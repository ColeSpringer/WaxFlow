package jointtag_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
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
// with is passed by its fixed length, and bytes that only open with its
// magic are not.
func TestAnID3v1TagIsPassed(t *testing.T) {
	v1 := make([]byte, 128)
	copy(v1, "TAGtitle")
	copy(v1[93:], "2001")
	if r, err := pass(context.Background(), container.BytesSource(slices.Concat(v1, units(3)))); err != nil || !r.On || r.At != 128 || r.Tags != 1 {
		t.Errorf("an ID3v1 tag: %+v, %v; want the stream going on at 128", r, err)
	}
	v1[100] = 3 // a control byte in the comment
	if r, _ := pass(context.Background(), container.BytesSource(slices.Concat(v1, units(3)))); r.Tags != 0 || r.On {
		t.Errorf("bytes opening with TAG: %+v, want no tag passed", r)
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
