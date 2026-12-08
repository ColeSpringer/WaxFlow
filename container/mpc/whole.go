package mpc

import (
	"encoding/binary"

	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/internal/trailer"
)

// Whole reports whether b, the bytes from a stream's magic up to where the
// next stream opens, hold that stream to its end: SV8's packets up to its
// stream-end packet, or SV7's frames (sv7Whole). It ports the tag library's
// Musepack HeadMarker.Whole (waxlabel v1.11.0), with the demuxer's SV7
// trailer and placeholder rules.
func Whole(b []byte) bool {
	if len(b) < 4 || string(b[:4]) != "MPCK" {
		return sv7Whole(b)
	}
	for pos := 4; pos+3 <= len(b); {
		if b[pos] < 'A' || b[pos] > 'Z' || b[pos+1] < 'A' || b[pos+1] > 'Z' {
			return false
		}
		size, n := uint64(0), 0
		for ; n < 9 && pos+2+n < len(b); n++ {
			size = size<<7 | uint64(b[pos+2+n]&0x7F)
			if b[pos+2+n]&0x80 == 0 {
				break
			}
		}
		if n == 9 || pos+2+n >= len(b) || size < uint64(3+n) || size > uint64(len(b)-pos) {
			return false
		}
		if string(b[pos:pos+2]) == "SE" {
			return true
		}
		pos += int(size)
	}
	return false
}

// sv7Whole walks an SV7 stream's frames, each opening with its 20-bit length
// in bits, from 8 bits into the little-endian words behind the 24-byte
// header, up to the tags the demuxer peels off its end. A length of 0 is no
// frame's. Where the header counts no frames, or holds a placeholder, the
// frames chain as far as one fits, and the place they end, or one at most two
// frames in front of it, must read as the trailer at the end of b. Where it
// counts them, a true-gapless stream holds what the demuxer reads behind them
// without a warning (sv7Counted), a non-gapless one only its frames. Any
// other stream was cut where its data ends inside its last word, or the word
// behind it.
func sv7Whole(b []byte) bool {
	const header, first = 24, 8
	if len(b) < header {
		return false
	}
	frames := binary.LittleEndian.Uint32(b[4:8])
	rate := musepack.Rates[binary.LittleEndian.Uint32(b[8:12])>>16&3]
	w5 := binary.LittleEndian.Uint32(b[20:24])
	last := int(w5 >> 20 & 0x7FF)
	data, ok := sv7DataEnd(b)
	if !ok {
		return false
	}
	data = min(max(data, header), int64(len(b)))
	words := b[header : header+(data-header)/4*4]
	bits := int64(len(words)) * 8
	// field is the n <= 32 bits at pos, which pos+n <= bits holds.
	field := func(pos, n int64) int64 {
		w := pos / 32 * 4
		v := uint64(binary.LittleEndian.Uint32(words[w:])) << 32
		if w+8 <= int64(len(words)) {
			v |= uint64(binary.LittleEndian.Uint32(words[w+4:]))
		}
		return int64(v >> (64 - pos%32 - n) & (1<<n - 1))
	}
	// cut reports a stream that ends at bit end, its data inside the word
	// it ends in or the one behind.
	cut := func(end int64) bool {
		return data%4 != 0 && data-(header+(end+31)/32*4) < 8
	}
	pos := int64(first)
	if frames == 0 || sv7Placeholder(frames, rate, last) {
		// The chain's end, or a place at most two frames in front of it,
		// reads as the trailer, as the demuxer's walk takes it.
		stop, stopAt, present := int64(-1), 0, 0
		for {
			if sv7Trailer(pos, bits, field) {
				stop, stopAt = pos, present
			}
			if pos+20 > bits {
				break
			}
			n := field(pos, 20)
			if n < minFrameBits || n > maxFrameBits || pos+20+n > bits {
				break
			}
			pos += 20 + n
			present++
		}
		return stop > first && present-stopAt <= 2 && !cut(bits)
	}
	if w5>>31 == 0 {
		for range min(frames, 1<<20) {
			if pos+20 > bits {
				return false
			}
			n := field(pos, 20)
			if n == 0 {
				return false // no frame: zeros where the frames break off
			}
			pos += 20 + n
		}
		return pos <= bits
	}
	end, ok := sv7Counted(int64(min(frames, 1<<20)), last, bits, field)
	return ok && !cut(end)
}

// sv7Counted walks a true-gapless stream whose header counts frames as the
// demuxer does and reports where it ends and whether the demuxer reads it
// with no warning: every frame a length a frame can have, within the data,
// then the stream's count of the last frame's samples, no more than a frame
// holds and the header's count or one against a header count of 1152, and
// where that count passes 671, or is 0, the decay frame.
func sv7Counted(frames int64, last int, bits int64, field func(pos, n int64) int64) (int64, bool) {
	pos := int64(8)
	frame := func() bool {
		if pos+20 > bits {
			return false
		}
		n := field(pos, 20)
		if n < minFrameBits || n > maxFrameBits || pos+20+n > bits {
			return false
		}
		pos += 20 + n
		return true
	}
	for range frames {
		if !frame() {
			return 0, false
		}
	}
	if pos+11 > bits {
		return 0, false
	}
	count := int(field(pos, 11))
	pos += 11
	if count == 0 {
		count = musepack.FrameLength
	}
	header := last
	if header == 0 {
		header = musepack.FrameLength
	}
	switch {
	case count > musepack.FrameLength:
		return 0, false
	case count != header && last != musepack.FrameLength:
		return 0, false
	case count > decayThreshold && !frame():
		return 0, false
	}
	return pos, true
}

// sv7DataEnd is where the stream b holds ends, the tags the demuxer peels off
// its end taken away, or false where a footer places its tag inside the first
// frame, which the demuxer warns of.
func sv7DataEnd(b []byte) (int64, bool) {
	floor := int64(sv7HeaderLen)
	if n, ok := sv7BitsIn(b, sv7FirstFrame, 20); ok && int(n) >= minFrameBits && int(n) <= maxFrameBits {
		floor = (sv7FirstFrame + 20 + int64(n) + 31) >> 5 << 2
	}
	w := srcwin.New(container.BytesSource(b), int64(len(b)), "musepack: ")
	end, _ := trailer.PeelAll(&w, trailer.APEv2|trailer.ID3v1|trailer.ID3v2|trailer.Lyrics3, floor, int64(len(b)))
	if _, bad := trailer.Refused(&w, floor, end); bad {
		return 0, false
	}
	return max(end, sv7HeaderLen), true
}

// sv7Trailer reports whether the bits from pos to the stream's end at bits
// read as what mppenc writes behind its last frame
// (docs/notes/musepack-encoder-output.md, fact 4): the 11-bit count of its
// samples, at most a frame's; where that count is 0, a whole frame, or past
// 671, a decay frame of a length a frame can have; then at least one zero
// bit, to the end of their word or, where they end one, of the next. field is
// the n <= 32 bits at pos.
func sv7Trailer(pos, bits int64, field func(pos, n int64) int64) bool {
	zeros := func(end int64) bool {
		return end < bits && bits-end <= 32 && field(end, bits-end) == 0
	}
	count := pos + 11
	if count >= bits {
		return false
	}
	switch last := field(pos, 11); {
	case last > musepack.FrameLength:
		return false
	case last != 0 && last <= decayThreshold:
		return zeros(count)
	}
	if count+20 > bits {
		return false
	}
	n := field(count, 20)
	return n >= minFrameBits && n <= maxFrameBits && zeros(count+20+n)
}
