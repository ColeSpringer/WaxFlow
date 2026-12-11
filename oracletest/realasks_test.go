package oracletest

// Real producers' files the two readers still part on, each a
// docs/upstream-requests.md entry: what both make of them is pinned, so a
// test fails when either side moves, and the failure announces the fix. The
// files are in testdata/real; recipes.sh there says how each was made.

import (
	"slices"
	"strings"
	"testing"

	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxflow/cli/label"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/meta"
)

// wlFormat is waxlabel's rate and channel count for r, 0 and 0 on a refusal.
func (r realRead) wlFormat() (rate, ch int) {
	if r.wlErr != nil || len(r.doc.Properties().Tracks) == 0 {
		return 0, 0
	}
	tr := r.doc.Properties().Tracks[0]
	return tr.SampleRate, tr.Channels
}

// TestRealCutShortStillMisread: downloads cut short that waxlabel still
// reads past their audio or warns of as whole. The engine delivers the whole
// units present. A named entry.
func TestRealCutShortStillMisread(t *testing.T) {
	t.Run("cut-wma-wmf.wma", func(t *testing.T) {
		// Windows Media Foundation sends its packets at the peak bit rate,
		// so their send times run past the audio; ffmpeg plays 61440 and
		// Windows 59392. The engine plays ffmpeg's and the half frame its
		// decoder drains (codec/wma Decoder.Drain).
		r := readReal(t, realFile(t, "cut-wma-wmf.wma"), "wma")
		if r.wlErr != nil || r.total != 114615 || r.decodeErr != nil || r.decoded != 61440+2048 {
			t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the entry names 114615 against 61440 played",
				r.total, r.wlErr, r.decoded, r.decodeErr)
		}
	})
	t.Run("cut-in-cover.m4a", func(t *testing.T) {
		// The sample table is whole: the engine plays the uncut file's 44100
		// samples, its edit list applied (ffmpeg plays 45056, every access
		// unit whole).
		r := readReal(t, realFile(t, "cut-in-cover.m4a"), "m4a")
		if r.wlErr == nil || !strings.Contains(r.wlErr.Error(), "udta") || r.decoded != 44100 || r.decodeErr != nil {
			t.Errorf("waxlabel: %v; the engine decodes %d (%v); the entry names a refusal against 44100 played",
				r.wlErr, r.decoded, r.decodeErr)
		}
	})
	t.Run("cut-flac-pipe-at-frame.flac", func(t *testing.T) {
		// flac -c states its input's true total in a header it cannot finish
		// (no MD5, no frame sizes); waxlabel takes any such total as no
		// claim, so a cut at a frame says nothing. flac -d reports the
		// shortfall, and the engine counts it.
		r := readReal(t, realFile(t, "cut-flac-pipe-at-frame.flac"), "flac")
		if r.wlErr != nil || r.total != 24576 || r.warns(waxlabel.WarnTruncatedAudio) || r.decoded != 24576 || r.strict != -1 {
			t.Errorf("waxlabel reads %d (%v), truncated-audio %v; the engine decodes %d, strict %d; the entry names no warning against 44100 declared",
				r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.decoded, r.strict)
		}
	})
	t.Run("cut-oga-before-audio.oga", func(t *testing.T) {
		r := readReal(t, realFile(t, "cut-oga-before-audio.oga"), "oga")
		if r.wlErr != nil || r.total != 22050 || !r.warns(waxlabel.WarnNoAudioFrames) || r.decoded != 0 {
			t.Errorf("waxlabel reads %d (%v), no-audio %v; the engine decodes %d; the entry names 22050 against none played",
				r.total, r.wlErr, r.warns(waxlabel.WarnNoAudioFrames), r.decoded)
		}
	})
	for _, tc := range []struct {
		name, hint string
		held       int64
	}{{"cut-mp3-in-last-header.mp3", "mp3", 44928}, {"cut-adts-in-last-header.aac", "aac", 45056}} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held ||
				r.warns(waxlabel.WarnTruncatedAudio) || !r.warns(waxlabel.WarnTrailingBytes) {
				t.Errorf("waxlabel reads %d (%v), truncated-audio %v, trailing-bytes %v; the engine decodes %d; the entry names %d and trailing-bytes alone",
					r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.warns(waxlabel.WarnTrailingBytes), r.decoded, tc.held)
			}
		})
	}
}

// TestRealMatroskaVideoLength: in a file with video, waxlabel measures the
// audio track from timestamp 0 by its blocks' millisecond timestamps. A
// yt-dlp merge shifts the Opus blocks 7 ms; ffmpeg's H.264 and AAC file ends
// a few samples short. The engine counts the frames. A named entry.
func TestRealMatroskaVideoLength(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		wl, held   int64
	}{
		{"mkv-video-ytdlp.webm", "webm", 48336, 48000},
		{"mkv-video-h264-aac.mkv", "mkv", 45026, 45056},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.wl || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the entry names %d and %d",
					r.total, r.wlErr, r.decoded, r.decodeErr, tc.wl, tc.held)
			}
		})
	}
}

// TestRealMatroskaEncoderCopy: ffmpeg's -c copy into Matroska keeps the
// source's encoder at track scope beside the Lavf stamp, which waxlabel
// reads as two conflicting ENCODER values. The mapper makes the conflict a
// note: a file output drops the stamp. A named entry.
func TestRealMatroskaEncoderCopy(t *testing.T) {
	for _, tc := range []struct{ name, hint, encoder string }{
		{"mka-copy-lame.mka", "mka", "LAME3.101"},
		{"webm-copy-opusenc.webm", "webm", "opusenc from opus-tools 0.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := realFile(t, tc.name)
			r := readReal(t, raw, tc.hint)
			if r.wlErr != nil {
				t.Fatal(r.wlErr)
			}
			if got := values(r.doc.Tags(), tag.Encoder); len(got) != 2 || !slices.Contains(got, tc.encoder) || !r.warns(waxlabel.WarnConflictingFamilies) {
				t.Errorf("waxlabel reads ENCODER %q, conflicting-families %v; the entry names two values, %q among them, in conflict",
					got, r.warns(waxlabel.WarnConflictingFamilies), tc.encoder)
			}
			info, err := label.New().Read(t.Context(), container.BytesSource(raw), tc.hint, meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(info.Warnings) != 0 {
				t.Errorf("the mapper warns: %v", info.Warnings)
			}
		})
	}
}

// TestRealXingPastItsFrames: GStreamer's xingmux counts its own Xing frame,
// and mp3splt's rewrite counts a frame past the piece; waxlabel reads the
// count. The engine plays the frames, as ffmpeg does. A named entry.
func TestRealXingPastItsFrames(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wl, held int64
	}{{"mp3-xingmux.mp3", 47232, 46080}, {"mp3-mp3splt.mp3", 43596, 42671}} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "mp3")
			if r.wlErr != nil || int64(r.total) != tc.wl || r.decoded != tc.held || r.strict != tc.held {
				t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the entry names %d and %d",
					r.total, r.wlErr, r.strict, r.decoded, r.decodeErr, tc.wl, tc.held)
			}
		})
	}
}

// TestRealITunSMPBOnly: fdkaac's default states its gapless trims in
// iTunSMPB alone; waxlabel reads every access unit, the engine and
// GStreamer play 44113. A named entry.
func TestRealITunSMPBOnly(t *testing.T) {
	r := readReal(t, realFile(t, "m4a-itunsmpb-fdkaac.m4a"), "m4a")
	if r.wlErr != nil || r.total != 47104 || r.decoded != 44113 || r.strict != 44113 {
		t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the entry names 47104 and 44113",
			r.total, r.wlErr, r.strict, r.decoded, r.decodeErr)
	}
}

// TestRealImplicitHEAACInMP4: ADTS HE-AAC and HE-AACv2 imported with MP4Box
// signal no SBR or PS; waxlabel reads the core rate and channels, the engine
// what a decoder plays. ffmpeg's copy of the same streams reads alike in
// both. A named entry, the copies its control.
func TestRealImplicitHEAACInMP4(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wlRate, wlCh int
		rate, ch     int
		samples      int64
	}{
		{"m4a-mp4box-hev1.m4a", 22050, 2, 44100, 2, 49152},
		{"m4a-mp4box-hev2.m4a", 24000, 1, 48000, 2, 49152},
		{"m4a-copy-hev1.m4a", 44100, 2, 44100, 2, 49152},
		{"m4a-copy-hev2.m4a", 48000, 2, 48000, 2, 49152},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "m4a")
			rate, ch := r.wlFormat()
			if r.wlErr != nil || rate != tc.wlRate || ch != tc.wlCh || r.rate != tc.rate || r.ch != tc.ch || r.decoded != tc.samples {
				t.Errorf("waxlabel reads %d Hz %d ch (%v); the engine %d Hz %d ch, %d samples (%v); want %d Hz %d ch and %d Hz %d ch, %d",
					rate, ch, r.wlErr, r.rate, r.ch, r.decoded, r.decodeErr, tc.wlRate, tc.wlCh, tc.rate, tc.ch, tc.samples)
			}
		})
	}
}

// TestRealOpusPreSkipInMP4: GStreamer's fragmented Opus states its first
// sample short by the pre-skip with no edit list, and ffmpeg's single-file
// fMP4 HLS has an edit from media time 0. waxlabel takes the pre-skip off
// twice in the first and not at all in the second; the engine plays the
// 60408 samples the source held. A named entry.
func TestRealOpusPreSkipInMP4(t *testing.T) {
	for _, tc := range []struct {
		name string
		wl   int64
	}{{"mp4-opus-gst-frag.mp4", 60096}, {"m4s-opus-hls.m4s", 60720}} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "mp4")
			if r.wlErr != nil || int64(r.total) != tc.wl || r.decoded != 60408 || r.strict != 60408 {
				t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the entry names %d and 60408",
					r.total, r.wlErr, r.strict, r.decoded, r.decodeErr, tc.wl)
			}
		})
	}
}

// TestRealLiquidsoapOgg: liquidsoap's Ogg outputs. Each Opus link ends with
// a page of no packets one granule past the page before; its Ogg FLAC file
// output writes link ends that fail their CRC; its Opus file output opens
// with a link of no audio. The engine plays what each holds. A named entry.
func TestRealLiquidsoapOgg(t *testing.T) {
	t.Run("opus-liquidsoap.opus", func(t *testing.T) {
		r := readReal(t, realFile(t, "opus-liquidsoap.opus"), "opus")
		if r.wlErr != nil || r.total != 13441 || r.decoded != 13440 || r.strict != 13440 {
			t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the entry names 13441 and 13440",
				r.total, r.wlErr, r.strict, r.decoded, r.decodeErr)
		}
	})
	t.Run("oga-liquidsoap.oga", func(t *testing.T) {
		r := readReal(t, realFile(t, "oga-liquidsoap.oga"), "oga")
		if r.wlErr != nil || r.total != 40572 || r.decoded != 55700 {
			t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the entry names 40572 and 55700",
				r.total, r.wlErr, r.decoded, r.decodeErr)
		}
	})
	t.Run("opus-liquidsoap-file.opus", func(t *testing.T) {
		r := readReal(t, realFile(t, "opus-liquidsoap-file.opus"), "opus")
		if r.wlErr != nil || !r.warns(waxlabel.WarnNoAudioFrames) || r.decoded != 34560 || r.strict != 34560 {
			t.Errorf("waxlabel: %v, no-audio %v; the engine probes %d and decodes %d (%v); the entry names no-audio and 34560",
				r.wlErr, r.warns(waxlabel.WarnNoAudioFrames), r.strict, r.decoded, r.decodeErr)
		}
	})
}

// TestRealOggFLACPipedWAV: flac --ogg reading a piped WAV leaves its
// STREAMINFO unfinished with the WAV's overstated total. The engine reads the
// whole file as whole; waxlabel warns truncated-audio. A named entry.
func TestRealOggFLACPipedWAV(t *testing.T) {
	r := readReal(t, realFile(t, "oga-wavpipe-overstated.oga"), "oga")
	if r.wlErr != nil || r.total != 11025 || !r.warns(waxlabel.WarnTruncatedAudio) || r.decoded != 11025 || r.strict != 11025 {
		t.Errorf("waxlabel reads %d (%v), truncated-audio %v; the engine probes %d and decodes %d (%v); the entry names 11025 and the warning",
			r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.strict, r.decoded, r.decodeErr)
	}
}

// TestRealChainedOggOtherRates: an Icecast rip of ezstream passing Vorbis
// files of three rates through. The engine plays each link of another rate
// converted to the first link's, ceil(samples*first/own) of them; waxlabel
// adds the links' durations and rounds once, a sample short here. A named
// entry.
func TestRealChainedOggOtherRates(t *testing.T) {
	r := readReal(t, realFile(t, "chained-ezstream-rates.ogg"), "ogg")
	if r.wlErr != nil || r.total != 132807 || r.decoded != 132808 || r.strict != 132808 {
		t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the entry names 132807 and 132808",
			r.total, r.wlErr, r.strict, r.decoded, r.decodeErr)
	}
}
