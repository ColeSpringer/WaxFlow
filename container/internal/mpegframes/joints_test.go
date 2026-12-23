package mpegframes

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/internal/testutil"
)

// noCountFrame is a metadata frame that states neither count, only the LAME
// trims behind its flags.
func noCountFrame(delay, padding uint16) []byte {
	f := make([]byte, frameLen)
	copy(f, frameHeader)
	off := mp3.HeaderLen + sideInfo
	copy(f[off:], "Xing")
	p := off + 8
	copy(f[p:], "LAME3.100")
	b := f[p+9+12:]
	b[0], b[1], b[2] = byte(delay>>4), byte(delay<<4)|byte(padding>>8), byte(padding)
	return f
}

// TestAHeaderWithNoFrameCountKeepsItsTrims: a bare stream whose metadata
// frame states no frame count keeps the trims it states. The front trim is the
// track's Delay and the end trim rides on the last frames, since no length
// carries it; a walk settles the length. A wrapped run states no trims
// without a count, as before.
func TestAHeaderWithNoFrameCountKeepsItsTrims(t *testing.T) {
	for _, tc := range []struct {
		name    string
		padding uint16
		trims   map[int][2]int64
	}{
		{"an end trim inside the last frame", 1000, map[int][2]int64{5: {0, 471}}},
		{"an end trim over two frames", 2000, map[int][2]int64{4: {0, 319}, 5: {0, frameSPF}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := slices.Concat(noCountFrame(576, tc.padding), frames(6))
			back := int64(tc.padding) - DecoderDelay
			var o walkOpts
			w, tag := beginBare(t, data, &o)
			if tag.Frames != 0 || tag.Delay != 576 {
				t.Fatalf("tag = %+v, want no count and the delay", tag)
			}
			if st := w.Stated(); st.Samples != -1 || st.Delay != 1105 || st.Padding != back || st.MidPadding != 0 {
				t.Errorf("stated %d samples, trims %d/%d, %d inside; want no length, 1105/%d, none", st.Samples, st.Delay, st.Padding, st.MidPadding, back)
			}
			if got := trimsOf(packets(t, w)); !maps.Equal(got, tc.trims) {
				t.Errorf("the packets carry trims %v, want %v", got, tc.trims)
			}
			if tr := settled(t, w); tr.Samples != 6*frameSPF-1105-back || tr.Padding != back || tr.MidPadding != 0 || !tr.SamplesExact {
				t.Errorf("a walk settled %d samples (exact %v), padding %d, %d inside; want %d, %d, none",
					tr.Samples, tr.SamplesExact, tr.Padding, tr.MidPadding, 6*frameSPF-1105-back, back)
			}
			if len(o.msgs) != 0 || len(o.notes) != 0 {
				t.Errorf("findings %v, notes %v", o.msgs, o.notes)
			}
			var wrapped walkOpts
			ww, wtag, _ := begin(t, data, &wrapped)
			if samples, delay, padding := wtag.Gapless(frameSPF); samples != -1 || delay != 0 || padding != 0 {
				t.Errorf("a wrapped run states %d samples, trims %d/%d; want none", samples, delay, padding)
			}
			if got := trimsOf(packets(t, ww)); len(got) != 0 {
				t.Errorf("a wrapped run's packets carry trims %v", got)
			}
		})
	}
}

// TestAMetadataFrameOpensAStreamWhereNoTotalIsStated: where the head states no
// total, a metadata frame the walk meets opens a stream with its own trims,
// though no byte count names the join. Behind a stated total any frame opens one
// where the frames counted end, as in two of this tree's own streams joined, or
// one and a file with no header; behind bytes that are none the count bounds the
// run, and nothing opens there but a metadata frame. Nothing does in a wrapped
// run.
func TestAMetadataFrameOpensAStreamWhereNoTotalIsStated(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		data                  []byte
		stated                [4]int64 // samples, delay, padding, trims inside
		trims                 map[int][2]int64
		samples, padding, mid int64
	}{
		{"after frames with no header", slices.Concat(frames(4), stream(5, 576, 1000)), [4]int64{-1, 0, 0, 0},
			map[int][2]int64{4: {0, frameSPF}, 5: {1105, 0}, 9: {0, 471}},
			4*frameSPF + 5*frameSPF - 1105 - 471, 471, frameSPF + 1105},
		{"after a header with no count", slices.Concat(noCountFrame(576, 1000), frames(3), stream(4, 576, 1200)), [4]int64{-1, 1105, 471, 0},
			map[int][2]int64{2: {0, 471}, 3: {0, frameSPF}, 4: {1105, 0}, 7: {0, 671}},
			3*frameSPF - 1105 - 471 + 4*frameSPF - 1105 - 671, 671, 471 + frameSPF + 1105},
		{"where the frames counted end", slices.Concat(xingFrame(5, true, 576, 1000), frames(5), stream(4, 576, 1200)),
			[4]int64{5*frameSPF - 1105 - 471 + 4*frameSPF - 1105 - 671, 1105, 671, 471 + frameSPF + 1105},
			map[int][2]int64{4: {0, 471}, 5: {0, frameSPF}, 6: {1105, 0}},
			5*frameSPF - 1105 - 471 + 4*frameSPF - 1105 - 671, 671, 471 + frameSPF + 1105},
		{"frames where the frames counted end", slices.Concat(xingFrame(5, true, 576, 1000), frames(7), stream(4, 576, 1200)), [4]int64{-1, 1105, 0, 471},
			map[int][2]int64{4: {0, 471}, 7: {0, frameSPF}, 8: {1105, 0}, 11: {0, 671}},
			7*frameSPF - 1105 - 471 + 4*frameSPF - 1105 - 671, 671, 471 + frameSPF + 1105},
		{"behind a stated total", slices.Concat(xingFrame(5, true, 576, 1000), frames(5), make([]byte, 700), frames(2), stream(4, 576, 1200)),
			[4]int64{5*frameSPF - 1105 - 471, 1105, 471, 0},
			map[int][2]int64{},
			5*frameSPF - 1105 - 471, 12*frameSPF - 1105 - (5*frameSPF - 1105 - 471), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, _ := beginBare(t, tc.data, &o)
			if st := w.Stated(); [4]int64{st.Samples, st.Delay, st.Padding, st.MidPadding} != tc.stated {
				t.Errorf("stated %d samples, trims %d/%d, %d inside; want %v", st.Samples, st.Delay, st.Padding, st.MidPadding, tc.stated)
			}
			if got := trimsOf(packets(t, w)); !maps.Equal(got, tc.trims) {
				t.Errorf("the packets carry trims %v, want %v", got, tc.trims)
			}
			if tr := settled(t, w); tr.Samples != tc.samples || tr.Padding != tc.padding || tr.MidPadding != tc.mid {
				t.Errorf("a walk settled %d samples, padding %d, %d inside; want %d, %d, %d",
					tr.Samples, tr.Padding, tr.MidPadding, tc.samples, tc.padding, tc.mid)
			}
			var wrapped walkOpts
			ww, _, _ := begin(t, tc.data, &wrapped)
			if got := trimsOf(packets(t, ww)); len(got) != 0 {
				t.Errorf("a wrapped run's packets carry trims %v", got)
			}
		})
	}
}

// TestStreamsPastTheBoundReadAsFrames: past maxStreams a metadata frame is a
// frame of the stream in front of it, said once in a note, so a run of
// nothing but metadata frames keeps a bounded list.
func TestStreamsPastTheBoundReadAsFrames(t *testing.T) {
	data := slices.Concat(frames(1), bytes.Repeat(xingFrame(0, false, 0, 0), maxStreams+3))
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(w.streams) != maxStreams || len(o.notes) != 1 {
		t.Errorf("%d streams kept, notes %v; want %d and one note", len(w.streams), o.notes, maxStreams)
	}
	if skip, pad := w.frameTrims(maxStreams + 1); skip != 0 || pad != 0 {
		t.Errorf("a metadata frame past the bound is trimmed %d/%d, want played", skip, pad)
	}
}

// TestAJoinedRunKeepsNoSnapshot: the streams of a joined run are found by its
// walk, and a restored index would read their frames without them, so a run
// with one keeps no snapshot. A blob that reaches a join the head names, as
// one taken from the same bytes as a wrapped run does, is declined, and so is
// one under the magic before the streams were found.
func TestAJoinedRunKeepsNoSnapshot(t *testing.T) {
	data := slices.Concat(stream(IdxMinFrames, 576, 1000), stream(8, 576, 1200))
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if blob := w.Snapshot(); blob != nil {
		t.Errorf("a joined run snapshotted %d bytes", len(blob))
	}
	var wrapped walkOpts
	ww, _, _ := begin(t, data, &wrapped)
	if err := ww.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	blob := ww.Snapshot()
	if blob == nil {
		t.Fatal("the wrapped run kept no snapshot; the restore below proves nothing")
	}
	if w, _ := beginBare(t, data, &o); w.Restore(blob) {
		t.Error("a blob reaching the join the head names was restored")
	}

	plain := frames(IdxMinFrames + 50)
	w, _ = beginBare(t, plain, &o)
	if err := w.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	blob = w.Snapshot()
	if blob == nil {
		t.Fatal("a plain run kept no snapshot")
	}
	old := slices.Clone(blob)
	old[len("WXMPAIDX")] = '2'
	if w, _ := beginBare(t, plain, &o); w.Restore(old) {
		t.Error("a blob under the old magic was restored")
	}
	if w, _ := beginBare(t, plain, &o); !w.Restore(blob) {
		t.Error("the plain run's own blob was declined")
	}
}

// TestAReadOfABareRunCostsOneReadPerWindow: a read looks ahead of the frame it
// delivers for that frame's trims, and the window keeps the frame meanwhile,
// so the read costs what a walk does: about a read per window.
func TestAReadOfABareRunCostsOneReadPerWindow(t *testing.T) {
	const n = 2000 // 834 KB, over six windows
	src := &testutil.CountingSource{Src: container.BytesSource(frames(n))}
	var o walkOpts
	w := New(src, src.Size(), o.bare())
	if _, _, err := w.Begin(0); err != nil {
		t.Fatal(err)
	}
	src.Reset()
	if got := len(packets(t, w)); got != n {
		t.Fatalf("read %d packets, want %d", got, n)
	}
	windows := (n*frameLen + srcwin.Chunk - 1) / srcwin.Chunk
	if src.Reads > windows+2 {
		t.Errorf("reading %d windows took %d reads, want about one per window", windows, src.Reads)
	}
}

// TestAStreamWithinTheDelayEndsIt: the Delay is the first stream's front
// trim, stated at open. Where a stream opens within the frames it spans, the
// open finds it there and ends the Delay with the first stream's frames, so
// the next stream plays alone, its own front trim whole.
func TestAStreamWithinTheDelayEndsIt(t *testing.T) {
	data := slices.Concat(noCountFrame(2000, 1000), frames(1), stream(4, 1500, 1200))
	const front1, back1 int64 = 1500 + DecoderDelay, 1200 - DecoderDelay
	var o walkOpts
	w, _ := beginBare(t, data, &o)
	if st := w.Stated(); st.Delay != frameSPF {
		t.Fatalf("stated delay %d, want the first stream's one frame, %d", st.Delay, frameSPF)
	}
	// The second stream's metadata frame and front trim: frame 1, frame 2
	// and 877 samples of frame 3.
	want := map[int][2]int64{1: {0, frameSPF}, 2: {0, frameSPF}, 3: {front1 - frameSPF, 0}, 5: {0, back1}}
	if got := trimsOf(packets(t, w)); !maps.Equal(got, want) {
		t.Errorf("the packets carry trims %v, want %v", got, want)
	}
	if tr := settled(t, w); tr.Samples != 4*frameSPF-front1-back1 {
		t.Errorf("a walk settled %d samples, want the next stream's own %d", tr.Samples, 4*frameSPF-front1-back1)
	}
}

// TestADelayPastTheFirstStreamLendsItToTheNext: where the open cannot see the
// stream that opens within the Delay (damage between), the walk finds the
// first stream shorter than its Delay, and the Delay runs on past it. It
// takes the trims that follow in place of audio, the earliest first: the next
// stream's metadata frame and front trim, and through a stream holding no
// audio, the stream behind it.
func TestADelayPastTheFirstStreamLendsItToTheNext(t *testing.T) {
	junk := bytes.Repeat([]byte{0x11}, 100)
	const front1, back1 int64 = 1500 + DecoderDelay, 1200 - DecoderDelay
	for _, tc := range []struct {
		name  string
		data  []byte
		delay int64
		trims map[int][2]int64
	}{
		// 1377 samples past the first stream's frame: the metadata frame and
		// 225 of the front trim.
		{"into the next stream's front trim", slices.Concat(noCountFrame(2000, 1000), frames(1), junk, stream(4, 1500, 1200)),
			2000 + DecoderDelay, map[int][2]int64{1: {0, frameSPF}, 2: {front1 - 1377, 0}, 5: {0, back1}}},
		// 3377 past it: a stream of a metadata frame alone takes 1152, and
		// the next one's metadata frame and front trim the other 2225.
		{"through a stream holding no audio", slices.Concat(noCountFrame(4000, 1000), frames(1), junk, stream(0, 576, 1000), stream(4, 1500, 1200)),
			4000 + DecoderDelay, map[int][2]int64{2: {frameSPF + front1 - 2225, 0}, 6: {0, back1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o walkOpts
			w, _ := beginBare(t, tc.data, &o)
			if st := w.Stated(); st.Delay != tc.delay {
				t.Fatalf("stated delay %d, want %d", st.Delay, tc.delay)
			}
			if got := trimsOf(packets(t, w)); !maps.Equal(got, tc.trims) {
				t.Errorf("the packets carry trims %v, want %v", got, tc.trims)
			}
			if tr := settled(t, w); tr.Samples != 4*frameSPF-front1-back1 {
				t.Errorf("a walk settled %d samples, want the last stream's own %d", tr.Samples, 4*frameSPF-front1-back1)
			}
			if len(o.msgs) != 1 {
				t.Errorf("findings %v, want the junk", o.msgs)
			}
		})
	}
}
