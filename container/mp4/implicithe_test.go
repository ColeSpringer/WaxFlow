package mp4_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
)

// The implicit-HE fixtures are the first 24 ADTS frames of
// codec/aac/testdata/fdk_he_v1.aac and fdk_he_v2.aac (he1.aac, he2.aac),
// muxed the way an AAC+ radio rip is:
//
//	ffmpeg -i he1.aac -c copy he1-ffcopy.m4a
//	MP4Box -add he2.aac -new he2-mp4box.m4a
//	MP4Box -add he2.aac:sbr -new he2-mp4box-sbr.m4a
//	MP4Box -add he2.aac:ps -new he2-mp4box-ps.m4a
//	ffmpeg -i he2.aac -c copy -bsf:a aac_adtstoasc -f hls -hls_segment_type fmp4 \
//	    -hls_flags single_file -hls_time 0.2 he2-hls.m3u8   (he2-hls.m4s)
//
// ffmpeg 8.0.1 and MP4Box (gpac 2.2) on Ubuntu.

// TestImplicitHEInMP4: an ADTS stream copied into MP4 keeps the AAC-LC config
// its ADTS header implies, at the core rate, with the SBR (and for v2 the PS)
// only in the access units. It plays at the doubled rate, v2 in stereo, 2048
// samples an access unit, as ffmpeg plays it and as the same frames play from
// the ADTS file, whatever timescale the muxer chose (ffmpeg's is the output
// rate, MP4Box's the core's). It read as 22050 Hz (v1) and 24000 Hz mono (v2)
// at half the length. An SBR config over a mono core with PS in its units
// widens to stereo; a config that states SBR absent stays the AAC-LC it says.
func TestImplicitHEInMP4(t *testing.T) {
	for _, tc := range []struct {
		file, adts string
		id         codec.ID
		rate, ch   int
		samples    int64
	}{
		{"he1-ffcopy.m4a", "he1.aac", codec.HEAAC, 44100, 2, 24 * 2048},
		{"he2-mp4box.m4a", "he2.aac", codec.HEAAC, 48000, 2, 24 * 2048},
		{"he2-mp4box-sbr.m4a", "he2.aac", codec.HEAAC, 48000, 2, 24 * 2048},
		{"he2-hls.m4s", "he2.aac", codec.HEAAC, 48000, 2, 24 * 2048},
		{"he2-mp4box-ps.m4a", "", codec.AACLC, 24000, 1, 24 * 1024},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw := readFixture(t, tc.file)
			info, err := format.Probe(context.Background(), container.BytesSource(raw), "", &format.Options{Strict: true})
			if err != nil {
				t.Fatalf("strict probe: %v", err)
			}
			tr := info.Default()
			if tr.Codec != tc.id || tr.Fmt.Rate != tc.rate || tr.Fmt.Channels != tc.ch || tr.Samples != tc.samples {
				t.Errorf("strict probe: %s %d Hz %d ch, %d samples; want %s %d Hz %d ch, %d samples",
					tr.Codec, tr.Fmt.Rate, tr.Fmt.Channels, tr.Samples, tc.id, tc.rate, tc.ch, tc.samples)
			}
			got, f := pcmOf(t, raw, false, 0)
			if f.Rate != tc.rate || f.Channels != tc.ch || int64(len(got)) != tc.samples*int64(tc.ch) {
				t.Fatalf("the read delivered %d samples at %d Hz %d ch, want %d at %d Hz %d ch",
					len(got)/max(f.Channels, 1), f.Rate, f.Channels, tc.samples, tc.rate, tc.ch)
			}
			if tc.adts == "" {
				return
			}
			want, _ := pcmOf(t, readFixture(t, tc.adts), false, 0)
			if i := firstApart(got, want); i >= 0 {
				t.Errorf("the read differs from the ADTS file's at %d", i)
			}
		})
	}
}

// pcmOf reads raw through format to its end, walked first or not, from a
// seek to from when it is positive, and returns the samples interleaved and
// the format they came in.
func pcmOf(t *testing.T, raw []byte, walk bool, from int64) ([]float32, audio.Format) {
	t.Helper()
	med := openMedia(t, raw)
	defer med.Close()
	if walk {
		if err := format.WalkMedia(context.Background(), med); err != nil {
			t.Fatalf("walk: %v", err)
		}
	}
	if from > 0 {
		if landed, err := med.SeekSample(context.Background(), from); err != nil || landed != from {
			t.Fatalf("seek to %d landed at %d: %v", from, landed, err)
		}
	}
	f := med.Info().Default().Fmt
	buf := audio.Get(f, audio.StandardChunk)
	defer audio.Put(buf)
	var out []float32
	for {
		err := med.ReadChunk(buf)
		for i := range buf.N {
			for c := range f.Channels {
				out = append(out, buf.ChanF(c)[i])
			}
		}
		if errors.Is(err, io.EOF) {
			return out, f
		}
		if err != nil {
			t.Fatalf("read after %d samples: %v", len(out)/f.Channels, err)
		}
	}
}
