package mp4

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/internal/testutil/mp3carrier"
)

func freeFormatMP4(t *testing.T, name string) (file []byte, frames int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	fr, rate, channels := mp3carrier.MP3Frames(t, raw)
	return mp3carrier.MP3InMP4(fr, rate, channels), len(fr)
}

// TestFreeFormatMP3InMP4SaysSo: a track of MP3 frames whose headers state no
// bit rate reports FreeFormat, as the bare reader does, so the copy to MP3 is
// declined: the head trim the edit list states would otherwise let it through.
func TestFreeFormatMP3InMP4SaysSo(t *testing.T) {
	for _, name := range []string{"freeformat.mp3", "freeformat22.mp3", "freeformat-crc.mp3"} {
		t.Run(name, func(t *testing.T) {
			file, frames := freeFormatMP4(t, name)
			d, err := NewDemuxer(container.BytesSource(file), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			tr := d.Tracks()[0]
			if !tr.FreeFormat {
				t.Errorf("FreeFormat = false for a track of free-format frames: %+v", tr)
			}
			if tr.Delay != mp3carrier.MP3CarrierDelay {
				t.Errorf("Delay = %d, want %d", tr.Delay, mp3carrier.MP3CarrierDelay)
			}
			if mpa.RemuxFits(tr) {
				t.Error("RemuxFits accepted a copy of free-format frames")
			}
			n := 0
			var pkt container.Packet
			for {
				err := d.ReadPacket(&pkt)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				n++
			}
			if n != frames {
				t.Errorf("%d packets, want the %d frames", n, frames)
			}
		})
	}
}

// TestSizedMP3InMP4IsNotFreeFormat: a track whose frames state their bit rate
// is unchanged, and its copy to MP3 is still allowed.
func TestSizedMP3InMP4IsNotFreeFormat(t *testing.T) {
	for _, name := range []string{"mp3.mp4", "mp3.mov"} {
		t.Run(name, func(t *testing.T) {
			tr := open(t, fixture(t, name)).Tracks()[0]
			if tr.FreeFormat {
				t.Error("FreeFormat set for a sized MP3 track")
			}
			if !mpa.RemuxFits(tr) {
				t.Errorf("RemuxFits declined a sized track: %+v", tr)
			}
		})
	}
}
