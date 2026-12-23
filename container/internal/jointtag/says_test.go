package jointtag

import (
	"encoding/binary"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/apev2"
	"github.com/colespringer/waxflow/container/internal/srcwin"
)

// closing is an ID3v1 tag of a title as a tagger's code page stores it.
func closing(title string, track byte) Says {
	b := make([]byte, 128)
	copy(b, "TAG")
	copy(b[3:33], title)
	copy(b[63:93], "The Book")
	b[126], b[127] = track, 0xFF
	return id3v1Says(b)
}

// TestAClosingTagOfTheSameFile: a tagger writes the title at both ends of a
// file, at the end in 30 bytes of the code page it had, and that is no other
// file's tag.
func TestAClosingTagOfTheSameFile(t *testing.T) {
	long := "A Title That Runs Well Past The Thirty Bytes Of ID3v1"
	for _, tc := range []struct {
		name, front, closing string
	}{
		{"short", "Chapter 1", "Chapter 1"},
		{"cut at 30 bytes", long, "A Title That Runs Well Past Th"},
		{"cut behind a space", "A Title That Is Cut Behind It, Too", "A Title That Is Cut Behind It,"},
		{"mutagen, Latin-1", "Épisode à part, suivi de quelques mots", "\xc9pisode \xe0 part, suivi de quelq"},
		{"mutagen, what Latin-1 lacks", "Глава первая, в которой ничего", "????? ??????, ? ??????? ??????"},
		{"page 1251", "Глава первая, в которой ничего", "\xc3\xeb\xe0\xe2\xe0 \xef\xe5\xf0\xe2\xe0\xff, \xe2 \xea\xee\xf2\xee\xf0\xee\xe9 \xed\xe8\xf7\xe5\xe3\xee"},
		{"page 932", "第一章 はじまり", "\x91\xe6\x88\xea\x8f\xcd \x82\xcd\x82\xb6\x82\xdc\x82\xe8"},
		{"id3v2, low bits", "Café Zoë live", "Cafi Zok live"},
		{"id3v2, a NUL among them", "第一章", ",\x00`"},
		{"ffmpeg, UTF-8 cut inside a character", "Глава 1, в которой", "Глава 1, в которо\xd0"},
		{"UTF-8 cut in front of one", "Глава 1, в которой", "Глава 1, в которо"},
	} {
		if front := (Says{"TITLE": {tc.front}, "ALBUM": {"The Book"}, "TRACKNUMBER": {"3/12"}}); apart(front, closing(tc.closing, 3)) {
			t.Errorf("%s: %q closing a file of %q is taken for another's", tc.name, tc.closing, tc.front)
		}
	}
}

// TestAClosingTagOfAnotherFile: the last chapter's tag at the end of a file
// that opens with the first's, or with one of the whole.
func TestAClosingTagOfAnotherFile(t *testing.T) {
	for _, tc := range []struct {
		name        string
		front, back Says
	}{
		{"another title", Says{"TITLE": {"Chapter 1"}}, closing("Chapter 3", 0)},
		{"one that goes on", Says{"TITLE": {"Chapter 1"}}, closing("Chapter 10", 0)},
		{"one that stops", Says{"TITLE": {"Chapter 10"}}, closing("Chapter 1", 0)},
		{"page 1251", Says{"TITLE": {"Глава 1"}}, closing("\xc3\xeb\xe0\xe2\xe0 3", 0)},
		{"an APEv2 tag's, no byte of it cut", Says{"TITLE": {"第一章"}}, Says{"TITLE": {"第三章"}}},
		{"another album", Says{"ALBUM": {"A Book"}}, closing("", 0)},
		{"the track number alone", Says{"TITLE": {"The Book"}, "TRACKNUMBER": {"1/12"}}, closing("The Book", 12)},
	} {
		if !apart(tc.front, tc.back) {
			t.Errorf("%s: %v is taken for the file's that opens with %v", tc.name, tc.back, tc.front)
		}
	}
	// What only one of them states tells nothing, nor do names joined as one.
	for name, tags := range map[string][2]Says{
		"nothing in common":  {{"TITLE": {"Chapter 1"}}, {"COMMENT": {"a word"}}},
		"a tag not read":     {{}, closing("Chapter 1", 1)},
		"two titles":         {{"TITLE": {"One", "Two"}}, closing("One / Two", 0)},
		"a side for a track": {{"TITLE": {"One"}, "TRACKNUMBER": {"A1"}}, closing("One", 1)},
	} {
		if apart(tags[0], tags[1]) {
			t.Errorf("%s: %v and %v are taken for two files'", name, tags[0], tags[1])
		}
	}
}

// TestAnAPETagIsReadPastItsCover: TagLib writes the items by name, so a cover
// comes in front of the title, and is not read.
func TestAnAPETagIsReadPastItsCover(t *testing.T) {
	item := func(flags uint32, key, value string) []byte {
		b := binary.LittleEndian.AppendUint32(nil, uint32(len(value)))
		b = binary.LittleEndian.AppendUint32(b, flags)
		return append(append(append(b, key...), 0), value...)
	}
	items := slices.Concat(item(0, "ALBUM", "The Book"), item(0, "ARTIST", strings.Repeat("Some Author", 1400)),
		item(2, "COVER ART (FRONT)", "c.jpg\x00"+strings.Repeat("\xff\xd8", 200<<10)), item(0, "TITLE", "Chapter 1"), item(0, "TRACK", "1"))
	record := func(flags uint32) []byte {
		b := binary.LittleEndian.AppendUint32([]byte("APETAGEX"), 2000)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(items)+apev2.FooterLen))
		b = binary.LittleEndian.AppendUint32(b, 5)
		return append(binary.LittleEndian.AppendUint32(b, flags), make([]byte, 8)...)
	}
	want := map[string][]string{"ALBUM": {"The Book"}, "ARTIST": {strings.Repeat("Some Author", 1400)}, "TITLE": {"Chapter 1"}, "TRACKNUMBER": {"1"}}
	for name, tag := range map[string][]byte{
		"with a header": slices.Concat(record(0xA0000000), items, record(0x80000000)),
		"without one":   slices.Concat(items, record(0)),
	} {
		read := 0
		w := srcwin.New(container.BytesSource(tag), int64(len(tag)), "a tag")
		got := apeItems(func(off int64, n int) []byte {
			read += n
			return w.Peek(off, n)
		}, 0, int64(len(tag)))
		if !maps.EqualFunc(got, want, slices.Equal) || read > 64<<10 {
			t.Errorf("%s: %d items, title %q, %d bytes read of %d; want all but the cover, unread", name, len(got), got["TITLE"], read, len(tag))
		}
	}
	// A tag its length cuts inside an item, and one of no item.
	cut := slices.Concat(items[:40], record(0))
	w := srcwin.New(container.BytesSource(cut), int64(len(cut)), "a tag")
	if got := apeItems(w.Peek, 0, int64(len(cut))); len(got) != 1 || got["ALBUM"] == nil {
		t.Errorf("a tag cut inside its second item reads %v, want its first", got)
	}
}
