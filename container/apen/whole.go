package apen

import (
	"encoding/binary"

	"github.com/colespringer/waxflow/codec/ape"
)

// Whole reports whether b, the bytes from a file header up to where the next
// file header opens, hold that file's stream to its end: from 3.98 on, the
// end its descriptor states; before then, its last frame, which its seek
// table places, its own end stated nowhere. It ports the tag library's
// Monkey's Audio HeadMarker.Whole.
func Whole(b []byte) bool {
	h, err := ape.ParseHeader(b[:min(len(b), ape.MaxHeaderLen)])
	if err != nil {
		return false
	}
	if h.FrameDataBytes >= 0 {
		return h.FrameDataOffset+h.FrameDataBytes+h.TerminatingBytes <= int64(len(b))
	}
	entry := h.SeekTableOffset + 4*int64(h.TotalFrames-1)
	if h.TotalFrames < 1 || entry+4 > int64(len(b)) {
		return false
	}
	return int64(binary.LittleEndian.Uint32(b[entry:])) < int64(len(b))
}
