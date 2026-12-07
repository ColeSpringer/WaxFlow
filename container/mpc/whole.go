package mpc

import "encoding/binary"

// Whole reports whether b, the bytes from a stream's magic up to where the
// next stream's opens, hold that stream to its end: SV8's packets up to its
// stream-end packet, or SV7's frames, as many as its header counts or, where
// it counts none, chaining whole to the end of b. It ports the tag library's
// Musepack HeadMarker.Whole, but where the header counts frames, as where it
// counts none, a length of 0 is no frame: zeros behind a cut head are no
// frames of a whole stream.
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

// sv7Whole walks an SV7 stream's frames, each opening with its length in
// bits, 20 bits wide, from 8 bits into the little-endian words behind the
// 24-byte header. A length of 0 is no frame's, where the header counts frames
// as where it counts none.
func sv7Whole(b []byte) bool {
	const header, first = 24, 8
	if len(b) < header {
		return false
	}
	frames := binary.LittleEndian.Uint32(b[4:8])
	words := b[header : header+(len(b)-header)/4*4]
	bits := int64(len(words)) * 8
	length := func(pos int64) int64 {
		w := pos / 32 * 4
		v := uint64(binary.LittleEndian.Uint32(words[w:])) << 32
		if w+8 <= int64(len(words)) {
			v |= uint64(binary.LittleEndian.Uint32(words[w+4:]))
		}
		return int64(v >> (44 - pos%32) & 0xFFFFF)
	}
	pos := int64(first)
	if frames == 0 {
		for pos+20 <= bits {
			n := length(pos)
			if n == 0 {
				break
			}
			pos += 20 + n
		}
		return pos > first && pos <= bits && bits-pos < 32
	}
	for range min(frames, 1<<20) {
		if pos+20 > bits {
			return false
		}
		n := length(pos)
		if n == 0 {
			return false // no frame: zeros where the frames break off
		}
		pos += 20 + n
	}
	return pos <= bits
}
