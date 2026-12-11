package oracletest

// Real producers' files the two readers once parted on, pinned here as both
// read them now, so a test fails when either side moves. The files are in
// testdata/real unless a test names another place; recipes.sh there says how
// each was made.

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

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
	rate, ch  int // the engine's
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
	r.rate, r.ch = med.Info().Default().Fmt.Rate, med.Info().Default().Fmt.Channels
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
// MP4, a cut). Both readers take the decoder's 529 samples off the head and
// max(padding-529, 0) off the tail, nothing here, as ffmpeg plays them.
func TestRealMP3InfoPaddingUnder529(t *testing.T) {
	for _, name := range []string{"mp3-info-shine.mp3", "mp3-info-copy-of-pipe.mp3", "mp3-info-copy-of-pipe-22050.mp3",
		"mp3-info-copy-from-mp4.mp3", "mp3-info-cut-copy.mp3"} {
		t.Run(name, func(t *testing.T) {
			r := readReal(t, realFile(t, name), "mp3")
			if r.wlErr != nil || r.decodeErr != nil || r.strict != r.decoded || int64(r.total) != r.decoded {
				t.Errorf("waxlabel reads %d samples (%v); the engine probes %d, decodes %d (%v)", r.total, r.wlErr, r.strict, r.decoded, r.decodeErr)
			}
		})
	}
}

// TestRealLyricsTerminator: every USLT frame mutagen writes ends its text with
// the encoding's terminator, which both waxlabel's lyrics and the mapper's
// read without, as a comment does.
func TestRealLyricsTerminator(t *testing.T) {
	for _, tc := range []struct{ name, lyrics string }{
		{"uslt-utf8-v24.mp3", "la la\nline two"}, {"uslt-utf16-v23.mp3", "la la\nline two"},
		{"uslt-latin1-v24.mp3", "la la\nline two"}, {"uslt-mid3v2.mp3", "la la"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := realFile(t, tc.name)
			doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
			if err != nil {
				t.Fatal(err)
			}
			if got := values(doc.Tags(), tag.Lyrics); !slices.Equal(got, []string{tc.lyrics}) {
				t.Errorf("waxlabel's lyrics are %q, want %q", got, tc.lyrics)
			}
			if c := values(doc.Tags(), tag.Comment); slices.ContainsFunc(c, func(s string) bool { return strings.Contains(s, "\x00") }) {
				t.Errorf("waxlabel's comment is %q, with a NUL", c)
			}
			info, err := label.New().Read(t.Context(), container.BytesSource(raw), "mp3", meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Tags["LYRICS"]; !slices.Equal(got, []string{tc.lyrics}) {
				t.Errorf("the mapper carries the lyrics %q, want %q", got, tc.lyrics)
			}
		})
	}
}

// TestRealCutShortReadsWhatItHolds: a file cut short, as an interrupted
// download leaves it. Both readers count the whole units present, as the
// reference decoders play them (mpg123 for MP3, where ffmpeg decodes a frame
// the cut ends too; ffmpeg for AAC, FLAC and WavPack; libmpcdec for Musepack,
// an SV8 block the cut ends included; Monkey's Audio 13.45, which decodes the
// whole frames and then stops with error 1009), and waxlabel warns
// truncated-audio.
func TestRealCutShortReadsWhatItHolds(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64 // what the reference decoder plays
	}{
		{"cut-lame-at-frame.mp3", "mp3", 20783},
		{"cut-lame-in-frame.mp3", "mp3", 20783},
		{"cut-vbr-at-frame.mp3", "mp3", 20783},
		{"cut-faststart.m4a", "m4a", 26624},
		{"cut.flac", "flac", 32768},
		{"cut.wv", "wv", 64000},
		{"cut.ape", "ape", 73728},
		{"cut-sv7.mpc", "mpc", 44447},
		{"../../../container/mpc/testdata/producers/sv8-trunc50.mpc", "mpc", 42143},
		{"../../../container/mpc/testdata/producers/sv8-trunc93.mpc", "mpc", 84767},
	} {
		t.Run(filepath.Base(tc.name), func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held || !r.warns(waxlabel.WarnTruncatedAudio) {
				t.Errorf("waxlabel reads %d samples (%v), truncated-audio %v; the engine decodes %d (%v); the reference plays %d",
					r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.decoded, r.decodeErr, tc.held)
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
// ID3v2 tag of a true size, as the bare mutagen ID3 API does. Both readers
// read a WAV, RF64, AIFF, AIFF-C, Matroska, WebM, MP4 or ASF stream behind it
// as they read it without the tag: waxlabel the same format, length and
// canonical tags, the stray tag a legacy family it warns of, and the engine
// the same samples. The mapper carries the file's own tags and floors the
// stray tag's values under them.
func TestRealStrayID3AheadOfAnUntaggedFormat(t *testing.T) {
	for _, tc := range []struct{ name, hint, title string }{
		{"stray-id3.wav", "wav", "Title"}, {"stray-id3-rf64.wav", "wav", "Title"}, {"stray-id3.aiff", "aiff", "Title"},
		{"stray-id3.aifc", "aiff", "Title"}, {"stray-id3.mka", "mka", "Title"}, {"stray-id3.webm", "webm", "Title"},
		{"stray-id3.m4a", "m4a", "Title"}, {"stray-id3-frag.m4a", "m4a", "Title"}, {"stray-id3.wma", "wma", "Title"},
		{"stray-id3-asftags.wma", "wma", "T asf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := realFile(t, tc.name)
			tagged, bare := readReal(t, raw, tc.hint), readReal(t, raw[id3Size(t, raw):], tc.hint)
			if tagged.wlErr != nil || bare.wlErr != nil {
				t.Fatalf("waxlabel: %v behind the tag, %v without it", tagged.wlErr, bare.wlErr)
			}
			if tagged.doc.Format() != bare.doc.Format() || tagged.total != bare.total || tagged.dur != bare.dur ||
				!maps.EqualFunc(maps.Collect(tagged.doc.Tags().All()), maps.Collect(bare.doc.Tags().All()), slices.Equal) {
				t.Errorf("waxlabel reads %v, %d samples, %v behind the tag; %v, %d, %v without it",
					tagged.doc.Format(), tagged.total, tagged.doc.Tags(), bare.doc.Format(), bare.total, bare.doc.Tags())
			}
			if !tagged.warns(waxlabel.WarnStrayLeadingID3) || !slices.ContainsFunc(tagged.doc.Families(), func(f waxlabel.FamilyValue) bool {
				return f.Legacy && f.Family == waxlabel.FamilyID3v2 && f.Key == tag.Title
			}) {
				t.Errorf("waxlabel reads no stray tag: warnings %v, families %v", tagged.doc.Warnings(), tagged.doc.Families())
			}
			if tagged.decodeErr != nil || tagged.decoded == 0 || tagged.decoded != bare.decoded {
				t.Errorf("the engine decodes %d samples (%v) behind the tag, %d without it", tagged.decoded, tagged.decodeErr, bare.decoded)
			}
			info, err := label.New().Read(t.Context(), container.BytesSource(raw), tc.hint, meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Tags["TITLE"]; !slices.Equal(got, []string{tc.title}) || len(info.Warnings) != 0 {
				t.Errorf("the mapper reads TITLE %q, warnings %v; want %q and none", got, info.Warnings, tc.title)
			}
		})
	}
}

// TestRealFLACUnfinishedStreaminfo: an encoder writing FLAC to a pipe cannot
// go back to STREAMINFO. ffmpeg, and flac from raw input, leave the total at
// 0; flac from a WAV whose sizes say 0xFFFFFFFF, as ffmpeg's piped WAV does,
// leaves what that size gave it. Both readers count every frame, as flac -d
// and ffmpeg play them.
func TestRealFLACUnfinishedStreaminfo(t *testing.T) {
	for _, name := range []string{"flac-pipe-total0.flac", "flac-raw-stdin-total0.flac", "flac-wavpipe-overstated.flac"} {
		t.Run(name, func(t *testing.T) {
			r := readReal(t, realFile(t, name), "flac")
			if r.wlErr != nil || r.total != 22050 || r.strict != 22050 || r.decoded != 22050 || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the frames hold 22050",
					r.total, r.wlErr, r.strict, r.decoded, r.decodeErr)
			}
		})
	}
}

// TestRealMatroskaLength: ffmpeg writes Matroska and WebM with a CodecDelay
// (Opus, MP3, AAC), blocks from a negative timestamp and a DiscardPadding at
// the end, and to a pipe no Duration. Both readers count the blocks' samples
// less the trims, the presented timeline, as ffmpeg plays Opus and Vorbis
// (ffmpeg 8.0.1 applies no CodecDelay for MP3 or AAC, which the Matroska
// specification says to).
func TestRealMatroskaLength(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64
	}{
		{"mka-length-opus.webm", "webm", 24000},
		{"mka-length-opus-native.mka", "mka", 23880},
		{"mka-length-vorbis.webm", "webm", 22080},
		{"mka-length-mp3.mka", "mka", 22050},
		{"mka-length-aac.mka", "mka", 22528},
		{"mka-length-opus-pipe.webm", "webm", 24000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the presented timeline is %d",
					r.total, r.wlErr, r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealMatroskaEncoderStamps: ffmpeg stamps ENCODER at segment scope (Lavf)
// and at track scope (Lavc) in every Matroska file it writes. waxlabel reads
// one ENCODER value and warns inherited-encoder of each stamp, its key set,
// with no conflict; the mapper makes the stamps notes.
func TestRealMatroskaEncoderStamps(t *testing.T) {
	raw := realFile(t, "mka-length-opus.webm")
	doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
	if err != nil {
		t.Fatal(err)
	}
	stamps := 0
	for _, w := range doc.Warnings() {
		switch w.Code {
		case waxlabel.WarnConflictingFamilies:
			t.Errorf("waxlabel warns of a conflict: %v", w)
		case waxlabel.WarnInheritedEncoder:
			stamps++
			if !slices.Equal(w.Keys, []tag.Key{tag.Encoder}) {
				t.Errorf("an inherited-encoder warning names keys %v", w.Keys)
			}
		}
	}
	if got := values(doc.Tags(), tag.Encoder); stamps != 2 || len(got) != 1 {
		t.Errorf("waxlabel reads ENCODER %q and warns of %d stamps; want one value and two", got, stamps)
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(raw), "webm", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Warnings) != 0 {
		t.Errorf("the mapper warns: %v", info.Warnings)
	}
}

// TestRealFragmentedMP4Length: every fragmented movie ffmpeg writes (an empty
// sample table, a delay_moov edit, a sidx per fragment, a hybrid table, an
// ismv's all-ones header duration, no edit list) reads in both readers as the
// samples its table and fragments hold less the edit list's media time, as
// ffprobe reports them.
func TestRealFragmentedMP4Length(t *testing.T) {
	for _, tc := range []struct {
		name string
		held int64
	}{
		{"frag-aac.m4a", 45124},
		{"frag-aac-delaymoov.mp4", 44100},
		{"frag300-aac.m4a", 45124},
		{"frag-mp3.mp4", 45205},
		{"frag-opus.mp4", 48000},
		{"hybrid-aac.m4a", 45124},
		{"frag-aac.ismv", 45124},
		{"noelst-aac.m4a", 45124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, repoFile(t, "container", "mp4", "testdata", tc.name), "m4a")
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine decodes %d (%v); the movie holds %d",
					r.total, r.wlErr, r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealChainedOggLength: a chained Ogg file, its logical streams one
// after another as an Icecast rip is, plays every link in both readers,
// each as it plays alone. A rip of a station that passes its files through
// (ezstream) changes rate and channel count where its playlist does: the
// engine converts those links to the first one's format, and waxlabel counts
// them at its rate; these links run whole seconds, where the two counts meet
// (TestRealChainedOggOtherRates has one that does not). waxlabel still reads
// the first link's tags alone, and says so.
func TestRealChainedOggLength(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64
	}{
		{"chained-vorbis.ogg", "ogg", 15435},
		{"chained-opus.opus", "opus", 33600},
		{"chained-flac.oga", "oga", 6400},
		{"ezstream-vorbis.ogg", "ogg", 197904},
		{"ezstream-opus.opus", "opus", 120000},
		{"ezstream-mono-vorbis.ogg", "ogg", 125685},
		{"ezstream-mono-opus.opus", "opus", 240000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, repoFile(t, "container", "ogg", "testdata", tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held || r.decodeErr != nil || !r.warns(waxlabel.WarnChainedStream) {
				t.Errorf("waxlabel reads %d (%v), chained %v; the engine decodes %d (%v); the links hold %d",
					r.total, r.wlErr, r.warns(waxlabel.WarnChainedStream), r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealMatroskaProducers: GStreamer's NUL-terminated strings, mkvmerge
// 5.x's header removal on MP3, and HE-AAC streams remuxed with their SBR or
// PS left implicit. Both readers read the rate, channels and samples ffmpeg
// plays.
func TestRealMatroskaProducers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rate, ch int
		held     int64
	}{
		{"gst-opus.webm", 48000, 2, 58883},
		{"gst-flac.mka", 44100, 2, 58883},
		{"headerstrip-mp3.mka", 44100, 2, 57600},
		{"mkvmerge-he-v2.mka", 48000, 2, 153600},
		{"ffmpeg-he-v1.mka", 44100, 2, 139264},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, repoFile(t, "container", "mka", "testdata", tc.name), "mka")
			rate, ch := r.wlFormat()
			if r.wlErr != nil || rate != tc.rate || ch != tc.ch || int64(r.total) != tc.held {
				t.Errorf("waxlabel reads %d Hz %d ch, %d samples (%v); ffmpeg plays %d Hz %d ch, %d", rate, ch, r.total, r.wlErr, tc.rate, tc.ch, tc.held)
			}
			if r.rate != tc.rate || r.ch != tc.ch || r.decoded != tc.held || r.strict != tc.held || r.decodeErr != nil {
				t.Errorf("the engine reads %d Hz %d ch, probes %d and decodes %d (%v); ffmpeg plays %d Hz %d ch, %d",
					r.rate, r.ch, r.strict, r.decoded, r.decodeErr, tc.rate, tc.ch, tc.held)
			}
		})
	}
}
