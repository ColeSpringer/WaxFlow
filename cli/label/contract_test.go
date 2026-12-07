package label_test

import (
	"cmp"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/cli/label"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/meta"
)

// TestReadHoldsItsContract holds Read to its contract over the legacy
// fixtures and a fixed set of damaged variants of each (truncations and
// byte flips at a stride, the fixtures joined): no error, chapters in start
// order, and HasPictures the same whether or not the payloads load, legacy
// pictures included. The library fuzzes its own parsers; these pin the
// mapping over what they return.
func TestReadHoldsItsContract(t *testing.T) {
	flac := encode(t, "flac")
	seeds := [][]byte{
		strayRich(flac),
		append(id3v23(id3Pic(3, "front"), id3Pic(4, "back")), flac...),
		append(id3v23(id3Pic(3, "front")), flac...),
		append(slices.Clip(flac), apev2(apeItem{key: "Cover Art (Front)", value: "c.png\x00" + string(smallPNG()), binary: true},
			apeItem{key: "Blob", value: "\x00\x01", binary: true})...),
		append(encode(t, "mp3"), id3v1("Old Title", "Old Artist")...),
	}
	srcs := [][]byte{slices.Concat(seeds...)}
	for _, s := range seeds {
		srcs = append(srcs, s)
		stride := max(len(s)/64, 1)
		for n := 0; n < len(s); n += stride {
			srcs = append(srcs, s[:n])
			flipped := slices.Clone(s)
			flipped[n] ^= 0xff
			srcs = append(srcs, flipped)
		}
	}
	for i, src := range srcs {
		full, err := label.New().Read(t.Context(), container.BytesSource(src), "", meta.ReadOptions{Pictures: true})
		if err != nil {
			t.Fatalf("source %d: %v", i, err)
		}
		bare, err := label.New().Read(t.Context(), container.BytesSource(src), "", meta.ReadOptions{})
		if err != nil {
			t.Fatalf("source %d: %v", i, err)
		}
		if full.HasPictures != (len(full.Pictures) > 0) || bare.HasPictures != full.HasPictures {
			t.Errorf("source %d: HasPictures %v with %d pictures, %v without payloads",
				i, full.HasPictures, len(full.Pictures), bare.HasPictures)
		}
		if !slices.IsSortedFunc(full.Chapters, func(a, b container.Chapter) int { return cmp.Compare(a.Start, b.Start) }) {
			t.Errorf("source %d: chapters out of start order: %+v", i, full.Chapters)
		}
	}
}
