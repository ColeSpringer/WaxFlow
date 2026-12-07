package mpc

import (
	"context"
	"fmt"
	"io"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/apev2"
	"github.com/colespringer/waxflow/container/internal/diag"
	"github.com/colespringer/waxflow/container/internal/headcopy"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/internal/trailer"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/waxerr"
)

var (
	_ container.Demuxer   = (*Demuxer)(nil)
	_ container.Seeker    = (*Demuxer)(nil)
	_ container.Warner    = (*Demuxer)(nil)
	_ container.Tagger    = (*Demuxer)(nil)
	_ container.Chapterer = (*Demuxer)(nil)
	_ container.Indexer   = (*Demuxer)(nil)
)

// DemuxerVersion is this demuxer's term in the ADR-0004 cache key, carried
// by its track. Bump it for a change that makes the demuxer deliver other
// samples or tags for a file that has not changed.
const DemuxerVersion = "mpc-demux-3"

// Demuxer reads one Musepack track from a native .mpc source.
type Demuxer struct {
	// src is the raw source, for the walk of a leading tag past the window.
	src container.Source
	w   srcwin.Window
	// base is the byte offset of the magic: nonzero when a tag or padding sits
	// in front of it. SV7 word positions and SV8 seek-table entries are both
	// measured from here.
	base int64

	cfg      musepack.Config
	track    container.Track
	tags     map[string][]string
	chapters []container.Chapter
	log      diag.Log
	rg       replayGain

	// total is how many packets the stream delivers (SV7 frames, SV8
	// blocks) and next the one ReadPacket yields next.
	total int64
	next  int64
	pkt   []byte
	// pending is the decoder state a seek landing owes the next packet.
	pending *musepack.State
	// truncated is how far the header's length runs past what the packets
	// present deliver (container.Truncated).
	truncated int64

	sv7 sv7Stream
	sv8 sv8Stream
}

// NewDemuxer parses the header of a Musepack source, verifies its declared
// length against the packets present, and positions on the first frame. The
// returned Demuxer implements container.Seeker, container.Warner,
// container.Tagger, container.Chapterer, and container.Indexer.
func NewDemuxer(src container.Source, opts *container.DemuxerOptions) (*Demuxer, error) {
	d := &Demuxer{src: src, w: srcwin.New(src, src.Size(), "musepack: reading stream data"), log: diag.New("musepack: ", opts)}
	if err := d.parse(); err != nil {
		return nil, err
	}
	return d, nil
}

// malformed reports bytes that deviate from this format: truncated,
// inconsistent, or out of range. See [waxerr.Malformed] for the rule that
// divides it from unsupported.
func malformed(format string, args ...any) error {
	return waxerr.Malformed("musepack: ", format, args...)
}

// unsupported names a well-formed stream this build does not cover. It is a
// different answer from malformed and carries a different code: the file is
// fine and we are not, which is a thing a caller can act on. See
// [waxerr.Malformed] for the rule.
func unsupported(format string, args ...any) error {
	return waxerr.Unsupported("musepack: ", format, args...)
}

// warn records tolerated damage, or fails in strict mode.
func (d *Demuxer) warn(off int64, format string, args ...any) error {
	return d.log.Warn(off, format, args...)
}

// note records a Warning that Strict must not escalate: this build doing
// something with a well-formed file that a caller should know about, rather
// than damage in the file. See [container.Note].
func (d *Demuxer) note(off int64, format string, args ...any) {
	d.log.Note(off, format, args...)
}

func (d *Demuxer) parse() error {
	base, err := d.findMagic()
	if err != nil {
		return err
	}
	d.base = base
	head := d.w.BytesAt(base, 4)
	if len(head) < 4 {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return malformed("stream header truncated")
	}
	switch {
	case string(head) == "MPCK":
		err = d.parseSV8()
	case string(head[:3]) == "MP+" && head[3]&0x0F == 7:
		err = d.parseSV7()
	case string(head[:3]) == "MP+":
		// The stream versions before SV7 share the magic and nothing else; the
		// reference refuses them too.
		return unsupported("Musepack SV%d is not supported: only SV7 and SV8 are", head[3]&0x0F)
	default:
		return malformed("not a Musepack stream")
	}
	if err != nil {
		return err
	}
	if err := d.w.Err(); err != nil {
		return err
	}
	f := d.cfg.Format()
	if err := f.Valid(); err != nil {
		return container.UnusableFormat("musepack", f, err)
	}
	blob, err := d.cfg.MarshalBinary()
	if err != nil {
		return err
	}
	d.track.Codec = codec.Musepack
	d.track.DemuxerVersion = DemuxerVersion
	d.track.CodecConfig = blob
	d.track.Fmt = f
	d.track.Default = true
	return nil
}

// findMagic locates the stream magic: at the end of a leading ID3v2 tag when
// there is one, else within the junk allowance. A "MP+" with a stream version
// this decoder refuses still counts as found, so the refusal can name it. A
// leading tag whose declared size leads to no magic, past the data or inside
// the stream, ends where its frames and padding do: the magic is looked for
// from there, past a copy of the stream's head a tagger left ahead of it, and
// the size is damage.
func (d *Demuxer) findMagic() (int64, error) {
	from := id3.Size(d.w.Peek(0, 10))
	end := d.w.DataEnd()
	refused := malformed("not a Musepack stream")
	if from <= end {
		off, ok := d.magicIn(from, from+maxJunk)
		switch {
		case ok:
			return off, nil
		case d.w.Err() != nil:
			return 0, d.w.Err()
		case from == 0:
			return 0, refused
		}
	} else {
		refused = malformed("leading ID3v2 tag declares %d bytes, past the %d the data holds", from, end)
	}
	t, _, err := id3.Walk(d.src, 0, end, magicStop)
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeSourceUnreadable, "musepack: reading stream data", err)
	}
	at := t.ContentEnd()
	off, ok := d.magicIn(at, at+maxJunk)
	if !ok {
		if d.w.Err() != nil {
			return 0, d.w.Err()
		}
		return 0, refused
	}
	if next, ok := d.magicIn(off+1, off+maxJunk); ok && d.copies(off, next) {
		off = next
	}
	if err := d.warn(0, "leading ID3v2 tag declares %d bytes, but the stream starts %d bytes in", from, off); err != nil {
		return 0, err
	}
	return off, nil
}

// copies reports whether the bytes at off are a copy of the head of the
// stream at next cut short (headcopy): the stream there is confirmed by its
// header, and must hold its first audio.
func (d *Demuxer) copies(off, next int64) bool {
	b := append([]byte(nil), d.w.Peek(off, int(next-off))...)
	head := append([]byte(nil), d.w.Peek(next, headcopy.Match)...)
	return headcopy.Ahead(b, head, Opens(d.w.Peek(next, opensNeed)), d.audioAt(next), Whole)
}

// audioAt reports whether the stream whose magic is at off holds its first
// audio whole within the data: for SV8, header packets that chain from the
// magic to an audio block, no more of them than a stream's chapters and its
// other headers; for SV7, the first frame. A stream's head cut short holds
// none.
func (d *Demuxer) audioAt(off int64) bool {
	if string(d.w.BytesAt(off, 4)) != "MPCK" {
		n, ok := sv7BitsIn(d.w.Peek(off, sv7FirstFrame/8+8), sv7FirstFrame, 20)
		return ok && n > 0 && off+(sv7FirstFrame+20+int64(n)+31)>>5<<2 <= d.w.DataEnd()
	}
	pos := off + 4
	for range maxChapters + 8 {
		blk, ok := d.sv8Header(pos)
		switch {
		case !ok:
			return false
		case blk.key == "AP":
			return true
		case blk.payload > maxHeaderPacket:
			return false
		}
		pos += int64(blk.hdrLen) + blk.payload
	}
	return false
}

// magicIn returns the first magic that starts in [from, limit). The one at
// from is tried first, through the window the header behind it is parsed
// from. Only junk pays the scan.
func (d *Demuxer) magicIn(from, limit int64) (int64, bool) {
	if from < limit && isMagic(d.w.BytesAt(from, 4)) {
		return from, true
	}
	return d.w.Scan(from, limit, []byte("MP"), 4, func(_ int64, hdr []byte) srcwin.Verdict {
		if isMagic(hdr) {
			return srcwin.Take
		}
		return srcwin.Skip
	})
}

// isMagic reports whether h is a stream magic: "MPCK", or "MP+" and a stream
// version of 4 to 7.
func isMagic(h []byte) bool {
	return len(h) == 4 && (string(h) == "MPCK" || (string(h[:3]) == "MP+" && h[3]&0x0F >= 4 && h[3]&0x0F <= 7))
}

// stripTrailers peels the tags a tagger appended after the audio, shrinking
// the window's data end so the packet walk never runs into them. The APEv2
// block is also where the track's tags come from. No warning for a tag: one
// after the audio is the normal shape of a .mpc file rather than damage
// recovered from. floor is where the first frame or audio packet ends: a
// footer that points in front of it is not a tag, and stays.
func (d *Demuxer) stripTrailers(floor int64) error {
	// The probes read the tail through a window of their own, or they would
	// move the window off the head and the walk would read the head again.
	// They decide where the audio ends, so a read that fails is the open's.
	end, refused, bad := d.w.DataEnd(), int64(0), false
	var tags map[string][]string
	if _, err := d.w.Try(false, func() bool {
		end, tags = trailer.PeelAll(&d.w, trailer.APEv2|trailer.ID3v1|trailer.ID3v2|trailer.Lyrics3, floor, end)
		refused, bad = trailer.Refused(&d.w, floor, end)
		return true
	}); err != nil {
		return err
	}
	d.tags = tags
	if bad {
		if err := d.warn(end-apev2.FooterLen, "an APEv2 footer places its tag at offset %d, inside the first frame; not read", d.log.At(refused)); err != nil {
			return err
		}
	}
	d.w.SetDataEnd(end)
	return nil
}

// tagBehindJunk reads the APEv2 tag that bytes no peel recognizes hide from
// it, when the peel found none and the stream's own structure ends at from,
// short of the data's end. That structure still says where the audio ends. A
// read that fails is no answer.
func (d *Demuxer) tagBehindJunk(from int64) {
	if d.tags != nil || d.w.DataEnd()-from < apev2.FooterLen {
		return
	}
	d.w.Try(false, func() bool {
		d.tags, _, _ = trailer.Behind(&d.w, from, d.w.DataEnd())
		return true
	})
}

// Tracks returns the single Musepack track.
func (d *Demuxer) Tracks() []container.Track { return []container.Track{d.track} }

// Warnings returns damage tolerated during parsing.
func (d *Demuxer) Warnings() []container.Warning { return d.log.List() }

// DamageCount implements container.Damaged.
func (d *Demuxer) DamageCount() int { return d.log.DamageCount() }

// TruncatedSamples implements container.Truncated.
func (d *Demuxer) TruncatedSamples(int) int64 { return d.truncated }

// ReadPacket yields one frame (SV7) or one block (SV8) behind the header the
// decoder reads, with the decoder state a seek landing owes in front of the
// first packet after it. Packet data is reused across calls.
func (d *Demuxer) ReadPacket(pkt *container.Packet) error {
	if d.next >= d.total {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return io.EOF
	}
	var err error
	if d.cfg.StreamVersion == 7 {
		err = d.sv7Packet(d.next, pkt)
	} else {
		err = d.sv8Packet(d.next, pkt)
	}
	if err != nil {
		return err
	}
	d.pending = nil
	d.next++
	return nil
}

// packetHeader lays out the packet header and the pending state block into
// d.pkt and returns the payload's start. The state block is what a decoder
// that was Reset needs to continue from anywhere but frame zero.
func (d *Demuxer) packetHeader(frames, bitLen int) int {
	n := musepack.PacketHeaderLen
	if d.pending != nil {
		n += musepack.StateLenSV8
		if d.cfg.StreamVersion == 7 {
			n += musepack.StateLenSV7 - musepack.StateLenSV8
		}
	}
	if cap(d.pkt) < n {
		d.pkt = make([]byte, n, n+4096)
	}
	d.pkt = d.pkt[:n]
	musepack.PutPacketHeader(d.pkt, frames, bitLen, d.pending != nil)
	if d.pending != nil {
		d.pkt = d.pending.AppendBinary(d.pkt[:musepack.PacketHeaderLen], d.cfg.StreamVersion)
	}
	return len(d.pkt)
}

// SeekSample repositions to the packet a seek must resume from: the one
// holding the frame that starts synthWarmup samples before the target, so the
// filter is warm again before the pre-roll ends. It returns that packet's first
// sample; format.Media pre-rolls the remainder. The decoder state at the
// landing is scanned from the stream (cached across seeks) and handed over in
// the first packet.
func (d *Demuxer) SeekSample(ctx context.Context, track int, sample int64) (int64, error) {
	if track != 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf("musepack: no track %d", track))
	}
	if sample < 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, "musepack: negative seek target")
	}
	if d.total == 0 {
		d.next = 0
		return 0, nil
	}
	frame := max(sample-synthWarmup, 0) / musepack.FrameLength
	if d.cfg.StreamVersion == 7 {
		frame = min(frame, d.total-1)
		st, err := d.sv7StateAt(ctx, frame)
		if err != nil {
			return 0, err
		}
		d.setLanding(frame, st)
		return frame * musepack.FrameLength, nil
	}
	fpb := int64(d.cfg.FramesPerBlock())
	block := min(frame/fpb, d.total-1)
	st, err := d.sv8StateAt(ctx, block)
	if err != nil {
		return 0, err
	}
	d.setLanding(block, st)
	return block * fpb * musepack.FrameLength, nil
}

// setLanding positions the next read and records the state it must carry. A
// landing at the stream's start carries none: the decoder's Reset state is
// the stream-start state, so the packet reads exactly as a linear read's.
func (d *Demuxer) setLanding(index int64, st musepack.State) {
	d.next = index
	d.pending = nil
	if index > 0 {
		d.pending = &st
	}
}

// magicStop is the ID3v2 walk's stop: a stream opens at b. "MPCK" and
// "MP+" are valid frame IDs.
func magicStop(b []byte) bool {
	if !Match(b) {
		return false
	}
	at, ok := FindStart(b)
	return ok && at == 0
}
