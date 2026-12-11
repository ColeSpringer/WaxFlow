package ogg

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

// The liquidsoap fixtures come from liquidsoap 2.4.0's %opus encoder, which
// ends every stream with a page that completes no packet and states a
// granule one past the samples its packets hold:
//
//   - liquidsoap-reopen.opus: one file of an output.file(%opus,
//     reopen_on_metadata=...) archive, 0.45 s of a 48 kHz stereo sine;
//   - liquidsoap-chain.opus: output.file(%opus) over a sequence of three
//     short sines, a chain whose first link holds no audio;
//   - liquidsoap-rip.opus: the first 25000 bytes curl read from an Icecast
//     mount liquidsoap fed with output.icecast(%opus) over a playlist of
//     those sines, its last link cut mid-page.
//
// opusdec and ffmpeg play 23040, 59520 and 65280 samples of them.
var bareEndFixtures = []struct {
	name   string
	chain  bool
	cut    bool
	played int64
}{
	{"liquidsoap-reopen.opus", false, false, 23040},
	{"liquidsoap-chain.opus", true, false, 59520},
	{"liquidsoap-rip.opus", true, true, 65280},
}

// delivered is what a read of d delivers past its front trim.
func delivered(t testing.TB, d *Demuxer) int64 {
	t.Helper()
	pkts, err := readEvery(d)
	if err != io.EOF {
		t.Fatalf("the read ended %v", err)
	}
	var n int64
	for _, p := range pkts {
		n += p.Lost + p.Dur - p.Skip - p.Padding
	}
	return max(n-d.Tracks()[0].Delay, 0)
}

// TestABareEndPageAddsNoSamples: a last page that completes no packet ends
// the stream where the page in front of it does, whatever granule it
// states, so the exact length a stream declares, alone or as a link of a
// chain, is what a read of it delivers and what the reference decoders
// play.
func TestABareEndPageAddsNoSamples(t *testing.T) {
	for _, fx := range bareEndFixtures {
		t.Run(fx.name, func(t *testing.T) {
			raw := fixtureLocal(t, fx.name)
			for _, strict := range []bool{false, true} {
				if strict && fx.cut {
					continue // the cut last link is damage
				}
				d := open(t, raw, strict)
				if fx.chain {
					walk(t, d)
				}
				tr := d.Tracks()[0]
				if !tr.SamplesExact || tr.Samples != fx.played {
					t.Fatalf("strict %v: declared %d (exact %v), the reference plays %d", strict, tr.Samples, tr.SamplesExact, fx.played)
				}
				if n := delivered(t, d); n != tr.Samples {
					t.Fatalf("strict %v: declared %d, a read delivers %d", strict, tr.Samples, n)
				}
			}
			if fx.cut {
				raw = raw[:16292] // the links whole in front of the cut one
			}
			for i, part := range links(t, raw) {
				d, err := NewDemuxer(container.BytesSource(part), nil)
				if err != nil {
					t.Fatalf("link %d alone: %v", i, err)
				}
				tr := d.Tracks()[0]
				if n := delivered(t, d); tr.SamplesExact && tr.Samples != n {
					t.Fatalf("link %d alone declares %d, a read delivers %d", i, tr.Samples, n)
				}
			}
			if testutil.HaveFFmpeg(t) {
				ch := int64(open(t, raw, false).Tracks()[0].Fmt.Channels)
				if n := int64(len(testutil.FFmpegDecodeF32(t, filepath.Join("testdata", fx.name)))) / ch; n != fx.played {
					t.Fatalf("ffmpeg plays %d samples, the test holds %d", n, fx.played)
				}
			}
		})
	}
}

// TestASeekNearABareEndLandsOnItsPacket: a seek to any of the last samples
// of a stream ending on a bare page lands on a packet where a read from the
// start places it, and one past the end lands on the last packet.
func TestASeekNearABareEndLandsOnItsPacket(t *testing.T) {
	raw := fixtureLocal(t, "liquidsoap-reopen.opus")
	d := open(t, raw, true)
	pkts, err := readEvery(d)
	if err != io.EOF {
		t.Fatal(err)
	}
	at := map[int64]string{}
	for _, p := range pkts {
		at[p.PTS] = string(p.Data)
	}
	tr := d.Tracks()[0]
	end := tr.Delay + tr.Samples
	for target := end - 2000; target <= end+100; target += 37 {
		landed, err := d.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatalf("seek to %d: %v", target, err)
		}
		var p container.Packet
		if err := d.ReadPacket(&p); err != nil {
			t.Fatalf("read after a seek to %d: %v", target, err)
		}
		if p.PTS != landed || at[p.PTS] != string(p.Data) {
			t.Fatalf("seek to %d landed at %d on a packet a read places elsewhere", target, landed)
		}
		if landed > min(target, end-1) {
			t.Fatalf("seek to %d landed past it at %d", target, landed)
		}
	}
}
