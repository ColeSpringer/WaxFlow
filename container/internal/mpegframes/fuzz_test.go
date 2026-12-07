package mpegframes

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
)

// FuzzWalk drives the walk over arbitrary bytes: Begin, the finishing walk a
// strict probe runs, then every frame the index holds. What it pins is the
// walk's own invariants, since nothing here decodes: no panic on any input,
// a finished walk is Done and stable, a hook that refuses stops the walk with
// its error, and the frames the index delivers are whole and kin.
func FuzzWalk(f *testing.F) {
	f.Add(frames(6))
	f.Add(append([]byte("not audio, sorry"), frames(3)...))
	f.Add(append(xingFrame(7, true, 576, 1000), frames(7)...))
	mid := frames(5)
	copy(mid[2*frameLen:], []byte{0, 0, 0, 0})
	f.Add(mid)
	f.Add(frames(3)[:2*frameLen+100])
	f.Add(append(frames(3), []byte("TAG this is an ID3v1 trailer, near enough")...))
	f.Add([]byte{0xFF, 0xFB, 0x00, 0x00, 1, 2, 3})
	// A bare stream's shapes: streams joined end to end and across a tag,
	// one joined onto frames that state no count, and tags behind a last
	// frame cut short.
	f.Add(slices.Concat(stream(5, 576, 1000), stream(7, 576, 1200)))
	f.Add(slices.Concat(stream(5, 576, 1000), id3v2(40), stream(7, 576, 1200), id3v1()))
	f.Add(slices.Concat(stream(5, 576, 1000), frames(4)))
	f.Add(slices.Concat(frames(3)[:2*frameLen+100], id3v1()))
	// A joined stream whose count no file could hold.
	f.Add(slices.Concat(stream(5, 576, 1000), streamCounting(7, 0xFFFFFFF0, 576, 1200)))
	// A header that states no count, with a stream met behind it, and one met
	// behind frames with no header; streams too short for their own trims.
	f.Add(slices.Concat(noCountFrame(576, 1000), frames(3), stream(4, 576, 1200)))
	f.Add(slices.Concat(frames(4), stream(5, 576, 2000)))
	f.Add(slices.Concat(stream(1, 576, 1000), stream(0, 576, 1000), stream(2, 4095, 4095)))
	// Free-format runs: padded, a damaged header among them, joined behind
	// frames that state their rate and behind frames of another length.
	f.Add(freeFrames(8, 400, 2, 5))
	broken := freeFrames(8, 400)
	broken[800] = 0
	f.Add(broken)
	f.Add(slices.Concat(frames(2), freeFrames(5, 300)))
	f.Add(slices.Concat(freeFrames(4, 400), freeFrames(5, 300), id3v1()))
	// A counted pair cut just behind the second stream's metadata frame, and
	// inside its first audio frame.
	f.Add(slices.Concat(stream(5, 576, 1000), stream(7, 576, 1200)[:frameLen]))
	f.Add(slices.Concat(stream(5, 576, 1000), stream(7, 576, 1200)[:frameLen+200]))
	// Tags between streams whose sizes claim frames behind their own, over a
	// metadata frame and over plain ones; behind an ID3v1 tag; and tags that
	// reach the end of the data with frames past theirs or inside one.
	tit := title()
	f.Add(slices.Concat(stream(5, 576, 1000), tagOf(3, tit, len(tit)+3*frameLen+1), stream(7, 576, 1200)))
	f.Add(slices.Concat(frames(4), tagOf(3, tit, len(tit)+3*frameLen), frames(5)))
	f.Add(slices.Concat(stream(5, 576, 1000), id3v1(), id3v2(40), stream(3, 576, 1200)))
	past := slices.Concat(tit, frames(3))
	f.Add(slices.Concat(stream(4, 576, 1000), tagOf(3, past, len(past))))
	inside := privOf(frames(3))
	f.Add(slices.Concat(frames(4), tagOf(3, inside, len(inside))))
	// A v2.4 frame size that reads two ways, over frames of the stream.
	body := slices.Concat(make([]byte, v24Safe), xingFrame(0, false, 0, 0), frames(127))
	two := tagFrame("TXXX", v24Sizes, body)
	f.Add(slices.Concat(frames(3), tagOf(4, two, len(two)+3*frameLen), frames(5)))
	f.Fuzz(func(t *testing.T, data []byte) {
		// As a wrapped run, and as the bare stream an owner peels and
		// follows through joins.
		fuzzWalk(t, data, (*walkOpts).options)
		fuzzWalk(t, data, (*walkOpts).bare)
		fuzzPackets(t, data)
	})
}

// fuzzPackets reads a bare run's packets and holds them to the timeline the
// trims leave: each starts where the one before it ends less its trims, which
// lie inside it, a walk settles the length a read delivers, and a seek lands on
// a packet that starts where it says. The settled track is free-format exactly
// where a packet is.
func fuzzPackets(t *testing.T, data []byte) {
	var o walkOpts
	w := New(container.BytesSource(data), int64(len(data)), o.bare())
	if _, _, err := w.Begin(0); err != nil {
		return
	}
	r := w.Reader()
	var pkt container.Packet
	var next, durs, n int64
	free := false
	for i := 0; ; i++ {
		err := r.ReadPacket(&pkt)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("a tolerant read failed at packet %d: %v", i, err)
		}
		if pkt.PTS != next || pkt.Skip < 0 || pkt.Padding < 0 || pkt.Skip+pkt.Padding > pkt.Dur {
			t.Fatalf("packet %d at %d trims %d/%d of %d; want it at %d with its trims inside it", i, pkt.PTS, pkt.Skip, pkt.Padding, pkt.Dur, next)
		}
		next, durs = pkt.PTS+pkt.Dur-pkt.Skip-pkt.Padding, durs+pkt.Dur
		free, n = free || mp3.FreeFormatHead(pkt.Data), n+1
	}
	tr := w.Stated()
	want := readLength(tr, next)
	if err := r.SettleLength(&tr); err != nil {
		t.Fatal(err)
	}
	if tr.Samples != want || tr.MidPadding < 0 || !tr.MidTrimsComplete() && len(tr.MidTrims) < maxMidTrims {
		t.Fatalf("settled %d samples, padding %d, %d inside at %v; a read delivers %d (packets of %d samples, %d left by their trims)",
			tr.Samples, tr.Padding, tr.MidPadding, tr.MidTrims, want, durs, next)
	}
	if tr.FreeFormat != free && n > 0 {
		t.Fatalf("the settled track says free format %v of %d packets, of which a free-format one was read: %v", tr.FreeFormat, n, free)
	}
	for _, target := range []int64{0, 1000, next / 2, next - 1, next + 1000} {
		landed, err := r.SeekSample(context.Background(), target)
		if err != nil {
			t.Fatalf("a seek to %d on a finished walk: %v", target, err)
		}
		if err := r.ReadPacket(&pkt); err == nil && pkt.PTS != landed {
			t.Fatalf("a seek to %d landed at %d and read a packet at %d", target, landed, pkt.PTS)
		}
		if landed > max(target, 0) {
			t.Fatalf("a seek to %d landed past it, at %d", target, landed)
		}
	}
}

func fuzzWalk(t *testing.T, data []byte, options func(*walkOpts) Options) {
	var o walkOpts
	w := New(container.BytesSource(data), int64(len(data)), options(&o))
	if _, _, err := w.Begin(0); err != nil {
		return
	}
	if err := w.Complete(context.Background()); err != nil {
		t.Fatalf("a tolerant Complete failed: %v", err)
	}
	if !w.Done() {
		t.Fatal("not Done after Complete")
	}
	found := len(o.msgs)
	if err := w.Complete(context.Background()); err != nil || len(o.msgs) != found {
		t.Fatalf("a second Complete returned %v and reported %d more findings", err, len(o.msgs)-found)
	}
	ref := w.Header()
	for n := int64(0); ; n++ {
		fr, err := w.Frame(n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Frame(%d) after Complete: %v", n, err)
		}
		// A free-format frame is as long as its stream's length, which lies
		// in the bounds the search keeps: no frame under the smallest
		// compliant one, none past the 640 kbit/s one.
		size := fr.Header.Size()
		if fr.Header.Bitrate == 0 {
			free := w.freeAt(n)
			if free < minFrameLen || free > int64(mp3.FreeSpan(fr.Header)/5) {
				t.Fatalf("Frame(%d) is of the free format at a length of %d", n, free)
			}
			size = fr.Header.SizeWith(int(free))
		}
		if len(fr.Data) != size || !ref.Kin(fr.Header) {
			t.Fatalf("Frame(%d) is %d bytes for a %d-byte header, kin %v", n, len(fr.Data), size, ref.Kin(fr.Header))
		}
	}
	// The strict half: a refusing hook stops at the first finding, and
	// only where there was one.
	strict := walkOpts{fail: errors.New("strict")}
	ws := New(container.BytesSource(data), int64(len(data)), options(&strict))
	if _, _, err := ws.Begin(0); err != nil {
		return
	}
	if err := ws.Complete(context.Background()); (err != nil) != (found > 0) {
		t.Fatalf("strict Complete returned %v where the tolerant walk found %d things", err, found)
	}
}

// readLength is what a read of a track whose open stated opened delivers from
// packets whose trims leave end samples, as format.Media reads them: the
// Delay comes off the front, and a decode stops at the length the open stated
// where it signals a trim or calls that length exact.
func readLength(opened container.Track, end int64) int64 {
	got := max(end-opened.Delay, 0)
	if !opened.SamplesAdvisory && (opened.SamplesExact || opened.Delay > 0 || opened.Padding > 0) && opened.Samples >= 0 {
		got = min(got, opened.Samples)
	}
	return got
}
