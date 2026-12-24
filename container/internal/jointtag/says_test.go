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

// TestTheTallyListsItsStreams: each joint taken lists the stream behind it, where
// its bytes and its frames begin, and settles whether the tags of the one in
// front go unread. The newest's wait for the run's end.
func TestTheTallyListsItsStreams(t *testing.T) {
	chapter, book := Says{"TITLE": {"chapter"}}, Says{"TITLE": {"book"}}
	for _, tc := range []struct {
		name  string
		drive func(*tally)
		want  []Part // at the run's end
		open  bool   // whether the newest is unread before it
	}{
		{"chapters tagged in front", func(j *tally) {
			j.Front(chapter)
			j.Took(nil, chapter, 1000, 10)
			j.Took(nil, chapter, 2000, 20)
		}, []Part{{0, 0, false}, {1000, 10, true}, {2000, 20, true}}, true},
		{"chapters tagged behind, the last's the file's", func(j *tally) {
			j.Back(chapter, nil)
			j.Took(chapter, nil, 1000, 10)
			j.Took(chapter, nil, 2000, 20)
		}, []Part{{0, 0, true}, {1000, 10, true}, {2000, 20, false}}, false},
		{"chapters tagged at both ends, then the whole", func(j *tally) {
			j.Front(book)
			j.Back(book, nil)
			j.Took(chapter, chapter, 1000, 10)
			j.Took(chapter, chapter, 2000, 20)
		}, []Part{{0, 0, true}, {1000, 10, true}, {2000, 20, true}}, true},
		{"no joint", func(j *tally) { j.Front(book) }, nil, false},
	} {
		var j tally
		tc.drive(&j)
		if got := j.Streams(true); !slices.Equal(got, tc.want) {
			t.Errorf("%s: the run's streams are %v, want %v", tc.name, got, tc.want)
		}
		if before := j.Streams(false); len(before) > 0 && before[len(before)-1].Unread != tc.open {
			t.Errorf("%s: before the run's end the newest is unread %v, want %v", tc.name, !tc.open, tc.open)
		}
	}
}

// TestTheTallyListsNoMoreThanMaxStreams: the joints past the last one listed
// leave the list as it is.
func TestTheTallyListsNoMoreThanMaxStreams(t *testing.T) {
	var j tally
	for i := range int64(MaxStreams + 10) {
		j.Took(nil, Says{"TITLE": {"chapter"}}, 100*(i+1), i+1)
	}
	got := j.Streams(true)
	if len(got) != MaxStreams {
		t.Fatalf("%d streams listed, want %d", len(got), MaxStreams)
	}
	if last := got[MaxStreams-1]; last != (Part{100 * (MaxStreams - 1), MaxStreams - 1, true}) {
		t.Errorf("the last listed is %v, want the one %d joints opened, its own tag unread", last, MaxStreams-1)
	}
	if allocs := testing.AllocsPerRun(10, func() { j.Streams(true) }); allocs != 0 {
		t.Errorf("a look at the list allocates %v times", allocs)
	}
}

// TestAListStatesEachStreamsExtent: a stream ends where the next begins, and the
// last where the run does, once that is met. A head's count can end the track in
// front of a stream the run holds, which the track then does not play.
func TestAListStatesEachStreamsExtent(t *testing.T) {
	streams := []Part{{0, 0, false}, {1000, 10, true}, {2000, 20, false}}
	start, at := func(frame int64) int64 { return frame * 100 }, func(off int64) int64 { return off + 7 }
	for _, tc := range []struct {
		name       string
		end, total int64
		want       []container.JoinedStream
	}{
		{"before the end", -1, -1, []container.JoinedStream{{Samples: 1000, End: 1007},
			{Start: 1000, Samples: 1000, Offset: 1007, End: 2007, Unread: true}, {Start: 2000, Samples: -1, Offset: 2007, End: -1}}},
		{"at it", 9000, 2500, []container.JoinedStream{{Samples: 1000, End: 1007},
			{Start: 1000, Samples: 1000, Offset: 1007, End: 2007, Unread: true}, {Start: 2000, Samples: 500, Offset: 2007, End: 9000}}},
		{"where the track ends inside the last, before the run's end", -1, 2200, []container.JoinedStream{{Samples: 1000, End: 1007},
			{Start: 1000, Samples: 1000, Offset: 1007, End: 2007, Unread: true}, {Start: 2000, Samples: -1, Offset: 2007, End: -1}}},
		{"where it ends in front of the last", 9000, 1500, []container.JoinedStream{{Samples: 1000, End: 1007},
			{Start: 1000, Samples: 500, Offset: 1007, End: 2007, Unread: true}}},
		{"the same, before the run's end", -1, 1500, []container.JoinedStream{{Samples: 1000, End: 1007},
			{Start: 1000, Samples: 500, Offset: 1007, End: 2007, Unread: true}}},
	} {
		if got := List(streams, start, at, tc.end, tc.total); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if List(nil, start, at, 9000, 2500) != nil {
		t.Error("a run of one stream lists it")
	}
}

// TestAListIsBuiltOnceForItsStreams: again where a stream is joined on, where the
// newest's tags are settled and at the run's end, and not for another look, though
// it holds fewer streams than the run does.
func TestAListIsBuiltOnceForItsStreams(t *testing.T) {
	parts := []Part{{0, 0, false}, {1000, 10, true}, {2000, 20, false}}
	var l Listed
	built := 0
	look := func(n int, done bool) {
		l.Of(parts[:n], done, func(frame int64) int64 { return frame * 100 }, func(off int64) int64 { return off },
			func() (end, total int64) { built++; return -1, 1500 })
	}
	for _, step := range []struct {
		name  string
		n     int
		done  bool
		flip  bool
		built int
	}{
		{"two streams", 2, false, false, 1}, {"another look", 2, false, false, 1},
		{"a third", 3, false, false, 2}, {"another look at three", 3, false, false, 2},
		{"its tags settled", 3, false, true, 3}, {"the run's end", 3, true, false, 4}, {"a look behind it", 3, true, false, 4},
	} {
		if step.flip {
			parts[2].Unread = true
		}
		if look(step.n, step.done); built != step.built {
			t.Errorf("%s: the list was built %d times, want %d", step.name, built, step.built)
		}
	}
}
