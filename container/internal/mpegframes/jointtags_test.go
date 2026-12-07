package mpegframes

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// tagOf is an ID3v2 tag of major version major holding body, its header
// declaring size bytes behind it.
func tagOf(major byte, body []byte, size int) []byte {
	return slices.Concat([]byte{'I', 'D', '3', major, 0, 0,
		byte(size >> 21 & 0x7F), byte(size >> 14 & 0x7F), byte(size >> 7 & 0x7F), byte(size & 0x7F)}, body)
}

// tagFrame is a frame of a v2.3 or v2.4 tag, its size bytes as given.
func tagFrame(id string, size [4]byte, body []byte) []byte {
	return slices.Concat([]byte(id), size[:], []byte{0, 0}, body)
}

// plainSize is n as four plain bytes, as v2.3 writes a frame size.
func plainSize(n int) (b [4]byte) {
	binary.BigEndian.PutUint32(b[:], uint32(n))
	return b
}

// title is the TIT2 frame of a v2.3 tag.
func title() []byte {
	body := []byte("\x00between")
	return tagFrame("TIT2", plainSize(len(body)), body)
}

// privOf is a v2.3 PRIV frame holding b.
func privOf(b []byte) []byte {
	body := slices.Concat([]byte("x\x00"), b)
	return tagFrame("PRIV", plainSize(len(body)), body)
}

// walkAll finishes a bare walk of data under a tolerant owner and a strict
// one, and returns the tolerant walk and its findings. A strict walk must
// agree.
func walkAll(t *testing.T, data []byte) (*Walker, *walkOpts) {
	t.Helper()
	strict := walkOpts{fail: errors.New("strict")}
	ws, _ := beginBare(t, data, &strict)
	strictErr := ws.Complete(context.Background())
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if (strictErr != nil) != (len(o.msgs) != 0) {
		t.Fatalf("a strict walk = %v where a tolerant one found %v", strictErr, o.msgs)
	}
	return w, &o
}

// TestATagThatOverstatesItsSizeEndsAtItsFrames: a tag between frames whose
// size claims frames behind its own, as a tagger that miscounted leaves it,
// ends where its frames and padding end when frames run on from there to
// exactly where its size lands. The walk notes it and goes on there, on a
// walk and on a read, and Strict reads it. Where the size lands on nothing,
// the tag is as long as it declares, and the frames inside it are found
// again behind damage.
func TestATagThatOverstatesItsSizeEndsAtItsFrames(t *testing.T) {
	tit := title()
	padded := slices.Concat(tit, make([]byte, 100))
	v24 := tagFrame("TIT2", [4]byte{0, 0, 0, byte(len(tit) - 10)}, tit[10:])
	for _, tc := range []struct {
		name  string
		tag   []byte
		warns int
	}{
		{"by three frames", tagOf(3, tit, len(tit)+3*frameLen), 0},
		{"its padding too", tagOf(3, padded, len(padded)+3*frameLen), 0},
		{"a v2.4 tag", tagOf(4, v24, len(v24)+3*frameLen), 0},
		{"by the rest of the run", tagOf(3, tit, len(tit)+9*frameLen), 0},
		{"to the middle of a frame", tagOf(3, tit, len(tit)+3*frameLen+1), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := slices.Concat(frames(6), tc.tag, frames(9))
			w, o := walkAll(t, data)
			if w.Frames() != 15 || len(o.msgs) != tc.warns || len(o.notes)+len(o.msgs) != 1 || append(o.noffs, o.offs...)[0] != 6*frameLen {
				t.Errorf("walked %d frames, warnings %v, notes %v at %v; want 15 frames and one finding at %d",
					w.Frames(), o.msgs, o.notes, o.noffs, 6*frameLen)
			}
			var read walkOpts
			w, _ = beginBare(t, data, &read)
			if got := collect(t, w); len(got) != 15 || len(read.msgs) != tc.warns {
				t.Errorf("a read: %d frames, warnings %v", len(got), read.msgs)
			}
		})
	}
}

// TestAMetadataFrameInsideATagsSizeOpensItsStream: a joined file's metadata
// frame where a tag's frames end, inside the size the tag declares, opens its
// stream there, wherever the size lands. The head names the join and the
// walk meets it, both as they do behind a tag of the right size.
func TestAMetadataFrameInsideATagsSizeOpensItsStream(t *testing.T) {
	a, b := stream(5, 576, 1000), stream(7, 576, 1200)
	tit := title()
	right := slices.Concat(a, tagOf(3, tit, len(tit)), b)
	var ro walkOpts
	rw, want := beginBare(t, right, &ro)
	if !want.Joined || want.Frames != 13 {
		t.Fatalf("behind a tag of the right size: tag = %+v", want)
	}
	for name, data := range map[string][]byte{
		"over its metadata frame and two more": slices.Concat(a, tagOf(3, tit, len(tit)+3*frameLen+1), b),
		"over the whole of it":                 slices.Concat(a, tagOf(3, tit, len(tit)+len(b)), b),
	} {
		var head walkOpts
		w, tag := beginBare(t, data, &head)
		if tag != want || w.Stated().Samples != rw.Stated().Samples || w.Stated().MidPadding != rw.Stated().MidPadding {
			t.Errorf("%s: the head states %+v and %+v, want %+v and %+v", name, tag, w.Stated(), want, rw.Stated())
		}
		w, o := walkAll(t, data)
		if w.Frames() != 13 || len(o.msgs) != 0 || len(o.notes) != 1 {
			t.Errorf("%s: walked %d frames, warnings %v, notes %v; want 13 and one note", name, w.Frames(), o.msgs, o.notes)
		}
	}
}

// TestFramesPastATrailingTagsFramesAreAJoinedStream: a tag that runs to the
// end of the data with frames past its own, running to its end, holds a
// stream joined there: the walk goes on through them, and behind a counted
// stream the head names the join, so the run holds no total.
func TestFramesPastATrailingTagsFramesAreAJoinedStream(t *testing.T) {
	body := slices.Concat(title(), frames(4))
	tail := tagOf(3, body, len(body))
	w, o := walkAll(t, slices.Concat(frames(6), tail))
	if w.Frames() != 10 || len(o.msgs) != 0 || len(o.notes) != 1 {
		t.Errorf("behind frames: walked %d frames, warnings %v, notes %v; want 10 and one note", w.Frames(), o.msgs, o.notes)
	}
	data := slices.Concat(stream(5, 576, 1000), tail)
	var head walkOpts
	w, tag := beginBare(t, data, &head)
	if st := w.Stated(); !tag.Joined || st.Samples != -1 || st.Delay != 576+DecoderDelay || st.MidPadding != 1000-DecoderDelay {
		t.Errorf("behind a counted stream: tag = %+v, stated %+v; want a join, no length, the first stream's trims", tag, st)
	}
	w, o = walkAll(t, data)
	if w.Frames() != 9 || len(o.msgs) != 0 || len(o.notes) != 1 {
		t.Errorf("behind a counted stream: walked %d frames, warnings %v, notes %v; want 9 and one note", w.Frames(), o.msgs, o.notes)
	}
}

// TestTagsThatReachTheEndOfTheDataEndTheRun: frames inside a frame of a tag
// that runs to the end of the data are the tag's, and a tag there ends the
// run however long it is, with nothing for an owner's trailer hook to judge.
// Frames past its own that stop short of its end are not taken for the
// tag's: nothing in it says they are, and the walk finds them behind damage.
func TestTagsThatReachTheEndOfTheDataEndTheRun(t *testing.T) {
	junked := slices.Concat(title(), frames(4), make([]byte, 50))
	w, o := walkAll(t, slices.Concat(frames(6), tagOf(3, junked, len(junked))))
	if w.Frames() != 10 || len(o.msgs) == 0 || o.offs[0] != 6*frameLen {
		t.Errorf("frames past its own that stop short of its end: walked %d frames, warnings %v at %v; want 10 found behind damage at %d",
			w.Frames(), o.msgs, o.offs, 6*frameLen)
	}
	priv := privOf(frames(4))
	long := slices.Concat(title(), make([]byte, 100<<10))
	for name, tail := range map[string][]byte{
		"frames inside a frame of it": tagOf(3, priv, len(priv)),
		"longer than a trailer scan":  tagOf(3, long, len(long)),
		"behind an ID3v1 tag":         slices.Concat(id3v1(), tagOf(3, priv, len(priv))),
	} {
		w, o := walkAll(t, slices.Concat(frames(6), tail))
		if w.Frames() != 6 || len(o.msgs) != 0 || len(o.notes) != 0 {
			t.Errorf("%s: walked %d frames, warnings %v, notes %v; want 6 and nothing", name, w.Frames(), o.msgs, o.notes)
		}
	}
}

// TestAnID3v1TagBetweenStreamsIsPassed: a file joined behind one that ends
// with an ID3v1 tag has that tag in front of its own, and the join is found
// past both, by the head's byte count and by the walk.
func TestAnID3v1TagBetweenStreamsIsPassed(t *testing.T) {
	a, b := stream(5, 576, 1000), stream(7, 576, 1200)
	for name, between := range map[string][]byte{
		"alone":             id3v1(),
		"with an ID3v2 tag": slices.Concat(id3v1(), id3v2(40)),
	} {
		var o walkOpts
		_, tag := beginBare(t, slices.Concat(a, between, b), &o)
		if !tag.Joined || tag.Frames != 13 {
			t.Errorf("%s: tag = %+v, want the join", name, tag)
		}
		w, wo := walkAll(t, slices.Concat(a, between, b))
		if w.Frames() != 13 || len(wo.msgs) != 0 || len(wo.notes) != 1 || wo.noffs[0] != int64(len(a)) {
			t.Errorf("%s: walked %d frames, warnings %v, notes %v; want 13 and one note", name, w.Frames(), wo.msgs, wo.notes)
		}
		w, wo = walkAll(t, slices.Concat(frames(6), between, frames(9)))
		if w.Frames() != 15 || len(wo.msgs) != 0 || len(wo.notes) != 1 {
			t.Errorf("%s, between frames: walked %d frames, warnings %v, notes %v; want 15 and one note", name, w.Frames(), wo.msgs, wo.notes)
		}
	}
}

// v24Sizes are the size bytes of a v2.4 frame that read two ways: 20,608
// bytes sync-safe and 73,984 plain, 128 frames apart.
var v24Sizes = [4]byte{0, 1, 33, 0}

const (
	v24Safe  = 1<<14 + 33<<7
	v24Plain = 1<<16 + 33<<8
)

// TestATagWhoseReadingsDisagreeIsAsLongAsItDeclares: a v2.4 frame size that
// reads one way sync-safe and another plain leaves the tag's frames two
// places to end. Where only the reading behind the likelier reaches the size
// the tag declares, and something opens there, the tag is as long as it
// declares, frames inside its frame the tag's; where both end short of it and
// apart, nothing here settles which is right, and the tag is as long as it
// declares too, even past frames of the stream.
func TestATagWhoseReadingsDisagreeIsAsLongAsItDeclares(t *testing.T) {
	// 128 frames of the stream inside the frame by its plain size, where the
	// sync-safe one ends it.
	body := slices.Concat(make([]byte, v24Safe), xingFrame(0, false, 0, 0), frames(127))
	frame := tagFrame("TXXX", v24Sizes, body)
	if len(frame) != 10+v24Plain {
		t.Fatalf("the frame is %d bytes, want %d", len(frame), 10+v24Plain)
	}
	for _, tc := range []struct {
		name         string
		size         int
		behind       []byte
		frames       int64
		warns, notes int
	}{
		{"the plain reading reaches its size", len(frame), nil, 6 + 9, 0, 1},
		{"neither reaches its size", len(frame) + 3*frameLen, nil, 6 + 6, 0, 1},
		// Where nothing opens where its size lands, a metadata frame where the
		// likelier reading ends opens the stream, as it does for a tag whose
		// frames read one way.
		{"the plain reading reaches a size that lands on nothing", len(frame), make([]byte, 50), 6 + 128 + 9, 1, 1},
	} {
		data := slices.Concat(frames(6), tagOf(4, frame, tc.size), tc.behind, frames(9))
		w, o := walkAll(t, data)
		if w.Frames() != tc.frames || len(o.msgs) != tc.warns || len(o.notes) != tc.notes {
			t.Errorf("%s: walked %d frames, warnings %v, notes %v; want %d, %d and %d", tc.name, w.Frames(), o.msgs, o.notes, tc.frames, tc.warns, tc.notes)
		}
	}
}

// TestPassesReadAShareOfTheRun: what passes read to tell where tags end is
// bounded by a share of the bytes in front of them, however many tags a run
// holds and however far they claim: the walk reads the run once and a share
// of it more. The runs here put a tag behind every pair of frames whose size
// lands inside a frame, and a tag at each of 20 breaks in a run that claims a
// second, hidden in a frame, whose size reaches the end of the data and
// whose frames run on there but for the last bytes, so following them reads
// nearly the rest of the run at each break.
func TestPassesReadAShareOfTheRun(t *testing.T) {
	tit := title()
	tag := tagOf(3, tit, len(tit)+5*frameLen+1)
	var pairs []byte
	for range 2000 {
		pairs = append(pairs, frames(2)...)
		pairs = append(pairs, tag...)
	}
	pairs = append(pairs, frames(10)...)
	for name, data := range map[string][]byte{
		"a tag behind every pair of frames": pairs,
		"tags claiming the rest of the run": breaks(20, 600),
	} {
		var o walkOpts
		src := &testutil.CountingSource{Src: container.BytesSource(data)}
		w := New(src, src.Size(), o.bare())
		if _, _, err := w.Begin(0); err != nil {
			t.Fatal(err)
		}
		if err := w.Complete(context.Background()); err != nil {
			t.Fatal(err)
		}
		if limit := int64(len(data)) + int64(len(data))/2 + 1<<20; src.Bytes > limit {
			t.Errorf("%s: the walk read %d bytes of a run of %d, want no more than %d", name, src.Bytes, len(data), limit)
		}
	}
}

// breaks is a run of frames with p breaks m frames apart: at each, the run
// goes on behind a tag claiming four frames and a part, where a second tag
// hidden in a frame claims the end of the data, and a second run of frames,
// interleaved with the first, reaches nearly there.
func breaks(p, m int) []byte {
	hdr := []byte{0xFF, 0xFB, 0x90, 0x64}
	var bs []int
	b := 3 * frameLen
	for range p {
		bs = append(bs, b)
		b += 10 + frameLen*m
	}
	data := make([]byte, b+3*frameLen+123)
	for pos := 0; pos < bs[0]; pos += frameLen {
		copy(data[pos:], hdr)
	}
	for k, bk := range bs {
		end := len(data)
		if k+1 < len(bs) {
			end = bs[k+1]
		}
		for pos := bk + 10; pos+4 <= end; pos += frameLen {
			copy(data[pos:], hdr)
		}
	}
	for pos := 300; pos+4 <= len(data); pos += frameLen {
		copy(data[pos:], hdr)
	}
	for k, bk := range bs {
		d1 := 4*frameLen + ((280-10*k)%frameLen+frameLen)%frameLen
		copy(data[bk:], tagOf(3, nil, d1))
		to := bk + 10 + d1
		copy(data[to:], tagOf(3, nil, len(data)-to-10))
	}
	return data
}

// TestAReadThatFailsInAPassIsTheWalksError: a pass that cannot read where a
// tag's size lands, or the frames between, ends the walk with the read's
// error, and the walk is not done.
func TestAReadThatFailsInAPassIsTheWalksError(t *testing.T) {
	tit := title()
	// The walk's window holds the tag; where its size lands it does not.
	at := 300 * frameLen
	data := slices.Concat(frames(300), tagOf(3, tit, len(tit)+400*frameLen), frames(500))
	from := int64(at + len(tit) + 10 + 390*frameLen)
	src := &testutil.FailingSource{Src: container.BytesSource(data), From: from, To: from + 20*frameLen}
	var o walkOpts
	w := New(src, src.Size(), o.bare())
	if _, _, err := w.Begin(0); err != nil {
		t.Fatal(err)
	}
	err := w.Complete(context.Background())
	if waxerr.CodeOf(err) != waxerr.CodeSourceUnreadable || w.Done() || len(o.msgs) != 0 || w.Frames() != 300 {
		t.Errorf("Complete = %v, Done = %v, findings %q, %d frames; want the read's error, a walk not done at the tag", err, w.Done(), o.msgs, w.Frames())
	}
}
