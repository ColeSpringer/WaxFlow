package tofile

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/internal/meta"
	"github.com/colespringer/waxflow/internal/testutil"
)

// joinedMP3 is a file of n chapters joined, each behind an ID3v2 tag.
func joinedMP3(t *testing.T, n int) string {
	t.Helper()
	raw, err := os.ReadFile(testutil.PkgFile("..", "..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	tag := []byte("ID3\x03\x00\x00\x00\x00\x00\x12TIT2\x00\x00\x00\x08\x00\x00\x00chapter")
	path := filepath.Join(t.TempDir(), "book.mp3")
	if err := os.WriteFile(path, bytes.Repeat(slices.Concat(tag, raw), n), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestTheTagsOfJoinedStreamsAreNoted: a chained Ogg rip's later songs and the
// chapters joined into one MP3 are in the output, and their tags are not: a
// warning, once, since the source held more than the output does.
func TestTheTagsOfJoinedStreamsAreNoted(t *testing.T) {
	const one, two = "the tags of a joined stream were not read",
		"the tags of 2 joined streams were not read"
	chained := testutil.PkgFile("..", "..", "container", "ogg", "testdata", "chained-vorbis.ogg")
	for _, tc := range []struct {
		name, src string
		change    func(*Request)
		want      []string
	}{
		{"a chained Ogg file", chained, nil, []string{one}},
		{"three MP3 chapters", joinedMP3(t, 3), nil, []string{two}},
		{"one MP3", joinedMP3(t, 1), nil, nil},
		{"no metadata wanted", chained, func(r *Request) { r.NoMetadata = true }, nil},
		{"no tag library, which reads the first stream's no more", chained, func(r *Request) { r.Mapper = nil }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t, tc.src, waxflow.TranscodeOptions{Format: "flac"})
			req.Mapper = &fakeMapper{info: &meta.Info{}}
			var got []string
			req.Note = func(n Note) {
				if n.Kind == NoteMetadataWarning {
					got = append(got, n.Text)
				}
			}
			if tc.change != nil {
				tc.change(&req)
			}
			if _, err := Run(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("warnings %q, want %q", got, tc.want)
			}
		})
	}
}

// TestASplitNotesJoinedTags: a split's pieces lack them alike, and a split
// under --no-tags, whose Album is empty, says nothing.
func TestASplitNotesJoinedTags(t *testing.T) {
	var got []string
	a := ReadAlbum(context.Background(), &fakeMapper{info: &meta.Info{}}, nil, "mp3", nil, false, "flac", "",
		func(n Note) { got = append(got, n.Text) })
	a.NoteJoinedTags(0)
	a.NoteJoinedTags(2)
	if want := []string{"the tags of 2 joined streams were not read"}; !slices.Equal(got, want) {
		t.Errorf("notes %q, want %q", got, want)
	}
	Album{}.NoteJoinedTags(2)
}
