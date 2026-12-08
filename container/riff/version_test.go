package riff

import (
	"context"
	"testing"

	"github.com/colespringer/waxflow/codec/adpcm"
	"github.com/colespringer/waxflow/container"
)

// TestTrackNamesTheDemuxerRevision: every track this demuxer builds names its
// revision, the term that puts it in a cache key: PCM, G.711 and ADPCM, and
// MP3 before and after the walk of its frames.
func TestTrackNamesTheDemuxerRevision(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"pcm", fixtureBytes(t, "id3v1.wav")},
		{"rf64", fixtureBytes(t, "golden-rf64.wav")},
		{"alaw", wavHeader(tagALaw, 1, 8000, 1, 8, nil, make([]byte, 64), 64)},
		{"ima", wavHeader(tagIMAADPCM, 1, 8000, 20, 4, imaExtra(33), make([]byte, 80), 100)},
		{"ms", wavHeader(tagMSADPCM, 1, 8000, 20, 4, msExtra(28, adpcm.DefaultCoefs), make([]byte, 80), 100)},
		{"mp3", fixtureBytes(t, "mp3.wav")},
	} {
		d, err := NewDemuxer(container.BytesSource(tc.raw), nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := "riff-demux-2"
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
