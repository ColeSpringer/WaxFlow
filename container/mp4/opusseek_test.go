package mp4

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/container"
)

// TestOpusSeekLandsAPreRollEarly: an Opus seek lands on the sample, or in a
// fragmented movie the fragment, that holds the target less the 80 ms the
// decoder needs to converge, and at the start for a target inside it, as the
// ogg and mka demuxers land. A fragmented movie lands the same through the
// index its first seek builds, the one a walk builds, and the scan past an
// index at its cap. The delivery half is in opusseek_read_test.go.
func TestOpusSeekLandsAPreRollEarly(t *testing.T) {
	targets := []int64{0, 2000, opus.SeekPreroll, 9000, 20000, 33000, 47000}
	at := func(starts []int64, target int64) int64 {
		want := starts[0]
		for _, s := range starts {
			if s <= max(target-opus.SeekPreroll, 0) {
				want = s
			}
		}
		return want
	}
	open := func(t *testing.T, raw []byte) *Demuxer {
		t.Helper()
		d, err := NewDemuxer(container.BytesSource(raw), nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	seek := func(t *testing.T, d *Demuxer, target int64) int64 {
		t.Helper()
		landed, err := d.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatalf("seek to %d: %v", target, err)
		}
		var pkt container.Packet
		if err := d.ReadPacket(&pkt); err != nil {
			t.Fatalf("read after the seek to %d: %v", target, err)
		}
		if pkt.PTS != landed {
			t.Fatalf("seek to %d reported %d, its first packet is at %d", target, landed, pkt.PTS)
		}
		return landed
	}

	t.Run("progressive", func(t *testing.T) {
		raw := readTestdata(t, "ffmpeg-opus.mp4")
		var starts []int64
		d := open(t, raw)
		for {
			var pkt container.Packet
			if err := d.ReadPacket(&pkt); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			starts = append(starts, pkt.PTS)
		}
		for _, target := range targets {
			if got, want := seek(t, d, target), at(starts, target); got != want {
				t.Errorf("seek to %d landed at %d, want the packet at %d", target, got, want)
			}
		}
	})

	t.Run("fragmented", func(t *testing.T) {
		raw := readTestdata(t, "ffmpeg-opus-frag.mp4")
		walked := open(t, raw)
		if err := walked.Walk(context.Background()); err != nil {
			t.Fatal(err)
		}
		var starts []int64
		for _, e := range walked.fragIndex {
			starts = append(starts, e.base)
		}
		if len(starts) < 8 {
			t.Fatalf("the fixture holds %d fragments; the landings need more", len(starts))
		}

		saved := maxFragments
		defer func() { maxFragments = saved }()
		for _, path := range []string{"the seek's index", "a walk's index", "past a capped index"} {
			maxFragments = saved
			if path == "past a capped index" {
				maxFragments = 2
			}
			for _, target := range targets {
				d := open(t, raw)
				if path != "the seek's index" {
					if err := d.Walk(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				if got, want := seek(t, d, target), at(starts, target); got != want {
					t.Errorf("%s: seek to %d landed at %d, want the fragment at %d", path, target, got, want)
				}
			}
		}
	})
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
