package format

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
)

// chainLinks cuts a chained Ogg file at its links' first pages: its first,
// and each first page met behind another page.
func chainLinks(t *testing.T, raw []byte) [][]byte {
	t.Helper()
	var starts []int
	run := false
	for off := 0; off+27 <= len(raw); {
		bos := raw[off+5]&0x02 != 0
		if bos && !run {
			starts = append(starts, off)
		}
		run = bos
		n := 27 + int(raw[off+26])
		for _, l := range raw[off+27 : off+n] {
			n += int(l)
		}
		off += n
	}
	var out [][]byte
	for i, s := range starts {
		end := len(raw)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		out = append(out, raw[s:end])
	}
	return out
}

// decodeFrames decodes med to its end, every channel's sample of each frame
// in turn, floats and integers alike as float64.
func decodeFrames(t *testing.T, med Media) []float64 {
	t.Helper()
	tr := med.Info().Default()
	dst := audio.Get(tr.Fmt, audio.StandardChunk)
	defer audio.Put(dst)
	var out []float64
	for {
		err := med.ReadChunk(dst)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
		out = append(out, frames(dst)...)
	}
}

func frames(b *audio.Buffer) []float64 {
	var out []float64
	for i := range b.N {
		for c := range b.Fmt.Channels {
			if b.Fmt.Type == audio.Float {
				out = append(out, float64(b.ChanF(c)[i]))
			} else {
				out = append(out, float64(b.ChanI(c)[i]))
			}
		}
	}
	return out
}

// TestAChainedOggDecodesEachLinkAsItDecodesAlone: the decoder starts afresh
// from each link's own headers, so a chained file decodes to its links'
// samples exactly as each decodes alone, end to end. The open states no
// length and the walk an exact one, what the read delivers, which a strict
// probe states too. A seek anywhere lands on the samples the read delivers
// there.
func TestAChainedOggDecodesEachLinkAsItDecodesAlone(t *testing.T) {
	for _, name := range []string{"chained-vorbis.ogg", "chained-opus.opus", "chained-flac.oga"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "container", "ogg", "testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			var want []float64
			for _, l := range chainLinks(t, raw) {
				med, err := Open(container.BytesSource(l), "ogg", nil)
				if err != nil {
					t.Fatal(err)
				}
				want = append(want, decodeFrames(t, med)...)
				med.Close()
			}
			med, err := Open(container.BytesSource(raw), "ogg", &Options{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			defer med.Close()
			tr := med.Info().Default()
			ch := tr.Fmt.Channels
			if tr.Samples != -1 || tr.Chained != 1 || MediaWalked(med) {
				t.Errorf("the open states %d samples, %d chained, walked %v; want no length before the walk", tr.Samples, tr.Chained, MediaWalked(med))
			}
			got := decodeFrames(t, med)
			if !slices.Equal(got, want) {
				t.Fatalf("decoded %d frames, the links alone %d, and they differ", len(got)/ch, len(want)/ch)
			}
			if err := WalkMedia(context.Background(), med); err != nil {
				t.Fatal(err)
			}
			if tr = med.Info().Default(); tr.Samples != int64(len(want)/ch) || !tr.SamplesExact || tr.Chained != 1 {
				t.Errorf("the walk states %d samples (exact %v), %d chained; the read delivers %d", tr.Samples, tr.SamplesExact, tr.Chained, len(want)/ch)
			}
			info, err := Probe(context.Background(), container.BytesSource(raw), "ogg", &Options{Strict: true})
			if err != nil || info.Default().Samples != tr.Samples {
				t.Errorf("a strict probe states %v (%v), the walk %d", info, err, tr.Samples)
			}
			dst := audio.Get(tr.Fmt, 256)
			defer audio.Put(dst)
			for _, target := range []int64{0, tr.Samples / 3, tr.Samples / 2, tr.Samples - 300, 1} {
				pos, err := med.SeekSample(context.Background(), target)
				if err != nil || pos != target {
					t.Fatalf("a seek to %d landed at %d (%v)", target, pos, err)
				}
				if err := med.ReadChunk(dst); err != nil {
					t.Fatal(err)
				}
				if at := int(target) * ch; !slices.Equal(frames(dst), want[at:at+dst.N*ch]) {
					t.Errorf("a seek to %d reads other samples than the read delivers there", target)
				}
			}
		})
	}
}
