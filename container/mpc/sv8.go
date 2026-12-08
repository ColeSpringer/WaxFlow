package mpc

import (
	"context"
	"hash/crc32"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
)

// SV8 framing. After "MPCK" the stream is packets: a two-letter key (A-Z),
// a variable-length size counting the key, the size field and the payload,
// then the payload. SH (stream header) comes first and is mandatory; RG, EI,
// SO, ST and CT are metadata; AP is one block of frames; SE ends the stream
// and tags follow it.

// sv8Stream is the packet walk's result and the seek scanner's cache.
type sv8Stream struct {
	count      uint64 // the header's sample count, 0 unknown
	begSilence uint64
	fpb        int64 // frames per full block
	lastFrames int   // frames in the final delivered block

	// blocks[k] is the offset of audio block k<<stride; the blocks between two
	// entries are reached by hopping packet headers.
	blocks  []int64
	stride  uint
	present int64 // audio blocks in the stream
	seAt    int64 // offset of the end marker, -1 when none
	end     int64 // where the packets end: behind the end marker, or where the walk stopped
	soAt    int64 // offset the SO packet points at, -1 when none
	ctAt    int64 // offset of the chapter run, -1 when none
	stHead  int64 // offset of the ST packet's header, -1 when none
	// soUnset is an SO packet pointing at itself, as mpcenc's pipe output
	// leaves it (docs/notes/musepack-encoder-output.md, facts 7 and 7b).
	soUnset bool
	// cutAt is the offset of an audio block the data's end cuts short, the
	// last one, -1 when none; cutFrames the frames libmpcdec decodes of it,
	// and cutPad whether the last of them ends in the byte past the data,
	// which libmpcdec reads as zeros and its packet carries.
	cutAt     int64
	cutFrames int
	cutPad    bool

	// The seek scanner: rng[b] is the noise generator's two words at the start
	// of block b for every block scanned so far. Only the generator is state
	// across SV8 blocks, so that is all that is kept.
	rng  [][2]uint32
	grew bool
}

// sv8Block is one packet header.
type sv8Block struct {
	key     string
	hdrLen  int   // key plus size field
	payload int64 // payload bytes
}

// sv8Header reads the packet header at off. A key outside A-Z, a size that
// does not cover its own header, or a size that runs past the end of the
// stream is not a packet; the last rule is also what keeps every offset sum
// below the end, so none of them can wrap.
func (d *Demuxer) sv8Header(off int64) (sv8Block, bool) {
	b := d.w.BytesAt(off, 2+musepack.MaxVarintBytes)
	if len(b) < 3 {
		return sv8Block{}, false
	}
	for _, c := range b[:2] {
		if c < 'A' || c > 'Z' {
			return sv8Block{}, false
		}
	}
	size, n, ok := musepack.ReadVarint(b[2:])
	if !ok || size < uint64(2+n) || size > uint64(d.w.DataEnd()-off) {
		return sv8Block{}, false
	}
	return sv8Block{key: string(b[:2]), hdrLen: 2 + n, payload: int64(size) - int64(2+n)}, true
}

// sv8Cut reads the packet header at off as an audio block the end of the
// data cuts short, as an interrupted download leaves its last: a whole
// header whose size, within the block bound, runs past the end.
func (d *Demuxer) sv8Cut(off int64) (sv8Block, bool) {
	b := d.w.BytesAt(off, 2+musepack.MaxVarintBytes)
	if len(b) < 3 || string(b[:2]) != "AP" {
		return sv8Block{}, false
	}
	size, n, ok := musepack.ReadVarint(b[2:])
	if !ok || size < uint64(2+n) || size <= uint64(d.w.DataEnd()-off) || size-uint64(2+n) > maxBlockBytes {
		return sv8Block{}, false
	}
	return sv8Block{key: "AP", hdrLen: 2 + n, payload: int64(size) - int64(2+n)}, true
}

// sv8At reads the packet header at off, where the block cut short reads as
// the bytes left of it.
func (d *Demuxer) sv8At(off int64) (sv8Block, bool) {
	if off != d.sv8.cutAt {
		return d.sv8Header(off)
	}
	blk, ok := d.sv8Cut(off)
	blk.payload = d.w.DataEnd() - off - int64(blk.hdrLen)
	return blk, ok
}

// strayByte reports whether the byte at off is the zero byte mpcenc's pipe
// output holds between its last audio block and its seek table, behind an SO
// packet left at zero, for an input of known length or not
// (docs/notes/musepack-encoder-output.md, facts 7 and 7b). It belongs to no
// packet and nothing is lost, so it is passed over unreported.
func (d *Demuxer) strayByte(off int64) bool {
	if !d.sv8.soUnset {
		return false
	}
	if b := d.w.BytesAt(off, 1); len(b) != 1 || b[0] != 0 {
		return false
	}
	blk, ok := d.sv8Header(off + 1)
	return ok && blk.key == "ST"
}

// parseSV8 reads the header packets up to the first audio block, peels the
// trailers, and walks every packet to the end marker.
func (d *Demuxer) parseSV8() error {
	s := &d.sv8
	*s = sv8Stream{seAt: -1, soAt: -1, ctAt: -1, stHead: -1, cutAt: -1}
	haveSH := false
	pos := d.base + 4
	var firstAP, firstEnd int64
	for {
		blk, ok := d.sv8Header(pos)
		if !ok {
			if d.w.Err() != nil {
				return d.w.Err()
			}
			// The first audio block cut short holds the only audio there is.
			// A footer may point anywhere behind its header.
			if blk, ok := d.sv8Cut(pos); ok {
				firstAP, firstEnd = pos, pos+int64(blk.hdrLen)
				break
			}
			if d.w.Err() != nil {
				return d.w.Err()
			}
			return malformed("no whole packet at offset %d before the first audio packet", d.log.At(pos))
		}
		if blk.key == "AP" {
			firstAP, firstEnd = pos, pos+int64(blk.hdrLen)+blk.payload
			break
		}
		if blk.payload > maxHeaderPacket {
			return malformed("%s packet of %d bytes exceeds the %d-byte bound", blk.key, blk.payload, maxHeaderPacket)
		}
		payload := d.w.BytesAt(pos+int64(blk.hdrLen), int(blk.payload))
		if int64(len(payload)) != blk.payload {
			if d.w.Err() != nil {
				return d.w.Err()
			}
			return malformed("%s packet truncated", blk.key)
		}
		switch blk.key {
		case "SH":
			if err := d.parseSH(payload); err != nil {
				return err
			}
			haveSH = true
		case "RG":
			d.parseRG(payload)
		case "EI":
			d.parseEI(payload)
		case "SO":
			if ptr, _, ok := musepack.ReadVarint(payload); ok {
				s.soAt = pos + int64(ptr)
				s.soUnset = ptr == 0
			}
		case "ST":
			s.stHead = pos
		}
		pos += int64(blk.hdrLen) + blk.payload
	}
	if !haveSH {
		return malformed("no stream header before the first audio packet")
	}

	if err := d.stripTrailers(firstEnd); err != nil {
		return err
	}
	if err := d.sv8Walk(firstAP); err != nil {
		return err
	}
	d.tagBehindJunk(s.end)
	init := musepack.InitialState()
	d.sv8.rng = [][2]uint32{init.RNG}
	return nil
}

// streamHeader is what a stream header packet states.
type streamHeader struct {
	cfg            musepack.Config
	count, silence uint64
}

// parseSH reads the stream header packet into the stream's shape and count.
func (d *Demuxer) parseSH(p []byte) error {
	h, err := readSH(p)
	if err != nil {
		return err
	}
	d.cfg = h.cfg
	d.sv8.count, d.sv8.begSilence = h.count, h.silence
	d.sv8.fpb = int64(d.cfg.FramesPerBlock())
	return nil
}

// readSH reads a stream header packet: a CRC over the rest of it, the
// stream version, the sample count and beginning silence, then the shape.
func readSH(p []byte) (streamHeader, error) {
	if len(p) < 4 {
		return streamHeader{}, malformed("stream header of %d bytes", len(p))
	}
	r := musepack.NewBitReader(p)
	crc := r.Bits(32)
	if crc != crc32.ChecksumIEEE(p[4:]) {
		return streamHeader{}, malformed("stream header fails its CRC")
	}
	if v := r.Bits(8); v != 8 {
		return streamHeader{}, malformed("stream header version %d, want 8", v)
	}
	count, ok1 := r.Varint()
	silence, ok2 := r.Varint()
	if !ok1 || !ok2 {
		return streamHeader{}, malformed("stream header truncated")
	}
	freq := int(r.Bits(3))
	maxBand := int(r.Bits(5)) + 1
	channels := int(r.Bits(4)) + 1
	ms := r.Bits(1) != 0
	blockPwr := int(r.Bits(3)) * 2
	if r.Overrun() {
		return streamHeader{}, malformed("stream header truncated")
	}
	if musepack.Rates[freq] == 0 {
		return streamHeader{}, malformed("sample rate index %d is reserved", freq)
	}
	// A count above this is not a length any stream could deliver, and it
	// would overflow the sample arithmetic downstream.
	const maxCount = 1 << 40
	if count > maxCount || silence > count {
		return streamHeader{}, malformed("stream header declares %d samples with %d of beginning silence", count, silence)
	}
	h := streamHeader{
		cfg: musepack.Config{
			StreamVersion: 8,
			Rate:          musepack.Rates[freq],
			Channels:      channels,
			MaxBand:       maxBand,
			MS:            ms,
			BlockPwr:      blockPwr,
			PNS:           musepack.PNSUnknown,
			TrueGapless:   true,
		},
		count:   count,
		silence: silence,
	}
	if err := h.cfg.Validate(); err != nil {
		return streamHeader{}, err
	}
	return h, nil
}

// parseRG reads the replay gain packet. Only version 1 is known; the reference
// ignores any other, and so does this.
func (d *Demuxer) parseRG(p []byte) {
	if len(p) < 9 || p[0] != 1 {
		return
	}
	r := musepack.NewBitReader(p[1:])
	d.rg = replayGain{
		titleGain: uint16(r.Bits(16)), titlePeak: uint16(r.Bits(16)),
		albumGain: uint16(r.Bits(16)), albumPeak: uint16(r.Bits(16)),
	}
}

// parseEI reads the encoder info packet, whose PNS flag is what decides
// whether a seek must walk the noise generator.
func (d *Demuxer) parseEI(p []byte) {
	if len(p) < 1 {
		return
	}
	d.cfg.PNS = p[0] & 1
}

// sv8Walk hops every packet from the first audio block to the end marker,
// recording the audio blocks' positions and the chapter run, and reconciles
// the header's sample count with the blocks present.
func (d *Demuxer) sv8Walk(first int64) error {
	s := &d.sv8
	pos := first
	end := d.w.DataEnd()
	for pos < end {
		blk, ok := d.sv8Header(pos)
		if !ok {
			if d.w.Err() != nil {
				return d.w.Err()
			}
			if d.strayByte(pos) {
				pos++
				continue
			}
			blk, cut := d.sv8Cut(pos)
			if cut {
				var err error
				if cut, err = d.sv8CutFrames(pos, blk); err != nil {
					return err
				}
			}
			if cut {
				s.retain(pos)
				s.present++
				s.cutAt = pos
				if err := d.warn(pos, "audio block %d is cut short: %d of its %d bytes are present",
					s.present-1, end-pos-int64(blk.hdrLen), blk.payload); err != nil {
					return err
				}
				pos = end
				break
			}
			if d.w.Err() != nil {
				return d.w.Err()
			}
			if pos == first {
				return malformed("no whole packet at offset %d before the first audio packet", d.log.At(pos))
			}
			if err := d.warn(pos, "%d trailing bytes are not a whole packet, dropped", end-pos); err != nil {
				return err
			}
			break
		}
		if blk.key == "SE" {
			s.seAt = pos
			pos += int64(blk.hdrLen) + blk.payload
			break
		}
		switch blk.key {
		case "AP":
			if blk.payload > maxBlockBytes {
				return malformed("audio block of %d bytes exceeds the %d-byte bound", blk.payload, maxBlockBytes)
			}
			s.retain(pos)
			s.present++
			s.ctAt = -1
		case "CT":
			if s.ctAt < 0 {
				s.ctAt = pos
			}
		default:
			if blk.key == "ST" && pos == s.soAt {
				s.stHead = pos
			}
			s.ctAt = -1
		}
		pos += int64(blk.hdrLen) + blk.payload
		d.w.Trim(pos)
	}
	s.end = pos
	if s.seAt < 0 {
		if err := d.warn(end, "the stream has no end marker"); err != nil {
			return err
		}
		// The reference reads the chapter run that ends at the end marker;
		// with no marker there is no such run.
		s.ctAt = -1
	}
	d.track.Delay = musepack.SynthDelay + int64(s.begSilence)
	s.lastFrames = int(s.fpb)
	d.settleCount()
	if err := d.readChapters(); err != nil {
		return err
	}
	if s.count == 0 {
		return d.sv8UnknownLength()
	}

	// The frame total follows from the count the way the reference decodes:
	// frames while decoded < count + delay, so ceil((count + 481) / 1152).
	// The reference stops there whatever the block holds behind it, which is
	// how mpccut's last block, kept whole, reads.
	frames := sv8FramesFor(s.count)
	blocks := (frames + s.fpb - 1) / s.fpb
	samples := int64(s.count - s.begSilence)
	whole, cut := d.sv8Present()
	if present := whole*s.fpb + int64(cut); present < frames {
		deliverable := max(present*musepack.FrameLength-d.track.Delay, 0)
		var err error
		if s.cutAt < 0 {
			err = d.warn(end, "the header declares %d samples in %d blocks but only %d blocks are present, delivering %d",
				samples, blocks, whole, deliverable)
		} else {
			err = d.warn(end, "the header declares %d samples in %d frames but only %d whole frames are present, delivering %d",
				samples, frames, present, deliverable)
		}
		if err != nil {
			return err
		}
		d.total = whole
		if cut > 0 {
			d.total++
			s.lastFrames = cut
		}
		d.truncated = samples - deliverable
		samples = deliverable
	} else {
		d.total = blocks
		s.lastFrames = int(frames - (blocks-1)*s.fpb)
	}
	d.track.Samples = samples
	d.track.SamplesExact = true
	return nil
}

// sv8FramesFor is how many frames the reference decodes for a count.
func sv8FramesFor(count uint64) int64 {
	return (int64(count) + musepack.SynthDelay + musepack.FrameLength - 1) / musepack.FrameLength
}

// sv8Present counts the audio present: the whole blocks, and the frames of a
// block cut short behind them.
func (d *Demuxer) sv8Present() (whole int64, cut int) {
	s := &d.sv8
	if s.cutAt < 0 {
		return s.present, 0
	}
	return s.present - 1, s.cutFrames
}

// sv8CutFrames reads the bytes left of a block cut short, at off, for the
// frames libmpcdec decodes of them (musepack.WholeSV8Frames). Where they hold
// a full block's frames and a byte or more behind them, the block's size is
// no cut's but damage, and it is read as no block, as a size running past
// the data was before blocks cut short were read.
func (d *Demuxer) sv8CutFrames(off int64, blk sv8Block) (bool, error) {
	from := off + int64(blk.hdrLen)
	n := d.w.DataEnd() - from
	p := d.w.BytesAt(from, int(n))
	if int64(len(p)) != n {
		return false, d.w.Err()
	}
	frames, end := musepack.WholeSV8Frames(p, d.cfg)
	if int64(frames) == d.sv8.fpb && end+8 <= len(p)*8 {
		return false, nil
	}
	d.sv8.cutFrames, d.sv8.cutPad = frames, end > len(p)*8
	return true, nil
}

// sv8UnknownLength settles a stream whose header states no sample count, or
// only mpcenc's placeholder for one. Every block but the last is full; the
// last one states nothing, so its frames are counted by parsing it, and the
// stream delivers everything its frames hold less the synthesis delay. A last
// block that does not parse is read as a full one and the length becomes
// advisory, which the decode then reports at that block; one cut short
// delivers the frames that parse whole.
func (d *Demuxer) sv8UnknownLength() error {
	s := &d.sv8
	d.total = s.present
	if s.present == 0 {
		d.track.Samples = 0
		d.track.SamplesExact = true
		return nil
	}
	last := int64(s.lastFrames)
	exact := true
	if s.cutAt >= 0 {
		if last = int64(s.cutFrames); last == 0 {
			d.total--
			last = s.fpb
		}
		s.lastFrames = int(last)
	} else if p, err := d.sv8Payload(s.present - 1); err != nil {
		return err
	} else if frames, err := musepack.CountSV8Frames(p, d.cfg); err == nil {
		last = int64(frames)
		s.lastFrames = frames
	} else {
		exact = false
		if err := d.warn(d.w.DataEnd(), "the stream states no length and its last block does not parse (%v); reading it as a full block", err); err != nil {
			return err
		}
	}
	if d.total == 0 {
		d.track.Samples = 0
	} else {
		d.track.Samples = max((d.total-1)*s.fpb*musepack.FrameLength+last*musepack.FrameLength-d.track.Delay, 0)
	}
	d.track.SamplesExact = exact
	return nil
}

// settleCount reads the count an mpcenc stream written to a pipe states.
// mpcenc's pipe output from an input of unknown length (a WAV whose sizes say
// 0 or 0xFFFFFFFF, or raw PCM) holds a placeholder count in its stream header
// and, behind the end marker, a second stream header byte-identical to the
// one its file output has, which states the true count
// (docs/notes/musepack-encoder-output.md, fact 7).
//
// The header behind the end marker is the encoder's own statement of the
// length, so where the blocks bear it out it is the length. A placeholder
// the blocks do not bear out states none, and the frames present are counted
// as for a stream of unknown length. libmpcdec reads neither: it takes the
// placeholder and decodes until a frame fails, playing every frame less the
// delay and ending in an error (fact 8). Where no header follows the marker
// the counted length is exactly that; where one does, the read departs from
// libmpcdec and stops at the encoder's count, short of its flush. Neither is
// damage.
func (d *Demuxer) settleCount() {
	s := &d.sv8
	if h, ok := d.trailingSH(); ok && h.count != s.count && h.silence == s.begSilence && d.sv8Holds(h.count) {
		d.note(s.end, "the stream header states %d samples, and the one mpcenc wrote behind the end marker %d, which is read",
			s.count-s.begSilence, h.count-h.silence)
		s.count = h.count
		return
	}
	if s.count != 0 && placeholderCount(d.cfg.Rate, s.count) && !d.sv8Holds(s.count) {
		d.note(d.base+4, "the stream header states mpcenc's placeholder of %d samples for an input of unknown length; the length is the frames present", s.count)
		s.count = 0
	}
}

// placeholderCount reports whether count is a length mpcenc's pipe output
// states for an input of unknown length: (rate * 36000000) mod 2^32 for a WAV
// at any of the four rates, 3810240000 for raw PCM at 44.1 kHz (fact 7).
func placeholderCount(rate int, count uint64) bool {
	return count == uint64(uint32(36_000_000*uint64(rate))) || rate == 44100 && count == 86400*44100
}

// trailingSH reads a stream header right behind the end marker, of the
// stream's own shape.
func (d *Demuxer) trailingSH() (streamHeader, bool) {
	s := &d.sv8
	if s.seAt < 0 {
		return streamHeader{}, false
	}
	blk, ok := d.sv8Header(s.end)
	if !ok || blk.key != "SH" || blk.payload > maxHeaderPacket {
		return streamHeader{}, false
	}
	p := d.w.BytesAt(s.end+int64(blk.hdrLen), int(blk.payload))
	if int64(len(p)) != blk.payload {
		return streamHeader{}, false
	}
	h, err := readSH(p)
	if err != nil {
		return streamHeader{}, false
	}
	h.cfg.PNS = d.cfg.PNS
	return h, h.cfg == d.cfg
}

// sv8Holds reports whether the blocks present hold exactly the frames a count
// needs: as many blocks, all whole, the last of them those frames and its
// padding.
func (d *Demuxer) sv8Holds(count uint64) bool {
	s := &d.sv8
	frames := sv8FramesFor(count)
	blocks := (frames + s.fpb - 1) / s.fpb
	if s.cutAt >= 0 || blocks != s.present || blocks == 0 {
		return false
	}
	p, err := d.sv8Payload(blocks - 1)
	return err == nil && musepack.SV8BlockHolds(p, int(frames-(blocks-1)*s.fpb), d.cfg)
}

// retain records an audio block's position at the current stride, halving
// the table's density when it outgrows the cap, as the reference does.
func (s *sv8Stream) retain(off int64) {
	if s.present&(1<<s.stride-1) == 0 {
		s.blocks = append(s.blocks, off)
	}
	if len(s.blocks) > maxSeekEntriesKept {
		kept := s.blocks[:0]
		for i := 0; i < len(s.blocks); i += 2 {
			kept = append(kept, s.blocks[i])
		}
		s.blocks = kept
		s.stride++
	}
}

// sv8BlockAt returns the offset of audio block b, hopping from the nearest
// retained entry over whatever packets sit between blocks.
func (d *Demuxer) sv8BlockAt(b int64) (int64, error) {
	s := &d.sv8
	k := b >> s.stride
	off := s.blocks[k]
	for i := k << s.stride; i < b; {
		blk, ok := d.sv8Header(off)
		if !ok {
			if d.w.Err() != nil {
				return 0, d.w.Err()
			}
			return 0, malformed("audio block %d is no longer readable", i)
		}
		off += int64(blk.hdrLen) + blk.payload
		for {
			next, ok := d.sv8At(off)
			if !ok {
				if d.w.Err() != nil {
					return 0, d.w.Err()
				}
				return 0, malformed("audio block %d is no longer readable", i+1)
			}
			if next.key == "AP" {
				break
			}
			off += int64(next.hdrLen) + next.payload
		}
		i++
	}
	return off, nil
}

// sv8Frames is how many frames block b delivers.
func (d *Demuxer) sv8Frames(b int64) int {
	if b == d.total-1 {
		return d.sv8.lastFrames
	}
	return int(d.sv8.fpb)
}

// sv8Payload returns block b's payload.
func (d *Demuxer) sv8Payload(b int64) ([]byte, error) {
	off, err := d.sv8BlockAt(b)
	if err != nil {
		return nil, err
	}
	blk, ok := d.sv8At(off)
	if !ok || blk.key != "AP" {
		if d.w.Err() != nil {
			return nil, d.w.Err()
		}
		return nil, malformed("audio block %d is no longer readable", b)
	}
	d.w.Trim(off)
	p := d.w.BytesAt(off+int64(blk.hdrLen), int(blk.payload))
	if int64(len(p)) != blk.payload {
		if d.w.Err() != nil {
			return nil, d.w.Err()
		}
		return nil, malformed("audio block %d truncated", b)
	}
	return p, nil
}

// sv8Packet builds the packet for block b.
func (d *Demuxer) sv8Packet(b int64, pkt *container.Packet) error {
	p, err := d.sv8Payload(b)
	if err != nil {
		return err
	}
	frames := d.sv8Frames(b)
	head := d.packetHeader(frames, 0)
	d.pkt = append(d.pkt[:head], p...)
	if d.sv8Padded(b) {
		d.pkt = append(d.pkt, 0)
	}
	*pkt = container.Packet{
		Track: 0,
		Packet: codec.Packet{
			Data: d.pkt,
			PTS:  b * d.sv8.fpb * musepack.FrameLength,
			Dur:  int64(frames) * musepack.FrameLength,
			// Every block starts with a key frame, but the noise generator
			// runs through blocks unreset, so a block is an exact resume point
			// only when nothing draws from it or the state comes with it, the
			// same rule the SV7 packets follow.
			Sync: b == 0 || d.pending != nil || d.cfg.PNS == 0,
		},
	}
	return nil
}

// sv8Padded reports whether block b is the block cut short whose last frame
// ends in the byte past the data, which its packet carries as zeros.
func (d *Demuxer) sv8Padded(b int64) bool {
	return d.sv8.cutPad && b == d.sv8.present-1
}

// sv8Advance scans block b on top of st.
func (d *Demuxer) sv8Advance(st *musepack.State, b int64) error {
	p, err := d.sv8Payload(b)
	if err != nil {
		return err
	}
	if d.sv8Padded(b) {
		p = append(p[:len(p):len(p)], 0)
	}
	return musepack.ScanSV8Block(p, d.sv8Frames(b), d.cfg, st)
}

// sv8StateAt returns the noise-generator state at the start of block b. With
// noise substitution declared off nothing ever draws from it, so the state is
// the initial one; otherwise (on, or undeclared) the blocks before b are
// scanned, incrementally and remembered.
//
// The declaration is the encoder's, and it is trusted the way a LAME tag or
// an iTunSMPB atom is: both encoders' declarations agree with their streams
// on every cell (TestNoiseDeclarationMatchesUse), and a stream that lied would
// resume after a seek with a different noise realisation, not wrong audio.
func (d *Demuxer) sv8StateAt(ctx context.Context, b int64) (musepack.State, error) {
	s := &d.sv8
	if d.cfg.PNS == 0 {
		return musepack.InitialState(), nil
	}
	for int64(len(s.rng)) <= b {
		if err := container.WalkCanceled(ctx, "musepack: "); err != nil {
			return musepack.State{}, err
		}
		i := int64(len(s.rng)) - 1
		st := musepack.State{RNG: s.rng[i]}
		if err := d.sv8Advance(&st, i); err != nil {
			return musepack.State{}, err
		}
		s.rng = append(s.rng, st.RNG)
		s.grew = true
	}
	return musepack.State{RNG: s.rng[b]}, nil
}
