package mpegframes

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/internal/trailer"
	"github.com/colespringer/waxflow/internal/testutil"
)

// stream is a metadata frame and the n frames it counts: its frame count, the
// byte count of the whole stream, and the LAME trims.
func stream(n int, delay, padding uint16) []byte {
	return streamCounting(n, uint32(n), delay, padding)
}

// streamCounting is stream with the frame count its metadata frame states
// given apart from the n frames it holds.
func streamCounting(n int, count uint32, delay, padding uint16) []byte {
	head := xingFrame(count, false, 0, 0)
	off := 4 + sideInfo
	binary.BigEndian.PutUint32(head[off+4:], 3) // frames and bytes
	p := off + 16
	copy(head[p:], "LAME3.100")
	b := head[p+9+12:]
	b[0], b[1], b[2] = byte(delay>>4), byte(delay<<4)|byte(padding>>8), byte(padding)
	putBytes(head, uint32((n+1)*frameLen))
	return append(head, frames(n)...)
}

// putBytes states n as the byte count of the stream that the metadata frame
// streamCounting lays out opens, and as its music length, which LAME writes
// alike: the extension vouches for the counts.
func putBytes(head []byte, n uint32) {
	off := 4 + sideInfo
	binary.BigEndian.PutUint32(head[off+12:], n)
	binary.BigEndian.PutUint32(head[off+16+28:], n)
}

// id3v2 is a leading tag of n body bytes; id3v1 a trailing one.
func id3v2(n int) []byte {
	return append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, byte(n >> 7), byte(n & 0x7f)}, make([]byte, n)...)
}

func id3v1() []byte {
	tag := make([]byte, 128)
	copy(tag, "TAGtitle")
	return tag
}

// bare is the options a bare stream's owner walks with.
func (o *walkOpts) bare() Options {
	opts := o.options()
	opts.Trailers = trailer.APEv2 | trailer.ID3v1 | trailer.ID3v2 | trailer.Lyrics3
	opts.Joined = true
	opts.Free = true
	return opts
}

func beginBare(t *testing.T, data []byte, o *walkOpts) (*Walker, VBRInfo) {
	t.Helper()
	w := New(container.BytesSource(data), int64(len(data)), o.bare())
	tag, _, err := w.Begin(0)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	return w, tag
}

// TestTrailersArePeeledAtBegin: the tags behind a bare stream come off the
// data at Begin, so the walk ends at the last frame with nothing asked of the
// hook, and a wrapped run, which names none, keeps every byte as its own.
func TestTrailersArePeeledAtBegin(t *testing.T) {
	data := slices.Concat(frames(3), id3v1())
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if w.DataEnd() != 3*frameLen {
		t.Errorf("the data ends at %d, want the %d the frames hold", w.DataEnd(), 3*frameLen)
	}
	if got := collect(t, w); len(got) != 3 || len(o.msgs) != 0 {
		t.Errorf("walked %d frames with %v, want 3 and nothing", len(got), o.msgs)
	}
	var wrapped walkOpts
	w, _, _ = begin(t, data, &wrapped)
	if got := collect(t, w); w.DataEnd() != int64(len(data)) || len(got) != 3 || len(wrapped.msgs) != 1 {
		t.Errorf("a wrapped run ends at %d, %d frames, %v; want every byte its own and the tail reported", w.DataEnd(), len(got), wrapped.msgs)
	}
}

// TestTruncatedFinalFrameEndsAtTheTags: a last frame cut short is dropped
// with tags behind it as it is without. Bounded by the end of the file the
// frame fit again, the tags' bytes its payload.
func TestTruncatedFinalFrameEndsAtTheTags(t *testing.T) {
	cut := frames(3)[:2*frameLen+100]
	for name, tail := range map[string][]byte{
		"nothing":    nil,
		"id3v1":      id3v1(),
		"two id3v1":  slices.Concat(id3v1(), id3v1()),
		"long id3v1": slices.Concat(id3v1(), id3v1(), id3v1(), id3v1()), // the frame's length and more
	} {
		var o walkOpts
		w, _ := beginBare(t, slices.Concat(cut, tail), &o)
		if got := collect(t, w); len(got) != 2 {
			t.Errorf("%s: walked %d frames, want the 2 whole ones", name, len(got))
		}
		if len(o.msgs) != 1 || o.msgs[0] != "truncated final frame dropped" || o.offs[0] != 2*frameLen {
			t.Errorf("%s: findings = %v at %v", name, o.msgs, o.offs)
		}
	}
}

// TestALoneFrameInFrontOfTags: a single frame has no header behind it to
// confirm it, and a tag there is not one. The tags come off first.
func TestALoneFrameInFrontOfTags(t *testing.T) {
	var o walkOpts
	w, _ := beginBare(t, slices.Concat(frames(1), id3v1()), &o)
	if got := collect(t, w); len(got) != 1 || len(o.msgs) != 0 {
		t.Errorf("walked %d frames with %v, want the one and nothing", len(got), o.msgs)
	}
}

// TestJoinedStreamsCountTogether: a byte count that ends on another stream's
// first frame ends its own stream there. Where every stream states its
// counts the run's is their sum, each later metadata frame counted as the
// frame it is delivered as, and the padding is the last stream's.
func TestJoinedStreamsCountTogether(t *testing.T) {
	a, b, c := stream(5, 576, 1000), stream(7, 576, 1200), stream(3, 576, 1300)
	for _, tc := range []struct {
		name            string
		data            []byte
		frames, padding int64
		walked          int
		notes           int
	}{
		{"two streams", slices.Concat(a, b), 5 + 1 + 7, 1200, 13, 0},
		{"three streams", slices.Concat(a, b, c), 5 + 1 + 7 + 1 + 3, 1300, 17, 0},
		{"a tag between them", slices.Concat(a, id3v2(40), b), 5 + 1 + 7, 1200, 13, 1},
		{"two tags between them", slices.Concat(a, id3v2(40), id3v2(9), b), 5 + 1 + 7, 1200, 13, 1},
		{"tags behind the last", slices.Concat(a, b, id3v1()), 5 + 1 + 7, 1200, 13, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, tag := beginBare(t, tc.data, &o)
			if !tag.Joined || tag.Frames != tc.frames || tag.Delay != 576 || tag.Padding != tc.padding {
				t.Errorf("tag = %+v, want joined, %d frames, delay 576, padding %d", tag, tc.frames, tc.padding)
			}
			if got := collect(t, w); len(got) != tc.walked {
				t.Errorf("walked %d frames, want %d", len(got), tc.walked)
			}
			if len(o.msgs) != 0 || len(o.notes) != tc.notes {
				t.Errorf("warnings %v, notes %v; want no damage and %d notes", o.msgs, o.notes, tc.notes)
			}
			if w.Truncated() != 0 {
				t.Errorf("truncated = %d", w.Truncated())
			}
		})
	}
}

// TestAJoinedRunWithNoCountPlaysToItsEnd: a stream joined on that states no
// counts of its own leaves the run's end unstated. The first stream's count
// is dropped, each stream keeps its own trims, the ones at a join riding on
// the frames there and the last stream's on the run's last frames, and the
// length is the walk's.
func TestAJoinedRunWithNoCountPlaysToItsEnd(t *testing.T) {
	a := stream(5, 576, 1000)
	// Streams of one frame each, whose trims take the whole of it: the first
	// stream's end trim is what its frame holds past the delay, 47.
	many := bytes.Repeat(stream(1, 576, 1000), maxJoins+2)
	for _, tc := range []struct {
		name         string
		data         []byte
		padding, mid int64
		trims        map[int][2]int64
		samples      int64
	}{
		{"frames with no metadata frame", slices.Concat(a, frames(4)), 0, 471,
			map[int][2]int64{4: {0, 471}}, 9*frameSPF - 1105 - 471},
		{"a metadata frame with no byte count", slices.Concat(a, xingFrame(4, true, 576, 900), frames(4)), 371, 471 + frameSPF + 1105,
			map[int][2]int64{4: {0, 471}, 5: {0, frameSPF}, 6: {1105, 0}, 9: {0, 371}}, 5*frameSPF - 1105 - 471 + 4*frameSPF - 1105 - 371},
		{"more streams than are followed", many, 471, (maxJoins + 1) * (47 + frameSPF + 1105),
			manyTrims(maxJoins + 2), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, tag := beginBare(t, tc.data, &o)
			if !tag.Joined || tag.Frames != 0 || tag.Delay != 576 {
				t.Errorf("tag = %+v, want joined with no count and the delay", tag)
			}
			if st := w.Stated(); st.Samples != -1 || st.Delay != 576+DecoderDelay || st.Padding != tc.padding || st.MidPadding != tc.mid {
				t.Errorf("stated = %d samples, trims %d/%d, %d inside; want no length, %d/%d, %d",
					st.Samples, st.Delay, st.Padding, st.MidPadding, 576+DecoderDelay, tc.padding, tc.mid)
			}
			if got := trimsOf(packets(t, w)); !maps.Equal(got, tc.trims) {
				t.Errorf("the packets carry trims %v, want %v", got, tc.trims)
			}
			if tr := settled(t, w); tr.Samples != tc.samples {
				t.Errorf("a walk settled %d samples, want %d", tr.Samples, tc.samples)
			}
			if len(o.msgs) != 0 {
				t.Errorf("warnings %v", o.msgs)
			}
		})
	}
}

// manyTrims is the trims n joined streams of one frame each carry: the first
// stream's end trim, then each later one's metadata frame and its one frame,
// which its front trim and its end trim, 1152 less 1105, take whole, so it
// states the whole frame as its Padding.
func manyTrims(n int) map[int][2]int64 {
	trims := map[int][2]int64{0: {0, 47}}
	for i := 1; i < n; i++ {
		trims[2*i-1] = [2]int64{0, frameSPF}
		trims[2*i] = [2]int64{0, frameSPF}
	}
	return trims
}

// TestAByteCountThatIsMerelyWrongDemotesNothing: only a count that ends on
// another stream's first frame is a join. One that ends inside a frame, past
// the data, at its end, in front of bytes that are no frame, or on a frame of
// its own stream short of where its frame count ends leaves the tag as it
// was, and so does any count in a run the container bounds.
func TestAByteCountThatIsMerelyWrongDemotesNothing(t *testing.T) {
	setBytes := func(data []byte, n int) []byte {
		data = bytes.Clone(data)
		putBytes(data, uint32(n))
		return data
	}
	a := stream(5, 576, 1000)
	for name, data := range map[string][]byte{
		"exact":                  a,
		"short by whole frames":  setBytes(a, 3*frameLen),
		"short by one frame":     setBytes(a, 5*frameLen),
		"inside a frame":         setBytes(a, 3*frameLen+17),
		"past the data":          setBytes(a, 9*frameLen),
		"in front of junk":       slices.Concat(a, bytes.Repeat([]byte{0x11}, 300)),
		"in front of a lone tag": slices.Concat(a, id3v2(40)),
	} {
		var o walkOpts
		_, tag := beginBare(t, data, &o)
		if tag.Joined || tag.Frames != 5 || tag.Delay != 576 || tag.Padding != 1000 {
			t.Errorf("%s: tag = %+v, want the stream's own", name, tag)
		}
		if samples, _, padding := tag.Gapless(frameSPF); samples <= 0 || padding <= 0 {
			t.Errorf("%s: Gapless = %d samples, %d padding; want the stream's length and end trim", name, samples, padding)
		}
		if len(o.msgs) != 0 {
			t.Errorf("%s: warnings %v", name, o.msgs)
		}
	}
	var o walkOpts
	_, tag, _ := begin(t, slices.Concat(a, stream(7, 576, 1200)), &o)
	if tag.Joined || tag.Frames != 5 {
		t.Errorf("a wrapped run: tag = %+v, want the first stream's own", tag)
	}
}

// paddedStream is stream with the frame lengths a 128 kbit/s encoder writes
// at 44.1 kHz to hold its bit rate: 417 bytes, or 418 with the padding bit,
// about 24 frames in 25. It returns the length of each audio frame too.
func paddedStream(n int, delay, padding uint16) (data []byte, lens []int) {
	data = stream(0, delay, padding)
	for i := range n {
		f := oneFrame()
		// 144 * 128000 / 44100 bytes a frame, held as a running floor.
		if k := int64(i); (k+1)*144*128000/44100-k*144*128000/44100 == frameLen+1 {
			f[2] |= 0x02
			f = append(f, 0)
		}
		data = append(data, f...)
		lens = append(lens, len(f))
	}
	binary.BigEndian.PutUint32(data[4+sideInfo+8:], uint32(n))
	putBytes(data, uint32(len(data)))
	return data, lens
}

// TestAShortCountOnAPaddedStreamDemotesNothing: the frames of a constant
// bit rate stream are not all one length, and a byte count short by whole
// frames must not pass for the stream's own end by the slack between them.
// The same stream with frames joined on is a join still.
func TestAShortCountOnAPaddedStreamDemotesNothing(t *testing.T) {
	const n = 2000
	whole, lens := paddedStream(n, 576, 1000)
	if padded := len(whole) - (n+1)*frameLen; padded < n*9/10 || padded >= n {
		t.Fatalf("%d of %d frames are padded, want most and not all", padded, n)
	}
	short := 0
	for k := 1; k <= 24; k++ {
		short += lens[n-k]
		data := bytes.Clone(whole)
		putBytes(data, uint32(len(whole)-short))
		var o walkOpts
		_, tag := beginBare(t, data, &o)
		if tag.Joined || tag.Frames != n || tag.Padding != 1000 {
			t.Errorf("short by %d frames: tag = %+v, want the stream's own", k, tag)
		}
	}
	var o walkOpts
	_, tag := beginBare(t, slices.Concat(whole, frames(4)), &o)
	if !tag.Joined || tag.Frames != 0 {
		t.Errorf("frames joined on: tag = %+v, want joined with no count", tag)
	}
	// A count one frame past the stream's frames ends it there too.
	counted := bytes.Clone(whole)
	binary.BigEndian.PutUint32(counted[4+sideInfo+8:], n+1)
	_, tag = beginBare(t, slices.Concat(counted, frames(4)), &o)
	if !tag.Joined || tag.Frames != 0 {
		t.Errorf("frames joined on a stream counting a frame past them: tag = %+v, want joined", tag)
	}
}

// variedStream is a metadata frame stating count frames, the stream's bytes
// and the LAME trims, and n frames whose bit rates alternate between 128 and
// 160 kbit/s, as a VBR encoder's vary: their bytes are no count's worth of
// frames at either rate, so only a walk of them bears a count out.
func variedStream(n int, count uint32, delay, padding uint16) []byte {
	data := streamCounting(0, count, delay, padding)
	for i := range n {
		f := oneFrame()
		if i%2 == 1 {
			f[2] = 0xA0 // 160 kbit/s, 522 bytes
			f = append(f, bytes.Repeat([]byte{0x11}, 522-frameLen)...)
		}
		data = append(data, f...)
	}
	putBytes(data, uint32(len(data)))
	return data
}

// TestFramesJoinedOntoAVariedStreamPlay: a byte count that ends on a frame
// with no metadata frame, behind a stream whose frames vary in size, ends its
// stream there where the frames up to it are as many as its count says, or
// one fewer, as a walk of them finds. The frames behind play untrimmed and
// the first stream keeps its trims, as behind a constant bit rate stream,
// but for an end trim the frame past them would have held, which a count one
// past them puts beyond its stream. A count those frames do not bear out
// leaves the tag as it was.
func TestFramesJoinedOntoAVariedStreamPlay(t *testing.T) {
	for count, back := range map[uint32]int64{5: 471, 6: 0} {
		data := slices.Concat(variedStream(5, count, 576, 1000), frames(4))
		var o walkOpts
		w, tag := beginBare(t, data, &o)
		if !tag.Joined || tag.Frames != 0 || tag.Delay != 576 {
			t.Errorf("count %d: tag = %+v, want joined with no count and the delay", count, tag)
		}
		if st := w.Stated(); st.Samples != -1 || st.Delay != 1105 || st.Padding != 0 || st.MidPadding != 471 {
			t.Errorf("count %d: stated %d samples, trims %d/%d, %d inside; want no length, 1105/0, 471",
				count, st.Samples, st.Delay, st.Padding, st.MidPadding)
		}
		want := map[int][2]int64{}
		if back > 0 {
			want[4] = [2]int64{0, back}
		}
		if got := trimsOf(packets(t, w)); !maps.Equal(got, want) {
			t.Errorf("count %d: the packets carry trims %v, want %v", count, got, want)
		}
		if tr := settled(t, w); tr.Samples != 9*frameSPF-1105-back {
			t.Errorf("count %d: a walk settled %d samples, want %d", count, tr.Samples, 9*frameSPF-1105-back)
		}
		if len(o.msgs) != 0 {
			t.Errorf("count %d: warnings %v", count, o.msgs)
		}
	}
	whole := variedStream(5, 5, 576, 1000)
	short := slices.Concat(whole, frames(4))
	// The last two frames are 522 and 417 bytes long.
	putBytes(short, uint32(len(whole)-522-frameLen))
	for name, tc := range map[string]struct {
		data  []byte
		count int64
	}{
		"a count two frames over": {slices.Concat(variedStream(5, 7, 576, 1000), frames(4)), 7},
		"bytes two frames short":  {short, 5},
	} {
		var o walkOpts
		_, tag := beginBare(t, tc.data, &o)
		if tag.Joined || tag.Frames != tc.count || tag.Padding != 1000 {
			t.Errorf("%s: tag = %+v, want the stream's own", name, tag)
		}
	}
}

// TestAWalkedCountCostsAReadPerWindow: the walk that bears a varied stream's
// count out reads the stream once at open, a read per window on top of what
// an open with no walk reads, and no further into it than its count's
// frames, whatever its byte count claims.
func TestAWalkedCountCostsAReadPerWindow(t *testing.T) {
	const n = 2000 // about 940 KB, over seven windows
	head := variedStream(n, n, 576, 1000)
	open := func(data []byte) (VBRInfo, *testutil.CountingSource) {
		src := &testutil.CountingSource{Src: container.BytesSource(data)}
		var o walkOpts
		w := New(src, src.Size(), o.bare())
		tag, _, err := w.Begin(0)
		if err != nil {
			t.Fatal(err)
		}
		return tag, src
	}
	few := bytes.Clone(head)
	binary.BigEndian.PutUint32(few[4+sideInfo+8:], 3)
	tag, short := open(slices.Concat(few, frames(4)))
	if tag.Joined || tag.Frames != 3 {
		t.Errorf("a count of 3: tag = %+v, want the stream's own", tag)
	}
	if short.Bytes > 2*srcwin.Chunk {
		t.Errorf("a count of 3 frames read %d bytes at open, want no more than a window past them", short.Bytes)
	}
	tag, src := open(slices.Concat(head, frames(4)))
	if !tag.Joined {
		t.Errorf("tag = %+v, want the frames behind joined", tag)
	}
	windows := (len(head) + srcwin.Chunk - 1) / srcwin.Chunk
	if src.Reads > short.Reads+windows || src.Bytes > int64(len(head))+2*srcwin.Chunk {
		t.Errorf("an open of %d windows read %d bytes in %d reads, %d more than a count of 3 frames; want the stream once, a read per window",
			windows, src.Bytes, src.Reads, src.Reads-short.Reads)
	}
}

// TestATagBetweenFramesIsSteppedOver: in a bare stream ID3v2 tags with the
// run's frames behind them are noted and stepped over, on a walk and on a
// read, and such a run keeps no snapshot, since a restored index would read
// it with the note unsaid. A wrapped run has no such baggage: there the
// bytes are damage.
func TestATagBetweenFramesIsSteppedOver(t *testing.T) {
	const n = IdxMinFrames + 50
	data := slices.Concat(frames(n/2), id3v2(40), frames(n-n/2))
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.Frames() != n || len(o.msgs) != 0 || len(o.notes) != 1 || o.noffs[0] != int64(n/2*frameLen) {
		t.Errorf("walked %d frames, warnings %v, notes %v at %v; want %d frames and one note at the tag", w.Frames(), o.msgs, o.notes, o.noffs, n)
	}
	if blob := w.Snapshot(); blob != nil {
		t.Errorf("a run with a tag in it snapshotted %d bytes", len(blob))
	}
	var read walkOpts
	w, _ = beginBare(t, data, &read)
	if got := collect(t, w); len(got) != n || len(read.msgs) != 0 || len(read.notes) != 1 {
		t.Errorf("a read: %d frames, warnings %v, notes %v", len(got), read.msgs, read.notes)
	}
	var wrapped walkOpts
	w, _, _ = begin(t, data, &wrapped)
	if got := collect(t, w); len(got) != n || len(wrapped.msgs) != 1 || wrapped.msgs[0] != "50 unparsable bytes skipped" {
		t.Errorf("a wrapped run: %d frames, findings %v", len(got), wrapped.msgs)
	}
}

// TestAJoinedCountPastTheBytesIsIgnored: a joined stream's frame count is
// held to what the bytes behind it can hold, as a lone stream's is, and so is
// the sum. One past it is reported and ignored, which leaves the run with no
// count: nothing a metadata frame claims becomes a length no file could hold.
func TestAJoinedCountPastTheBytesIsIgnored(t *testing.T) {
	a := stream(5, 576, 1000)
	whole := (5 + 1 + 7) * frameLen
	for name, tc := range map[string]struct {
		data []byte
		msg  string
	}{
		"one stream's count": {slices.Concat(a, streamCounting(7, 0xFFFFFFF0, 576, 1200)),
			"the metadata frame declares 4294967280 frames, more than 2919 bytes can hold; ignored"},
		// Each count fits the bytes behind its own frame; together they do not.
		"the sum": {slices.Concat(streamCounting(5, uint32(MaxFrames(int64(whole))), 576, 1000), streamCounting(7, uint32(MaxFrames(7*frameLen)), 576, 1200)),
			"the joined metadata frames declare 347 frames, more than 5421 bytes can hold; ignored"},
	} {
		var o walkOpts
		w, tag := beginBare(t, tc.data, &o)
		if !tag.Joined || tag.Frames != 0 {
			t.Errorf("%s: tag = %+v, want joined with no count", name, tag)
		}
		// The ignored count takes its stream's padding with it and leaves
		// its delay, as a lone stream's does; the first stream's trims stand,
		// its end trim at the join.
		const mid = 471 + frameSPF + 1105
		if st := w.Stated(); st.Samples != -1 || st.Delay != 576+DecoderDelay || st.Padding != 0 || st.MidPadding != mid {
			t.Errorf("%s: stated = %d samples, trims %d/%d, %d inside; want no length, the front trim, none, %d",
				name, st.Samples, st.Delay, st.Padding, st.MidPadding, mid)
		}
		if len(o.msgs) != 1 || o.msgs[0] != tc.msg {
			t.Errorf("%s: findings = %v, want %q", name, o.msgs, tc.msg)
		}
		if got := collect(t, w); len(got) != 13 {
			t.Errorf("%s: walked %d frames, want 13", name, len(got))
		}
		// An owner that refuses the finding stops the open.
		strict := walkOpts{fail: errors.New("strict")}
		ws := New(container.BytesSource(tc.data), int64(len(tc.data)), strict.bare())
		if _, _, err := ws.Begin(0); err == nil {
			t.Errorf("%s: a refusing owner opened the run", name)
		}
	}
}

// TestAJoinedCountIsHeldToTheWholeRun: the streams' counts are held together to what
// the run's bytes can hold from its first frame on, not from the stream in hand: a
// long first file in front of short ones is a whole book, and is read as one.
func TestAJoinedCountIsHeldToTheWholeRun(t *testing.T) {
	var o walkOpts
	w, tag := beginBare(t, slices.Concat(stream(400, 576, 1000), stream(3, 576, 1000), stream(3, 576, 1200)), &o)
	if tag.Frames != 408 || len(o.msgs) != 0 {
		t.Errorf("the open counts %d frames and says %q, want 408 and nothing", tag.Frames, o.msgs)
	}
	const want = 406*frameSPF - 3*1105 - 2*471 - 671
	if tr := settled(t, w); w.Stated().Samples != want || tr.Samples != want || tr.Padding != 671 {
		t.Errorf("the open states %d samples and a walk settles %d, padding %d; want %d and 671", w.Stated().Samples, tr.Samples, tr.Padding, want)
	}
}

// splitPiece is streamCounting whose extension's music length is music
// rather than the byte count, as mp3splt leaves a piece's: it rewrites the
// counts and keeps its source's extension.
func splitPiece(n int, count uint32, delay, padding uint16, music uint32) []byte {
	data := streamCounting(n, count, delay, padding)
	binary.BigEndian.PutUint32(data[4+sideInfo+16+28:], music)
	return data
}

// xingmuxStream is a metadata frame stating a frame count and a byte count
// with no extension behind them, counting itself among the frames, as
// GStreamer's xingmux writes one, and the n frames behind it.
func xingmuxStream(n int) []byte {
	head := xingFrame(uint32(n+1), false, 0, 0)
	binary.BigEndian.PutUint32(head[4+sideInfo+4:], 3) // frames and bytes
	binary.BigEndian.PutUint32(head[4+sideInfo+12:], uint32((n+1)*frameLen))
	return append(head, frames(n)...)
}

// TestACountNotVouchedForIsNoClaim: a count its metadata frame does not
// vouch for (VBRInfo.Vouched) states no length, and the walk measures the
// run. GStreamer's xingmux counts its own frame and writes no extension, so
// nothing is trimmed; an mp3splt piece counts frames it does not hold and
// keeps its source's extension, so its delay comes off the head and its end
// trim only as far as its frames reach its count, which is where a decoder
// would take it. Neither is damage, alone or joined, and nothing is
// truncated. A count the extension vouches for one frame past the run is a
// file cut short.
func TestACountNotVouchedForIsNoClaim(t *testing.T) {
	const music = 41147 // the source's stream, which no piece is
	for _, tc := range []struct {
		name    string
		data    []byte
		samples int64
		trims   map[int][2]int64
		damage  bool
	}{
		{"xingmux", xingmuxStream(5), 5 * frameSPF, map[int][2]int64{}, false},
		{"xingmux joined", slices.Concat(xingmuxStream(5), xingmuxStream(7)), 12 * frameSPF,
			map[int][2]int64{5: {0, frameSPF}}, false},
		{"a piece counting three frames past", splitPiece(5, 8, 576, 1000, music), 5*frameSPF - 1105,
			map[int][2]int64{}, false},
		{"a piece counting its frames", splitPiece(5, 5, 576, 1000, music), 5*frameSPF - 1105 - 471,
			map[int][2]int64{4: {0, 471}}, false},
		{"pieces joined", slices.Concat(splitPiece(5, 6, 576, 1000, music), splitPiece(7, 8, 576, 1200, music)),
			5*frameSPF - 1105 + 7*frameSPF - 1105, map[int][2]int64{5: {0, frameSPF}, 6: {1105, 0}}, false},
		{"a vouched count a frame past", streamCounting(5, 6, 576, 1000), 5*frameSPF - 1105, map[int][2]int64{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, _ := beginBare(t, tc.data, &o)
			if st := w.Stated(); (st.Samples < 0) == tc.damage {
				t.Errorf("the open states %d samples", st.Samples)
			}
			if got := trimsOf(packets(t, w)); !maps.Equal(got, tc.trims) {
				t.Errorf("the packets carry trims %v, want %v", got, tc.trims)
			}
			if tr := settled(t, w); tr.Samples != tc.samples {
				t.Errorf("a walk settled %d samples, want %d", tr.Samples, tc.samples)
			}
			if len(o.notes) != 0 || (len(o.msgs) != 0) != tc.damage || (w.Truncated() != 0) != tc.damage {
				t.Errorf("notes %v, warnings %v, %d samples truncated", o.notes, o.msgs, w.Truncated())
			}
		})
	}
}

// TestALAME397SelfTaggedCountStands: LAME 3.97 and earlier counted the
// ID3 tags it wrote around a file into the byte count and the stream alone
// into the music length. Where the music length runs from the metadata frame
// to the tags at the end of the data, the counts stand: the open states the
// length, and the walk settles it with nothing to report.
func TestALAME397SelfTaggedCountStands(t *testing.T) {
	data := stream(5, 576, 1000)
	putBytes(data, uint32(len(data)+128))
	binary.BigEndian.PutUint32(data[4+sideInfo+16+28:], uint32(len(data)))
	data = append(data, id3v1()...)
	const want = 5*frameSPF - 1105 - 471
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if st := w.Stated(); st.Samples != want || st.Padding != 471 {
		t.Errorf("the open states %d samples, padding %d; want %d, 471", st.Samples, st.Padding, want)
	}
	if tr := settled(t, w); tr.Samples != want || len(o.msgs) != 0 || len(o.notes) != 0 {
		t.Errorf("a walk settled %d samples, findings %v %v; want %d and none", tr.Samples, o.msgs, o.notes, want)
	}
}

// TestARestoredIndexOfAPieceSettlesAsItsWalk: a sidecar of a run whose
// count its frame does not vouch for restores complete, and the restore
// settles the length and trims a cold walk does, with nothing to report: the
// count is no claim on either path.
func TestARestoredIndexOfAPieceSettlesAsItsWalk(t *testing.T) {
	const n = IdxMinFrames + 50
	data := splitPiece(n, n+3, 576, 1000, 99999)
	build, _ := beginBare(t, data, &walkOpts{})
	cold := settled(t, build)
	blob := build.Snapshot()
	if blob == nil {
		t.Fatal("no snapshot after a full walk")
	}
	strict := walkOpts{fail: errors.New("strict")}
	w, _ := beginBare(t, data, &strict)
	if !w.Restore(blob) || !w.Done() {
		t.Fatal("a strict owner declined a complete blob of a whole piece")
	}
	tr := w.Stated()
	if err := w.Reader().SettleLength(&tr); err != nil || tr.Samples != cold.Samples || tr.Padding != cold.Padding ||
		tr.Samples != n*frameSPF-1105 {
		t.Errorf("a restore settled %d samples, padding %d (%v); a walk %d, %d; want %d",
			tr.Samples, tr.Padding, err, cold.Samples, cold.Padding, n*frameSPF-1105)
	}
	if len(strict.msgs) != 0 || len(strict.notes) != 0 || w.Truncated() != 0 {
		t.Errorf("a restore reported %v, notes %v, %d samples truncated", strict.msgs, strict.notes, w.Truncated())
	}
}

// TestACutPieceFallsShortOfItsCount: a count its frame does not vouch for is
// no claim while the data holds the byte count beside it, but a stream that
// holds fewer bytes than that was cut, and its count is the claim the cut
// falls short of: a walk reports the shortfall as damage, with the samples
// it says are gone, alone or joined behind a stream that vouches for its own.
func TestACutPieceFallsShortOfItsCount(t *testing.T) {
	const music = 41147
	piece := splitPiece(7, 8, 576, 1000, music) // a frame past its 7, as mp3splt 2.6.2 counts
	for _, tc := range []struct {
		name     string
		data     []byte
		declared int64
		run      int64
	}{
		{"alone, cut on a frame", piece[:len(piece)-2*frameLen], 8, 5},
		{"alone, cut in a frame", piece[:len(piece)-2*frameLen-100], 8, 4},
		{"joined, cut on a frame", slices.Concat(stream(5, 576, 1000), piece[:len(piece)-2*frameLen]), 5 + 1 + 8, 5 + 1 + 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, _ := beginBare(t, tc.data, &o)
			if err := w.Complete(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("the metadata frame declares %d frames but the run holds %d", tc.declared, tc.run)
			if !slices.Contains(o.msgs, want) || w.Truncated() <= 0 {
				t.Errorf("findings %q, %d samples truncated; want %q and samples gone", o.msgs, w.Truncated(), want)
			}
		})
	}
	// Whole, the piece holds its byte count: nothing to report.
	var o walkOpts
	w, _ := beginBare(t, piece, &o)
	if err := w.Complete(context.Background()); err != nil || len(o.msgs) != 0 || len(o.notes) != 0 || w.Truncated() != 0 {
		t.Errorf("whole: %v, findings %v %v, %d truncated", err, o.msgs, o.notes, w.Truncated())
	}
}

// TestAStreamCutShortOfItsCountKeepsItsEnd: a stream the walk finds inside a
// run that states no length, cut short of what its metadata frame counts, as
// the last file of a radio rip is, plays as it plays alone: its end trim
// lies past its frames, where no decoder reaches, so none of it comes off
// them.
func TestAStreamCutShortOfItsCountKeepsItsEnd(t *testing.T) {
	cut := streamCounting(5, 8, 576, 1000)
	putBytes(cut, 9*frameLen)
	var o walkOpts
	w, _ := beginBare(t, slices.Concat(frames(3), cut), &o)
	if got, want := trimsOf(packets(t, w)), map[int][2]int64{3: {0, frameSPF}, 4: {1105, 0}}; !maps.Equal(got, want) {
		t.Errorf("the packets carry trims %v, want %v", got, want)
	}
	if tr := settled(t, w); tr.Samples != 8*frameSPF-1105 {
		t.Errorf("a walk settled %d samples, want %d", tr.Samples, 8*frameSPF-1105)
	}
	if len(o.msgs) != 0 || w.Truncated() != 0 {
		t.Errorf("warnings %v, %d samples truncated", o.msgs, w.Truncated())
	}
}

// packets reads every packet the run's Reader delivers and holds each to the
// timeline: it starts where the one before it ends less that one's trims,
// and its trims lie inside it.
func packets(t *testing.T, w *Walker) []container.Packet {
	t.Helper()
	r := w.Reader()
	var out []container.Packet
	var pkt container.Packet
	var next int64
	for {
		err := r.ReadPacket(&pkt)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if pkt.PTS != next || pkt.Skip < 0 || pkt.Padding < 0 || pkt.Skip+pkt.Padding > pkt.Dur {
			t.Fatalf("packet %d at %d trims %d/%d of %d; want it at %d with its trims inside it",
				len(out), pkt.PTS, pkt.Skip, pkt.Padding, pkt.Dur, next)
		}
		next = pkt.PTS + pkt.Dur - pkt.Skip - pkt.Padding
		pkt.Data = nil
		out = append(out, pkt)
	}
}

// trimsOf maps each packet that carries a trim to its Skip and Padding.
func trimsOf(pkts []container.Packet) map[int][2]int64 {
	out := map[int][2]int64{}
	for i, p := range pkts {
		if p.Skip != 0 || p.Padding != 0 {
			out[i] = [2]int64{p.Skip, p.Padding}
		}
	}
	return out
}

// settled is the track the head states, settled by a walk to the end.
func settled(t *testing.T, w *Walker) container.Track {
	t.Helper()
	r := w.Reader()
	if err := r.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	tr := w.Stated()
	if err := r.SettleLength(&tr); err != nil {
		t.Fatal(err)
	}
	return tr
}

// TestJoinedStreamsTrimEachAlone: each stream of a joined run takes its own
// trims. The first stream's front trim is the track's Delay and its end trim
// rides on its last frame; a joined stream's metadata frame is trimmed whole
// and its front trim comes off its first frame. Where every stream is counted
// the last one's end trim is the track's Padding, which the length caps. The
// head states the length and the trims at the joins, a walk settles the
// same, and every position on the timeline the trims leave maps back to the
// frame that delivers it.
func TestJoinedStreamsTrimEachAlone(t *testing.T) {
	a, b, c := stream(5, 576, 1000), stream(7, 576, 1200), stream(3, 576, 1300)
	// Alone, each plays its frames less its trims: the decoder's 529 joins
	// the delay and comes off the padding.
	const lenA, lenB, lenC = 5*frameSPF - 1105 - 471, 7*frameSPF - 1105 - 671, 3*frameSPF - 1105 - 771
	ab := map[int][2]int64{4: {0, 471}, 5: {0, frameSPF}, 6: {1105, 0}}
	abc := map[int][2]int64{4: {0, 471}, 5: {0, frameSPF}, 6: {1105, 0}, 12: {0, 671}, 13: {0, frameSPF}, 14: {1105, 0}}
	for _, tc := range []struct {
		name                         string
		data                         []byte
		trims                        map[int][2]int64
		samples, delay, padding, mid int64
	}{
		{"two streams", slices.Concat(a, b), ab, lenA + lenB, 1105, 671, 471 + frameSPF + 1105},
		{"a tag between them", slices.Concat(a, id3v2(40), b), ab, lenA + lenB, 1105, 671, 471 + frameSPF + 1105},
		{"three streams", slices.Concat(a, b, c), abc, lenA + lenB + lenC, 1105, 771, 2*(frameSPF+1105) + 471 + 671},
		// A first stream shorter than its own front trim plays nothing, and
		// its trim stops at its end: the next plays alone.
		{"a first stream shorter than its delay", slices.Concat(stream(1, 2000, 1000), b),
			map[int][2]int64{1: {0, frameSPF}, 2: {1105, 0}}, lenB, frameSPF, 671, frameSPF + 1105},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, _ := beginBare(t, tc.data, &o)
			if st := w.Stated(); st.Samples != tc.samples || st.Delay != tc.delay || st.Padding != tc.padding || st.MidPadding != tc.mid {
				t.Errorf("stated %d samples, trims %d/%d, %d inside; want %d, %d/%d, %d",
					st.Samples, st.Delay, st.Padding, st.MidPadding, tc.samples, tc.delay, tc.padding, tc.mid)
			}
			pkts := packets(t, w)
			if got := trimsOf(pkts); !maps.Equal(got, tc.trims) {
				t.Errorf("the packets carry trims %v, want %v", got, tc.trims)
			}
			tr := settled(t, w)
			if tr.Samples != tc.samples || tr.Padding != tc.padding || tr.MidPadding != tc.mid || !tr.MidTrimsComplete() {
				t.Errorf("a walk settled %d samples, padding %d, %d inside at %v; want %d, %d, %d",
					tr.Samples, tr.Padding, tr.MidPadding, tr.MidTrims, tc.samples, tc.padding, tc.mid)
			}
			// Every position lands on the frame that delivers it.
			end := pkts[len(pkts)-1].PTS + frameSPF
			for pos := int64(0); pos < end; pos += 7 {
				k, err := w.frameOf(context.Background(), pos)
				if err != nil {
					t.Fatal(err)
				}
				p := pkts[k]
				if pos < p.PTS || pos >= p.PTS+p.Dur-p.Skip-p.Padding {
					t.Fatalf("position %d maps to frame %d, which delivers [%d, %d)", pos, k, p.PTS, p.PTS+p.Dur-p.Skip-p.Padding)
				}
			}
			if len(o.msgs) != 0 {
				t.Errorf("warnings %v", o.msgs)
			}
		})
	}
}

// TestASeekLandsOnThePacketTimeline: a seek reports the position of the frame
// it lands on, on the timeline the trims leave, and the read behind it
// delivers that frame there and every frame after it as a read from the start
// does, across a join.
func TestASeekLandsOnThePacketTimeline(t *testing.T) {
	data := slices.Concat(stream(9, 576, 1000), stream(9, 576, 1200))
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	want := packets(t, w)
	end := want[len(want)-1].PTS + frameSPF
	for target := int64(0); target <= end; target += 101 {
		w, _ := beginBare(t, data, &o)
		r := w.Reader()
		landed, err := r.SeekSample(context.Background(), target)
		if err != nil {
			t.Fatal(err)
		}
		var pkt container.Packet
		land := r.cur
		for i := land; ; i++ {
			err := r.ReadPacket(&pkt)
			if errors.Is(err, io.EOF) {
				if i != int64(len(want)) {
					t.Fatalf("a seek to %d read to EOF at frame %d of %d", target, i, len(want))
				}
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			p := want[i]
			if i == land && pkt.PTS != landed {
				t.Fatalf("a seek to %d reported %d and read a frame at %d", target, landed, pkt.PTS)
			}
			if pkt.PTS != p.PTS || pkt.Skip != p.Skip || pkt.Padding != p.Padding {
				t.Fatalf("a seek to %d read frame %d at %d trimmed %d/%d; from the start it is at %d trimmed %d/%d",
					target, i, pkt.PTS, pkt.Skip, pkt.Padding, p.PTS, p.Skip, p.Padding)
			}
		}
		if landed > target {
			t.Fatalf("a seek to %d landed past it, at %d", target, landed)
		}
	}
}

// TestAJoinTheWalkStepsPastStillOpens: a join the head names opens where the
// walk finds the joined stream, though damage the open does not read makes
// the walk resync past its metadata frame: the first stream's last frame
// claims more bytes than it holds, so the hop lands inside that frame and the
// walk resyncs on the stream's first audio frame. The stream opens there with
// its metadata frame's trims, and the length the head stated is what the
// frames the walk keeps hold, so nothing of either stream is capped away. The
// count the heads sum is a frame past the run, the one the damage took, which
// held no audio: nothing is truncated.
func TestAJoinTheWalkStepsPastStillOpens(t *testing.T) {
	a, b := stream(5, 576, 1000), stream(7, 576, 1200)
	data := slices.Concat(a, b)
	data[5*frameLen+2] = 0xA0 // 160 kbit/s, 522 bytes: into the metadata frame
	const lenA, lenB = 5*frameSPF - 1105 - 471, 7*frameSPF - 1105 - 671
	var o walkOpts
	w, tag := beginBare(t, data, &o)
	if !tag.Joined {
		t.Fatalf("tag = %+v, want the join named", tag)
	}
	if got, want := trimsOf(packets(t, w)), map[int][2]int64{4: {0, 471}, 5: {1105, 0}}; !maps.Equal(got, want) {
		t.Errorf("the packets carry trims %v, want %v", got, want)
	}
	if tr := settled(t, w); tr.Samples != lenA+lenB || tr.MidPadding != 471+1105 || tr.Padding != 671 {
		t.Errorf("a walk settled %d samples, %d inside, padding %d; want %d, %d, 671", tr.Samples, tr.MidPadding, tr.Padding, lenA+lenB, 471+1105)
	}
	want := "312 unparsable bytes skipped | the metadata frame declares 13 frames but the run holds 12"
	if got := joined(o.msgs); got != want || w.Truncated() != 0 {
		t.Errorf("findings %q, %d samples truncated; want %q and none", got, w.Truncated(), want)
	}
}
