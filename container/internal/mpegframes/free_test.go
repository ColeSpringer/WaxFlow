package mpegframes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// freeFrames is n free-format frames of unpadded length size, of the stream
// frames() is (MPEG-1 Layer III, 44.1 kHz) but mono, with silent side
// information; the frames listed in pads are padded a byte.
func freeFrames(n, size int, pads ...int) []byte {
	var b []byte
	for i := range n {
		f := make([]byte, size)
		copy(f, []byte{0xFF, 0xFB, 0x00, 0xC4})
		if slices.Contains(pads, i) {
			f[2] |= 2
			f = append(f, 0)
		}
		b = append(b, f...)
	}
	return b
}

// lengths reads every frame the run holds and returns their lengths.
func lengths(t *testing.T, w *Walker) []int {
	t.Helper()
	var got []int
	for n := int64(0); ; n++ {
		f, err := w.Frame(n)
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatalf("Frame(%d): %v", n, err)
		}
		got = append(got, len(f.Data))
	}
}

// TestAFreeFormatRunWalks: a bare stream of free-format frames is as long as
// its headers' spacing says, each frame its padding slot longer where it
// pads, on a read, a walk and a landing; a wrapped run refuses one, as
// before.
func TestAFreeFormatRunWalks(t *testing.T) {
	data := freeFrames(50, 400, 3, 17, 49)
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if !w.FreeFormat() {
		t.Error("the run is not of the free format")
	}
	want := slices.Repeat([]int{400}, 50)
	want[3], want[17], want[49] = 401, 401, 401
	if got := lengths(t, w); !slices.Equal(got, want) {
		t.Errorf("frames of %v, want %v", got, want)
	}
	if err := w.Complete(context.Background()); err != nil || !w.Done() || w.Frames() != 50 || len(o.msgs)+len(o.notes) != 0 {
		t.Errorf("Complete = %v, done %v, %d frames, findings %v %v; want 50 and none", err, w.Done(), w.Frames(), o.msgs, o.notes)
	}
	if land, err := w.Landing(context.Background(), 40); err != nil || land >= 40 {
		t.Errorf("Landing(40) = %d, %v", land, err)
	}
	var wrapped walkOpts
	ww := New(container.BytesSource(data), int64(len(data)), wrapped.options())
	if _, _, err := ww.Begin(0); !errors.Is(err, waxerr.ErrUnsupportedFormat) {
		t.Errorf("a wrapped run's Begin = %v, want the free format refused", err)
	}
}

// TestAFreeFormatStreamJoinsOn: a free-format stream behind frames that
// state their rate, or behind free-format frames of another length, takes
// the length its own headers bear out from its first frame on.
func TestAFreeFormatStreamJoinsOn(t *testing.T) {
	sized := frames(3)
	for i := 0; i < len(sized); i += frameLen {
		sized[i+3] = 0xC4 // mono, as the free frames are
	}
	for _, tc := range []struct {
		name string
		data []byte
		want []int
	}{
		{"behind frames that state their rate", slices.Concat(sized, freeFrames(5, 400)), []int{417, 417, 417, 400, 400, 400, 400, 400}},
		{"behind free-format frames of another length", slices.Concat(freeFrames(4, 400), freeFrames(5, 300)), []int{400, 400, 400, 400, 300, 300, 300, 300, 300}},
	} {
		var o walkOpts
		w, _ := beginBare(t, tc.data, &o)
		if got := lengths(t, w); !slices.Equal(got, tc.want) || len(o.msgs) != 0 {
			t.Errorf("%s: frames of %v, findings %v; want %v and none", tc.name, got, o.msgs, tc.want)
		}
	}
}

// TestAWalkMarksFreeFormatFramesJoinedOn: frames of the free format joined
// behind frames of stated rates are not the head's, so the open cannot say
// the run holds them; the finished walk does, and the settled track carries
// it. Runs of stated rates alone stay unmarked, and a free-format head is
// marked from the open on.
func TestAWalkMarksFreeFormatFramesJoinedOn(t *testing.T) {
	sized := frames(3)
	for i := 0; i < len(sized); i += frameLen {
		sized[i+3] = 0xC4 // mono, as the free frames are
	}
	for _, tc := range []struct {
		name         string
		data         []byte
		atOpen, want bool
	}{
		{"free frames behind frames of stated rates", slices.Concat(sized, freeFrames(5, 400)), false, true},
		{"frames of stated rates alone", sized, false, false},
		{"frames of stated rates joined on", slices.Concat(sized, sized), false, false},
		{"a free-format head", slices.Concat(freeFrames(5, 400), sized), true, true},
	} {
		var o walkOpts
		w, _ := beginBare(t, tc.data, &o)
		if got := w.FreeFormat(); got != tc.atOpen {
			t.Errorf("%s: at the open FreeFormat = %v, want %v", tc.name, got, tc.atOpen)
		}
		if err := w.Complete(context.Background()); err != nil {
			t.Fatalf("%s: Complete = %v", tc.name, err)
		}
		track := container.Track{Samples: -1}
		if err := w.Reader().SettleLength(&track); err != nil {
			t.Fatalf("%s: SettleLength = %v", tc.name, err)
		}
		if w.FreeFormat() != tc.want || track.FreeFormat != tc.want {
			t.Errorf("%s: after the walk FreeFormat = %v, the settled track's %v; want %v", tc.name, w.FreeFormat(), track.FreeFormat, tc.want)
		}
	}
}

// TestFreeFormatSearchesAreBounded: bytes dense with free-format headers no
// stream bears out cost a walk at most maxFreeTries searches, each over at
// most mp3.FreeSpan bytes, and the walk still ends.
func TestFreeFormatSearchesAreBounded(t *testing.T) {
	// Headers 37 bytes apart, whose side information states big_values of
	// 511: no stream opens at any of them.
	unit := append([]byte{0xFF, 0xFB, 0x00, 0xC4}, bytes.Repeat([]byte{0x7F}, 33)...)
	junk := bytes.Repeat(unit, 20000)
	data := slices.Concat(freeFrames(4, 400), junk, freeFrames(4, 400))
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if err := w.Complete(context.Background()); err != nil || !w.Done() {
		t.Fatalf("Complete = %v, done %v", err, w.Done())
	}
	if w.tries != maxFreeTries {
		t.Errorf("the walk searched %d times, want its %d and no more", w.tries, maxFreeTries)
	}
	if len(o.notes) != 1 || !strings.Contains(o.notes[0], "searches for a free-format frame length spent") {
		t.Errorf("notes %v, want one saying the searches are spent", o.notes)
	}
}

// TestAFreeFormatRunKeepsItsSnapshot: the length Begin finds is found again
// by every open, so a free-format run's index restores, every frame as long
// as before. A run whose walk took another length past Begin keeps none,
// since a restore would read its frames at the first.
func TestAFreeFormatRunKeepsItsSnapshot(t *testing.T) {
	const n = IdxMinFrames + 50
	data := freeFrames(n, 100, 7, 4000)
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	blob := w.Snapshot()
	if blob == nil {
		t.Fatal("a free-format run kept no snapshot")
	}
	r, _ := beginBare(t, data, &o)
	if !r.Restore(blob) || !r.Done() {
		t.Fatal("the snapshot was declined")
	}
	if got, want := lengths(t, r), lengths(t, w); !slices.Equal(got, want) {
		t.Error("the restored index reads frames of other lengths")
	}
	two := slices.Concat(freeFrames(n, 100), freeFrames(10, 120))
	w, _ = beginBare(t, two, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if blob := w.Snapshot(); blob != nil {
		t.Errorf("a run of two free-format lengths snapshotted %d bytes", len(blob))
	}
}

// TestAFreeFormatRunOfNoLengthIsRefusedAsOne: frames that state no bit rate
// and whose headers bear out no length are no frames, and the refusal says
// they are of the free format.
func TestAFreeFormatRunOfNoLengthIsRefusedAsOne(t *testing.T) {
	var o walkOpts
	w := New(container.BytesSource(freeFrames(1, 400)), 400, o.bare())
	if _, _, err := w.Begin(0); err == nil || !strings.Contains(err.Error(), "free-format") {
		t.Errorf("Begin = %v, want a refusal that names the free format", err)
	}
}
