package mpc

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
)

// SV7 framing. The stream after the magic is little-endian 32-bit words read
// most-significant-bit first, so bit b of the stream is bit 7-(b&7) of the byte
// at (b>>3)^3 within its word. The 28-byte header (magic plus six words) ends
// with the 8-bit encoder version, and the first frame's 20-bit length field
// follows it at bit 200. Frames are bit-packed with no alignment; after the
// header's last frame comes an 11-bit copy of the last frame's sample count,
// and when that count exceeds what the synthesis delay leaves in the final
// frame, one more frame (the decay frame) with its own length.

const (
	sv7HeaderLen  = 28
	sv7FirstFrame = 200
	// minFrameBits is the shortest frame the syntax allows: the two 4-bit
	// resolutions of band zero. A length field below it is damage.
	minFrameBits = 8
	// decayThreshold is the last-frame sample count above which the reference
	// decodes one frame past the header's count: the frame's samples less the
	// 481-sample synthesis delay do not fit in the frame before it.
	decayThreshold = musepack.FrameLength - musepack.SynthDelay
)

// sv7Stream is the hop walk's result and the seek scanner's cache.
type sv7Stream struct {
	frames  int64 // the header's frame count, 0 where it states none
	endBits int64 // the stream's whole-word length in bits, from base
	used    int64 // the bit position the walk's frames and tail fields end at
	// placeholder is the header's frame count where it is one mppenc writes
	// for an input of unknown length (sv7Placeholder): the walk counts the
	// frames, and the header's count stands only where they reach it.
	placeholder int64

	// checkpoints[k] is the bit position of frame k*checkpointFrames's length
	// field; frames in between are reached by hopping their lengths.
	checkpoints []int64
	// cursor is the frame whose length field sits at cursorPos, remembered
	// after every lookup so a sequential read hops nothing.
	cursor    int64
	cursorPos int64

	// The seek scanner: states[k] is the decoder state before frame
	// k*checkpointFrames, scanState the state before frame scanned.
	states    []musepack.State
	scanned   int64
	scanState musepack.State
	grew      bool
	scratch   []byte
}

// parseSV7 reads the header, peels trailers, and walks every frame.
func (d *Demuxer) parseSV7() error {
	h := d.w.BytesAt(d.base, sv7HeaderLen)
	if len(h) < sv7HeaderLen {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return malformed("SV7 header truncated")
	}
	frames := int64(binary.LittleEndian.Uint32(h[4:]))
	w2 := binary.LittleEndian.Uint32(h[8:])
	w3 := binary.LittleEndian.Uint32(h[12:])
	w4 := binary.LittleEndian.Uint32(h[16:])
	w5 := binary.LittleEndian.Uint32(h[20:])
	maxBand := int(w2 >> 24 & 0x3F)
	freq := int(w2 >> 16 & 3)
	last := int(w5 >> 20 & 0x7FF)
	switch {
	case maxBand < 1 || maxBand > musepack.MaxBands-1:
		return malformed("max band %d outside 1..31", maxBand)
	case last > musepack.FrameLength:
		return malformed("header states %d samples in the last frame, more than a frame holds", last)
	}
	pns := uint8(0)
	if h[3]>>4 != 0 {
		pns = 1
	}
	d.cfg = musepack.Config{
		StreamVersion:    7,
		Rate:             musepack.Rates[freq],
		Channels:         2,
		MaxBand:          maxBand,
		MS:               w2>>30&1 != 0,
		PNS:              pns,
		TrueGapless:      w5>>31 != 0,
		LastFrameSamples: last,
	}
	if err := d.cfg.Validate(); err != nil {
		return err
	}
	d.rg = sv7ReplayGain(uint16(w3>>16), uint16(w3), uint16(w4>>16), uint16(w4))
	d.sv7 = sv7Stream{frames: frames, cursor: -1}
	if sv7Placeholder(uint32(frames), d.cfg.Rate, last) {
		d.sv7.frames, d.sv7.placeholder = 0, frames
	}

	// A trailing tag starts no lower than the word the first frame ends in.
	floor := d.base + sv7HeaderLen
	d.sv7.endBits = ((d.w.DataEnd() - d.base) &^ 3) * 8
	if n, ok := d.sv7Bits(sv7FirstFrame, 20); ok && int(n) >= minFrameBits && int(n) <= maxFrameBits {
		floor = d.base + (sv7FirstFrame+20+int64(n)+31)>>5<<2
	}
	if err := d.w.Err(); err != nil {
		return err
	}
	if err := d.stripTrailers(floor); err != nil {
		return err
	}
	d.sv7.endBits = ((d.w.DataEnd() - d.base) &^ 3) * 8
	if err := d.sv7Walk(); err != nil {
		return err
	}
	d.tagBehindJunk(d.base + (d.sv7.used+31)>>5<<2)
	d.sv7.states = []musepack.State{musepack.InitialState()}
	d.sv7.scanState = d.sv7.states[0]
	return nil
}

// sv7Walk hops every frame's length field to the end of the stream. It is the
// only way to confirm an SV7 length (a frame states no position), it is where
// the header's last-frame count is checked against the stream's, and it
// records the checkpoint positions the seek path hops from. A header that
// counts no frames, or holds a placeholder, states no length: the frames are
// walked to the trailer behind the last (sv7End), else as far as they chain,
// and the stream is read as one whose header counts them. A placeholder
// stands where the frames reach it.
func (d *Demuxer) sv7Walk() error {
	s := &d.sv7
	pos := int64(sv7FirstFrame)
	present := int64(0)
	uncounted := s.frames == 0
	// atCount is where the placeholder's count of frames ends.
	atCount := int64(-1)
	// cand is the last place that reads as the trailer. The chain may run up
	// to two frames past it: a whole last frame counted 0 reads, with the
	// decay frame's length, as a frame, and the decay frame as maybe one
	// more. Real frames chaining further, as a quiet tail's do, make it no
	// end.
	type place struct{ pos, present int64 }
	cand := place{pos: -1}
	for uncounted || present < s.frames {
		if present%checkpointFrames == 0 {
			s.checkpoints = append(s.checkpoints, pos)
			// To the word the length field's read starts in, or that read
			// lands in front of the window and reads it all again; to the
			// trailer's where the walk may come back to it.
			from := pos
			if cand.pos >= 0 && present-cand.present <= 2 {
				from = cand.pos
			}
			d.w.Trim(d.base + (from>>3)&^3)
		}
		if uncounted {
			if present == s.placeholder {
				atCount = pos
			}
			if d.sv7End(pos) {
				cand = place{pos, present}
			}
		}
		n, ok := d.sv7Bits(pos, 20)
		switch {
		case d.w.Err() != nil:
			return d.w.Err()
		case uncounted && (!ok || int(n) < minFrameBits || int(n) > maxFrameBits || pos+20+int64(n) > s.endBits):
			// Where no frame follows, the chain ends.
		case !ok || int(n) < minFrameBits || int(n) > maxFrameBits || pos+20+int64(n) > s.endBits:
			if err := d.sv7Short(pos, present); err != nil {
				return err
			}
		default:
			pos += 20 + int64(n)
			present++
			continue
		}
		break
	}
	trailer := cand.pos >= 0 && present-cand.present <= 2
	if uncounted && s.placeholder != 0 && present >= s.placeholder {
		// The frames reach the placeholder's count, so it is the stream's.
		// Short of it, cut or not, it is no claim.
		uncounted, s.frames, s.placeholder = false, s.placeholder, 0
		pos, present = atCount, s.frames
		s.checkpoints = s.checkpoints[:(present+checkpointFrames-1)/checkpointFrames]
	}
	if uncounted {
		if trailer {
			pos, present = cand.pos, cand.present
		}
		// The checkpoints past the last frame are no frame's.
		s.checkpoints = s.checkpoints[:(present+checkpointFrames-1)/checkpointFrames]
		// libmpcdec plays mppenc's pipe output by its placeholder and loses
		// the decay frame (docs/notes/musepack-encoder-output.md, facts 2, 3
		// and 6); this plays the frames and the count behind them.
		switch {
		case s.placeholder != 0 && trailer && present > 0:
			d.note(d.base+4, "the header counts %d frames, mppenc's placeholder for an input of unknown length; the %d frames walked to the trailer stand for its count", s.placeholder, present)
		case s.placeholder != 0:
			if err := d.warn(d.base+4, "the header counts %d frames, mppenc's placeholder for an input of unknown length, and the %d frames walked end in no trailer", s.placeholder, present); err != nil {
				return err
			}
		case present > 0:
			to := "the stream's end"
			if trailer {
				to = "the trailer"
			}
			if err := d.warn(d.base+4, "the header counts no frames; the %d frames walked to %s stand for its count", present, to); err != nil {
				return err
			}
		case s.endBits > sv7HeaderLen*8:
			// The first frame cut short, or no frame where one is due.
			if err := d.warn(d.base+pos>>3, "the header counts no frames, and its first frame is not whole"); err != nil {
				return err
			}
		}
		s.frames = present
	}
	d.total = present

	// The declared length: the header's frame count with the last frame's
	// sample count applied for a true-gapless stream, else the synthesis
	// delay dropped from a whole number of frames.
	last := d.cfg.LastFrameSamples
	if last == 0 {
		last = musepack.FrameLength
	}
	// The placeholder's last-frame count is no claim: it is a whole frame's,
	// what a cut frame's bits of a quiet stream read as too.
	if present == s.frames && s.frames > 0 && (!uncounted || trailer || s.placeholder == 0 && d.countIs(pos, last)) {
		tail, field := d.sv7Bits(pos, 11)
		inStream := int(tail)
		if inStream == 0 {
			inStream = musepack.FrameLength
		}
		if field {
			pos += 11
			if inStream > musepack.FrameLength {
				if err := d.warn(d.base+pos>>3, "the stream states %d samples in its last frame, more than a frame holds; the header's %d stands", inStream, last); err != nil {
					return err
				}
			} else if inStream != last {
				// The reference plays the stream's count. A header count of
				// 1152 against another is mppenc's stdout or pipe output
				// (facts 2 and 4), no damage; any other difference is.
				const msg = "the header says the last frame holds %s, the stream says %d"
				said := fmt.Sprintf("%d samples", d.cfg.LastFrameSamples)
				if d.cfg.LastFrameSamples == 0 {
					said = "0 samples, a whole frame"
				}
				if d.cfg.LastFrameSamples == musepack.FrameLength {
					d.note(d.base+pos>>3, msg, said, inStream)
				} else if err := d.warn(d.base+pos>>3, msg, said, inStream); err != nil {
					return err
				}
				last = inStream
			}
		} else if d.w.Err() != nil {
			return d.w.Err()
		} else if err := d.warn(d.base+pos>>3, "the stream ends before its last-frame sample count"); err != nil {
			return err
		}
		if d.cfg.TrueGapless && last > decayThreshold {
			n, ok := d.sv7Bits(pos, 20)
			switch {
			case !ok || int(n) < minFrameBits || int(n) > maxFrameBits || pos+20+int64(n) > s.endBits:
				if d.w.Err() != nil {
					return d.w.Err()
				}
				if err := d.warn(d.base+pos>>3, "the last frame's %d samples need a decay frame the stream does not hold", last); err != nil {
					return err
				}
			default:
				if present%checkpointFrames == 0 {
					s.checkpoints = append(s.checkpoints, pos)
				}
				d.total = present + 1
				pos += 20 + int64(n)
			}
		}
	}
	if err := d.w.Err(); err != nil {
		return err
	}
	s.used = pos
	if err := d.sv7CutWord(); err != nil {
		return err
	}

	declared := int64(0)
	switch {
	case s.frames == 0:
	case d.cfg.TrueGapless:
		declared = (s.frames-1)*musepack.FrameLength + int64(last)
	default:
		declared = s.frames*musepack.FrameLength - musepack.SynthDelay
	}
	deliverable := max(d.total*musepack.FrameLength-musepack.SynthDelay, 0)
	samples := declared
	if deliverable < declared {
		if err := d.warn(d.w.DataEnd(), "the header declares %d samples but the frames present deliver %d", declared, deliverable); err != nil {
			return err
		}
		d.truncated = declared - deliverable
		samples = deliverable
	}
	d.track.Samples = samples
	d.track.Delay = musepack.SynthDelay
	// The count is a header claim the trim needs: the decay frame is decoded
	// whole and the trailing samples past the count are the filter's flush.
	d.track.SamplesExact = true
	return nil
}

// countIs reports whether the last-frame count field at pos agrees with the
// header's count, for a stream a walk counted that ended at no trailer, as a
// stream cut short does too: the field is read only where it agrees, and the
// header's count else stands with no decay frame behind it.
func (d *Demuxer) countIs(pos int64, last int) bool {
	tail, ok := d.sv7Bits(pos, 11)
	n := int(tail)
	if n == 0 {
		n = musepack.FrameLength
	}
	return ok && n == last
}

// sv7End reports whether the bits from pos to the data's end read as the
// trailer (sv7Trailer). A trailer ends within a frame of pos, so the read
// runs from pos's word, which the walk holds, and extends the window rather
// than moves it.
func (d *Demuxer) sv7End(pos int64) bool {
	end, w0 := d.sv7.endBits, (pos>>3)&^3
	if end-pos > 31+maxFrameBits+32 {
		return false
	}
	if n := end>>3 - w0; int64(len(d.w.BytesAt(d.base+w0, int(n)))) < n {
		return false
	}
	return sv7Trailer(pos, end, func(pos, n int64) int64 {
		v, _ := d.sv7Bits(pos, int(n))
		return int64(v)
	})
}

// sv7CutWord warns of a stream whose data ends inside the word its frames
// and trailer end in, or the zero word behind it: mppenc writes whole words
// (docs/notes/musepack-encoder-output.md, fact 4), so the stream was cut
// there, though every frame may be whole. Junk further behind is no cut.
func (d *Demuxer) sv7CutWord() error {
	end := d.w.DataEnd()
	tail := d.base + (d.sv7.used+31)>>5<<2
	if (end-d.base)&3 == 0 || end-tail >= 8 {
		return nil
	}
	return d.warn(end, "the stream ends %d bytes into a word: it was cut there", (end-d.base)&3)
}

// sv7RawPlaceholder is the frame count mppenc's pipe output states for raw
// PCM, which it reads at 44.1 kHz only: 75 frames a hertz, a day of audio.
const sv7RawPlaceholder = 75 * 44100

// sv7Placeholder reports whether a header holds the counts mppenc's pipe
// output states for an input of unknown length, with a whole last frame:
// 31250 frames a hertz for a WAV at any of the four rates, or
// sv7RawPlaceholder for raw PCM (docs/notes/musepack-encoder-output.md, facts
// 2 and 3).
func sv7Placeholder(frames uint32, rate, last int) bool {
	f := int64(frames)
	return last == musepack.FrameLength && (f == 31250*int64(rate) || rate == 44100 && f == sv7RawPlaceholder)
}

// sv7Short warns of a stream that ends, at pos, short of the frames its
// header counts.
func (d *Demuxer) sv7Short(pos, present int64) error {
	n, ok := d.sv7Bits(pos, 20)
	switch {
	case !ok:
		return d.warn(d.base+pos>>3, "the header counts %d frames but the stream ends after %d", d.sv7.frames, present)
	case int(n) < minFrameBits || int(n) > maxFrameBits:
		return d.warn(d.base+pos>>3, "frame %d declares %d bits, which no frame can hold; the stream ends there", present, n)
	}
	return d.warn(d.base+pos>>3, "frame %d runs past the end of the stream", present)
}

// sv7Bits reads n <= 32 bits at bit position pos of the word-swapped stream,
// or false when the read would leave the stream's whole-word extent or the
// source fails (the window's sticky error says which).
func (d *Demuxer) sv7Bits(pos int64, n int) (uint32, bool) {
	if pos < 0 || pos+int64(n) > d.sv7.endBits {
		return 0, false
	}
	m0 := pos >> 3
	w0 := m0 &^ 3
	wEnd := (m0+4)&^3 + 4
	buf := d.w.BytesAt(d.base+w0, int(wEnd-w0))
	if buf == nil && d.w.Err() != nil {
		return 0, false
	}
	var acc uint64
	for j := range int64(5) {
		acc <<= 8
		if i := int((m0 + j - w0) ^ 3); i < len(buf) {
			acc |= uint64(buf[i])
		}
	}
	return uint32(acc << (24 + pos&7) >> (64 - n)), true
}

// sv7Realign copies bitLen bits from bit position pos of the word-swapped
// stream into a byte-aligned run, pad bits zero, and returns it appended to
// dst.
func (d *Demuxer) sv7Realign(dst []byte, pos int64, bitLen int) ([]byte, bool) {
	if pos < 0 || pos+int64(bitLen) > d.sv7.endBits {
		return dst, false
	}
	m0 := pos >> 3
	shift := uint(pos & 7)
	count := (bitLen + 7) / 8
	w0 := m0 &^ 3
	wEnd := (m0+int64(count))&^3 + 4
	buf := d.w.BytesAt(d.base+w0, int(wEnd-w0))
	if buf == nil && d.w.Err() != nil {
		return dst, false
	}
	at := len(dst)
	dst = append(dst, make([]byte, count)...)
	lb := func(m int64) byte {
		if i := int((m - w0) ^ 3); i < len(buf) {
			return buf[i]
		}
		return 0
	}
	for j := range count {
		m := m0 + int64(j)
		b := lb(m) << shift
		if shift != 0 {
			b |= lb(m+1) >> (8 - shift)
		}
		dst[at+j] = b
	}
	if pad := count*8 - bitLen; pad > 0 {
		dst[at+count-1] &^= 1<<uint(pad) - 1
	}
	return dst, true
}

// sv7Frame returns the bit position and length of frame i's data, hopping
// from the frame after the last one looked up when that is i, else from the
// nearest checkpoint. The 11-bit tail field between the header's last frame
// and the decay frame is part of the hop.
func (d *Demuxer) sv7Frame(i int64) (pos int64, bitLen int, err error) {
	s := &d.sv7
	j := i / checkpointFrames * checkpointFrames
	pos = s.checkpoints[i/checkpointFrames]
	if i == s.cursor {
		j, pos = i, s.cursorPos
	}
	for ; ; j++ {
		n, ok := d.sv7Bits(pos, 20)
		if !ok {
			if d.w.Err() != nil {
				return 0, 0, d.w.Err()
			}
			return 0, 0, malformed("frame %d is no longer readable", j)
		}
		next := pos + 20 + int64(n)
		if j == s.frames-1 {
			next += 11
		}
		if j == i {
			s.cursor, s.cursorPos = i+1, next
			return pos + 20, int(n), nil
		}
		pos = next
	}
}

// sv7Packet builds the packet for frame i.
func (d *Demuxer) sv7Packet(i int64, pkt *container.Packet) error {
	pos, bitLen, err := d.sv7Frame(i)
	if err != nil {
		return err
	}
	d.w.Trim(d.base + (pos>>3)&^3) // the word sv7Realign's read starts in
	head := d.packetHeader(1, bitLen)
	var ok bool
	if d.pkt, ok = d.sv7Realign(d.pkt[:head], pos, bitLen); !ok {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return malformed("frame %d runs past the end of the stream", i)
	}
	*pkt = container.Packet{
		Track: 0,
		Packet: codec.Packet{
			Data: d.pkt,
			PTS:  i * musepack.FrameLength,
			Dur:  musepack.FrameLength,
			// No SV7 frame is a sync point on its own; the first is, and so
			// is one carrying the state the frames before it left behind.
			Sync: i == 0 || d.pending != nil,
		},
	}
	return nil
}

// sv7Advance scans frames [from, to) on top of st.
func (d *Demuxer) sv7Advance(st *musepack.State, from, to int64) error {
	s := &d.sv7
	for i := from; i < to; i++ {
		pos, bitLen, err := d.sv7Frame(i)
		if err != nil {
			return err
		}
		var ok bool
		if s.scratch, ok = d.sv7Realign(s.scratch[:0], pos, bitLen); !ok {
			if d.w.Err() != nil {
				return d.w.Err()
			}
			return malformed("frame %d runs past the end of the stream", i)
		}
		if err := musepack.ScanSV7Frame(s.scratch, bitLen, d.cfg, st); err != nil {
			return err
		}
	}
	return nil
}

// sv7StateAt returns the decoder state before frame i, scanning frames from
// the nearest cached checkpoint. The scan is incremental and remembered, and
// each interval is committed whole: a scan that fails partway leaves the cache
// where it was, so the retry does not start from a half-advanced state.
func (d *Demuxer) sv7StateAt(ctx context.Context, i int64) (musepack.State, error) {
	s := &d.sv7
	if i < s.scanned {
		k := i / checkpointFrames
		s.scanState = s.states[k]
		s.scanned = k * checkpointFrames
	}
	for s.scanned < i {
		if err := container.WalkCanceled(ctx, "musepack: "); err != nil {
			return musepack.State{}, err
		}
		next := min(i, (s.scanned/checkpointFrames+1)*checkpointFrames)
		st := s.scanState
		if err := d.sv7Advance(&st, s.scanned, next); err != nil {
			return musepack.State{}, err
		}
		s.scanState, s.scanned = st, next
		if s.scanned%checkpointFrames == 0 && int64(len(s.states)) == s.scanned/checkpointFrames {
			s.states = append(s.states, s.scanState)
			s.grew = true
		}
	}
	return s.scanState, nil
}

// replayGain is the stream's gain and peak information in the reference's
// storage form: a gain is a loudness in Q8.8 dB (replay gain = 64.82 - value/256),
// a peak is 20*log10 of the 16-bit peak in Q8.8. Zero means not set.
type replayGain struct {
	titleGain, titlePeak, albumGain, albumPeak uint16
}

// oldGainRef is the reference level the SV7 header's gains were measured
// against, MPC_OLD_GAIN_REF in the reference.
const oldGainRef = 64.82

// sv7ReplayGain converts the SV7 header's fields, which hold the gain in
// hundredths of a dB and the peak as a 16-bit sample value, into the storage
// form (streaminfo_read_header_sv7's conversion).
func sv7ReplayGain(titleGain, titlePeak, albumGain, albumPeak uint16) replayGain {
	conv := func(g uint16) uint16 {
		if g == 0 {
			return 0
		}
		v := int((oldGainRef-float64(int16(g))/100)*256 + .5)
		if v >= 1<<16 || v < 0 {
			return 0
		}
		return uint16(v)
	}
	peak := func(p uint16) uint16 {
		if p == 0 {
			return 0
		}
		return uint16(math.Log10(float64(p))*20*256 + .5)
	}
	return replayGain{conv(titleGain), peak(titlePeak), conv(albumGain), peak(albumPeak)}
}
