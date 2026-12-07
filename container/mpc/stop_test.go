package mpc

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/id3"
)

// TestTheTagWalkStopsAtTheMagic: "MP+" is a valid ID3v2.2 frame ID, and the
// bytes behind an SV7 magic state a frame of half a megabyte, so a walk of a
// v2.2 tag in front of a long file stops where the stream opens rather than
// step over it, and an open finds the stream there.
func TestTheTagWalkStopsAtTheMagic(t *testing.T) {
	audio, err := os.ReadFile(filepath.Join("..", "..", "testdata", "noise-s16.mpc"))
	if err != nil {
		t.Fatal(err)
	}
	title := []byte("TT2\x00\x00\x0a\x00Tag Title")
	// The tag declares more than the file holds.
	tag := slices.Concat([]byte{'I', 'D', '3', 2, 0, 0, 0x7F, 0x7F, 0x7F, 0x7F}, title)
	src := container.BytesSource(slices.Concat(tag, audio, make([]byte, 3<<20)))
	got, _, err := id3.Walk(src, 0, src.Size(), magicStop)
	if err != nil || got.ContentEnd() != int64(len(tag)) {
		t.Errorf("the walk ends at %d (%v), want the stream at %d", got.ContentEnd(), err, len(tag))
	}
	if d, err := NewDemuxer(src, nil); err != nil {
		t.Errorf("an open = %v", err)
	} else if d.base != int64(len(tag)) {
		t.Errorf("an open finds the stream at %d, want %d", d.base, len(tag))
	}
}
