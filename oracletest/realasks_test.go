package oracletest

// Real producers' files the two readers still part on, each a
// docs/upstream-requests.md entry: what both make of them is pinned, so a
// test fails when either side moves, and the failure announces the fix. The
// files are in testdata/real; recipes.sh there says how each was made.

import (
	"strings"
	"testing"

	waxlabel "github.com/colespringer/waxlabel"
)

// TestRealCutShortStillMisread: downloads cut short that waxlabel misreads
// where the engine plays the whole units present. GStreamer's mp4mux puts the
// tags and cover in the track (moov.trak.udta), which the sound does not need;
// cut there, waxlabel refuses the file. WMA Pro, Lossless and Voice from
// Windows' encoders, cut where the third packet starts: waxlabel reads the
// span the whole packets present, the engine the frames they hold, as Windows
// plays them (ffmpeg adds a partial Lossless frame of wrong audio). A named
// entry.
func TestRealCutShortStillMisread(t *testing.T) {
	t.Run("cut-gst-in-trak-cover.m4a", func(t *testing.T) {
		r := readReal(t, realFile(t, "cut-gst-in-trak-cover.m4a"), "m4a")
		if r.wlErr == nil || !strings.Contains(r.wlErr.Error(), "moov.trak.udta") || r.decoded != 45137 || r.decodeErr != nil {
			t.Errorf("waxlabel: %v; the engine decodes %d (%v); the entry names a refusal against 45137 played",
				r.wlErr, r.decoded, r.decodeErr)
		}
	})
	for _, tc := range []struct {
		name     string
		wl, held int64
	}{
		{"cut-wmapro.wma", 32722, 24576},
		{"cut-wmalossless.wma", 10187, 8192},
		{"cut-wmavoice.wma", 5760, 4800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "wma")
			if r.wlErr != nil || int64(r.total) != tc.wl || !r.warns(waxlabel.WarnTruncatedAudio) || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), truncated-audio %v; the engine decodes %d (%v); the entry names %d against %d played",
					r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.decoded, r.decodeErr, tc.wl, tc.held)
			}
		})
	}
}

// TestRealMatroskaMovieSpan: where waxlabel does not count a movie's audio
// frames it measures the span of their blocks' timestamps: Vorbis and PCM
// beside video read the span to the millisecond, and a movie joined with
// mkvmerge's append reads the gaps the joins leave and none of the
// DiscardPadding inside. The engine counts the samples the blocks hold, as
// ffmpeg plays them. A named entry.
func TestRealMatroskaMovieSpan(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		wl, held   int64
	}{
		{"mkv-video-pcm.mkv", "mkv", 22067, 22050},
		{"mkv-video-vorbis.mkv", "mkv", 45653, 45632},
		{"webm-video-ytdlp-vorbis.webm", "webm", 45653, 45632},
		{"mkv-append-opus.mkv", "mkv", 97704, 97560},
		{"mkv-append-split-opus.mkv", "mkv", 151800, 144000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.wl || r.strict != tc.held || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the entry names %d against %d played",
					r.total, r.wlErr, r.strict, r.decoded, r.decodeErr, tc.wl, tc.held)
			}
		})
	}
}

// TestRealRadioRipMidFrame: curl recording an Icecast MP3, AAC or HE-AAC
// mount starts at whatever byte the server sends first, and so does
// streamripper's single-file mode. waxlabel finds a stream only where the file
// or a leading ID3v2 tag starts it, and refuses these; the engine plays from
// the first frame another confirms, as mpg123, faad and ffmpeg do. A named
// entry.
func TestRealRadioRipMidFrame(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64
	}{
		{"rip-icecast-mp3.mp3", "mp3", 77184},
		{"rip-icecast-aac.aac", "aac", 72704},
		{"rip-icecast-heaac.aac", "aac", 59392},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr == nil || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel: %v, %d samples; the engine decodes %d (%v); the entry names a refusal against %d played",
					r.wlErr, r.total, r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}
