package format

import (
	"context"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
)

const trimFrame = 100

// trimDemux is a run of packets of trimFrame samples, packet i trimmed by
// trims[i] (its Skip, then its Padding), stamped on the timeline the trims
// leave, and landing a seek on the last packet that starts at or before it.
type trimDemux struct {
	trims  [][2]int64
	pts    []int64
	cursor int
}

func newTrimDemux(trims [][2]int64) *trimDemux {
	d := &trimDemux{trims: trims}
	var pts int64
	for _, tr := range trims {
		d.pts = append(d.pts, pts)
		pts += trimFrame - tr[0] - tr[1]
	}
	return d
}

func (d *trimDemux) Tracks() []container.Track { return []container.Track{historyTrack} }

func (d *trimDemux) ReadPacket(p *container.Packet) error {
	if d.cursor >= len(d.trims) {
		return io.EOF
	}
	i := d.cursor
	*p = container.Packet{Skip: d.trims[i][0], Padding: d.trims[i][1],
		Packet: codec.Packet{Data: []byte{byte(i)}, PTS: d.pts[i], Dur: trimFrame, Sync: true}}
	d.cursor++
	return nil
}

func (d *trimDemux) SeekSample(_ context.Context, _ int, sample int64) (int64, error) {
	i := 0
	for i+1 < len(d.pts) && d.pts[i+1] <= sample {
		i++
	}
	d.cursor = i
	return d.pts[i], nil
}

// indexDecoder emits packet i's frame as its raw sample numbers, i*trimFrame
// up, so a read shows exactly which samples a trim took.
type indexDecoder struct{ out *audio.Buffer }

func (d *indexDecoder) Decode(pkt []byte, emit func(*audio.Buffer) error) error {
	if d.out == nil {
		d.out = audio.Get(historyTrack.Fmt, trimFrame)
	}
	d.out.N = trimFrame
	for j := range trimFrame {
		d.out.ChanF(0)[j] = float32(int(pkt[0])*trimFrame + j)
	}
	return emit(d.out)
}

func (d *indexDecoder) Drain(func(*audio.Buffer) error) error { return nil }
func (d *indexDecoder) Reset()                                {}

// TestAFrontTrimDropsTheHeadOfItsPacket: a packet's Skip comes off the front
// of its output as its Padding comes off the back, wherever a chunk boundary
// splits that output between the read's buffer and the carry, and a seek on
// the timeline the trims leave lands on the sample it names. The run holds a
// packet trimmed at both ends, a run of trims across packets, and a packet
// trimmed whole between them, the shape a joint of two MP3 files makes.
func TestAFrontTrimDropsTheHeadOfItsPacket(t *testing.T) {
	trims := [][2]int64{{0, 0}, {0, 30}, {0, 100}, {45, 0}, {0, 0}, {10, 20}, {0, 0}, {99, 0}, {0, 0}}
	var want []float32
	for i, tr := range trims {
		for j := tr[0]; j < trimFrame-tr[1]; j++ {
			want = append(want, float32(int64(i)*trimFrame+j))
		}
	}
	open := func() *media {
		d := newTrimDemux(trims)
		m := &media{info: &Info{Tracks: []container.Track{historyTrack}}, demux: d, seeker: d,
			track: historyTrack, decoder: &indexDecoder{}, rawEnd: -1}
		m.stashFn = m.stash
		return m
	}
	for _, n := range []int{1, 7, 45, 60, 100, 133, 1000} {
		got, err := readAll(t, open(), n)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("chunks of %d: read %v, want %v", n, got, want)
		}
	}
	for target := range int64(len(want)) {
		m := open()
		landed, err := m.SeekSample(context.Background(), target)
		if err != nil || landed != target {
			t.Fatalf("a seek to %d landed at %d: %v", target, landed, err)
		}
		got, err := readAll(t, m, 37)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want[target:]) {
			t.Fatalf("a read behind a seek to %d delivered %v, want %v", target, got, want[target:])
		}
	}
}
