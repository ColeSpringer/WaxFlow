package trailer

import (
	"maps"
	"slices"
	"testing"
)

// v1Tag lays out an ID3v1 tag from its fields; track 0 writes ID3v1.0.
func v1Tag(title, artist, album, year, comment string, track, genre byte) []byte {
	b := make([]byte, id3v1Len)
	copy(b, "TAG")
	copy(b[3:33], title)
	copy(b[33:63], artist)
	copy(b[63:93], album)
	copy(b[93:97], year)
	copy(b[97:127], comment)
	if track != 0 {
		b[125], b[126] = 0, track
	}
	b[127] = genre
	return b
}

// TestReadID3v1 reads the fields under the tag library's keys: Latin-1 text
// to its first NUL, trailing spaces off, the ID3v1.1 track, the genre by
// name, and empty fields left out.
func TestReadID3v1(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    []byte
		want map[string][]string
	}{
		{"every field", v1Tag("Title", "Artist", "Album", "1999", "Note", 7, 17), map[string][]string{
			"TITLE": {"Title"}, "ARTIST": {"Artist"}, "ALBUM": {"Album"}, "RECORDINGDATE": {"1999"},
			"COMMENT": {"Note"}, "GENRE": {"Rock"}, "TRACKNUMBER": {"7"},
		}},
		{"ID3v1.0's full comment", v1Tag("", "", "", "", "a comment thirty bytes long...", 0, 255),
			map[string][]string{"COMMENT": {"a comment thirty bytes long..."}}},
		{"padding and stale bytes", v1Tag("Short\x00ale", "Spaced   ", "", "", "", 0, 191),
			map[string][]string{"TITLE": {"Short"}, "ARTIST": {"Spaced"}, "GENRE": {"Psybient"}}},
		{"Latin-1", v1Tag("Bj\xf6rk", "", "", "", "", 0, 192), map[string][]string{"TITLE": {"Björk"}}},
		{"nothing", v1Tag("", "", "", "", "", 0, 255), map[string][]string{}},
	} {
		got, ok := ReadID3v1(tc.b)
		if !ok || !maps.EqualFunc(got, tc.want, slices.Equal) {
			t.Errorf("%s: %v %v, want %v", tc.name, got, ok, tc.want)
		}
	}
}

// TestReadID3v1RefusesBytesThatAreNoTag: the magic alone is not a tag.
func TestReadID3v1RefusesBytesThatAreNoTag(t *testing.T) {
	short := v1Tag("Title", "", "", "", "", 0, 0)[:id3v1Len-1]
	control := v1Tag("Ti\x01le", "", "", "", "", 0, 0)
	year := v1Tag("Title", "", "", "19x9", "", 0, 0)
	comment := v1Tag("Title", "", "", "", "a\x02b", 0, 0)
	magic := v1Tag("Title", "", "", "", "", 0, 0)
	copy(magic, "TAB")
	for name, b := range map[string][]byte{
		"short": short, "a control byte": control, "a year of letters": year,
		"a control byte in the comment": comment, "no magic": magic,
	} {
		if got, ok := ReadID3v1(b); ok {
			t.Errorf("%s: read as %v", name, got)
		}
	}
}
