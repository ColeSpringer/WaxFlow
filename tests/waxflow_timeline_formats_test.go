package waxflow_test

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
)

// TestConcatCrossfadesEveryFormat fades two of each format into each other for
// as long as they can and seeks to both edges of the fade and into it. A seek
// in there reaches the outgoing member's tail by a seek of its own, so what
// plays is as good as that format's seek: it lands on its target, ends where
// the timeline does and reads what a straight read does. HE-AAC, whose decoder
// converges on state no seek can hand it, comes within 1e-5 of full scale.
func TestConcatCrossfadesEveryFormat(t *testing.T) {
	if raceEnabled {
		t.Skip("pure-numeric decode and seek sweep; skipped under -race")
	}
	check := func(what string, raw []byte, hint string) {
		t.Run(what, func(t *testing.T) {
			open := func() (format.Media, error) {
				return waxflow.New().OpenStream(container.BytesSource(raw), hint)
			}
			med, err := open()
			if err != nil {
				t.Fatal(err)
			}
			track, err := waxflow.MeasureLength(t.Context(), med)
			med.Close()
			if err != nil {
				t.Fatal(err)
			}
			fades, err := waxflow.FitCrossfades([]container.Track{track, track}, []float64{math.Inf(1)})
			if err != nil {
				t.Fatal(err)
			}
			build := func() format.Media {
				m := waxflow.ConcatSource{Track: track, Open: open}
				med, err := waxflow.Concat([]waxflow.ConcatSource{m, m}, waxflow.ConcatOptions{Crossfades: fades})
				if err != nil {
					t.Fatal(err)
				}
				return med
			}
			zone, x := track.Samples-fades[0], fades[0]
			total := int(zone + track.Samples)
			ref := build()
			whole := drainMedia(t, ref, total)
			defer audio.Put(whole)
			ref.Close()
			if whole.N != total {
				t.Fatalf("the timeline reads to %d samples, want %d", whole.N, total)
			}
			for _, target := range []int64{zone - 1, zone, zone + 1, zone + x/2, zone + x - 1, zone + x, zone + x + 1} {
				med := build()
				landed, err := med.SeekSample(t.Context(), target)
				if err != nil {
					t.Fatalf("seek to %d: %v", target, err)
				}
				got := drainMedia(t, med, total)
				med.Close()
				if landed != target || int64(got.N) != int64(total)-target {
					t.Errorf("a seek to %d landed at %d with %d samples left, want %d", target, landed, got.N, int64(total)-target)
				} else if i := sameFrames(got, 0, whole, int(target), got.N); i >= 0 {
					if d := worstFrame(got, whole, int(target)); !strings.HasSuffix(what, "he-aac") || d > 1e-5 {
						t.Errorf("%d samples after a seek to %d the timeline differs from a straight read, by up to %.1g of full scale", i, target, d)
					}
				}
				audio.Put(got)
			}
		})
	}
	for _, c := range measureSweep {
		raw, err := os.ReadFile(repoPath(c.path...))
		if err != nil {
			t.Fatal(err)
		}
		check(c.what, raw, filepath.Ext(c.path[len(c.path)-1])[1:])
	}
	// Three clusters, the fade beginning in the second: a seek into the short
	// Opus fixtures above decodes them from the top.
	for _, codec := range []string{"vorbis", "opus"} {
		check("webm "+codec, transcodeBytes(t, loopedWAV(t, 10), waxflow.TranscodeOptions{Format: codec, Container: "webm"}), "webm")
	}
}

// worstFrame is the largest difference between got and want from frame off on,
// over full scale.
func worstFrame(got, want *audio.Buffer, off int) float64 {
	worst := 0.0
	for c := range got.Fmt.Channels {
		for i := range got.N {
			var d float64
			if got.Fmt.Type == audio.Float {
				d = float64(got.ChanF(c)[i]) - float64(want.ChanF(c)[off+i])
			} else {
				d = math.Ldexp(float64(got.ChanI(c)[i])-float64(want.ChanI(c)[off+i]), 1-got.Fmt.BitDepth)
			}
			worst = max(worst, math.Abs(d))
		}
	}
	return worst
}
