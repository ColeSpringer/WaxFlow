package mpc_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/format"
)

// uncounted is raw, an SV7 stream at its start, with its header's frame
// count zeroed.
func uncounted(raw []byte) []byte {
	out := bytes.Clone(raw)
	clear(out[4:8])
	return out
}

// TestAnSV7HeaderCountingNoFramesIsWalked: a header that counts no frames
// states no length, so the frames are walked to the stream's end and the
// stream reads as the one whose header counts them, sample for sample, with
// a warning Strict refuses on.
func TestAnSV7HeaderCountingNoFramesIsWalked(t *testing.T) {
	for _, name := range []string{"gapless-sv7.mpc", "seek-sv7.mpc"} {
		raw := fixture(t, name)
		zero := uncounted(raw)
		want, got := open(t, raw, false), open(t, zero, false)
		if a, b := want.Tracks()[0], got.Tracks()[0]; a.Samples != b.Samples || a.SamplesExact != b.SamplesExact || a.Delay != b.Delay || !bytes.Equal(a.CodecConfig, b.CodecConfig) {
			t.Errorf("%s: the uncounted stream's track is %+v, the counted one's %+v", name, b, a)
		}
		if w := got.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "the header counts no frames") {
			t.Errorf("%s: warnings %v, want the uncounted header named", name, w)
		}
		if a, b := decodeAll(t, open(t, raw, false)), decodeAll(t, open(t, zero, false)); !slices.Equal(a, b) {
			t.Errorf("%s: the uncounted stream decodes %d samples, the counted one %d, or other ones", name, len(b), len(a))
		}
		if _, err := mpc.NewDemuxer(container.BytesSource(zero), &container.DemuxerOptions{Strict: true}); err == nil {
			t.Errorf("%s: Strict opened a stream whose header counts no frames", name)
		}
		// A seek lands where it lands in the counted stream.
		for _, target := range []int64{1, 50000, 1 << 40} {
			a, errA := open(t, raw, false).SeekSample(context.Background(), 0, target)
			b, errB := open(t, zero, false).SeekSample(context.Background(), 0, target)
			if a != b || (errA == nil) != (errB == nil) {
				t.Errorf("%s: a seek to %d landed at %d (%v), in the counted stream at %d (%v)", name, target, b, errB, a, errA)
			}
		}
	}
	// Cut short, it reads as the counted stream cut short: the walk stops
	// where no frame follows, as at the end, and the header's last-frame
	// count stands over what lies there.
	for _, name := range []string{"gapless-sv7.mpc", "seek-sv7.mpc"} {
		raw := fixture(t, name)
		cut := raw[:len(raw)*2/3]
		a, b := decodeAll(t, open(t, cut, false)), decodeAll(t, open(t, uncounted(cut), false))
		if !slices.Equal(a, b) {
			t.Errorf("%s cut short: the uncounted stream decodes %d samples, the counted one %d, or other ones", name, len(b), len(a))
		}
		// The bits behind the last whole frame are the next frame's, no
		// last-frame count: nothing is read off them.
		if ws := open(t, uncounted(cut), false).Warnings(); hasWarning(ws, "the header says the last frame holds") || hasWarning(ws, "decay frame") {
			t.Errorf("%s cut short: warnings %v read a last-frame count off the cut frame", name, ws)
		}
	}
	// A footer that would place its tag inside the first frame is refused,
	// as in a stream whose header counts its frames.
	for _, name := range []string{"seek-sv7.mpc"} {
		d := open(t, uncounted(footerIntoFirstFrame(t, name)), false)
		sameSamples(t, name, d, open(t, fixture(t, name), false))
		if ws := d.Warnings(); !hasWarning(ws, "APEv2 footer places its tag at offset 60") {
			t.Errorf("%s uncounted: warnings = %v, want the footer named", name, ws)
		}
	}
	// Through format, behind trailing tags.
	raw := fixture(t, "tagged.mpc")
	a, b := decodedThroughFormat(t, raw), decodedThroughFormat(t, uncounted(raw))
	if a != b {
		t.Errorf("tagged.mpc: an uncounted header decodes %d samples, the counted one %d", b, a)
	}
}

// decodedThroughFormat is how many samples a decode of raw delivers.
func decodedThroughFormat(t *testing.T, raw []byte) int64 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mpc", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	var n int64
	for {
		buf := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
		err := med.ReadChunk(buf)
		n += int64(buf.N)
		audio.Put(buf)
		if err != nil {
			return n
		}
	}
}
