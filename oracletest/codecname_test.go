package oracletest

// The names WaxFlow refuses by are waxlabel's names, deliberately: a file
// scanned with one reader and refused by the other should be talking about the
// same codec, and two vocabularies for one WAVE format tag is how that stops
// being true. MP2 is the pin because it is a permanent refusal (this build has
// a Layer III decoder and no Layer II one), so the cell is about the wording
// rather than about a decoder that might arrive.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

func TestRefusalUsesWaxlabelsCodecName(t *testing.T) {
	testutil.FFmpegEncoder(t, "mp2")
	path := filepath.Join(t.TempDir(), "mp2.wav")
	testutil.FFmpegGenerate(t, path, 44100, 1, "mp2", "-f", "wav")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	name := waxlabelTrack(t, raw).Codec
	if name == "" {
		t.Fatal("waxlabel names no codec for an MP2 WAV")
	}
	_, err = waxflow.New().Probe(context.Background(), container.BytesSource(raw), "", nil)
	if err == nil {
		t.Fatal("waxflow decoded an MP2 WAV; this build has no Layer II decoder")
	}
	if !strings.Contains(err.Error(), name) {
		t.Errorf("waxflow refuses with %v, which does not carry waxlabel's name %q", err, name)
	}
}

// TestRefusalNamesTheCodecInAnACMTrack: Matroska keeps a codec with no
// CodecID of its own under A_MS/ACM, named by the format tag of the
// WAVEFORMATEX in its private data, as ffmpeg and mkvmerge store WMA. The
// 5.1 one is a WAVEFORMATEXTENSIBLE.
func TestRefusalNamesTheCodecInAnACMTrack(t *testing.T) {
	ff := testutil.FFmpeg(t)
	for _, tc := range []struct{ name, src string }{
		{"WMA v2", filepath.Join("testdata", "sine-s16.wma")},
		{"WMA Voice", filepath.Join("container", "asf", "testdata", "voice-mono.wma")},
		{"WMA Pro", filepath.Join("container", "asf", "testdata", "copy-pro-51.wma")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "acm.mka")
			if out, err := exec.Command(ff, "-v", "error", "-i", filepath.Join("..", tc.src), "-c", "copy", path).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg: %v\n%s", err, out)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := waxlabelTrack(t, raw).Codec; got != tc.name {
				t.Errorf("waxlabel names the track %q, want %q", got, tc.name)
			}
			_, err = waxflow.New().Probe(context.Background(), container.BytesSource(raw), "", nil)
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Errorf("waxflow refuses with %v, which does not carry waxlabel's name %q", err, tc.name)
			}
		})
	}
}
