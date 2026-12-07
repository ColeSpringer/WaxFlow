package mpa

import (
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container/internal/mpegframes"
)

// MetaFrame reports whether b opens with a whole frame that holds a stream's
// metadata, a Xing, Info or VBRI tag, rather than audio, as the demuxer
// reads a bare stream's (mpegframes.ParseBareVBRTag): its length, and the
// length it states for its stream from its own first byte, 0 for none.
func MetaFrame(b []byte) (n int, stream int64, ok bool) {
	h, err := mp3.ParseHeader(b)
	if err != nil {
		return 0, 0, false
	}
	n = h.Size()
	if h.Bitrate == 0 {
		n = h.SizeWith(mp3.FreeLength(b, false))
	}
	if n <= 0 || n > len(b) {
		return 0, 0, false
	}
	tag, ok := mpegframes.ParseBareVBRTag(h, b[:n])
	return n, tag.Bytes, ok
}
