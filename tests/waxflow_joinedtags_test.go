package waxflow_test

// The streams joined in a file play on as one track, and nothing reads the tags
// of any but one: a chained Ogg rip's later songs, chapters joined into one MP3.
// The read counts them (format.Info.JoinedTags).

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
)

// joinedTagsFile is a file and how many of its streams hold tags nothing reads.
type joinedTagsFile struct {
	name, hint string
	raw        []byte
	want       int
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
	return []joinedTagsFile{
		{"a chained Ogg file", "ogg", read("container", "ogg", "testdata", "chained-vorbis.ogg"), 1},
		{"an Ogg file of one stream", "ogg", read("container", "ogg", "testdata", "golden-vorbis.ogg"), 0},
		{"MP3 chapters", "mp3", slices.Concat(title, lame, title, lame, title, lame), 2},
		{"MP3 chapters no header counts", "mp3", slices.Concat(title, bare, title, bare, title, bare), 2},
		{"MP3s joined with no tag between", "mp3", slices.Concat(title, lame, lame), 0},
		{"a tagged MP3", "mp3", slices.Concat(title, lame), 0},
		{"MP3 chapters tagged at both ends", "mp3", slices.Concat(title, lame, closing, title, lame, closing, title, lame, closing), 2},
		{"MP3 chapters tagged at their ends, the last's the file's", "mp3", slices.Concat(lame, closing, lame, closing, lame, closing), 2},
		{"an MP3 tagged at both ends in front of others", "mp3", slices.Concat(title, lame, closing, lame, lame), 0},
		{"an MP3 tagged at its end in front of others", "mp3", slices.Concat(lame, closing, lame, lame), 1},
		{"MP3 chapters an encoder stamped", "mp3", slices.Concat(stamp, lame, stamp, lame, stamp, lame), 0},
		{"MP3 chapters tagged in APEv2", "mp3", slices.Concat(lame, ape, lame, ape, lame, ape), 2},
		{"MP3 chapters no header counts, tagged in APEv2", "mp3", slices.Concat(bare, ape, bare, ape, bare, ape), 2},
		{"MP3 chapters mp3gain levelled", "mp3", slices.Concat(lame, gain, lame, gain, lame, gain), 0},
		{"MP3 chapters id3v2 tagged at both ends", "mp3", slices.Concat(title, lame, low, title, lame, low, title, lame, low), 2},
		{"MP3 chapters id3v2 tagged at their ends alone", "mp3", slices.Concat(lame, low, lame, low, lame, low), 3},
		{"MP3s joined, then tagged at both ends by id3v2", "mp3", slices.Concat(book, lame, lame, lame, low), 0},
		{"MP3s joined, then tagged at both ends", "mp3", slices.Concat(book, lame, lame, lame, bookEnd), 0},
		{"MP3 chapters tagged at both ends, joined, then tagged so", "mp3", slices.Concat(book, lame, closing, title, lame, closing, title, lame, bookEnd), 3},
		{"MP3 chapters tagged at their ends, joined, then tagged at both", "mp3", slices.Concat(book, lame, closing, lame, closing, lame, bookEnd), 2},
		{"ADTS chapters", "aac", slices.Concat(title, adts, title, adts, title, adts), 2},
		{"a tagged ADTS file", "aac", slices.Concat(title, adts), 0},
		{"ADTS chapters tagged in APEv2", "aac", slices.Concat(adts, ape, adts, ape, adts, ape), 2},
		{"ADTS chapters tagged in APEv2, joined, then tagged in front", "aac", slices.Concat(book, adts, ape, adts, ape, adts, ape), 3},
		{"ADTS chapters an encoder stamped", "aac", slices.Concat(stamp, adts, stamp, adts, stamp, adts), 0},
		{"the segments of an HLS stream", "aac", slices.Concat(segment, adts, segment, adts, segment, adts), 0},
		{"an ADTS file tagged at both ends in front of others", "aac", slices.Concat(title, adts, closing, adts, adts), 0},
	}
}

func TestJoinedStreamsTagsAreCounted(t *testing.T) {
	for _, tc := range joinedTagsFiles(t) {
		t.Run(tc.name, func(t *testing.T) {
			open := func() format.Media {
				med, err := format.Open(container.BytesSource(tc.raw), tc.hint, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { med.Close() })
				return med
			}
			walked := open()
			if err := format.WalkMedia(context.Background(), walked); err != nil {
				t.Fatal(err)
			}
			if got := walked.Info().JoinedTags; got != tc.want {
				t.Errorf("a walk counts %d, want %d", got, tc.want)
			}
			if ws := walked.Info().Warnings; len(ws) != 0 {
				t.Errorf("a walk warns %v, want every tag passed", ws)
			}
			// Read behind the walk, which must not count them again.
			for name, med := range map[string]format.Media{"a read": open(), "a read behind the walk": walked} {
				drain(t, med)
				if got := med.Info().JoinedTags; got != tc.want {
					t.Errorf("%s counts %d, want %d", name, got, tc.want)
				}
			}
			// The end of the file alone, as a split's last piece is read.
			end := open()
			tail, err := waxflow.Slice(end, walked.Info().Default().Samples-100, waxflow.ToEnd)
			if err != nil {
				t.Fatal(err)
			}
			drain(t, tail)
			if got := tail.Info().JoinedTags; got != tc.want {
				t.Errorf("a read of the end counts %d, want %d", got, tc.want)
			}
			res, err := waxflow.New().Transcode(context.Background(), container.BytesSource(tc.raw), tc.hint, &bytes.Buffer{},
				waxflow.TranscodeOptions{Format: "flac"})
			if err != nil {
				t.Fatal(err)
			}
			if res.JoinedTags != tc.want {
				t.Errorf("a transcode counts %d, want %d", res.JoinedTags, tc.want)
			}
		})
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
		if res.JoinedTags != tc.want {
			t.Errorf("%s: a copy counts %d, want %d", tc.name, res.JoinedTags, tc.want)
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
		if cut.JoinedTags != tc.want {
			t.Errorf("%s: a cut counts %d, want %d", tc.name, cut.JoinedTags, tc.want)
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
		if got := med.Info().JoinedTags; got != want {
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
