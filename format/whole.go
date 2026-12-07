package format

import (
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/codec/wavpack"
)

// Whole-stream tests, the driver table's whole: each reports whether b, the
// bytes from a stream's start up to where the next stream of its format
// opens, hold that stream to its end. A stream so whole is never passed over
// as a copy of the next one's head (see pastCopies), the tag library's rule.
// Monkey's Audio's and Musepack's are their demuxers' (apen.Whole, mpc.Whole).

// flacWhole: the metadata blocks up to the last, then the frame whose samples
// reach the total STREAMINFO states, or with no total stated the last frame,
// whole by its CRC-16.
func flacWhole(b []byte) bool {
	pos := 4
	var si flac.StreamInfo
	for last := false; !last; {
		if pos+4 > len(b) {
			return false
		}
		n := int(b[pos+1])<<16 | int(b[pos+2])<<8 | int(b[pos+3])
		if pos == 4 {
			var err error
			if b[pos]&0x7F != 0 || pos+4+n > len(b) {
				return false
			}
			if si, err = flac.ParseStreamInfo(b[pos+4 : pos+4+n]); err != nil {
				return false
			}
		}
		last, pos = b[pos]&0x80 != 0, pos+4+n
	}
	fixed := int64(0)
	if si.MinBlock == si.MaxBlock {
		fixed = int64(si.MinBlock)
	}
	at := -1
	for i := pos; i+6 <= len(b); i++ {
		if b[i] != 0xFF || b[i+1]&0xFE != 0xF8 {
			continue
		}
		fi, err := flac.ParseFrameHeader(b[i:])
		if err != nil {
			continue
		}
		if si.Samples > 0 {
			first := int64(fi.Coded)
			if !fi.Variable {
				first *= fixed
			}
			if !fi.Variable && fixed == 0 || first+int64(fi.BlockSize) != si.Samples {
				continue
			}
		}
		at = i
	}
	if at < 0 {
		return false
	}
	_, err := flac.FrameLen(b[at:], si, nil)
	return err == nil
}

// wvWhole: blocks that follow one another from one at index 0, up to the
// final block of the group whose samples reach the total the first states.
// A stream that states no total does not say.
func wvWhole(b []byte) bool {
	first, err := wavpack.ParseBlockHeader(b)
	if err != nil || first.BlockIndex != 0 || first.TotalSamples <= 0 {
		return false
	}
	const flagFinal = 0x1000 // the last block of a multichannel group
	for pos := int64(0); pos+wavpack.BlockHeaderLen <= int64(len(b)); {
		h, err := wavpack.ParseBlockHeader(b[pos:])
		if err != nil || h.Size <= 0 || pos+h.Size > int64(len(b)) {
			return false
		}
		if h.Flags&flagFinal != 0 && h.BlockSamples > 0 && h.BlockIndex+int64(h.BlockSamples) == first.TotalSamples {
			return true
		}
		pos += h.Size
	}
	return false
}

// wvBegins reports whether b opens with a WavPack block of samples at index
// 0, which begins a stream; a stream's closing block holds none at index 0.
func wvBegins(b []byte) bool {
	h, err := wavpack.ParseBlockHeader(b)
	return err == nil && h.BlockIndex == 0 && h.BlockSamples > 0
}
