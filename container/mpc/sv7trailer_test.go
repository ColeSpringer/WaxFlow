package mpc_test

import (
	"math"
	"os"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/internal/testutil"
)

// TestTheStdoutHeaderYieldsToTheStreamsCount: mppenc writing to a pipe
// takes its header's counts from the input's declared length, here a
// last-frame count of 1152, while the count behind the last frame holds the
// one the source had, 900 (docs/notes/musepack-encoder-output.md, facts 2
// and 4). libmpcdec plays the stream's count, and so
// does the engine: the declared length, the decode and the reference's
// decode agree, with a note naming both counts, which Strict takes.
func TestTheStdoutHeaderYieldsToTheStreamsCount(t *testing.T) {
	const want = 76*musepack.FrameLength + 900
	d := open(t, fixture(t, "piped-sv7.mpc"), true)
	track := d.Tracks()[0]
	if track.Samples != want || !track.SamplesExact {
		t.Errorf("the open states %d samples (exact %v), want %d exact", track.Samples, track.SamplesExact, want)
	}
	if ws := d.Warnings(); !noted(ws, "the header says the last frame holds 1152 samples, the stream says 900") || d.DamageCount() != 0 {
		t.Errorf("warnings %v, want both counts named in a note and no damage", ws)
	}
	raw := decodeAll(t, d)
	from, to := int(track.Delay)*2, int(track.Delay+track.Samples)*2
	if to > len(raw) {
		t.Fatalf("the decode holds %d samples, short of the %d stated", len(raw)/2-int(track.Delay), want)
	}
	got := raw[from:to]
	if !testutil.HaveMPCTools(t) {
		t.Skip("Musepack reference tools not found (run `make mpc-tools`)")
	}
	ref := testutil.MPCDecodeRaw(t, repoPath("container", "mpc", "testdata", "piped-sv7.mpc"))
	if len(ref) != len(got) {
		t.Fatalf("libmpcdec decodes %d samples, the engine %d", len(ref)/2, len(got)/2)
	}
	for i := range got {
		if math.Abs(float64(got[i]-ref[i])) > 1e-6 {
			t.Fatalf("sample %d is %g, libmpcdec's %g", i, got[i], ref[i])
		}
	}
}

// TestAnUncountedSV7StreamIsWholeToItsTrailer: a stream whose header counts
// no frames is whole where its frames chain up to what an encoder writes
// behind the last, in each shape that takes: a short last frame's count and
// zeros, a long one's count and decay frame, and a whole one's counted 0 and
// a decay frame long enough to read as a frame, a count or a decay frame
// ending a word and a zero word behind it, and a quiet tail whose frames read
// as a trailer ahead of the encoder's. Cut short, with zeros behind or not,
// it is not, though its frames read as a trailer at the cut.
func TestAnUncountedSV7StreamIsWholeToItsTrailer(t *testing.T) {
	for _, c := range []struct {
		name string
		raw  []byte
	}{
		{"a short last frame", readRepo(t, "testdata", "noise-s16.mpc")},
		{"a long last frame", fixture(t, "gapless-sv7.mpc")},
		{"a whole last frame", fixture(t, "seek-sv7.mpc")},
		{"the stdout header", fixture(t, "piped-sv7.mpc")},
		{"a whole last frame counted 0", testutil.SV7CountedZero(t, fixture(t, "decay-sv7.mpc"))},
		{"a count ending a word", fixture(t, "aligned-count-sv7.mpc")},
		{"a decay frame ending a word", fixture(t, "aligned-decay-sv7.mpc")},
		{"a quiet tail", fixture(t, "quiet-tail-sv7.mpc")},
	} {
		raw := testutil.SV7Uncounted(c.raw)
		if !mpc.Whole(raw) {
			t.Errorf("%s: the uncounted stream is not whole", c.name)
		}
		for _, cut := range []int{64, len(raw) / 4, len(raw) / 2, len(raw) * 3 / 4, len(raw) * 9 / 10, len(raw) - 8} {
			if mpc.Whole(raw[:cut]) || mpc.Whole(slices.Concat(raw[:cut], make([]byte, 37))) {
				t.Errorf("%s: the uncounted stream cut at %d of %d is whole", c.name, cut, len(raw))
			}
		}
	}
}

func readRepo(t testing.TB, rel ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(repoPath(rel...))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
