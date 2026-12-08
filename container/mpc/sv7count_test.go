package mpc_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

var uncounted = testutil.SV7Uncounted

// TestAnSV7HeaderCountingNoFramesIsWalked: a header that counts no frames
// states no length, so the frames are walked to the trailer behind the last
// and the stream reads as the one whose header counts them, sample for
// sample, with a warning Strict refuses on. The trailer is a last-frame count
// of up to 671 and zeros, or a larger count, or 0 for a whole frame, and a
// decay frame: one counted 0 whose decay frame runs to 16384 bits or more
// opens with a legal frame length, and the stdout header counts its last
// frame other than the trailer does, which the trailer's count overrules.
func TestAnSV7HeaderCountingNoFramesIsWalked(t *testing.T) {
	for _, c := range []struct {
		name string
		raw  []byte
	}{
		{"gapless-sv7.mpc", fixture(t, "gapless-sv7.mpc")},
		{"seek-sv7.mpc", fixture(t, "seek-sv7.mpc")},
		{"piped-sv7.mpc", fixture(t, "piped-sv7.mpc")},
		{"decay-sv7.mpc, its whole last frame counted 0", testutil.SV7CountedZero(t, fixture(t, "decay-sv7.mpc"))},
	} {
		name, raw := c.name, c.raw
		zero := uncounted(raw)
		want, got := open(t, raw, false), open(t, zero, false)
		if a, b := want.Tracks()[0], got.Tracks()[0]; a.Samples != b.Samples || a.SamplesExact != b.SamplesExact || a.Delay != b.Delay || !bytes.Equal(a.CodecConfig, b.CodecConfig) {
			t.Errorf("%s: the uncounted stream's track is %+v, the counted one's %+v", name, b, a)
		}
		if w := got.Warnings(); len(w) != len(want.Warnings())+1 || !strings.Contains(w[0].Msg, "the header counts no frames") {
			t.Errorf("%s: warnings %v, want the uncounted header named in front of the counted stream's %v", name, w, want.Warnings())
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

// TestAnEmptyEncodeCutShortIsDamage: from a WAV holding no samples, mppenc
// 1.16 writes to a file or stdout a header that counts no frames and one
// frame of 64 bits. Cut into that frame, the stream delivers nothing, and
// says so.
func TestAnEmptyEncodeCutShortIsDamage(t *testing.T) {
	empty, err := hex.DecodeString("4d502b07000000000000a05c0000000000000000000008c800040074ffffff0ff0ffffff")
	if err != nil {
		t.Fatal(err)
	}
	for cut := 1; cut <= 4; cut++ {
		b := empty[:len(empty)-cut]
		d := open(t, b, false)
		if !hasWarning(d.Warnings(), "first frame is not whole") || d.Tracks()[0].Samples != 0 {
			t.Errorf("cut by %d: %d samples, warnings %v", cut, d.Tracks()[0].Samples, d.Warnings())
		}
		if _, err := mpc.NewDemuxer(container.BytesSource(b), &container.DemuxerOptions{Strict: true}); err == nil {
			t.Errorf("cut by %d: Strict took it", cut)
		}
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
