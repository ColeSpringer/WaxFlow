package mka

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// faultingSource serves reads until from, then fails every read of at most
// small bytes: the element headers, while the block bodies still arrive.
type faultingSource struct {
	src   container.Source
	from  int64
	small int
}

func (s *faultingSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= s.from && len(p) <= s.small {
		return 0, errors.New("disk fault")
	}
	return s.src.ReadAt(p, off)
}

func (s *faultingSource) Size() int64 { return s.src.Size() }

// TestAReadFaultIsNotDamage: a source that fails an element header read is
// unreadable, not a damaged file that ends there. The walk fails and settles
// nothing, and a read fails rather than ending early.
func TestAReadFaultIsNotDamage(t *testing.T) {
	p := BuildMidPadding(t)
	src := &faultingSource{src: container.BytesSource(p.File), from: int64(len(p.File)) / 2, small: 12}
	d, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Walk(t.Context()); !errors.Is(err, waxerr.ErrSourceUnreadable) {
		t.Fatalf("Walk over a faulting source = %v, want source-unreadable", err)
	}
	if d.Walked() {
		t.Error("a walk stopped by a read fault reports Walked")
	}
	if tr := d.Tracks()[0]; tr.SamplesExact {
		t.Errorf("a walk stopped by a read fault settled %d samples as exact", tr.Samples)
	}

	rd, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	var pkt container.Packet
	for {
		err := rd.ReadPacket(&pkt)
		if err == io.EOF {
			t.Fatal("a read over a faulting source ended with a clean EOF")
		}
		if err != nil {
			if !errors.Is(err, waxerr.ErrSourceUnreadable) {
				t.Fatalf("the read failed with %v, want source-unreadable", err)
			}
			break
		}
	}
}

// otherTrack returns p's file with every block moved to track 5, so the
// selected track has no blocks and a walk skips every element it meets.
func otherTrack(t *testing.T, p MidPadding) []byte {
	t.Helper()
	offs := simpleBlockOffsets(t, p.File)
	file := append([]byte(nil), p.File...)
	for _, off := range offs {
		if file[off] != 0x81 {
			t.Fatalf("block at %d carries track vint %#x, want 0x81", off, file[off])
		}
		file[off] = 0x85
	}
	return file
}

// TestWalkStopsBetweenOtherTracksBlocks: the context is read per element, not
// per selected-track block, so a walk over a stream whose blocks all belong to
// another track stops within an element of the cancel.
func TestWalkStopsBetweenOtherTracksBlocks(t *testing.T) {
	file := otherTrack(t, BuildMidPadding(t))
	src := &testutil.CountingSource{Src: container.BytesSource(file)}
	d, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	opened := src.Reads
	if err := d.Walk(testutil.CancelAfterChecks(t, 3)); waxerr.CodeOf(err) != waxerr.CodeCanceled {
		t.Fatalf("Walk = %v, want canceled", err)
	}
	if n := src.Reads - opened; n > 6 {
		t.Errorf("a walk canceled on its third check read %d times, want two elements' worth at most", n)
	}
	if err := d.Walk(t.Context()); err != nil || !d.Walked() {
		t.Fatalf("Walk after the cancel = %v, Walked %v", err, d.Walked())
	}
}

// TestSeeksAgreeAfterAFailedFullWalk: a full walk the file's own damage
// stopped is kept. Under Strict every seek refuses with it, the one that ran
// the walk included; tolerant, every seek lands on what the walk indexed. Two
// identical seeks answer alike either way, and Walk reports the failure.
func TestSeeksAgreeAfterAFailedFullWalk(t *testing.T) {
	p := BuildMidPadding(t)
	file := damageBlocks(t, p.File, 250)
	target := p.PTS(400)

	strict, err := NewDemuxer(container.BytesSource(file), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err1 := strict.SeekSample(t.Context(), 0, target)
	_, err2 := strict.SeekSample(t.Context(), 0, target)
	if !errors.Is(err1, waxerr.ErrMalformedInput) || err2 == nil || err2.Error() != err1.Error() {
		t.Errorf("two strict seeks to %d over a refused walk gave %v and %v, want the refusal twice", target, err1, err2)
	}
	if err := strict.Walk(t.Context()); !errors.Is(err, waxerr.ErrMalformedInput) {
		t.Errorf("Walk after the refusing seeks = %v, want the refusal", err)
	}

	src := &testutil.CountingSource{Src: container.BytesSource(file)}
	tolerant, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err1 := tolerant.SeekSample(t.Context(), 0, target)
	reads := src.Reads
	second, err2 := tolerant.SeekSample(t.Context(), 0, target)
	if err1 != nil || err2 != nil || first != second {
		t.Errorf("two tolerant seeks to %d gave (%d, %v) and (%d, %v)", target, first, err1, second, err2)
	}
	if src.Reads-reads > 4 {
		t.Errorf("the second tolerant seek read %d times; the walk finished once", src.Reads-reads)
	}
}

// flakyHeaders fails every element header read while armed, which fails the
// walk as source-unreadable; disarmed, every read serves.
type flakyHeaders struct {
	src   container.Source
	armed bool
}

func (s *flakyHeaders) ReadAt(p []byte, off int64) (int, error) {
	if s.armed && len(p) <= 12 {
		return 0, errors.New("disk fault")
	}
	return s.src.ReadAt(p, off)
}

func (s *flakyHeaders) Size() int64 { return s.src.Size() }

// TestATransientFaultDoesNotLatchTheWalk: a seek whose walk a read fault
// stopped fails with it, since a landing short of the target would have the
// caller decode all that lies between. The next seek or Walk tries again and
// succeeds once the source serves; only the file's own faults are kept.
func TestATransientFaultDoesNotLatchTheWalk(t *testing.T) {
	p := BuildMidPadding(t)
	fresh, err := NewDemuxer(container.BytesSource(p.File), nil)
	if err != nil {
		t.Fatal(err)
	}
	target := p.PTS(400)
	want, err := fresh.SeekSample(t.Context(), 0, target)
	if err != nil {
		t.Fatal(err)
	}
	src := &flakyHeaders{src: container.BytesSource(p.File)}
	d, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	src.armed = true
	if at, err := d.SeekSample(t.Context(), 0, target); !errors.Is(err, waxerr.ErrSourceUnreadable) {
		t.Fatalf("a seek over a faulting source = %d, %v; want source-unreadable", at, err)
	}
	if d.walked {
		t.Fatal("the walk finished through a faulting source")
	}
	src.armed = false
	if got, err := d.SeekSample(t.Context(), 0, target); err != nil || got != want {
		t.Errorf("the seek after the source recovered landed at %d (%v), a fresh demuxer at %d: the walk was not tried again", got, err, want)
	}
	if err := d.Walk(t.Context()); err != nil || !d.walked {
		t.Errorf("the walk after the source recovered did not finish: %v", err)
	}
}

// lacedVorbis is a Vorbis file whose blocks lace lace packets each.
func lacedVorbis(t *testing.T, lace int) []byte {
	t.Helper()
	const blocks = 6 // a cluster
	track, packets, tr := vorbisPackets(t, 8000, VorbisSeekSamples)
	whole := muxToBytes(t, track, nil, packets, tr)
	body, dataOff, _ := segment(t, whole)
	out := slices.Clone(whole[:dataOff])
	for off := 0; off < len(body); {
		id, _, end := readElemAt(t, body, off)
		if id != idCluster {
			out = append(out, body[off:end]...)
		}
		off = end
	}
	for c := 0; len(packets) > 0; c++ {
		cluster := appendUint(nil, idTimestamp, uint64(c*1000))
		for b := 0; b < blocks && len(packets) > 0; b++ {
			var frames [][]byte
			for _, p := range packets[:min(lace, len(packets))] {
				frames = append(frames, p.Data)
			}
			packets = packets[len(frames):]
			cluster = appendElement(cluster, idSimpleBlock, xiphLaced(int16(b*100), frames, true))
		}
		out = appendElement(out, idCluster, cluster)
	}
	return out
}

// TestAFailedReadCostsTheCallItStops: a source that fails one read, whichever
// of a seek, the reads behind it and a walk makes it, stops that call and no
// more. The seek after it lands, and reads and walks on, as if none had failed,
// and the file is not called damaged for it.
func TestAFailedReadCostsTheCallItStops(t *testing.T) {
	film, _ := movie{clusters: 8, pictures: 4, size: 40_000}.file()
	for _, tc := range []struct {
		name  string
		file  []byte
		reads int // the least a pass makes
	}{
		{"a movie", film, 20},
		{"laced Vorbis", lacedVorbis(t, 12), 6},
		{"a trim mid-file", BuildMidPadding(t).File, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := func(src container.Source) *Demuxer {
				d, err := NewDemuxer(src, nil)
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			settled := open(container.BytesSource(tc.file))
			if err := settled.Walk(t.Context()); err != nil {
				t.Fatal(err)
			}
			target := settled.Tracks()[0].Samples * 3 / 4

			// pass seeks, reads to the end and walks, and tells what it was given.
			pass := func(d *Demuxer, failed func() bool) (string, error) {
				landed, err := d.SeekSample(t.Context(), 0, target)
				if err != nil {
					return "", err
				}
				if failed() {
					t.Errorf("a seek with a read that failed landed at %d", landed)
				}
				h, n := fnv.New64a(), 0
				for pkt := (container.Packet{}); ; n++ {
					if err := d.ReadPacket(&pkt); err == io.EOF {
						break
					} else if err != nil {
						return "", err
					}
					fmt.Fprintln(h, pkt.PTS, pkt.Dur, pkt.Padding, pkt.Data)
				}
				if err := d.Walk(t.Context()); err != nil {
					return "", err
				}
				tr := d.Tracks()[0]
				return fmt.Sprintf("landed at %d, read %d packets (%x), settled %d samples, padding %d, trims %v",
					landed, n, h.Sum64(), tr.Samples, tr.Padding, tr.MidTrims), nil
			}
			never := func() bool { return false }
			want, err := pass(open(container.BytesSource(tc.file)), never)
			if err != nil {
				t.Fatal(err)
			}
			for n := 0; ; n++ {
				src := &testutil.FailingRead{Source: container.BytesSource(tc.file), N: -1}
				d := open(src)
				src.N = n
				if _, err := pass(d, func() bool { return src.Failed }); err != nil && waxerr.CodeOf(err) != waxerr.CodeSourceUnreadable {
					t.Errorf("read %d failing stopped the pass with %v", n, err)
				}
				if !src.Failed {
					if n < tc.reads {
						t.Fatalf("a pass made %d reads, want %d for this to try enough of them", n, tc.reads)
					}
					return
				}
				if got, err := pass(d, never); err != nil || got != want {
					t.Errorf("behind read %d, which failed, a pass %s (%v)\nwant %s", n, got, err, want)
				}
				if d.DamageCount() != 0 {
					t.Errorf("read %d failing left damage: %v", n, d.Warnings())
				}
			}
		})
	}
}

// TestAFailedReadIsNoEnd: whichever read of a file fails, the packet that asked
// for it is not lost behind the end of the stream when it is read again. The
// packets are larger than the read-ahead, so the last one takes its own read.
func TestAFailedReadIsNoEnd(t *testing.T) {
	const packets, frames = 6, 20_000
	f := audio.Format{Rate: 96000, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 32}
	var pkts []codec.Packet
	for i := range packets {
		pkts = append(pkts, codec.Packet{Data: make([]byte, frames*8), PTS: int64(i * frames), Dur: frames, Sync: true})
	}
	file := muxToBytes(t, container.Track{Codec: codec.PCM, Fmt: f, Samples: packets * frames, Default: true}, nil, pkts,
		codec.Trailer{Samples: packets * frames})
	for n := 0; ; n++ {
		src := &testutil.FailingRead{Source: container.BytesSource(file), N: -1}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		src.N = n
		got := 0
		var pkt container.Packet
		for err = d.ReadPacket(&pkt); err == nil; err = d.ReadPacket(&pkt) {
			got++
		}
		if !src.Failed {
			if got != packets || n < packets {
				t.Fatalf("%d packets in %d reads, want %d and a read each at least", got, n, packets)
			}
			return
		}
		if err = d.ReadPacket(&pkt); err == io.EOF && got < packets {
			t.Errorf("behind read %d, which failed, the stream ends at packet %d of %d", n, got, packets)
		}
	}
}

// TestADeadContextStopsNoSeekThatWalksNothing: a seek to 0, which lands on
// the first cluster without a walk, lands whatever its context says.
func TestADeadContextStopsNoSeekThatWalksNothing(t *testing.T) {
	p := BuildMidPadding(t)
	d, err := NewDemuxer(container.BytesSource(p.File), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if landed, err := d.SeekSample(ctx, 0, 0); err != nil || landed != 0 {
		t.Errorf("a seek to 0 under an ended context = %d, %v; want 0 and nil, since nothing walks", landed, err)
	}
}
