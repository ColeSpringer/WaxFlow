package oracletest

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mka"
)

// TestMKAFLACTrackReadsItsSTREAMINFO: both readers take a FLAC track's rate,
// channels and depth from the STREAMINFO in its CodecPrivate, over what its
// Audio element states, in the marker form whatever its first four bytes are
// and in the bare 34-byte form.
func TestMKAFLACTrackReadsItsSTREAMINFO(t *testing.T) {
	f := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	wav, _ := synthWAV(t, f, 4410)
	base := transcodeMKA(t, wav, "flac", false)
	marker := bytes.Index(base, []byte("fLaC"))
	if marker < 0 {
		t.Fatal("no fLaC CodecPrivate in the muxer's output")
	}
	// The Audio element's three fields, found by their IDs ahead of the CodecPrivate.
	rate := bytes.Index(base, []byte{0xB5, 0x88})
	channels := bytes.Index(base, []byte{0x9F, 0x81})
	if rate < 0 || channels < 0 {
		t.Fatalf("Audio fields not found: %d %d", rate, channels)
	}
	disagree := func(b []byte) []byte {
		binary.BigEndian.PutUint64(b[rate+2:], math.Float64bits(96000))
		b[channels+2] = 1
		return b
	}
	for _, c := range []struct {
		name string
		edit func([]byte) []byte
	}{
		{"as muxed", func(b []byte) []byte { return b }},
		{"audio element disagrees", disagree},
		{"marker bytes not fLaC", func(b []byte) []byte { copy(b[marker:], "ABCD"); return b }},
		{"both", func(b []byte) []byte { copy(b[marker:], "ABCD"); return disagree(b) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw := c.edit(bytes.Clone(base))
			lt := waxlabelTrack(t, raw)
			d, err := mka.NewDemuxer(container.BytesSource(raw), nil)
			if err != nil {
				t.Fatalf("demuxer: %v (library reads %d Hz %d ch %d bit)", err, lt.SampleRate, lt.Channels, lt.BitsPerSample)
			}
			if got := d.Tracks()[0].Fmt; got.Rate != 44100 || got.Channels != 2 || got.BitDepth != 16 ||
				lt.SampleRate != 44100 || lt.Channels != 2 || lt.BitsPerSample != 16 {
				t.Errorf("demuxer %d Hz %d ch %d bit, library %d Hz %d ch %d bit, want 44100 2 16 from the STREAMINFO", got.Rate, got.Channels, got.BitDepth, lt.SampleRate, lt.Channels, lt.BitsPerSample)
			}
		})
	}
}
