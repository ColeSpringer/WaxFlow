package waxflow_test

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/internal/testutil/mp3carrier"
	"github.com/colespringer/waxflow/waxerr"
)

// TestFreeFormatMP3InAContainerIsNotCopied: MP4 and Matroska carrying MP3
// frames that state no bit rate are not packet-copied to MP3, whose metadata
// frame cannot state their length, so the head trim they state would be lost;
// the transcode rung plays the length they state. The same carriers around
// sized frames still copy.
func TestFreeFormatMP3InAContainerIsNotCopied(t *testing.T) {
	load := func(name string) []byte {
		b, err := os.ReadFile(repoPath("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	free, freeRate, freeCh := mp3carrier.MP3Frames(t, load("freeformat.mp3"))
	sized, sizedRate, sizedCh := mp3carrier.MP3Frames(t, load("sine-cbr128.mp3"))
	e := waxflow.New()
	for _, tc := range []struct {
		name, container string
		file            []byte
		frames          int
		free            bool
	}{
		{"free mp4", "mp4", mp3carrier.MP3InMP4(free, freeRate, freeCh), len(free), true},
		{"free mka", "mka", mp3carrier.MP3InMKA(free, freeRate, freeCh), len(free), true},
		{"sized mp4", "mp4", mp3carrier.MP3InMP4(sized, sizedRate, sizedCh), len(sized), false},
		{"sized mka", "mka", mp3carrier.MP3InMKA(sized, sizedRate, sizedCh), len(sized), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, err := e.Probe(context.Background(), container.BytesSource(tc.file), tc.container, nil)
			if err != nil {
				t.Fatal(err)
			}
			track := info.Default()
			if track.FreeFormat != tc.free {
				t.Fatalf("FreeFormat = %v, want %v: %+v", track.FreeFormat, tc.free, track)
			}
			plan, err := e.PlanRemux(track, waxflow.TranscodeOptions{Format: "mp3"})
			if err != nil {
				t.Fatal(err)
			}
			if (plan == nil) != tc.free {
				t.Errorf("PlanRemux declined = %v, want %v", plan == nil, tc.free)
			}
			res, err := e.Transcode(context.Background(), container.BytesSource(tc.file), tc.container, io.Discard,
				waxflow.TranscodeOptions{Format: "wav"})
			if err != nil {
				t.Fatalf("a transcode: %v", err)
			}
			perFrame := int64(1152)
			if track.Fmt.Rate < 32000 {
				perFrame = 576
			}
			if want := int64(tc.frames)*perFrame - mp3carrier.MP3CarrierDelay; res.Samples != want {
				t.Errorf("a transcode delivers %d samples, want the %d the carrier states", res.Samples, want)
			}
		})
	}
}

// TestFreeFormatFramesBehindSizedOnesInAContainerAreNotCopied: MP4 and
// Matroska carrying sized MP3 frames with free-format ones behind them say
// only what their first frame is, so the plan copies, and the copy refuses at
// the first free-format frame rather than write frames no player decodes. The
// transcode rung plays every frame.
func TestFreeFormatFramesBehindSizedOnesInAContainerAreNotCopied(t *testing.T) {
	load := func(name string) []byte {
		b, err := os.ReadFile(repoPath("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sized, rate, ch := mp3carrier.MP3Frames(t, load("sine-mono-cbr64.mp3"))
	free, _, _ := mp3carrier.MP3Frames(t, load("freeformat.mp3"))
	frames := slices.Concat(sized, free)
	e := waxflow.New()
	for _, tc := range []struct {
		container string
		file      []byte
	}{
		{"mp4", mp3carrier.MP3InMP4(frames, rate, ch)},
		{"mka", mp3carrier.MP3InMKA(frames, rate, ch)},
	} {
		t.Run(tc.container, func(t *testing.T) {
			info, err := e.Probe(context.Background(), container.BytesSource(tc.file), tc.container, nil)
			if err != nil {
				t.Fatal(err)
			}
			opts := waxflow.TranscodeOptions{Format: "mp3"}
			if plan, err := e.PlanRemux(info.Default(), opts); err != nil || plan == nil {
				t.Fatalf("PlanRemux = %v, %v; want the copy planned from the first frame", plan != nil, err)
			}
			_, err = e.Remux(context.Background(), container.BytesSource(tc.file), tc.container, &testutil.MemWriteSeeker{}, opts)
			if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "MP3 frames of the free format") {
				t.Errorf("a copy = %v, want it refused at the first free-format frame", err)
			}
			res, err := e.Transcode(context.Background(), container.BytesSource(tc.file), tc.container, io.Discard,
				waxflow.TranscodeOptions{Format: "wav"})
			if want := int64(len(frames))*1152 - mp3carrier.MP3CarrierDelay; err != nil || res.Samples != want {
				t.Errorf("a transcode = %v, %v; want the %d samples the carrier states", res, err, want)
			}
		})
	}
}
