package waxflow_test

// A WavPack source whose blocks have a damaged marker or size, through the
// engine: a span, a copy and HLS segments deliver every sample the blocks
// hold, each at its own place, and a block read past damage that does not
// decode is silence where it lies.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/container/wv"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

// A named stream's first channel holds each sample's own index plus one, so
// a decode says which samples arrived; silence (0) names none.
const (
	wvNamedBlocks = 20
	wvNamedBlock  = 1500
	wvNamedTotal  = wvNamedBlocks * wvNamedBlock
)

// wvNamed is a named WavPack stream as the engine's muxer writes it, its
// total stated or, with total false, the escape, and its block starts.
func wvNamed(t *testing.T, total bool) ([]byte, []int) {
	t.Helper()
	f := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	enc, err := wavpack.NewEncoder(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var dst testutil.MemWriteSeeker
	m := wv.NewMuxer(&dst, nil)
	if err := m.Begin([]container.Track{{Codec: codec.WavPack, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: wvNamedTotal, Default: true}}); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	buf := audio.Get(f, wvNamedBlock)
	defer audio.Put(buf)
	for k := range wvNamedBlocks {
		buf.N = wvNamedBlock
		l, r := buf.ChanI(0), buf.ChanI(1)
		for i := range wvNamedBlock {
			l[i], r[i] = int32(k*wvNamedBlock+i+1), int32(rng.IntN(1<<16)-1<<15)
		}
		if err := enc.Encode(buf, func(p codec.Packet) error {
			return m.WritePacket(container.Packet{Packet: codec.Packet{Data: p.Data, PTS: p.PTS, Dur: p.Dur, Sync: true}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.End(codec.Trailer{Samples: wvNamedTotal}); err != nil {
		t.Fatal(err)
	}
	raw := dst.Buf
	starts := testutil.WavPackBlockStarts(t, raw)
	if !total {
		if err := wavpack.SetTotalSamples(raw[:starts[1]], -1); err != nil {
			t.Fatal(err)
		}
	}
	return raw, starts
}

// wvDamage is one damage done to a named stream: the bytes, and the source
// the engine reads, behind a tag where tagged.
type wvDamage struct {
	name    string
	tagged  bool
	silence int64 // the samples a block that does not decode leaves silent
	make    func(raw []byte, s []int) []byte
}

func wvDamages() []wvDamage {
	marked := func(raw []byte, off int) []byte {
		out := bytes.Clone(raw)
		copy(out[off:], "xxxx")
		return out
	}
	sized := func(raw []byte, off, n int) []byte {
		out := bytes.Clone(raw)
		binary.LittleEndian.PutUint32(out[off+4:], uint32(n-8))
		return out
	}
	flipped := func(raw []byte, off int) []byte {
		out := bytes.Clone(raw)
		for i := off + 200; i < off+260; i++ {
			out[i] ^= 0xff
		}
		return out
	}
	const k, last = 5, wvNamedBlocks - 1
	return []wvDamage{
		{"marker", false, 0, func(raw []byte, s []int) []byte { return marked(raw, s[k]) }},
		{"size-long", false, 0, func(raw []byte, s []int) []byte { return sized(raw, s[k], s[k+3]+100-s[k]) }},
		{"size-short", false, 0, func(raw []byte, s []int) []byte { return sized(raw, s[k], 100) }},
		{"last-marker", false, 0, func(raw []byte, s []int) []byte { return marked(raw, s[last]) }},
		{"first-marker-behind-a-tag", true, 0, func(raw []byte, s []int) []byte { return marked(raw, 0) }},
		{"size-short-flipped", false, wvNamedBlock, func(raw []byte, s []int) []byte { return flipped(sized(raw, s[k], 100), s[k]) }},
	}
}

// wvSource is the bytes the engine reads for d over raw.
func wvSource(t *testing.T, d wvDamage, raw []byte, s []int) []byte {
	b := d.make(raw, s)
	if d.tagged {
		tag := make([]byte, 10)
		copy(tag, "ID3\x03")
		b = append(tag, b...)
	}
	return b
}

// namedRuns names the samples in the first channel of chunks read from
// next: runs of indexes and silence, "?" for any other value.
func namedRuns(t *testing.T, f audio.Format, next func(*audio.Buffer) error) (string, error) {
	t.Helper()
	var runs []string
	var from, at, zeros int64 = -1, -1, 0
	flush := func() {
		if from >= 0 {
			runs = append(runs, fmt.Sprintf("%d-%d", from, at-1))
			from = -1
		}
		if zeros > 0 {
			runs = append(runs, fmt.Sprintf("silence %d", zeros))
			zeros = 0
		}
	}
	for {
		buf := audio.Get(f, audio.StandardChunk)
		err := next(buf)
		for _, v := range buf.ChanI(0)[:buf.N] {
			switch g := int64(v) - 1; {
			case v == 0:
				if from >= 0 {
					flush()
				}
				zeros++
			case v < 0 || v > wvNamedTotal:
				flush()
				runs = append(runs, "?")
			case from >= 0 && g == at:
				at++
			default:
				flush()
				from, at = g, g+1
			}
		}
		audio.Put(buf)
		if err != nil {
			flush()
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return strings.Join(runs, " "), err
		}
	}
}

// wvWant is what every path delivers from a span [from, to) of d's stream.
func wvWant(d wvDamage, from, to int64) string {
	const k = 5
	if d.silence == 0 {
		return fmt.Sprintf("%d-%d", from, to-1)
	}
	hole, end := int64(k*wvNamedBlock), int64(k*wvNamedBlock)+d.silence
	var runs []string
	if from < hole {
		runs = append(runs, fmt.Sprintf("%d-%d", from, min(hole, to)-1))
	}
	if to > hole && from < end {
		runs = append(runs, fmt.Sprintf("silence %d", min(end, to)-max(from, hole)))
	}
	if to > end {
		runs = append(runs, fmt.Sprintf("%d-%d", max(from, end), to-1))
	}
	return strings.Join(runs, " ")
}

// TestWavPackDamageThroughTheEngine holds a span, a copy and HLS segments,
// from the start and from a later segment, to deliver every sample of a
// stream whose blocks are read past damage, at its own place.
func TestWavPackDamageThroughTheEngine(t *testing.T) {
	ctx := context.Background()
	e := waxflow.New()
	for _, total := range []bool{true, false} {
		raw, starts := wvNamed(t, total)
		for _, d := range wvDamages() {
			name := fmt.Sprintf("%s total=%v", d.name, total)
			src := wvSource(t, d, raw, starts)
			open := func() format.Media {
				med, err := format.Open(container.BytesSource(src), "wavpack", nil)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				return med
			}

			// A span inside the stream, across the damaged block.
			med := open()
			sl, err := waxflow.Slice(med, 6000, 12000)
			if err != nil {
				t.Fatalf("%s: Slice: %v", name, err)
			}
			got, err := namedRuns(t, sl.Info().Default().Fmt, sl.ReadChunk)
			sl.Close()
			if want := wvWant(d, 6000, 12000); got != want || err != nil {
				t.Errorf("%s: a span of [6000, 12000) delivered %q (%v), want %q", name, got, err, want)
			}

			// A copy writes the blocks as read, so it reads back whole: its
			// one damage is the hole a block that does not decode leaves.
			var dst testutil.MemWriteSeeker
			base := len(src) - len(d.make(raw, starts)) // where the stream sits behind a tag
			dm, err := wv.NewDemuxer(container.BytesSource(src[base:]), &container.DemuxerOptions{Base: int64(base)})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			res, err := e.RemuxDemuxer(ctx, dm, dm.Tracks()[0], &dst, waxflow.TranscodeOptions{Format: "wavpack"})
			if err != nil {
				t.Fatalf("%s: the copy failed: %v", name, err)
			}
			cp, err := format.Open(container.BytesSource(dst.Buf), "wavpack", nil)
			if err != nil {
				t.Fatalf("%s: the copy does not open: %v", name, err)
			}
			got, err = namedRuns(t, cp.Info().Default().Fmt, cp.ReadChunk)
			info := cp.Info()
			cp.Close()
			holes := 0
			if d.silence > 0 {
				holes = 1
			}
			if want := wvWant(d, 0, wvNamedTotal); got != want || err != nil || res.LostSamples != d.silence || info.Damage != holes {
				t.Errorf("%s: the copy holds %q (%v), lost %d, %d damage; want %q, lost %d, %d damage",
					name, got, err, res.LostSamples, info.Damage, want, d.silence, holes)
			}

			// HLS: FLAC segments from the start and from the third.
			opts := waxflow.TranscodeOptions{Format: "flac"}
			plan, err := e.PlanSegments(med.Info().Default(), opts, 0.1)
			med.Close()
			if err != nil {
				t.Fatalf("%s: PlanSegments: %v", name, err)
			}
			init, err := e.InitSegment(plan, opts)
			if err != nil {
				t.Fatalf("%s: InitSegment: %v", name, err)
			}
			for _, start := range []int64{0, 2} {
				var fmp4 []byte
				fmp4 = append(fmp4, init...)
				if _, err := e.TranscodeSegments(ctx, container.BytesSource(src), "wavpack", opts,
					waxflow.SegmentedOptions{SegmentSamples: plan.SegmentSamples, StartSegment: start},
					func(s mp4.Segment) error { fmp4 = append(fmp4, s.Data...); return nil }); err != nil {
					t.Fatalf("%s: segments from %d: %v", name, start, err)
				}
				seg, err := format.Open(container.BytesSource(fmp4), "mp4", nil)
				if err != nil {
					t.Fatalf("%s: the segments from %d do not open: %v", name, start, err)
				}
				got, err := namedRuns(t, seg.Info().Default().Fmt, seg.ReadChunk)
				seg.Close()
				from := start * int64(plan.SegmentSamples)
				if want := wvWant(d, from, wvNamedTotal); got != want || err != nil {
					t.Errorf("%s: segments from %d deliver %q (%v), want %q", name, start, got, err, want)
				}
			}
		}
	}
}

// TestWavPackCopyOfAMendedBlockReadsBackWhole: a block whose marker and size
// are damaged, an odd count of bytes that are no block behind it, is copied
// as a block whose stated size a reader takes, so the copy reads back with no
// damage and every sample in place.
func TestWavPackCopyOfAMendedBlockReadsBackWhole(t *testing.T) {
	raw, starts := wvNamed(t, true)
	const k = 5
	for _, gap := range []int{1, 3, 5} {
		damaged := bytes.Clone(raw)
		copy(damaged[starts[k]:], "xxxx")
		binary.LittleEndian.PutUint32(damaged[starts[k]+4:], 0x7777)
		damaged = slices.Concat(damaged[:starts[k+1]], bytes.Repeat([]byte{1}, gap), damaged[starts[k+1]:])
		d, err := wv.NewDemuxer(container.BytesSource(damaged), nil)
		if err != nil {
			t.Fatal(err)
		}
		var dst testutil.MemWriteSeeker
		if _, err := waxflow.New().RemuxDemuxer(context.Background(), d, d.Tracks()[0], &dst, waxflow.TranscodeOptions{Format: "wavpack"}); err != nil {
			t.Fatalf("%d bytes behind it: the copy failed: %v", gap, err)
		}
		cp, err := format.Open(container.BytesSource(dst.Buf), "wavpack", nil)
		if err != nil {
			t.Fatalf("%d bytes behind it: the copy does not open: %v", gap, err)
		}
		got, err := namedRuns(t, cp.Info().Default().Fmt, cp.ReadChunk)
		info := cp.Info()
		cp.Close()
		if want := fmt.Sprintf("0-%d", wvNamedTotal-1); got != want || err != nil || info.Damage != 0 {
			t.Errorf("%d bytes behind it: the copy holds %q (%v) with %d damage %v, want %q and none",
				gap, got, err, info.Damage, info.Warnings, want)
		}
	}
}
