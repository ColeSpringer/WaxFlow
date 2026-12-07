// Package wv demuxes native WavPack framing: the self-delimiting run of
// "wvpk" blocks a .wv file is, plus the APEv2 tag most of them carry after
// the audio. Each block declares its own byte length, so a boundary is
// confirmed rather than guessed: a block is accepted only when the bytes
// right after it are either the end of the audio or another parsable block
// header. Seeking bisects on the blocks' own sample indexes, landing on the
// block containing the target; format.Media pre-rolls the rest, sample-exact.
//
// The package is named wv rather than wavpack because the registry imports
// codec/wavpack alongside it (the flacn precedent). The public container name
// and error prefix are "wavpack" either way.
package wv

import (
	"bytes"

	"github.com/colespringer/waxflow/codec/wavpack"
)

// Match reports whether head begins with a WavPack block. It is the format
// sniff-table entry.
func Match(head []byte) bool { return wavpack.Match(head) }

// FindStart returns the offset of the first block header window holds whole:
// the magic behind which the reference's own sync predicate holds and the
// header parses. It is how a stream behind stray bytes is told from four
// letters in them. Where a block whose marker or size is damaged opens in
// front of that one, leads into it and decodes, the stream starts there: a
// stream's first block behind a tag, read past the damage.
func FindStart(window []byte) (int, bool) {
	j := -1
	for i := 0; j < 0; i++ {
		k := bytes.Index(window[i:], magic)
		if k < 0 {
			return 0, false
		}
		if i += k; whole(window[i:]) {
			j = i
		}
	}
	// The earliest offset whose version field is the block's own.
	for i := max(0, j-maxSpan); i+wavpack.BlockHeaderLen <= j; i++ {
		if window[i+8] == window[j+8] && window[i+9] == window[j+9] {
			if _, _, _, ok := damagedLead(window[i:], j-i); ok {
				return i, true
			}
		}
	}
	return j, true
}

// Opens reports whether b opens with a whole block header, where FindStart
// takes a stream by its header alone: a damaged lead, which only a decode
// tells, is not looked for.
func Opens(b []byte) bool { return whole(b) }

// whole reports whether b opens with a block header the reference's sync
// predicate holds for and that parses.
func whole(b []byte) bool {
	if len(b) < wavpack.BlockHeaderLen || !wavpack.SyncOK(b) {
		return false
	}
	_, err := wavpack.ParseBlockHeader(b)
	return err == nil
}
