package mka_test

import (
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mka"
	"github.com/colespringer/waxflow/format"
)

// TestVorbisSeeksReadTheLinearTail: a decode begun on a cluster delivers
// nothing for its first packet, so that is not where a landing there counts
// from. A seek into any cluster lands on its target and reads what the linear
// read does from there, bit for bit and to the same end.
func TestVorbisSeeksReadTheLinearTail(t *testing.T) {
	for _, f := range mka.VorbisFiles(t) {
		t.Run(f.Name, func(t *testing.T) {
			open := func() format.Media {
				med, err := format.Open(container.BytesSource(f.File), "", &format.Options{Strict: true})
				if err != nil {
					t.Fatal(err)
				}
				return med
			}
			med := open()
			_, linear := readAll(t, med)
			med.Close()
			if len(linear) != mka.VorbisSeekSamples {
				t.Fatalf("the linear read holds %d samples, want %d", len(linear), mka.VorbisSeekSamples)
			}
			for _, first := range f.Firsts {
				// The last of these is the first to land on the cluster itself;
				// those before it land on the one ahead of it.
				for _, past := range []int64{1, mka.VorbisLongBlock + 60, mka.VorbisLongBlock + 700, 2 * mka.VorbisLongBlock} {
					target := first.PTS + past
					med := open()
					landed, err := med.SeekSample(t.Context(), target)
					if err != nil {
						t.Fatalf("seek to %d: %v", target, err)
					}
					_, got := readAll(t, med)
					med.Close()
					if want := linear[target:]; landed != target || len(got) != len(want) {
						t.Errorf("seek to %d landed at %d with %d samples left, want %d", target, landed, len(got), len(want))
					} else if !slices.Equal(got, want) {
						t.Errorf("after a seek to %d the decode differs from the linear one", target)
					}
				}
			}
		})
	}
}
