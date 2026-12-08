package aiff

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/codec/adpcm"
	"github.com/colespringer/waxflow/container"
)

// TestTrackNamesTheDemuxerRevision: every track this demuxer builds names its
// revision, the term that puts it in a cache key: PCM, G.711 and ima4, and
// MP3 in AIFF-C before and after the walk of its frames.
func TestTrackNamesTheDemuxerRevision(t *testing.T) {
	pcm, err := os.ReadFile(filepath.Join("testdata", "id3v1.aiff"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"pcm", pcm},
		{"alaw", buildAIFCn(compALaw, 1, 8, make([]byte, 64), 64)},
		{"ima4", buildAIFCn(compIMA4, 1, 4, make([]byte, adpcm.QuickTimeBlockBytes*3), 3)},
		{"mp3", buildAIFCrate(compMP3, mp3Channels, 0, mp3Rate, mp3Payload(), mp3FrameCount)},
	} {
		d, err := NewDemuxer(container.BytesSource(tc.raw), nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := "aiff-demux-2"
		if got := d.Tracks()[0].DemuxerVersion; got != want || want != DemuxerVersion {
			t.Errorf("%s: the track names demuxer revision %q, want %q", tc.name, got, want)
		}
		if err := d.Walk(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := d.Tracks()[0].DemuxerVersion; got != want {
			t.Errorf("%s: after the walk the track names %q", tc.name, got)
		}
	}
}
