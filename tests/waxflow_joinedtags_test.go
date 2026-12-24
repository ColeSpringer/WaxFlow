package waxflow_test

// The streams joined in a file play on as one track, and nothing reads the tags
// of any but one: a chained Ogg rip's later songs, chapters joined into one MP3.
// The read lists them (format.Info.Joined).

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
)

// joinedTagsFile is a file, how many of its streams hold tags nothing reads, and
// which: nil where it is of one stream.
type joinedTagsFile struct {
	name, hint string
	raw        []byte
	want       int
	unread     []bool
}

func joinedTagsFiles(t *testing.T) []joinedTagsFile {
	t.Helper()
	read := func(parts ...string) []byte {
		raw, err := os.ReadFile(repoPath(parts...))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	title := []byte("ID3\x03\x00\x00\x00\x00\x00\x12TIT2\x00\x00\x00\x08\x00\x00\x00chapter")
	stamp := []byte("ID3\x04\x00\x00\x00\x00\x00\x18TSSE\x00\x00\x00\x0e\x00\x00\x03Lavf62.3.100\x00")
	segment := []byte("ID3\x04\x00\x00\x00\x00\x00\x3fPRIV\x00\x00\x00\x35\x00\x00com.apple.streaming.transportStreamTimestamp\x00\x00\x00\x00\x00\x00\x0d\xbb\xa0")
	closing := make([]byte, 128)
	copy(closing, "TAGchapter")
	// What id3v2 0.1.12 leaves behind a file for a title past Latin-1, which
	// nothing reads.
	low := append([]byte("TAG\x13;020 1"), make([]byte, 118)...)
	book := []byte("ID3\x03\x00\x00\x00\x00\x00\x0fTIT2\x00\x00\x00\x05\x00\x00\x00book")
	bookEnd := make([]byte, 128)
	copy(bookEnd, "TAGbook")
	// What kid3 3.9 and mp3gain 1.6.2 leave behind a file.
	ape := []byte("APETAGEX\xd0\x07\x00\x00\x51\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\xa0\x00\x00\x00\x00\x00\x00\x00\x00" +
		"\x0b\x00\x00\x00\x00\x00\x00\x00ARTIST\x00Some Author\x09\x00\x00\x00\x00\x00\x00\x00TITLE\x00Chapter 1" +
		"APETAGEX\xd0\x07\x00\x00\x51\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x80\x00\x00\x00\x00\x00\x00\x00\x00")
	gain := []byte("APETAGEX\xd0\x07\x00\x00\x5e\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\xa0\x00\x00\x00\x00\x00\x00\x00\x00" +
		"\x07\x00\x00\x00\x00\x00\x00\x00MP3GAIN_MINMAX\x00122,208\x0b\x00\x00\x00\x00\x00\x00\x00MP3GAIN_UNDO\x00+002,+002,N" +
		"APETAGEX\xd0\x07\x00\x00\x5e\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x80\x00\x00\x00\x00\x00\x00\x00\x00")
	lame, bare, adts := read("testdata", "sine-cbr128.mp3"), read("testdata", "sine-untagged.mp3"), read("container", "adts", "testdata", "stereo.aac")
	// Which of three chapters' tags go unread.
	later, earlier := []bool{false, true, true}, []bool{true, true, false}
	all, none := []bool{true, true, true}, []bool{false, false, false}
	return []joinedTagsFile{
		{"a chained Ogg file", "ogg", read("container", "ogg", "testdata", "chained-vorbis.ogg"), 1, []bool{false, true}},
		{"an Ogg file of one stream", "ogg", read("container", "ogg", "testdata", "golden-vorbis.ogg"), 0, nil},
		{"MP3 chapters", "mp3", slices.Concat(title, lame, title, lame, title, lame), 2, later},
		{"MP3 chapters no header counts", "mp3", slices.Concat(title, bare, title, bare, title, bare), 2, later},
		{"MP3s joined with no tag between", "mp3", slices.Concat(title, lame, lame), 0, []bool{false, false}},
		{"a tagged MP3", "mp3", slices.Concat(title, lame), 0, nil},
		{"MP3 chapters tagged at both ends", "mp3", slices.Concat(title, lame, closing, title, lame, closing, title, lame, closing), 2, later},
		{"MP3 chapters tagged at their ends, the last's the file's", "mp3", slices.Concat(lame, closing, lame, closing, lame, closing), 2, earlier},
		{"an MP3 tagged at both ends in front of others", "mp3", slices.Concat(title, lame, closing, lame, lame), 0, none},
		{"an MP3 tagged at its end in front of others", "mp3", slices.Concat(lame, closing, lame, lame), 1, []bool{true, false, false}},
		{"MP3 chapters an encoder stamped", "mp3", slices.Concat(stamp, lame, stamp, lame, stamp, lame), 0, none},
		{"MP3 chapters tagged in APEv2", "mp3", slices.Concat(lame, ape, lame, ape, lame, ape), 2, earlier},
		{"MP3 chapters no header counts, tagged in APEv2", "mp3", slices.Concat(bare, ape, bare, ape, bare, ape), 2, earlier},
		{"MP3 chapters mp3gain levelled", "mp3", slices.Concat(lame, gain, lame, gain, lame, gain), 0, none},
		{"MP3 chapters id3v2 tagged at both ends", "mp3", slices.Concat(title, lame, low, title, lame, low, title, lame, low), 2, later},
		{"MP3 chapters id3v2 tagged at their ends alone", "mp3", slices.Concat(lame, low, lame, low, lame, low), 3, all},
		{"MP3s joined, then tagged at both ends by id3v2", "mp3", slices.Concat(book, lame, lame, lame, low), 0, none},
		{"MP3s joined, then tagged at both ends", "mp3", slices.Concat(book, lame, lame, lame, bookEnd), 0, none},
		{"MP3 chapters tagged at both ends, joined, then tagged so", "mp3", slices.Concat(book, lame, closing, title, lame, closing, title, lame, bookEnd), 3, all},
		{"MP3 chapters tagged at their ends, joined, then tagged at both", "mp3", slices.Concat(book, lame, closing, lame, closing, lame, bookEnd), 2, earlier},
		{"ADTS chapters", "aac", slices.Concat(title, adts, title, adts, title, adts), 2, later},
		{"a tagged ADTS file", "aac", slices.Concat(title, adts), 0, nil},
		{"ADTS chapters tagged in APEv2", "aac", slices.Concat(adts, ape, adts, ape, adts, ape), 2, earlier},
		{"ADTS chapters tagged in APEv2, joined, then tagged in front", "aac", slices.Concat(book, adts, ape, adts, ape, adts, ape), 3, all},
		{"ADTS chapters an encoder stamped", "aac", slices.Concat(stamp, adts, stamp, adts, stamp, adts), 0, none},
		{"the segments of an HLS stream", "aac", slices.Concat(segment, adts, segment, adts, segment, adts), 0, none},
		{"an ADTS file tagged at both ends in front of others", "aac", slices.Concat(title, adts, closing, adts, adts), 0, []bool{false, false}},
	}
}

// openJoined opens src for the length of the test, walked where asked.
func openJoined(t *testing.T, src container.Source, hint string, walked bool) format.Media {
	t.Helper()
	med, err := format.Open(src, hint, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { med.Close() })
	if walked {
		if err := format.WalkMedia(context.Background(), med); err != nil {
			t.Fatal(err)
		}
	}
	return med
}

// TestJoinedStreamsAreListed: a walk lists the streams joined in a file, each with
// what it plays and the bytes of a file of its own, on the Media, on the track it
// settled and on a measure's; and a file of one stream lists none.
func TestJoinedStreamsAreListed(t *testing.T) {
	for _, tc := range joinedTagsFiles(t) {
		t.Run(tc.name, func(t *testing.T) {
			info := openJoined(t, container.BytesSource(tc.raw), tc.hint, true).Info()
			var unread []bool
			for _, s := range info.Joined {
				unread = append(unread, s.Unread)
			}
			if !slices.Equal(unread, tc.unread) || container.UnreadJoined(info.Joined) != tc.want {
				t.Fatalf("the streams' tags go unread %v, want %v", unread, tc.unread)
			}
			if got := info.Default().Joined; !reflect.DeepEqual(got, info.Joined) {
				t.Errorf("the walked track lists %+v, the Media %+v", got, info.Joined)
			}
			measured, err := waxflow.MeasureLength(context.Background(), openJoined(t, container.BytesSource(tc.raw), tc.hint, false))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(measured.Joined, info.Joined) {
				t.Errorf("the measured track lists %+v, the Media %+v", measured.Joined, info.Joined)
			}
			if len(info.Joined) == 0 {
				return
			}
			next, at := int64(0), int64(0) // where the last stream ended, in samples and in bytes
			for i, s := range info.Joined {
				if s.Start != next || tc.hint != "ogg" && s.Offset != at {
					t.Errorf("stream %d is at sample %d and byte %d, want %d and %d", i, s.Start, s.Offset, next, at)
				}
				next, at = s.Start+s.Samples, s.End
				// A file of its own, that plays there what it plays here.
				own := io.NewSectionReader(bytes.NewReader(tc.raw), s.Offset, s.End-s.Offset)
				if got := openJoined(t, own, tc.hint, true).Info().Default().Samples; got != s.Samples {
					t.Errorf("stream %d plays %d samples alone and %d in the file", i, got, s.Samples)
				}
			}
			if total := info.Default().Samples; next != total || at != int64(len(tc.raw)) {
				t.Errorf("the last stream ends at sample %d and byte %d, the file at %d and %d", next, at, total, len(tc.raw))
			}
		})
	}
}

// TestAReadListsTheStreamsItHasMet: a read into the second stream lists the first
// whole, and of the second where it begins and no end.
func TestAReadListsTheStreamsItHasMet(t *testing.T) {
	for _, tc := range joinedTagsFiles(t) {
		if len(tc.unread) == 0 {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			whole := openJoined(t, container.BytesSource(tc.raw), tc.hint, true).Info().Joined
			med := openJoined(t, container.BytesSource(tc.raw), tc.hint, false)
			if got := med.Info().Joined; got != nil {
				t.Errorf("the open lists %+v", got)
			}
			into := whole[1].Start + 1
			sl, err := waxflow.Slice(med, 0, into)
			if err != nil {
				t.Fatal(err)
			}
			drain(t, sl)
			met := med.Info().Joined
			if len(met) != 2 || met[0] != whole[0] {
				t.Fatalf("a read into the second stream lists %+v, want it and the first, %+v", met, whole[0])
			}
			second := whole[1]
			second.Samples, second.End, second.Unread = -1, -1, met[1].Unread // its closing tag is ahead
			if met[1] != second {
				t.Errorf("a read into the second stream lists it as %+v, want %+v", met[1], second)
			}
			// A window that opens behind the read is in that stream too, for as
			// long as the window lasts.
			second.Start, second.Samples = 0, 100
			if got := container.JoinedWithin(met, into, into+100); len(got) != 1 || got[0] != second {
				t.Errorf("100 samples behind the read are of %+v, want %+v", got, second)
			}
			drain(t, med)
			if got := med.Info().Joined; !reflect.DeepEqual(got, whole) {
				t.Errorf("a read to the end lists %+v, want %+v", got, whole)
			}
		})
	}
}

func TestJoinedStreamsTagsAreCounted(t *testing.T) {
	for _, tc := range joinedTagsFiles(t) {
		t.Run(tc.name, func(t *testing.T) {
			open := func() format.Media { return openJoined(t, container.BytesSource(tc.raw), tc.hint, false) }
			walked := openJoined(t, container.BytesSource(tc.raw), tc.hint, true)
			if got := walked.Info().JoinedTags(); got != tc.want {
				t.Errorf("a walk counts %d, want %d", got, tc.want)
			}
			if ws := walked.Info().Warnings; len(ws) != 0 {
				t.Errorf("a walk warns %v, want every tag passed", ws)
			}
			// Read behind the walk, which must not count them again.
			for name, med := range map[string]format.Media{"a read": open(), "a read behind the walk": walked} {
				drain(t, med)
				if got := med.Info().JoinedTags(); got != tc.want {
					t.Errorf("%s counts %d, want %d", name, got, tc.want)
				}
			}
			// The end of the file alone is of its last stream alone.
			tail, err := waxflow.Slice(open(), walked.Info().Default().Samples-100, waxflow.ToEnd)
			if err != nil {
				t.Fatal(err)
			}
			drain(t, tail)
			var want []container.JoinedStream
			count := 0
			if list := walked.Info().Joined; len(list) > 0 {
				last := list[len(list)-1]
				last.Start, last.Samples = 0, 100
				if want = append(want, last); last.Unread {
					count = 1
				}
			}
			if info := tail.Info(); !reflect.DeepEqual(info.Joined, want) || info.JoinedTags() != count {
				t.Errorf("a read of the end lists %+v and counts %d, want %+v and %d", info.Joined, info.JoinedTags(), want, count)
			}
			res, err := waxflow.New().Transcode(context.Background(), container.BytesSource(tc.raw), tc.hint, &bytes.Buffer{},
				waxflow.TranscodeOptions{Format: "flac"})
			if err != nil {
				t.Fatal(err)
			}
			if got := res.JoinedTags(); got != tc.want {
				t.Errorf("a transcode counts %d, want %d", got, tc.want)
			}
		})
	}
}

// TestATranscodeListsTheJoinedStreamsOfItsOutput: where the output plays them, at
// its own rate, from the sample the run began at.
func TestATranscodeListsTheJoinedStreamsOfItsOutput(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		opts       waxflow.TranscodeOptions
		first      int     // the first of the file's streams listed
		starts     []int64 // of the streams listed
		unread     int
	}{
		{"the whole", "MP3 chapters", waxflow.TranscodeOptions{}, 0, []int64{0, 22050, 44100}, 2},
		{"from the third", "MP3 chapters", waxflow.TranscodeOptions{FromSample: 44100}, 2, []int64{0}, 1},
		{"from inside the second", "MP3 chapters", waxflow.TranscodeOptions{FromSample: 22150}, 1, []int64{0, 21950}, 2},
		{"at 48 kHz", "MP3 chapters", waxflow.TranscodeOptions{Rate: 48000}, 0, []int64{0, 24000, 48000}, 2},
		// 21 frames of 1152 a chapter: 26331.43 samples at 48 kHz, each starting on the first behind it.
		{"at 48 kHz, off its grid", "MP3 chapters no header counts", waxflow.TranscodeOptions{Rate: 48000}, 0, []int64{0, 26332, 52663}, 2},
		{"at 48 kHz, from inside the second", "MP3 chapters no header counts", waxflow.TranscodeOptions{Rate: 48000, FromSample: 24292}, 1, []int64{0, 26222}, 2},
	} {
		f, m, _ := joinedNamed(t, tc.file)
		tc.opts.Format = "flac"
		res, err := waxflow.New().Transcode(context.Background(), container.BytesSource(f.raw), f.hint, &bytes.Buffer{}, tc.opts)
		if err != nil {
			t.Fatal(err)
		}
		var starts []int64
		for i, s := range res.Joined {
			starts = append(starts, s.Start)
			end := res.Samples
			if i+1 < len(res.Joined) {
				end = res.Joined[i+1].Start
			}
			if s.Offset != m.Joined[tc.first+i].Offset || s.Start+s.Samples != end {
				t.Errorf("%s: stream %d of the output is %+v, want the file's at byte %d, up to sample %d", tc.name, i, s, m.Joined[tc.first+i].Offset, end)
			}
		}
		if !slices.Equal(starts, tc.starts) || res.JoinedTags() != tc.unread {
			t.Errorf("%s: the output's streams start at %v, %d unread; want %v and %d", tc.name, starts, res.JoinedTags(), tc.starts, tc.unread)
		}
	}
	if (*waxflow.TranscodeResult)(nil).JoinedTags() != 0 {
		t.Error("no result counts a stream")
	}
}

// TestACopyCountsJoinedTags: a copy rung, whole or cut, passes the same tags a
// decode does.
func TestACopyCountsJoinedTags(t *testing.T) {
	for _, tc := range joinedTagsFiles(t) {
		if tc.hint != "aac" {
			continue
		}
		res, err := waxflow.New().Remux(context.Background(), container.BytesSource(tc.raw), tc.hint, &bytes.Buffer{},
			waxflow.TranscodeOptions{Format: "aac"})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := res.JoinedTags(); got != tc.want {
			t.Errorf("%s: a copy counts %d, want %d", tc.name, got, tc.want)
		}
		e, src := waxflow.New(), container.BytesSource(tc.raw)
		grid, err := e.PacketGrid(context.Background(), src, tc.hint)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		cut, err := e.CutStream(context.Background(), src, tc.hint, &bytes.Buffer{}, waxflow.TranscodeOptions{Format: "aac"},
			[]waxflow.Span{{From: 0, To: waxflow.ToEnd}}, grid, container.Track{Samples: -1})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := cut.JoinedTags(); got != tc.want {
			t.Errorf("%s: a cut counts %d, want %d", tc.name, got, tc.want)
		}
	}
}

// cutView is a packet cut of src from track to spans, run to its end, as a caller
// that holds the demuxer cuts, and the result of the run.
func cutView(t *testing.T, src container.Source, hint string, track container.Track, spans []waxflow.Span) (container.Demuxer, *waxflow.TranscodeResult) {
	t.Helper()
	e, opts := waxflow.New(), waxflow.TranscodeOptions{Format: hint}
	grid, err := e.PacketGrid(context.Background(), src, hint)
	if err != nil {
		t.Fatal(err)
	}
	demux, _, err := format.OpenDemuxer(src, hint, nil)
	if err != nil {
		t.Fatal(err)
	}
	view, err := waxflow.Cut(demux, track, opts, spans, grid)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.RemuxDemuxer(context.Background(), view, view.Tracks()[0], &bytes.Buffer{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return view, res
}

// TestACutListsTheJoinedStreamsItKeeps: a stream that lies in what a cut takes out
// is neither listed nor counted, and one behind it is listed where the output
// plays it: by the cut's track before it runs, where a walk measured the source,
// and by the view once it has.
func TestACutListsTheJoinedStreamsItKeeps(t *testing.T) {
	tc, m, open := joinedNamed(t, "ADTS chapters")
	src, w := container.BytesSource(tc.raw), m.Joined
	spans := []waxflow.Span{{From: 0, To: w[1].Start}, {From: w[2].Start, To: waxflow.ToEnd}}
	third := w[2]
	third.Start = w[1].Start
	want := []container.JoinedStream{w[0], third}
	track, _, err := waxflow.CutTrack(m, waxflow.TranscodeOptions{Format: "aac"}, spans, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(track.Joined, want) {
		t.Errorf("the cut's track lists %+v, want %+v", track.Joined, want)
	}
	for how, source := range map[string]container.Track{"a measured source": m, "one nothing walked": open().Info().Default()} {
		view, res := cutView(t, src, tc.hint, source, spans)
		if got := container.JoinedOf(view); !reflect.DeepEqual(got, want) {
			t.Errorf("a cut of %s lists %+v, want %+v", how, got, want)
		}
		if !reflect.DeepEqual(res.Joined, want) || res.JoinedTags() != 1 {
			t.Errorf("a cut of %s reports %+v, %d unread; want %+v and the third's", how, res.Joined, res.JoinedTags(), want)
		}
	}
}

// TestACutThatKeepsTheEndSaysWhatDoesNotPlay: a rip that goes on in another codec
// plays up to there, and a packet cut of it that keeps the end says so as a
// decoded one does; one that ends before it holds all it asked for.
func TestACutThatKeepsTheEndSaysWhatDoesNotPlay(t *testing.T) {
	first, vorbis := codecChangingRip(t)
	src, unplayed := container.BytesSource(slices.Concat(first, vorbis)), int64(len(vorbis))
	open := func() format.Media { return openJoined(t, src, "opus", false) }
	m, err := waxflow.MeasureLength(context.Background(), open())
	if err != nil {
		t.Fatal(err)
	}
	if m.Samples != 48000 {
		t.Fatalf("the rip plays %d samples, want its first song's 48000", m.Samples)
	}
	for _, tc := range []struct {
		name    string
		span    waxflow.Span
		want    int64
		decoded bool // a decode's read of it says as much
	}{
		{"to the end", waxflow.Span{From: 0, To: waxflow.ToEnd}, unplayed, true},
		{"bounded at it", waxflow.Span{From: 9600, To: m.Samples}, unplayed, false}, // which stops there, and looks no further
		{"bounded short of it", waxflow.Span{From: 0, To: m.Samples / 2}, 0, true},
	} {
		if _, res := cutView(t, src, "opus", m, []waxflow.Span{tc.span}); res.UnplayedBytes != tc.want {
			t.Errorf("%s: a packet cut counts %d bytes unplayed, want %d", tc.name, res.UnplayedBytes, tc.want)
		}
		if !tc.decoded {
			continue
		}
		sl, err := waxflow.SliceMeasured(context.Background(), open(), m, tc.span.From, tc.span.To)
		if err != nil {
			t.Fatal(err)
		}
		drain(t, sl)
		if got := sl.Info().Unplayed; got != tc.want {
			t.Errorf("%s: a decoded cut counts %d bytes unplayed, want %d", tc.name, got, tc.want)
		}
	}
}

// ripMember is src as a timeline's member, its length measured.
func ripMember(t *testing.T, e *waxflow.Engine, src container.Source) waxflow.ConcatSource {
	t.Helper()
	open := func() (format.Media, error) { return e.OpenStream(src, "") }
	med, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	track, err := waxflow.MeasureLength(context.Background(), med)
	if err != nil {
		t.Fatal(err)
	}
	return waxflow.ConcatSource{Track: track, Open: open}
}

// joinedNamed is the file of joinedTagsFiles called name, its measured track, and
// an open of it that nothing has read.
func joinedNamed(t *testing.T, name string) (joinedTagsFile, container.Track, func() format.Media) {
	t.Helper()
	files := joinedTagsFiles(t)
	tc := files[slices.IndexFunc(files, func(f joinedTagsFile) bool { return f.name == name })]
	open := func() format.Media { return openJoined(t, container.BytesSource(tc.raw), tc.hint, false) }
	m, err := waxflow.MeasureLength(context.Background(), open())
	if err != nil {
		t.Fatal(err)
	}
	return tc, m, open
}

// TestASpanListsTheJoinedStreamsItReaches: a window lists the streams its audio is
// of, on its own timeline. Bounded by a measured track it lists them before it is
// read, and says of each whether its tags go unread though the read never comes to
// the end of the stream, where they may lie.
func TestASpanListsTheJoinedStreamsItReaches(t *testing.T) {
	for _, name := range []string{"MP3 chapters", "MP3 chapters tagged at their ends, the last's the file's", "ADTS chapters tagged in APEv2", "a chained Ogg file"} {
		_, m, open := joinedNamed(t, name)
		w := m.Joined
		last := len(w) - 1
		at := func(i int, start, samples int64) container.JoinedStream {
			s := w[i]
			s.Start, s.Samples = start, samples
			return s
		}
		for _, tc := range []struct {
			name     string
			from, to int64
			want     []container.JoinedStream
		}{
			{"the first of it", 0, 100, []container.JoinedStream{at(0, 0, 100)}},
			{"its last stream", w[last].Start, waxflow.ToEnd, []container.JoinedStream{at(last, 0, w[last].Samples)}},
			{"across a joint", w[1].Start - 50, w[1].Start + 50, []container.JoinedStream{at(0, 0, 50), at(1, 50, 50)}},
			{"up to a joint", 0, w[1].Start, []container.JoinedStream{w[0]}},
		} {
			count := 0
			for _, s := range tc.want {
				if s.Unread {
					count++
				}
			}
			span, err := waxflow.SpanTrack(m, tc.from, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(span.Joined, tc.want) {
				t.Errorf("%s, %s: the span's track lists %+v, want %+v", name, tc.name, span.Joined, tc.want)
			}
			sl, err := waxflow.SliceMeasured(context.Background(), open(), m, tc.from, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"unread", "read"} {
				if info := sl.Info(); !reflect.DeepEqual(info.Joined, tc.want) || info.JoinedTags() != count {
					t.Errorf("%s, %s: the span, %s, lists %+v and counts %d, want %+v and %d", name, tc.name, when, info.Joined, info.JoinedTags(), tc.want, count)
				}
				drain(t, sl)
			}
		}
	}
}

// TestAMeasuredSpanIsStillASpan: a span confirms its own length, so it is refused
// a length that is not its own, and one it has is no refusal, whatever the
// measured track lists beside it.
func TestAMeasuredSpanIsStillASpan(t *testing.T) {
	_, m, open := joinedNamed(t, "MP3 chapters")
	span, err := waxflow.SpanTrack(m, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	sl, err := waxflow.Slice(open(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := waxflow.MeasuredMedia(sl, span); err != nil || got != sl {
		t.Errorf("MeasuredMedia of a span of its length = %v, %v; want the span", got, err)
	}
	if got, err := waxflow.MeasuredMedia(sl, m); err == nil {
		t.Errorf("MeasuredMedia of a span of another length = %v, want it refused", got)
	}
}

// spanMember is a timeline's member of [from, to) of the file open opens, whose
// measured track is m, named source.
func spanMember(t *testing.T, m container.Track, open func() format.Media, from, to int64, source string) waxflow.ConcatSource {
	t.Helper()
	track, err := waxflow.SpanTrack(m, from, to)
	if err != nil {
		t.Fatal(err)
	}
	return waxflow.ConcatSource{Track: track, Source: source, Open: func() (format.Media, error) {
		return waxflow.SliceMeasured(context.Background(), open(), m, from, to)
	}}
}

// TestSpansOfOneFileCountAJoinedStreamOnce: the spans a cut leaves of a file are
// of one file where the caller names it, so a stream two of them reach counts
// once, and one that lies in what was cut away not at all.
func TestSpansOfOneFileCountAJoinedStreamOnce(t *testing.T) {
	_, m, open := joinedNamed(t, "MP3 chapters")
	const l = 22050 // a chapter's samples
	w, cut := m.Joined, [][2]int64{{0, l / 2}, {l/2 + 100, l + l/2}, {l + l/2 + 100, 2*l + l/2}, {2*l + l/2 + 100, waxflow.ToEnd}}
	ends := [][2]int64{{0, l}, {2 * l, waxflow.ToEnd}}
	for _, tc := range []struct {
		name    string
		spans   [][2]int64
		source  string
		fades   []int64
		offsets []int64
		starts  []int64
		member  []int
		want    int
	}{
		{"three cuts of a rip", cut, "rip", nil, []int64{w[0].Offset, w[0].Offset, w[1].Offset, w[1].Offset, w[2].Offset, w[2].Offset},
			[]int64{0, l / 2, l - 100, l + l/2 - 100, 2*l - 200, 2*l + l/2 - 200}, []int{0, 0, 0, 0, 0, 0}, 2},
		{"four files", cut, "", nil, []int64{w[0].Offset, w[0].Offset, w[1].Offset, w[1].Offset, w[2].Offset, w[2].Offset},
			[]int64{0, l / 2, l - 100, l + l/2 - 100, 2*l - 200, 2*l + l/2 - 200}, []int{0, 1, 1, 2, 2, 3}, 4},
		{"the first chapter", ends[:1], "rip", nil, []int64{w[0].Offset}, []int64{0}, []int{0}, 0},
		{"the last", ends[1:], "rip", nil, []int64{w[2].Offset}, []int64{0}, []int{0}, 1},
		{"the second cut away", ends, "rip", nil, []int64{w[0].Offset, w[2].Offset}, []int64{0, l}, []int{0, 0}, 1},
		{"the same, faded", ends, "rip", []int64{1000}, []int64{w[0].Offset, w[2].Offset}, []int64{0, l - 1000}, []int{0, 0}, 1},
	} {
		var members []waxflow.ConcatSource
		for _, sp := range tc.spans {
			members = append(members, spanMember(t, m, open, sp[0], sp[1], tc.source))
		}
		med, err := waxflow.Concat(members, waxflow.ConcatOptions{Crossfades: tc.fades})
		if err != nil {
			t.Fatal(err)
		}
		drain(t, med)
		var offsets, starts []int64
		var member []int
		for _, s := range med.Info().Joined {
			offsets, starts, member = append(offsets, s.Offset), append(starts, s.Start), append(member, s.Member)
		}
		if !slices.Equal(offsets, tc.offsets) || !slices.Equal(starts, tc.starts) || !slices.Equal(member, tc.member) {
			t.Errorf("%s: streams at %v of members %v starting at %v; want %v, %v, %v", tc.name, offsets, member, starts, tc.offsets, tc.member, tc.starts)
		}
		if got := med.Info().JoinedTags(); got != tc.want {
			t.Errorf("%s: %d streams' tags go unread, want %d", tc.name, got, tc.want)
		}
		med.Close()
	}
}

// TestATimelinePlacesItsMembersJoinedStreams: on a timeline at another rate than
// the member's, its streams lie end to end from the member's start to its end, so
// a window opened where one starts is of that one alone; and one inside a member
// of a single stream lists none.
func TestATimelinePlacesItsMembersJoinedStreams(t *testing.T) {
	e := waxflow.New()
	raw, err := os.ReadFile(repoPath("container", "ogg", "testdata", "golden-opus.opus"))
	if err != nil {
		t.Fatal(err)
	}
	single := ripMember(t, e, container.BytesSource(raw))
	for name, each := range map[string]int64{"MP3 chapters": 24000, "MP3 chapters no header counts": 0} { // 22050 samples at 48 kHz
		_, m, open := joinedNamed(t, name)
		chapters := spanMember(t, m, open, 0, waxflow.ToEnd, "")
		for at, members := range [][]waxflow.ConcatSource{{chapters, single}, {single, chapters}} {
			bounds, _, err := waxflow.ConcatBoundaries([]container.Track{members[0].Track, members[1].Track}, waxflow.ConcatOptions{})
			if err != nil {
				t.Fatal(err)
			}
			timeline := func() format.Media {
				med, err := waxflow.Concat(members, waxflow.ConcatOptions{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { med.Close() })
				return med
			}
			med := timeline()
			drain(t, med)
			list := med.Info().Joined
			if len(list) != 3 {
				t.Fatalf("%s as member %d: %d streams listed, want 3", name, at, len(list))
			}
			next := bounds[at].OffsetSamples
			for i, s := range list {
				if s.Start != next || s.Member != at || s.Offset != m.Joined[i].Offset || each > 0 && s.Samples != each {
					t.Errorf("%s as member %d: stream %d is %+v, want it from sample %d", name, at, i, s, next)
				}
				next = s.Start + s.Samples
			}
			if end := bounds[at].OffsetSamples + bounds[at].DurationSamples; next != end {
				t.Errorf("%s as member %d: its streams end at sample %d, the member at %d", name, at, next, end)
			}
			for i, s := range list {
				// Over a timeline already read, whose list is whole.
				sl, err := waxflow.Slice(med, s.Start, s.Start+s.Samples)
				if err != nil {
					t.Fatal(err)
				}
				if got := sl.Info().Joined; len(got) != 1 || got[0].Offset != s.Offset || got[0].Samples != s.Samples {
					t.Errorf("%s as member %d: a window of stream %d lists %+v", name, at, i, got)
				}
			}
			alone := bounds[1-at]
			sl, err := waxflow.Slice(med, alone.OffsetSamples, alone.OffsetSamples+alone.DurationSamples)
			if err != nil {
				t.Fatal(err)
			}
			if got := sl.Info(); got.Joined != nil || got.JoinedTags() != 0 {
				t.Errorf("a window of the member of one stream lists %+v", got.Joined)
			}
		}
	}
}

// TestASeekBackKeepsTheStreamsATimelineMet: a member opened again by a seek back
// has not met the end of its last stream, where that one's tag lies, and the
// timeline has.
func TestASeekBackKeepsTheStreamsATimelineMet(t *testing.T) {
	tc, m, _ := joinedNamed(t, "MP3 chapters id3v2 tagged at their ends alone")
	med, err := waxflow.Concat([]waxflow.ConcatSource{ripMember(t, waxflow.New(), container.BytesSource(tc.raw))}, waxflow.ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	drain(t, med)
	want := med.Info().Joined
	if !reflect.DeepEqual(want, m.Joined) || med.Info().JoinedTags() != 3 {
		t.Fatalf("the timeline lists %+v, want the file's %+v", want, m.Joined)
	}
	if _, err := med.SeekSample(context.Background(), m.Joined[2].Start+100); err != nil {
		t.Fatal(err)
	}
	if got := med.Info(); !reflect.DeepEqual(got.Joined, want) || got.JoinedTags() != 3 {
		t.Errorf("a seek back into the last stream lists %+v and counts %d, want %+v and 3", got.Joined, got.JoinedTags(), want)
	}
}

// TestATimelineSumsItsMembersJoinedTags, a member read twice counted once.
func TestATimelineSumsItsMembersJoinedTags(t *testing.T) {
	e := waxflow.New()
	var members []waxflow.ConcatSource
	want := 0
	for _, tc := range joinedTagsFiles(t) {
		if tc.hint == "mp3" {
			members = append(members, ripMember(t, e, container.BytesSource(tc.raw)))
			want += tc.want
		}
	}
	med, err := waxflow.Concat(members, waxflow.ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	for range 2 {
		drain(t, med)
		if got := med.Info().JoinedTags(); got != want {
			t.Errorf("the timeline counts %d, want %d", got, want)
		}
		if _, err := med.SeekSample(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
	}
}

// TestARipThatChangesItsFormatSaysWhatIsLeftOut: a chained Ogg rip plays up to
// the first link of another codec or format, and a transcode, an analysis and a
// timeline of it say that the file goes on. A window that stops in front of
// that holds all it asked for.
func TestARipThatChangesItsFormatSaysWhatIsLeftOut(t *testing.T) {
	read := func(name string) []byte {
		raw, err := os.ReadFile(repoPath("container", "ogg", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	first, next := read("chained-vorbis.ogg"), read("ezstream-opus.opus")
	rip, want := slices.Concat(first, next), int64(len(next))
	note := fmt.Sprintf("the source goes on for %d bytes in a stream of another codec or format, which does not play", want)
	e, src := waxflow.New(), container.BytesSource(rip)
	res, err := e.Transcode(context.Background(), src, "ogg", &bytes.Buffer{}, waxflow.TranscodeOptions{Format: "flac"})
	if err != nil {
		t.Fatal(err)
	}
	if res.UnplayedBytes != want || res.UnplayedNote() != note || res.LossNote() != "" {
		t.Errorf("a transcode counts %d bytes unplayed and notes %q, and %q lost; want %d and %q", res.UnplayedBytes, res.UnplayedNote(), res.LossNote(), want, note)
	}
	an, err := e.Analyze(context.Background(), src, "ogg", waxflow.AnalyzeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if an.UnplayedBytes != want || an.UnplayedNote() != note {
		t.Errorf("an analysis counts %d bytes unplayed and notes %q, want %d and %q", an.UnplayedBytes, an.UnplayedNote(), want, note)
	}
	member := ripMember(t, e, src)
	timeline, err := waxflow.Concat([]waxflow.ConcatSource{member, member}, waxflow.ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer timeline.Close()
	drain(t, timeline)
	if got := timeline.Info().Unplayed; got != 2*want {
		t.Errorf("a timeline of two counts %d bytes unplayed, want %d", got, 2*want)
	}
	for _, to := range []int64{waxflow.ToEnd, 100} {
		med, err := e.OpenStream(src, "ogg")
		if err != nil {
			t.Fatal(err)
		}
		if err := format.WalkMedia(context.Background(), med); err != nil {
			t.Fatal(err)
		}
		sl, err := waxflow.Slice(med, 0, to)
		if err != nil {
			t.Fatal(err)
		}
		defer sl.Close()
		drain(t, sl)
		held := want
		if to >= 0 {
			held = 0
		}
		if got := sl.Info().Unplayed; got != held {
			t.Errorf("a window to %d counts %d bytes unplayed, want %d", to, got, held)
		}
	}
}
