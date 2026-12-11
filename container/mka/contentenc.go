package mka

import (
	"errors"
	"fmt"
)

// ContentEncodings element IDs.
const (
	idContentEncodings    = 0x6D80
	idContentEncoding     = 0x6240
	idContentEncodingScp  = 0x5032
	idContentEncodingType = 0x5033
	idContentCompression  = 0x5034
	idContentCompAlgo     = 0x4254
	idContentCompSettings = 0x4255
	idContentEncryption   = 0x5035
)

// ContentEncodingScope bits.
const (
	scopeFrames  = 1 // every frame's contents
	scopePrivate = 2 // the track's CodecPrivate
)

// compHeaderStrip is ContentCompAlgo 3, header removal: the bytes in
// ContentCompSettings were cut from the front of every frame.
const compHeaderStrip = 3

// errSecondEncoding stops the walk at a second ContentEncoding.
var errSecondEncoding = errors.New("more than one content encoding")

// maxStrippedHeader bounds the bytes header removal puts back on each frame.
// An audio sync word is at most four bytes, and a long prefix on many tiny
// laced frames would multiply what a block delivers.
const maxStrippedHeader = 64

// contentEncoding is one ContentEncoding of a TrackEntry.
type contentEncoding struct {
	scope     uint64
	typ       uint64
	haveComp  bool
	algo      uint64
	settings  []byte
	encrypted bool
}

// parseContentEncodings reads a TrackEntry's ContentEncodings and returns the
// bytes header removal stripped from each frame and from the CodecPrivate.
// Muxers write one encoding per track (mkvmerge's header removal, or zlib),
// so a second is refused. Any encoding but header removal (zlib, bzlib, lzo,
// encryption) is unsupported, since the frames are not the codec's without
// undoing it.
func parseContentEncodings(body []byte) (frame, priv []byte, err error) {
	var e contentEncoding
	n := 0
	walkErr := walkElements(body, func(id uint32, data []byte) error {
		if id != idContentEncoding {
			return nil
		}
		if n++; n > 1 {
			return errSecondEncoding
		}
		e = contentEncoding{scope: scopeFrames}
		_ = walkElements(data, func(id uint32, data []byte) error {
			switch id {
			case idContentEncodingScp:
				e.scope = beUint(data)
			case idContentEncodingType:
				e.typ = beUint(data)
			case idContentCompression:
				e.haveComp = true
				_ = walkElements(data, func(id uint32, data []byte) error {
					switch id {
					case idContentCompAlgo:
						e.algo = beUint(data)
					case idContentCompSettings:
						e.settings = data
					}
					return nil
				})
			case idContentEncryption:
				e.encrypted = true
			}
			return nil
		})
		return nil
	})
	switch {
	case walkErr == errSecondEncoding:
		return nil, nil, unsupported("more than one content encoding")
	case n == 0:
		return nil, nil, nil
	case e.encrypted || e.typ != 0:
		return nil, nil, unsupported("the track is encrypted (ContentEncryption)")
	case !e.haveComp || e.algo != compHeaderStrip:
		return nil, nil, unsupported("the track is compressed with %s, which this build does not undo", compAlgoName(e.haveComp, e.algo))
	case len(e.settings) > maxStrippedHeader:
		return nil, nil, unsupported("header removal of more than %d bytes", maxStrippedHeader)
	}
	if e.scope&scopeFrames != 0 {
		frame = append([]byte(nil), e.settings...)
	}
	if e.scope&scopePrivate != 0 {
		priv = append([]byte(nil), e.settings...)
	}
	return frame, priv, nil
}

// compAlgoName names a ContentCompAlgo for a refusal. A ContentCompression
// that states no algorithm is zlib, its default.
func compAlgoName(have bool, algo uint64) string {
	switch {
	case !have:
		return "an unstated content compression"
	case algo == 0:
		return "zlib (ContentCompAlgo 0)"
	case algo == 1:
		return "bzlib (ContentCompAlgo 1)"
	case algo == 2:
		return "lzo1x (ContentCompAlgo 2)"
	}
	return fmt.Sprintf("ContentCompAlgo %d", algo)
}
