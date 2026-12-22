package waxflow_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/pcm"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

// TestFLACSpeakersReadElsewhere: speakers FLAC does not assign to a channel
// count reach other readers from every form the engine writes: flac and ffprobe
// off a .flac, flac alone off Ogg, whose comments ffmpeg reads none from, and
// ffprobe off Matroska and fMP4.
func TestFLACSpeakersReadElsewhere(t *testing.T) {
	tool := testutil.FlacTool(t)
	testutil.FFprobe(t)
	const front, frames = audio.FrontLeft | audio.FrontRight, 24000
	e := waxflow.New()
	for _, tc := range []struct {
		name   string
		layout audio.ChannelMask
		// mp4 is the ffmpeg release that reads the fMP4, zero for any: 6.1
		// opens no file whose chnl places Ls and Rs.
		mp4 [2]int
	}{
		{name: "4.0", layout: front | audio.FrontCenter | audio.BackCenter},
		{name: "2.1", layout: front | audio.LowFrequency},
		{name: "5.1(side)", layout: front | audio.FrontCenter | audio.LowFrequency | audio.SideLeft | audio.SideRight},
		{name: "7.0", layout: front | audio.FrontCenter | audio.BackLeft | audio.BackRight | audio.SideLeft | audio.SideRight, mp4: [2]int{7, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, src := makeWAVIn(t, pcm.Config{Bits: 16}, tc.layout, frames, func(b *audio.Buffer) { synth(b, 7) })
			defer audio.Put(src)
			write := func(name string, data []byte) string {
				path := filepath.Join(t.TempDir(), name)
				if err := os.WriteFile(path, data, 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			}
			ffprobe := func(path string) {
				if got := ffprobeLayout(t, testutil.FFprobeFile(t, path).ChannelLayout); got != tc.layout {
					t.Errorf("ffprobe reads %s as %v, want %v", filepath.Base(path), got, tc.layout)
				}
			}
			for _, form := range []struct {
				container, file string
				flac, ffprobe   bool
			}{
				{"", "out.flac", true, true},
				{waxflow.ContainerOgg, "out.oga", true, false},
				{"mka", "out.mka", false, true},
			} {
				var out bytes.Buffer
				if _, err := e.Transcode(t.Context(), container.BytesSource(raw), "wav", &out,
					waxflow.TranscodeOptions{Format: "flac", Container: form.container}); err != nil {
					t.Fatalf("%s: %v", form.file, err)
				}
				path := write(form.file, out.Bytes())
				if form.ffprobe {
					ffprobe(path)
				}
				if !form.flac {
					continue
				}
				if msg, err := exec.Command(tool, "-d", "-s", "-f", "-o", path+".wav", path).CombinedOutput(); err != nil {
					t.Fatalf("flac -d %s: %v\n%s", form.file, err, msg)
				}
				wav, err := os.ReadFile(path + ".wav")
				if err != nil {
					t.Fatal(err)
				}
				info, err := e.Probe(context.Background(), container.BytesSource(wav), "wav", nil)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Default().Fmt.Layout; got != tc.layout {
					t.Errorf("flac decodes %s as %v, want %v", form.file, got, tc.layout)
				}
			}

			if tc.mp4 != [2]int{} && !testutil.FFmpegAtLeast(t, tc.mp4[0], tc.mp4[1]) {
				return
			}
			opts := waxflow.TranscodeOptions{Format: "flac"}
			plan, err := e.PlanSegments(pcmTrack(src.Fmt, frames), opts, 1)
			if err != nil {
				t.Fatal(err)
			}
			init, err := e.InitSegment(plan, opts)
			if err != nil {
				t.Fatal(err)
			}
			segs, _ := collectSegments(t, e, raw, opts, plan.SegmentSamples, 0)
			ffprobe(write("out.mp4", concatSegments(init, segs...)))
		})
	}
}
