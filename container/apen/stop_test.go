package apen

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/diag"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/internal/id3"
)

// TestTheTagWalkStopsAtTheHeader: "MAC" is a valid ID3v2.2 frame ID, and the
// bytes behind it state a frame of 2 MiB, so a walk of a v2.2 tag in front of
// a long file stops where the file header opens rather than step over it,
// and the search for the header finds it there.
func TestTheTagWalkStopsAtTheHeader(t *testing.T) {
	audio, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.ape"))
	if err != nil {
		t.Fatal(err)
	}
	title := []byte("TT2\x00\x00\x0a\x00Tag Title")
	// The tag declares more than the file holds.
	tag := slices.Concat([]byte{'I', 'D', '3', 2, 0, 0, 0x7F, 0x7F, 0x7F, 0x7F}, title)
	src := container.BytesSource(slices.Concat(tag, audio, make([]byte, 3<<20)))
	got, _, err := id3.Walk(src, 0, src.Size(), headerStop)
	if err != nil || got.ContentEnd() != int64(len(tag)) {
		t.Errorf("the walk ends at %d (%v), want the header at %d", got.ContentEnd(), err, len(tag))
	}
	// The zeros behind the stream are no frame data, so the header search
	// is asked alone.
	d := &Demuxer{src: src, w: srcwin.New(src, src.Size(), "ape: reading the file header"), log: diag.New("ape: ", nil)}
	if off, _, err := d.findHeader(); err != nil || off != int64(len(tag)) {
		t.Errorf("the header found at %d (%v), want %d", off, err, len(tag))
	}
}
