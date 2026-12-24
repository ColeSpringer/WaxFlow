package jointtag_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/jointtag"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/internal/testutil"
)

// unitLen is the length of the frames of units, a stream for these tests:
// each opens 0xFF 0xF0, a frame being borne out by the next or by the end.
const unitLen = 100

func units(n int) []byte {
	u := make([]byte, unitLen)
	u[0], u[1] = 0xFF, 0xF0
	return bytes.Repeat(u, n)
}

type unitStream struct{ end int64 }

func (s unitStream) opens(read jointtag.Reader, at int64) bool {
	b := read(at, 2)
	return len(b) == 2 && b[0] == 0xFF && b[1] == 0xF0
}

func (s unitStream) Opens(read jointtag.Reader, at int64) (int64, bool, bool) {
	ok := s.opens(read, at) && (at+unitLen == s.end || s.opens(read, at+unitLen))
	return at, ok, false
}

func (s unitStream) Runs(read jointtag.Reader, at, to int64) bool {
	for ; at < to; at += unitLen {
		if !s.opens(read, at) {
			return false
		}
	}
	return at == to
}

// tagOver is an ID3v2.3 tag of a title frame whose header declares n bytes
// more than the frame.
func tagOver(n int) []byte {
	frame := []byte("TIT2\x00\x00\x00\x08\x00\x00\x00between")
	size := len(frame) + n
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(size >> 21 & 0x7F), byte(size >> 14 & 0x7F), byte(size >> 7 & 0x7F), byte(size & 0x7F)}, frame)
}

func pass(ctx context.Context, src container.Source) (jointtag.Result[int64], error) {
	w := srcwin.New(src, src.Size(), "units: reading frame data")
	j := jointtag.New(src, &w, "units: ")
	return jointtag.Pass[int64](ctx, &j, 0, unitStream{src.Size()})
}

// TestAPassReadsNoMoreThanItsShare: a tag whose size claims frames past its
// own, running to the end of the data, is borne out by following them; a
// pass reads them while its share lasts, read by read, and past it takes the
// tag as long as it declares, bearing nothing out.
func TestAPassReadsNoMoreThanItsShare(t *testing.T) {
	for _, tc := range []struct {
		name  string
		n     int
		on    bool
		limit int64
	}{
		{"within the share", 100, true, 32 << 10},
		{"past it", 20000, false, 160 << 10},
	} {
		data := slices.Concat(tagOver(tc.n*unitLen), units(tc.n))
		src := &testutil.CountingSource{Src: container.BytesSource(data)}
		r, err := pass(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		if r.On != tc.on || r.Over == tc.on || src.Bytes > tc.limit {
			t.Errorf("%s: on %v, over %v, %d bytes read of %d; want on %v and no more than %d read",
				tc.name, r.On, r.Over, src.Bytes, len(data), tc.on, tc.limit)
		}
	}
}

// TestFollowingFramesStopsWithItsContext: frames a pass follows are read
// only while ctx lasts, and its end is the pass's error.
func TestFollowingFramesStopsWithItsContext(t *testing.T) {
	data := slices.Concat(tagOver(100*unitLen), units(100))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pass(ctx, container.BytesSource(data)); !errors.Is(err, context.Canceled) {
		t.Errorf("a pass on an ended context = %v, want it canceled", err)
	}
	if r, err := pass(context.Background(), container.BytesSource(data)); err != nil || !r.On || r.At != 28 {
		t.Errorf("a pass = %+v, %v; want the stream going on behind the title frame", r, err)
	}
}

// TestAnID3v1TagIsPassed: the ID3v1 tag a joined file's predecessor ends
// with is passed by its fixed length, and so is one whose text no tag should
// hold, as id3v2 writes, where the stream goes on behind it. Bytes that only
// open with its magic are not.
func TestAnID3v1TagIsPassed(t *testing.T) {
	v1 := make([]byte, 128)
	copy(v1, "TAGtitle")
	copy(v1[93:], "2001")
	if r, err := pass(context.Background(), container.BytesSource(slices.Concat(v1, units(3)))); err != nil || !r.On || r.At != 128 || r.Tags != 1 {
		t.Errorf("an ID3v1 tag: %+v, %v; want the stream going on at 128", r, err)
	}
	for name, odd := range map[string]func(b []byte){
		"a control byte in it": func(b []byte) { b[100] = 3 },
		"a year of letters":    func(b []byte) { copy(b[93:], "c. 1") },
	} {
		b := slices.Clone(v1)
		odd(b)
		if r, err := pass(context.Background(), container.BytesSource(slices.Concat(b, units(3)))); err != nil || !r.On || r.At != 128 || r.Closes == nil || len(r.Closes) > 0 {
			t.Errorf("an ID3v1 tag with %s: %+v, %v; want the stream going on at 128, and a tag nothing reads", name, r, err)
		}
		if r, _ := pass(context.Background(), container.BytesSource(slices.Concat(b, []byte("more"), units(3)))); r.Tags != 0 || r.On {
			t.Errorf("bytes opening with TAG, %s, no stream behind them: %+v, want no tag passed", name, r)
		}
	}
}

// gainTag is the APEv2 tag mp3gain 1.6.2 left behind a file it levelled.
const gainTag = "APETAGEX\xd0\x07\x00\x00\xae\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\xa0\x00\x00\x00\x00\x00\x00\x00\x00" +
	"\x07\x00\x00\x00\x00\x00\x00\x00MP3GAIN_MINMAX\x00169,220" +
	"\x0b\x00\x00\x00\x00\x00\x00\x00MP3GAIN_UNDO\x00-010,-010,N" +
	"\x0c\x00\x00\x00\x00\x00\x00\x00REPLAYGAIN_TRACK_GAIN\x00+0.140000 dB" +
	"\x08\x00\x00\x00\x00\x00\x00\x00REPLAYGAIN_TRACK_PEAK\x000.621267" +
	"APETAGEX\xd0\x07\x00\x00\xae\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\x80\x00\x00\x00\x00\x00\x00\x00\x00"

// TestAnAPETagIsPassed: the APEv2 tag mp3gain leaves behind each file is
// passed by the length its header and footer both state, alone and in front of
// an ID3 tag. A header whose footer is not where it says heads no tag.
func TestAnAPETagIsPassed(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags []byte
		n    int
	}{
		{"alone", []byte(gainTag), 1},
		{"in front of an ID3v2 tag", slices.Concat([]byte(gainTag), tagOver(0)), 2},
	} {
		r, err := pass(context.Background(), container.BytesSource(slices.Concat(tc.tags, units(3))))
		if err != nil || !r.On || r.Over || r.At != int64(len(tc.tags)) || r.Tags != tc.n {
			t.Errorf("%s: %+v, %v; want %d tags passed to %d", tc.name, r, err, tc.n, len(tc.tags))
		}
	}
	for what, at := range map[string]int{"its footer's magic": len(gainTag) - 32, "its footer's size": len(gainTag) - 20} {
		tag := []byte(gainTag)
		tag[at]++
		if r, err := pass(context.Background(), container.BytesSource(slices.Concat(tag, units(3)))); err != nil || r.Tags != 0 || r.On {
			t.Errorf("%s broken: %+v, %v; want no tag passed", what, r, err)
		}
	}
}

// titleTag is the APEv2 tag kid3 3.9 wrote for a chapter's title and artist.
const titleTag = "APETAGEX\xd0\x07\x00\x00\x51\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\xa0\x00\x00\x00\x00\x00\x00\x00\x00" +
	"\x0b\x00\x00\x00\x00\x00\x00\x00ARTIST\x00Some Author" +
	"\x09\x00\x00\x00\x00\x00\x00\x00TITLE\x00Chapter 1" +
	"APETAGEX\xd0\x07\x00\x00\x51\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x80\x00\x00\x00\x00\x00\x00\x00\x00"

// TestAPassTellsWhatTheTagsSay: an ID3v1 or APEv2 tag speaks of the file in
// front and an ID3v2 tag of the one behind, where they say anything of its
// recording: an encoder stamps a file it was given no tags for, LAME leaves an
// ID3v1 tag blank for a title it cannot store there, and mp3gain leaves figures
// in either tag.
func TestAPassTellsWhatTheTagsSay(t *testing.T) {
	v1 := func(title string) []byte {
		tag := make([]byte, 128)
		copy(tag, "TAG"+title)
		tag[127] = 0xFF
		return tag
	}
	const (
		stamp = "ID3\x04\x00\x00\x00\x00\x00\x22TSSE\x00\x00\x00\x0e\x00\x00\x03Lavf62.3.100\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
		// What ffmpeg carries out of an .m4a.
		brands = "ID3\x04\x00\x00\x00\x00\x01\x05TXXX\x00\x00\x00\x12\x00\x00\x03major_brand\x00M4A \x00" +
			"TXXX\x00\x00\x00\x13\x00\x00\x03minor_version\x00512\x00" +
			"TXXX\x00\x00\x00 \x00\x00\x03compatible_brands\x00M4A isomiso2\x00" +
			"TSSE\x00\x00\x00\x0e\x00\x00\x03Lavf62.3.100\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
		// The timestamp each packed audio segment of an HLS stream opens with
		// (RFC 8216, section 3.4).
		segment = "ID3\x04\x00\x00\x00\x00\x00\x3fPRIV\x00\x00\x00\x35\x00\x00com.apple.streaming.transportStreamTimestamp\x00\x00\x00\x00\x00\x00\x0d\xbb\xa0"
		// What mp3gain 1.6.2 leaves with -s i, its first two frames.
		level = "ID3\x04\x00\x00\x00\x00\x00\x46TXXX\x00\x00\x00\x26\x00\x00\x00replaygain_reference_loudness\x0089.0 dB" +
			"RVA2\x00\x00\x00\x0c\x00\x00track\x00\x01\x01\x7a\x10\x15\xab"
		// A level in UTF-16, and a frame of the tagger's user.
		wide  = "ID3\x03\x00\x00\x00\x00\x00\x45TXXX\x00\x00\x00\x3b\x00\x00\x01\xff\xfeR\x00E\x00P\x00L\x00A\x00Y\x00G\x00A\x00I\x00N\x00_\x00T\x00R\x00A\x00C\x00K\x00_\x00G\x00A\x00I\x00N\x00\x00\x00\xff\xfe-\x003\x00 \x00d\x00B\x00"
		named = "ID3\x04\x00\x00\x00\x00\x00\x15TXXX\x00\x00\x00\x0b\x00\x00\x03mood\x00calm\x00"
	)
	chapter := func(title string) jointtag.Says { return jointtag.Says{"TITLE": {title}} }
	kid3 := jointtag.Says{"TITLE": {"Chapter 1"}, "ARTIST": {"Some Author"}}
	for _, tc := range []struct {
		name          string
		tags          []byte
		closes, opens jointtag.Says
	}{
		{"an ID3v1 tag", v1("Chapter 1"), chapter("Chapter 1"), nil},
		{"a blank one", v1(""), nil, nil},
		{"an APEv2 tag", []byte(titleTag), kid3, nil},
		{"a title", tagOver(0), nil, chapter("between")},
		{"a TXXX frame of its own", []byte(named), nil, jointtag.Says{}},
		{"an encoder's stamp", []byte(stamp), nil, nil},
		{"an MP4's brands", []byte(brands), nil, nil},
		{"an HLS segment's timestamp", []byte(segment), nil, nil},
		{"mp3gain's figures", []byte(gainTag), nil, nil},
		{"mp3gain's figures in ID3v2", []byte(level), nil, nil},
		{"a level in UTF-16", []byte(wide), nil, nil},
		{"all a chapter carries", slices.Concat([]byte(gainTag), v1("Chapter 1"), tagOver(0)), chapter("Chapter 1"), chapter("between")},
		{"an APEv2 tag in front of an ID3v1 one, which cuts it", slices.Concat([]byte(titleTag), v1("Chapter")), kid3, nil},
	} {
		r, err := pass(context.Background(), container.BytesSource(slices.Concat(tc.tags, units(3))))
		if err != nil || !r.On || !reflect.DeepEqual(r.Closes, tc.closes) || !reflect.DeepEqual(r.Opens, tc.opens) {
			t.Errorf("%s: %+v, %v; want it to close %v and open %v", tc.name, r, err, tc.closes, tc.opens)
		}
	}
}

// TestAPassTellsWhereTheNextFileOpens: the file behind begins with its first ID3v2
// tag, or with its frames where it opens with none, so the ID3v1 and APEv2 tags
// ahead of that are the front file's last bytes.
func TestAPassTellsWhereTheNextFileOpens(t *testing.T) {
	v1 := make([]byte, 128)
	copy(v1, "TAGtitle")
	for _, tc := range []struct {
		name string
		tags []byte
		want int64
	}{
		{"an ID3v1 tag, then an ID3v2 one", slices.Concat(v1, tagOver(0)), 128},
		{"an ID3v1 tag alone", v1, 128},
		{"an ID3v2 tag alone", tagOver(0), 0},
		{"two ID3v2 tags", slices.Concat(tagOver(0), tagOver(0)), 0},
		{"all a chapter carries", slices.Concat([]byte(gainTag), v1, tagOver(0)), int64(len(gainTag)) + 128},
	} {
		r, err := pass(context.Background(), container.BytesSource(slices.Concat(tc.tags, units(3))))
		if err != nil || !r.On || r.At != int64(len(tc.tags)) || r.Split != tc.want {
			t.Errorf("%s: %+v, %v; want the next file to open at %d", tc.name, r, err, tc.want)
		}
	}
}

// TestAReservedVersionIsATag: an ID3v2 header whose version or revision byte
// is 0xFF, which ID3v2 reserves and waxlabel takes for no tag, is passed at
// its size between joined streams as any other: taken for bytes that are no
// frames, it would leave the second file's Info frame read as audio and its
// stream cut to the first's count. Both files of a joined MP3 play whole.
func TestAReservedVersionIsATag(t *testing.T) {
	clean, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int{3, 4} {
		tag := slices.Concat([]byte("ID3\x03\x00\x00\x00\x00\x00\x12"), []byte("TIT2\x00\x00\x00\x08\x00\x00\x00between"))
		tag[at] = 0xFF
		raw := slices.Concat(clean, tag, clean)
		d, err := mpa.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Walk(context.Background()); err != nil {
			t.Fatalf("byte %d reserved: a strict walk = %v", at, err)
		}
		if got := d.Tracks()[0].Samples; got != 2*22050 {
			t.Errorf("byte %d reserved: %d samples, want both files' %d", at, got, 2*22050)
		}
		if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Note || ws[0].Offset != int64(len(clean)) {
			t.Errorf("byte %d reserved: findings %v, want one note at %d", at, ws, len(clean))
		}
	}
}
