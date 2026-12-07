package format

import (
	"bytes"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container/apen"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/container/ogg"
)

// TestAWholeStreamIsToldFromOneCutShort: each format's whole-stream test
// holds a stream's own bytes whole, with bytes of no stream behind them or
// not, and the stream cut short of its end, as a copy of its head a tagger
// leaves is, not.
func TestAWholeStreamIsToldFromOneCutShort(t *testing.T) {
	for _, c := range []struct {
		name  string
		whole func([]byte) bool
		raw   []byte
	}{
		{"flac", flacWhole, readFixture(t, "testdata", "sine-s16.flac")},
		{"ape", apen.Whole, readFixture(t, "testdata", "sine-s16.ape")},
		{"musepack SV8", mpc.Whole, readFixture(t, "testdata", "sine-s16.mpc")},
		{"musepack SV7", mpc.Whole, readFixture(t, "testdata", "noise-s16.mpc")},
		{"wavpack", wvWhole, readFixture(t, "testdata", "sine-s16.wv")},
		{"ogg", ogg.Ends, readFixture(t, "container", "ogg", "testdata", "golden-vorbis.ogg")},
		{"ogg flac", ogg.Ends, readFixture(t, "testdata", "sine-s16.oga")},
	} {
		if !c.whole(c.raw) || !c.whole(slices.Concat(c.raw, bytes.Repeat([]byte{0x11}, 100))) {
			t.Errorf("%s: the stream is not whole", c.name)
		}
		for _, cut := range []int{64, len(c.raw) / 4, len(c.raw) / 2, len(c.raw) * 3 / 4, len(c.raw) * 9 / 10} {
			if c.whole(c.raw[:cut]) || c.whole(slices.Concat(c.raw[:cut], make([]byte, 37))) {
				t.Errorf("%s: the stream cut at %d of %d is whole", c.name, cut, len(c.raw))
			}
		}
	}
}
