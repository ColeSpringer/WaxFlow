package mp3

import (
	"bytes"
	"encoding/binary"
)

// The free format: a header that states no bit rate (index 0) heads a frame
// as long as every frame of its stream, and nothing in the frame says how
// long that is. A reader finds the length where the stream's headers stand.
// The rule is waxlabel's, so the two readers agree on what a stream is: a
// frame opens one only where it is Layer III, its CRC checks where its header
// says one follows, its side information keeps the standard's limits, and it
// and the two frames behind it hold the main data they state. The length is
// the distance to the next free-format header of the stream, the shortest
// first, where the headers behind bear it out.

const (
	// maxFreeFrame is the longest frame tried: Layer III at 640 kbit/s and
	// 8 kHz, which LAME encodes.
	maxFreeFrame = 5760
	// MinFrameLen is the shortest Layer III frame: 8 kbit/s at 24 kHz. A
	// free-format length is never shorter, so a reader may bound the frames a
	// payload holds by it.
	MinFrameLen = 24
)

// SizeWith is the frame's length in bytes: what its header states, or for a
// free-format frame free, its stream's unpadded length, and its padding slot.
// It is 0 for a free-format frame of no length found.
func (h Header) SizeWith(free int) int {
	if h.Bitrate > 0 {
		return h.Size()
	}
	if free <= 0 {
		return 0
	}
	if h.Padding {
		return free + 1
	}
	return free
}

// maxFreeLen is the longest unpadded free-format frame tried in h's stream:
// the 640 kbit/s one, no longer than maxFreeFrame.
func maxFreeLen(h Header) int {
	return min(h.SamplesPerFrame()/8*640000/h.Rate, maxFreeFrame)
}

// FreeSpan is how many bytes from a free-format header of h's stream
// FreeLength reads at most: a sixth header, the five frames between the
// longest tried and each a padding slot, as one of them may be damaged.
func FreeSpan(h Header) int { return 5*(maxFreeLen(h)+1) + HeaderLen }

// sideEnd is where h's side information ends, behind the header and a CRC.
func sideEnd(h Header) int {
	n := HeaderLen + h.SideInfoLen()
	if h.Protected {
		n += 2
	}
	return n
}

// crc16 is crc taken on over b as an MPEG audio frame's CRC is: polynomial
// 0x8005, each byte's most significant bit first. A frame's starts at 0xFFFF.
func crc16(crc uint16, b []byte) uint16 {
	for _, x := range b {
		crc ^= uint16(x) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// sideBits reads the side information of the frame h that b opens with:
// main_data_begin, the bits its granules' part2_3_length add up to, and
// whether it keeps the standard's limits (big_values at most 288, a block
// type other than 0 where the window switches), as the decoder reads it.
func sideBits(h Header, b []byte) (begin, bits int, ok bool) {
	end := sideEnd(h)
	if len(b) < end {
		return 0, 0, false
	}
	var si sideInfo
	if !parseSideInfo(h, b[end-h.SideInfoLen():end], &si) {
		return 0, 0, false
	}
	granules := 1
	if h.Version == MPEG1 {
		granules = 2
	}
	for g := range granules {
		for ch := range h.Channels {
			bits += si.gr[g][ch].part23Len
		}
	}
	return si.mainDataBegin, bits, true
}

// OpensFree reports whether the free-format frame b opens with may open a
// stream: its header parses and states no bit rate, its CRC checks where the
// header says one follows, and its side information is in b and keeps the
// standard's limits. Layer I and II, whose free-format headers text and
// pixels spell, never reach here: ParseHeader takes Layer III alone.
func OpensFree(b []byte) bool {
	h, err := ParseHeader(b)
	return err == nil && h.Bitrate == 0 && opensFree(b, h)
}

func opensFree(b []byte, h Header) bool {
	end := sideEnd(h)
	if len(b) < end {
		return false
	}
	if h.Protected && crc16(crc16(0xFFFF, b[2:4]), b[6:end]) != binary.BigEndian.Uint16(b[4:6]) {
		return false
	}
	_, _, ok := sideBits(h, b)
	return ok
}

// opensWith reports whether the free-format frame h that b opens with can
// open a stream of frames n bytes long unpadded: it and the two frames behind
// it, as far as b holds their headers and side information, each open one
// and state no more main data than the frame holds behind its side
// information and main_data_begin reaches back. A header behind it that is no
// frame of the stream ends the frames asked.
func opensWith(b []byte, h Header, n int) bool {
	f := h
	for p, k := 0, 0; k < 3; k++ {
		if k > 0 {
			g, err := ParseHeader(b[min(p, len(b)):])
			if err != nil || g.Bitrate != 0 || !h.Kin(g) || len(b)-p < sideEnd(g) {
				break
			}
			f = g
		}
		size := f.SizeWith(n)
		if size < sideEnd(f) || !opensFree(b[p:], f) {
			return false
		}
		if begin, bits, _ := sideBits(f, b[p:]); bits > 8*(begin+size-sideEnd(f)) {
			return false
		}
		p += size
	}
	return true
}

// FreeLength is the unpadded length the free-format frame b opens with shares
// with its stream's frames (FreeSearch), 0 for none.
func FreeLength(b []byte, ends bool) int { return FreeSearch(b, ends).N }

// FreeFound is what FreeSearch finds: N, the length, 0 for none; At, where in
// b the header it is taken from opens; and Sure, whether more headers than
// three bear it out.
type FreeFound struct {
	N, At int
	Sure  bool
}

// FreeSearch finds the unpadded length the free-format frame b opens with
// shares with its stream's frames, as waxlabel does: the distance to the next
// header of the stream less the frame's padding slot, the shortest first up
// to the 640 kbit/s frame, where the headers behind bear it out, one damaged
// header among them read past. The frame and the two behind it must open a
// stream at it (opensWith). ends says b runs to the end of the stream's
// range. It reads at most FreeSpan bytes of b and allocates nothing.
func FreeSearch(b []byte, ends bool) FreeFound {
	h, err := ParseHeader(b)
	if err != nil || h.Bitrate != 0 || !opensFree(b, h) {
		return FreeFound{}
	}
	if span := FreeSpan(h); len(b) > span {
		b, ends = b[:span], false
	}
	f := freeLength(b, h, ends)
	if f.N < MinFrameLen || !opensWith(b, h, f.N) {
		return FreeFound{}
	}
	return f
}

// freeLength is FreeSearch's search, on the headers of h's stream in b. The
// length holds where a third header follows at it, and a fourth, or the range
// ends there. A damaged header is read past where those behind it keep the
// length: a fifth and sixth past a damaged fourth, a fourth and fifth past a
// damaged third, and three more past a damaged second, which is tried first.
// Three headers no fourth follows may be two frames and a header a body spells
// halfway into the first: the length is twice as long where it holds at that.
func freeLength(b []byte, h Header, ends bool) FreeFound {
	limit := maxFreeLen(h)
	from := padSlot(b, 0) // where a frame of no length would end
	first, last := from+HeaderLen, from+2*limit+1
	// holds reports whether a free-format header of the stream opens at p.
	holds := func(p int) bool {
		if p < 0 || p+HeaderLen > len(b) {
			return false
		}
		g, err := ParseHeader(b[p:])
		return err == nil && g.Bitrate == 0 && h.Kin(g)
	}
	// next is the first header of the stream at or past p, before upTo; -1
	// where there is none.
	next := func(p, upTo int) int {
		for upTo = min(upTo, len(b)-HeaderLen+1); p < upTo; p++ {
			j := bytes.IndexByte(b[p:upTo], 0xFF)
			if j < 0 {
				return -1
			}
			if p += j; holds(p) {
				return p
			}
		}
		return -1
	}
	// ended is where the frame of unpadded length n at p ends.
	ended := func(p, n int) int { return p + n + padSlot(b, p) }
	// follows reports whether k frames of length n follow the one at p, the
	// last of them ending the range where ends says b runs to its end.
	follows := func(p, n, k int) bool {
		for ; k > 0; k-- {
			if p = ended(p, n); k == 1 && ends && p == len(b) {
				return true
			}
			if !holds(p) {
				return false
			}
		}
		return true
	}
	for at, behind := next(first, last+1), -1; at >= 0; at = behind {
		d := at - from
		behind = next(at+1, at+2*(limit+1)+1)
		// The header two frames on, the one between damaged.
		for _, lost := range [2]int{0, 1} {
			if n := (d - lost) / 2; (d-lost)%2 == 0 && n >= HeaderLen && n <= limit && behind == ended(at, n) &&
				(follows(behind, n, 2) || 2*n > limit && ends && ended(behind, n) == len(b)) {
				return FreeFound{n, at, true}
			}
		}
		if d > limit {
			if behind > last {
				return FreeFound{}
			}
			continue
		}
		third := ended(at, d)
		switch {
		case holds(third):
			if follows(third, d, 1) {
				return FreeFound{d, at, true}
			}
			for _, lost := range [2]int{0, 1} { // a damaged fourth: a fifth one frame on, and a sixth
				if fifth := ended(third, d) + d + lost; holds(fifth) && follows(fifth, d, 1) {
					return FreeFound{d, at, true}
				}
			}
			if twice := third - from; twice <= limit && (ends && ended(third, twice) == len(b) || follows(third, twice, 2)) {
				return FreeFound{twice, third, true}
			}
			return FreeFound{d, at, false}
		case ends && third == len(b):
			return FreeFound{d, at, false}
		case behind == third+d || behind == third+d+1: // a damaged third: a fourth one frame on
			if follows(behind, d, 1) {
				return FreeFound{d, at, true}
			}
		}
		if behind > last {
			return FreeFound{}
		}
	}
	return FreeFound{}
}

// padSlot is the byte the padding bit of the header at b[p:] adds.
func padSlot(b []byte, p int) int {
	if p+2 < len(b) && b[p+2]&2 != 0 {
		return 1
	}
	return 0
}
