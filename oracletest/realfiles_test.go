package oracletest

// Real producers' files the two readers part on: what each makes of them is
// pinned here, so a test fails when either side moves. Each test is a
// docs/upstream-requests.md entry, whose fix the failure announces. The files
// are in testdata/real unless a test names another place; recipes.sh there
// says how each was made.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/cli/label"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/meta"
)

// realFile reads one of the real producers' files.
func realFile(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "real", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// realRead is what both readers make of one file: waxlabel's document or its
// refusal, and the engine's strict probe and the samples a tolerant read
// delivers.
type realRead struct {
	doc       *waxlabel.Document
	wlErr     error
	total     uint64
	dur       time.Duration
	strict    int64 // -1 where the strict probe refuses
	decoded   int64
	rate      int
	decodeErr error
}

func readReal(t *testing.T, raw []byte, hint string) realRead {
	t.Helper()
	r := realRead{strict: -1}
	r.doc, r.wlErr = waxlabel.Parse(t.Context(), container.BytesSource(raw))
	if r.wlErr == nil && len(r.doc.Properties().Tracks) > 0 {
		tr := r.doc.Properties().Tracks[0]
		r.total, r.dur = tr.TotalSamples, tr.Duration
	}
	if info, err := format.Probe(t.Context(), container.BytesSource(raw), hint, &format.Options{Strict: true}); err == nil {
		r.strict = info.Default().Samples
	}
	med, err := format.Open(container.BytesSource(raw), hint, nil)
	if err != nil {
		r.decodeErr = err
		return r
	}
	defer med.Close()
	r.rate = med.Info().Default().Fmt.Rate
	dst := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
	defer audio.Put(dst)
	for {
		err := med.ReadChunk(dst)
		r.decoded += int64(dst.N)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.decodeErr = err
			}
			return r
		}
	}
}

// values is ts's values of key, nil for none.
func values(ts tag.TagSet, key tag.Key) []string {
	v, _ := ts.Get(key)
	return v
}

// warns reports whether waxlabel's document carries a warning of code.
func (r realRead) warns(code waxlabel.WarningCode) bool {
	return r.doc != nil && slices.ContainsFunc(r.doc.Warnings(), func(w waxlabel.Warning) bool { return w.Code == code })
}

// TestRealMP3InfoPaddingUnder529: ffmpeg's MP3 muxer writes an Info frame
// stating a delay of 0 and a padding of 0 for packets that carry no trims:
// a libshine encode, and every stream copy to .mp3 (out of a pipe, out of an
// MP4, a cut). ffmpeg and the engine take the decoder's 529 samples off the
// head and max(padding-529, 0) off the tail, which is nothing here; waxlabel
// takes the fields as written, 529 samples long. A named entry.
func TestRealMP3InfoPaddingUnder529(t *testing.T) {
	for _, name := range []string{"mp3-info-shine.mp3", "mp3-info-copy-of-pipe.mp3", "mp3-info-copy-of-pipe-22050.mp3",
		"mp3-info-copy-from-mp4.mp3", "mp3-info-cut-copy.mp3"} {
		t.Run(name, func(t *testing.T) {
			r := readReal(t, realFile(t, name), "mp3")
			if r.wlErr != nil || r.decodeErr != nil || r.strict != r.decoded {
				t.Fatalf("waxlabel %v; the engine probes %d, decodes %d (%v)", r.wlErr, r.strict, r.decoded, r.decodeErr)
			}
			if got := int64(r.total) - r.decoded; got != 529 {
				t.Errorf("waxlabel reads %d samples, the engine decodes %d: apart by %d, the entry names 529", r.total, r.decoded, got)
			}
		})
	}
}

// TestRealLyricsTerminator: every USLT frame mutagen writes ends its text with
// the encoding's terminator; waxlabel keeps it in the lyrics, as it does not
// in a comment. The mapper drops it. A named entry.
func TestRealLyricsTerminator(t *testing.T) {
	for _, name := range []string{"uslt-utf8-v24.mp3", "uslt-utf16-v23.mp3", "uslt-latin1-v24.mp3", "uslt-mid3v2.mp3"} {
		t.Run(name, func(t *testing.T) {
			raw := realFile(t, name)
			doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
			if err != nil {
				t.Fatal(err)
			}
			lyrics := values(doc.Tags(), tag.Lyrics)
			if len(lyrics) != 1 || !strings.HasSuffix(lyrics[0], "\x00") {
				t.Errorf("waxlabel's lyrics are %q; the entry names a text ending in its terminator", lyrics)
			}
			if c := values(doc.Tags(), tag.Comment); slices.ContainsFunc(c, func(s string) bool { return strings.Contains(s, "\x00") }) {
				t.Errorf("waxlabel's comment is %q, with a NUL", c)
			}
			info, err := label.New().Read(t.Context(), container.BytesSource(raw), "mp3", meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Tags["LYRICS"]; len(got) != 1 || strings.Contains(got[0], "\x00") {
				t.Errorf("the mapper carries the lyrics %q", got)
			}
		})
	}
}

// TestRealCutShortKeepsTheDeclaredLength: a file cut short, as an interrupted
// download leaves it. The engine delivers the whole units present, as the
// reference decoders play them (ffmpeg for MP3, AAC, FLAC and WavPack,
// libmpcdec for Musepack, an SV8 block the cut ends included, Monkey's Audio
// 13.45, which decodes the whole frames and then stops with error 1009);
// waxlabel states the length the header declares, warning of the cut on
// some formats only. A named entry.
func TestRealCutShortKeepsTheDeclaredLength(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		declared   time.Duration // waxlabel's
		held       int64         // the engine's decode
		warns      bool          // waxlabel says truncated-audio
	}{
		{"cut-lame-at-frame.mp3", "mp3", time.Second, 20783, true},
		{"cut-lame-in-frame.mp3", "mp3", time.Second, 20783, true},
		{"cut-vbr-at-frame.mp3", "mp3", time.Second, 20783, true},
		{"cut-faststart.m4a", "m4a", time.Second, 26624, true},
		{"cut.flac", "flac", 1500 * time.Millisecond, 32768, true},
		{"cut.wv", "wv", 3 * time.Second, 64000, false},
		{"cut.ape", "ape", 3 * time.Second, 73728, false},
		{"cut-sv7.mpc", "mpc", 1500 * time.Millisecond, 44447, false},
		{"../../../container/mpc/testdata/producers/sv8-trunc50.mpc", "mpc", 2 * time.Second, 42143, false},
		{"../../../container/mpc/testdata/producers/sv8-trunc93.mpc", "mpc", 2 * time.Second, 84767, false},
	} {
		t.Run(filepath.Base(tc.name), func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || r.dur != tc.declared || r.decoded != tc.held || r.warns(waxlabel.WarnTruncatedAudio) != tc.warns {
				t.Errorf("waxlabel reads %v (%v), truncated-audio %v; the engine decodes %d (%v); the entry names %v, %v and %d",
					r.dur, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.decoded, r.decodeErr, tc.declared, tc.warns, tc.held)
			}
		})
	}
}

// id3Size is the length of the ID3v2 tag raw opens with.
func id3Size(t *testing.T, raw []byte) int {
	t.Helper()
	if len(raw) < 10 || string(raw[:3]) != "ID3" {
		t.Fatal("the file opens with no ID3v2 tag")
	}
	n := 10 + (int(raw[6])<<21 | int(raw[7])<<14 | int(raw[8])<<7 | int(raw[9]))
	if raw[5]&0x10 != 0 {
		n += 10
	}
	return n
}

// TestRealStrayID3AheadOfAnUntaggedFormat: mid3v2 run on any file prepends an
// ID3v2 tag of a true size, as the bare mutagen ID3 API does. waxlabel then
// identifies no WAV, RF64, AIFF, AIFF-C, Matroska, WebM, MP4 or ASF stream
// behind it and reads none of the file's own tags either; the engine reads the
// stream as it reads it without the tag. A named entry, the real files behind
// TestWaxlabelAgreesStreamOfAnUntaggedFormatBehindATag.
func TestRealStrayID3AheadOfAnUntaggedFormat(t *testing.T) {
	for _, tc := range []struct{ name, hint string }{
		{"stray-id3.wav", "wav"}, {"stray-id3-rf64.wav", "wav"}, {"stray-id3.aiff", "aiff"}, {"stray-id3.aifc", "aiff"},
		{"stray-id3.mka", "mka"}, {"stray-id3.webm", "webm"}, {"stray-id3.m4a", "m4a"}, {"stray-id3-frag.m4a", "m4a"},
		{"stray-id3.wma", "wma"}, {"stray-id3-asftags.wma", "wma"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := realFile(t, tc.name)
			tagged, bare := readReal(t, raw, tc.hint), readReal(t, raw[id3Size(t, raw):], tc.hint)
			if !errors.Is(tagged.wlErr, wlerr.ErrUnsupportedFormat) || bare.wlErr != nil {
				t.Errorf("waxlabel: %v behind the tag, %v without it; the entry names a refusal behind it alone", tagged.wlErr, bare.wlErr)
			}
			if tagged.decodeErr != nil || tagged.decoded == 0 || tagged.decoded != bare.decoded {
				t.Errorf("the engine decodes %d samples (%v) behind the tag, %d without it", tagged.decoded, tagged.decodeErr, bare.decoded)
			}
		})
	}
}

// TestRealFLACUnfinishedStreaminfo: an encoder writing FLAC to a pipe cannot
// go back to STREAMINFO. ffmpeg, and flac from raw input, leave the total at
// 0; flac from a WAV whose sizes say 0xFFFFFFFF, as ffmpeg's piped WAV does,
// leaves what that size gave it. flac -d and ffmpeg play every frame, and so
// does the engine; waxlabel states no length for the first and the
// overstated one for the second. A named entry.
func TestRealFLACUnfinishedStreaminfo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total uint64 // waxlabel's
	}{{"flac-pipe-total0.flac", 0}, {"flac-raw-stdin-total0.flac", 0}, {"flac-wavpipe-overstated.flac", 1073741823}} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "flac")
			if r.wlErr != nil || r.total != tc.total || r.decoded != 22050 || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the entry names %d and 22050",
					r.total, r.wlErr, r.decoded, r.decodeErr, tc.total)
			}
		})
	}
}

// TestRealMatroskaLength: ffmpeg writes Matroska and WebM with a CodecDelay
// (Opus, MP3, AAC), blocks from a negative timestamp and a DiscardPadding at
// the end, and to a pipe no Duration. waxlabel states the Info Duration as
// written; the engine plays the presented timeline, as ffmpeg does for Opus
// and Vorbis (ffmpeg 8.0.1 applies no CodecDelay for MP3 or AAC, which the
// Matroska specification says to). A named entry.
func TestRealMatroskaLength(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		dur        time.Duration // waxlabel's
		held       int64         // the engine's decode
	}{
		{"mka-length-opus.webm", "webm", 508 * time.Millisecond, 24000},
		{"mka-length-opus-native.mka", "mka", 504 * time.Millisecond, 23880},
		{"mka-length-vorbis.webm", "webm", 503 * time.Millisecond, 22080},
		{"mka-length-mp3.mka", "mka", 525 * time.Millisecond, 22050},
		{"mka-length-aac.mka", "mka", 523 * time.Millisecond, 22528},
		{"mka-length-opus-pipe.webm", "webm", 0, 24000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || r.dur != tc.dur || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %v (%v), the engine decodes %d (%v); the entry names %v and %d",
					r.dur, r.wlErr, r.decoded, r.decodeErr, tc.dur, tc.held)
			}
		})
	}
}

// TestRealMatroskaEncoderConflict: ffmpeg stamps ENCODER at segment scope
// (Lavf) and at track scope (Lavc) in every Matroska file it writes, which
// waxlabel reports as conflicting families, the key named in the message and
// not in Keys. The mapper makes it a note. A named entry.
func TestRealMatroskaEncoderConflict(t *testing.T) {
	raw := realFile(t, "mka-length-opus.webm")
	doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(doc.Warnings(), func(w waxlabel.Warning) bool { return w.Code == waxlabel.WarnConflictingFamilies })
	if i < 0 || len(doc.Warnings()[i].Keys) != 0 || !strings.Contains(doc.Warnings()[i].Message, string(tag.Encoder)) {
		t.Errorf("waxlabel's warnings are %v; the entry names a conflict over ENCODER with no Keys", doc.Warnings())
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(raw), "webm", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(info.Warnings, func(w string) bool { return strings.Contains(w, "conflicting-families") }) {
		t.Errorf("the mapper warns of it: %v", info.Warnings)
	}
}

// TestRealFragmentedMP4Length: waxlabel measures a movie by its media
// header and edit list and counts no fragment, so every fragmented movie
// ffmpeg writes (an empty sample table) has no length, a hybrid has its
// table's, and an ismv's all-ones header duration saturates. The engine
// sums the fragments' stated durations, as ffprobe reports them, less the
// edit list's media time. A named entry.
func TestRealFragmentedMP4Length(t *testing.T) {
	for _, tc := range []struct {
		name string
		dur  time.Duration // waxlabel's
		held int64         // the engine's decode
	}{
		{"frag-aac.m4a", 0, 45124},
		{"frag-aac-delaymoov.mp4", 0, 44100},
		{"frag300-aac.m4a", 0, 45124},
		{"frag-mp3.mp4", 0, 45205},
		{"frag-opus.mp4", 0, 48000},
		{"hybrid-aac.m4a", 510839002, 45124},
		{"frag-aac.ismv", time.Duration(1<<63 - 1), 45124},
		{"noelst-aac.m4a", 1023219955, 45124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, repoFile(t, "container", "mp4", "testdata", tc.name), "m4a")
			if r.wlErr != nil || r.dur != tc.dur || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %v (%v), the engine decodes %d (%v); the entry names %v and %d",
					r.dur, r.wlErr, r.decoded, r.decodeErr, tc.dur, tc.held)
			}
		})
	}
}

// TestRealChainedOggLength: a chained Ogg file, its logical streams one
// after another as every Icecast rip and a cat of Ogg files is, plays every
// link in the engine, each as it plays alone; waxlabel reads the first link
// and states its length. A named entry.
func TestRealChainedOggLength(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		total      uint64 // waxlabel's
		held       int64  // the engine's decode
	}{
		{"chained-vorbis.ogg", "ogg", 8820, 15435},
		{"chained-opus.opus", "opus", 19200, 33600},
		{"chained-flac.oga", "oga", 4000, 6400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, repoFile(t, "container", "ogg", "testdata", tc.name), tc.hint)
			if r.wlErr != nil || r.total != tc.total || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the entry names %d and %d",
					r.total, r.wlErr, r.decoded, r.decodeErr, tc.total, tc.held)
			}
		})
	}
}
