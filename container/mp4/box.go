package mp4

import (
	"cmp"
	"encoding/binary"
	"errors"
	"io"
	"math"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// box is one parsed box header plus its payload offset within a parent
// buffer or the source. size is the whole box length including the header.
type box struct {
	typ    string
	off    int64 // box start
	hdrLen int64 // 8, or 16 with a 64-bit largesize
	size   int64 // whole box size; a size-0 box was resolved to reach end
	toEnd  bool  // the box declared size 0 (extends to end of its container)
}

// payloadOff is the offset where the box body begins.
func (b box) payloadOff() int64 { return b.off + b.hdrLen }

// payloadLen is the box body length in bytes.
func (b box) payloadLen() int64 { return b.size - b.hdrLen }

// read fills p from off, which the source's size covers, so a read that falls
// short is the source's fault as any other is. what names what p holds. The
// first failure is kept for the open (opened), but not a source that ends short
// of its size, which an open lets by where it does without what p would hold
// (tableTrim).
func (d *Demuxer) read(p []byte, off int64, what string) error {
	err := container.ReadFull(d.src, p, off)
	if err == nil {
		return nil
	}
	fault := waxerr.Wrap(waxerr.CodeSourceUnreadable, "mp4: reading "+what, err)
	if d.readErr == nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		d.readErr = fault
	}
	return fault
}

// opened is d where every read of its open was served, and err is nil. What an
// open looks at beside the sample tables it does without where the file lacks
// it, a chapter title, an index, the first fragment's head, and one that made do
// without what a source failed to serve would say something else of the file, so
// a read that failed is the open's, whatever came of it.
func (d *Demuxer) opened(err error) (*Demuxer, error) {
	if err := cmp.Or(d.readErr, d.w.Err(), err); err != nil {
		return nil, err
	}
	return d, nil
}

// readBox parses a box header at off from the source, bounded by end. A
// size-0 box resolves to reach end (the top-level mdat convention). The
// progress guarantee holds: a returned box always has size >= hdrLen >= 8,
// so callers advancing by size make progress.
func (d *Demuxer) readBox(off, end int64) (box, error) {
	if off+8 > end {
		return box{}, malformed("box header at %d runs past end", d.log.At(off))
	}
	var hdr [16]byte
	if err := d.read(hdr[:8], off, "box header"); err != nil {
		return box{}, err
	}
	b := box{typ: string(hdr[4:8]), off: off, hdrLen: 8}
	size := int64(be32(hdr[:]))
	switch size {
	case 1:
		if off+16 > end {
			return box{}, malformed("64-bit box size at %d runs past end", d.log.At(off))
		}
		if err := d.read(hdr[8:16], off+8, "box header"); err != nil {
			return box{}, err
		}
		size = int64(be64(hdr[8:]))
		b.hdrLen = 16
	case 0:
		size = end - off
		b.toEnd = true
	}
	if size < b.hdrLen {
		return box{}, malformed("box %q size %d smaller than its header", b.typ, size)
	}
	// size > end-off, not off+size > end: a 64-bit largesize near 2^63 would
	// overflow the sum and slip past the guard. off <= end here (the header
	// reads above bounded it), so end-off does not underflow.
	if size > end-off {
		return box{}, malformed("box %q at %d (size %d) runs past end %d", b.typ, d.log.At(off), size, d.log.At(end))
	}
	b.size = size
	return b, nil
}

// walkBoxes iterates the child boxes packed in body, calling fn for each
// with its type and payload slice. It enforces the progress guarantee (a
// box shorter than its header ends the walk with an error) and validates
// every size against the remaining bytes before slicing. A size-0 child
// runs to the end of body.
func walkBoxes(body []byte, fn func(typ string, payload []byte) error) error {
	for len(body) >= 8 {
		size := int64(be32(body))
		typ := string(body[4:8])
		hdr := int64(8)
		switch size {
		case 1:
			if len(body) < 16 {
				return malformed("64-bit box %q size truncated", typ)
			}
			size = int64(be64(body[8:16]))
			hdr = 16
		case 0:
			size = int64(len(body))
		}
		if size < hdr {
			return malformed("box %q size %d smaller than its header", typ, size)
		}
		if size > int64(len(body)) {
			return malformed("box %q size %d exceeds %d remaining bytes", typ, size, len(body))
		}
		if err := fn(typ, body[hdr:size]); err != nil {
			return err
		}
		body = body[size:]
	}
	// Any trailing bytes too short for a box header are tolerated padding at
	// the tail of a container, not a hard error (real files pad).
	return nil
}

// fullBox splits a FullBox payload into its version byte and the content
// after the 4-byte version+flags prefix. It returns ok=false when the
// payload is too short to carry the prefix.
func fullBox(payload []byte) (version byte, flags uint32, rest []byte, ok bool) {
	if len(payload) < 4 {
		return 0, 0, nil, false
	}
	return payload[0], be32(payload[:4]) & 0xFFFFFF, payload[4:], true
}

// makeBox assembles a box: a 4-byte size, the 4-byte type, and the
// concatenated parts. Every box the muxer writes fits in 32 bits (fragments
// are bounded), so no 64-bit largesize form is needed.
func makeBox(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	b := make([]byte, 8, n)
	binary.BigEndian.PutUint32(b, uint32(n))
	copy(b[4:], typ)
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

// makeFullBox assembles a FullBox: the version byte and 24-bit flags precede
// the body.
func makeFullBox(typ string, version byte, flags uint32, parts ...[]byte) []byte {
	head := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return makeBox(typ, append([][]byte{head}, parts...)...)
}

// durVersion is the full-box version a movie, track or media header needs
// to state dur: 0 while it fits in 32 bits, 1 when it does not. Version 1
// widens creation_time, modification_time and duration to 64 bits and
// changes nothing else.
//
// This is not a hypothetical bound at audio rates, which is why the choice
// is made per file rather than pinned at 0. A header's duration counts
// media ticks, and for an audio track a tick is a sample, so 2^32 of them
// is 27 hours at 44.1 kHz and under 25 at 48. An audiobook read is
// routinely longer than that, and a wrapped duration is a file that lies
// about its own length to every player. The edit list has been version 1
// since it was written, for exactly this reason; the headers were simply
// left at 0 behind it.
//
// Version 0 stays the answer for everything short enough, so ordinary
// output is byte-identical to what it always was.
func durVersion(dur int64) byte {
	if dur > math.MaxUint32 {
		return 1
	}
	return 0
}

// zeroTimes renders the creation_time and modification_time pair a movie,
// track or media header opens with, at the width its version implies.
//
// Both are zero, deliberately: this muxer does not date its output, so the
// same input produces the same bytes and a golden file means something.
func zeroTimes(version byte) []byte {
	if version == 1 {
		return make([]byte, 16)
	}
	return make([]byte, 8)
}

// durField renders a duration at the width its version implies. A negative
// duration is a bug upstream rather than a value to encode, and clamps to
// zero rather than wrapping to enormous.
func durField(version byte, dur int64) []byte {
	if dur < 0 {
		dur = 0
	}
	if version == 1 {
		return u64(uint64(dur))
	}
	return u32(uint32(dur))
}

// u16, u32, u64 render big-endian integer fields for box assembly.
func u16(v uint16) []byte { return []byte{byte(v >> 8), byte(v)} }

func u32(v uint32) []byte {
	return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

func u64(v uint64) []byte {
	return []byte{byte(v >> 56), byte(v >> 48), byte(v >> 40), byte(v >> 32),
		byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}
