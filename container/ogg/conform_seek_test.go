package ogg_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/ogg"
	"github.com/colespringer/waxflow/format"
)

// chunkSamples is every channel's sample of each frame of b in turn.
func chunkSamples(b *audio.Buffer) []float32 {
	out := make([]float32, 0, b.N*b.Fmt.Channels)
	for i := range b.N {
		for c := range b.Fmt.Channels {
			out = append(out, b.ChanF(c)[i])
		}
	}
	return out
}

// TestAConvertedLinkSeeksAsItReads: a seek that lands inside a link of
// another rate or channel count, as one does in any link longer than a
// bisection window (lowered here, so these short rips bisect), lands where
// it asks and delivers what a read from the start delivers there, sample
// for sample. The link's conversion restarts on a multiple of its ratio's
// m, and a run-up of the limiter's settling time ahead of the target where
// its remix runs the limiter. The fixtures are conform_test.go's.
func TestAConvertedLinkSeeksAsItReads(t *testing.T) {
	defer ogg.LowerBisectWindowForTest(512)()
	for _, name := range []string{"ezstream-vorbis.ogg", "ezstream-opus.opus", "ezstream-mono-vorbis.ogg", "ezstream-mono-opus.opus"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			med, err := format.Open(container.BytesSource(raw), "ogg", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer med.Close()
			f := med.Info().Default().Fmt
			dst := audio.Get(f, 1024)
			defer audio.Put(dst)
			var want []float32
			for {
				err := med.ReadChunk(dst)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				want = append(want, chunkSamples(dst)...)
			}
			total := int64(len(want) / f.Channels)
			for target := int64(0); target < total; target += 997 {
				pos, err := med.SeekSample(context.Background(), target)
				if err != nil || pos != target {
					t.Fatalf("a seek to %d landed at %d (%v)", target, pos, err)
				}
				for at := target; at < min(target+2048, total); at += int64(dst.N) {
					if err := med.ReadChunk(dst); err != nil {
						t.Fatalf("a read %d samples behind a seek to %d: %v", at-target, target, err)
					}
					if i := int(at) * f.Channels; !slices.Equal(chunkSamples(dst), want[i:i+dst.N*f.Channels]) {
						t.Fatalf("%d samples behind a seek to %d, the read delivers other samples than a read from the start", at-target, target)
					}
				}
			}
		})
	}
}
