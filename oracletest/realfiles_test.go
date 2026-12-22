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
	truncated int64 // what the engine counts as cut off, after the read
	rate, ch  int   // the engine's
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
			r.truncated = med.Info().Truncated
			return r
		}
	}
}

// wlFormat is waxlabel's rate and channel count for r, 0 and 0 on a refusal.
func (r realRead) wlFormat() (rate, ch int) {
	if r.wlErr != nil || len(r.doc.Properties().Tracks) == 0 {
		return 0, 0
	}
	tr := r.doc.Properties().Tracks[0]
	return tr.SampleRate, tr.Channels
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
// truncated-audio. A stream with no frame count cut inside the header of the
// frame after its last whole one ends at that frame. flac -c states its
// input's true total in a header it cannot finish, and flac -d reports the
// shortfall of a cut. An M4A cut in the boxes behind its sample table, or in
// the sound track's own udta, where GStreamer puts the tags and cover, plays
// that table less its edit list, where ffmpeg plays every access unit whole
// (45056, 46080). WMA Pro, Lossless and Voice from Windows' encoders play the
// frames held whole, as Windows plays them (ffmpeg adds a partial Lossless
// frame of wrong audio).
func TestRealCutShortReadsWhatItHolds(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64 // what the reference decoder plays
	}{
		{"cut-lame-at-frame.mp3", "mp3", 20783},
		{"cut-lame-in-frame.mp3", "mp3", 20783},
		{"cut-vbr-at-frame.mp3", "mp3", 20783},
		{"cut-mp3-in-last-header.mp3", "mp3", 44928},
		{"cut-adts-in-last-header.aac", "aac", 45056},
		{"cut-faststart.m4a", "m4a", 26624},
		{"cut-in-cover.m4a", "m4a", 44100},
		{"cut-gst-in-trak-cover.m4a", "m4a", 45137},
		{"cut-wmapro.wma", "wma", 24576},
		{"cut-wmalossless.wma", "wma", 8192},
		{"cut-wmavoice.wma", "wma", 4800},
		{"cut.flac", "flac", 32768},
		{"cut-flac-pipe-at-frame.flac", "flac", 24576},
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

// TestRealCutOggFLACBeforeAudio: an Ogg FLAC file cut inside its first audio
// page holds no audio. Both readers read none; waxlabel warns no-audio, and
// the engine counts STREAMINFO's total as cut off.
func TestRealCutOggFLACBeforeAudio(t *testing.T) {
	r := readReal(t, realFile(t, "cut-oga-before-audio.oga"), "oga")
	if r.wlErr != nil || r.total != 0 || !r.warns(waxlabel.WarnNoAudioFrames) || r.decoded != 0 || r.truncated != 22050 {
		t.Errorf("waxlabel reads %d (%v), no-audio %v; the engine decodes %d, %d cut off; want 0, no-audio, 0 and 22050",
			r.total, r.wlErr, r.warns(waxlabel.WarnNoAudioFrames), r.decoded, r.truncated)
	}
}

// TestRealCutWMA: WMA as Windows Media Foundation writes it (Windows Media
// Player rips), cut where its last packet starts. waxlabel reads what ffmpeg
// decodes from it (61440; Windows plays 59392) and warns truncated-audio. The
// engine plays one frame more, as on every WMA v1 or v2 file, since it drops
// one frame of lead-in where ffmpeg drops two.
func TestRealCutWMA(t *testing.T) {
	r := readReal(t, realFile(t, "cut-wma-wmf.wma"), "wma")
	if r.wlErr != nil || r.total != 61440 || !r.warns(waxlabel.WarnTruncatedAudio) || r.decoded != 61440+2048 || r.decodeErr != nil {
		t.Errorf("waxlabel reads %d (%v), truncated-audio %v; the engine decodes %d (%v); want 61440, the warning and %d",
			r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.decoded, r.decodeErr, 61440+2048)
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
// leaves what that size gave it, natively and in Ogg. Both readers count
// every frame, as flac -d and ffmpeg play them, and neither calls the whole
// file cut.
func TestRealFLACUnfinishedStreaminfo(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64
	}{
		{"flac-pipe-total0.flac", "flac", 22050},
		{"flac-raw-stdin-total0.flac", "flac", 22050},
		{"flac-wavpipe-overstated.flac", "flac", 22050},
		{"oga-wavpipe-overstated.oga", "oga", 11025},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.warns(waxlabel.WarnTruncatedAudio) ||
				r.strict != tc.held || r.decoded != tc.held || r.decodeErr != nil || r.truncated != 0 {
				t.Errorf("waxlabel reads %d (%v), truncated-audio %v; the engine probes %d, decodes %d (%v), %d cut off; the frames hold %d",
					r.total, r.wlErr, r.warns(waxlabel.WarnTruncatedAudio), r.strict, r.decoded, r.decodeErr, r.truncated, tc.held)
			}
		})
	}
}

// TestRealMatroskaLength: ffmpeg writes Matroska and WebM with a CodecDelay
// (Opus, MP3, AAC), blocks from a negative timestamp and a DiscardPadding at
// the end, and to a pipe no Duration. Both readers count the blocks' samples
// less the trims, the presented timeline, as ffmpeg plays Opus and Vorbis
// (ffmpeg 8.0.1 applies no CodecDelay for MP3 or AAC, which the Matroska
// specification says to). Beside a video track as alone: yt-dlp merges, whose
// Opus blocks the merge shifts 7 ms, ffmpeg's H.264 with AAC, PCM and Vorbis,
// and movies joined with mkvmerge's append, less the gaps the joins leave and
// the DiscardPadding a joined part ends with.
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
		{"mkv-video-ytdlp.webm", "webm", 48000},
		{"mkv-video-h264-aac.mkv", "mkv", 45056},
		{"mkv-video-pcm.mkv", "mkv", 22050},
		{"mkv-video-vorbis.mkv", "mkv", 45632},
		{"webm-video-ytdlp-vorbis.webm", "webm", 45632},
		{"mkv-append-opus.mkv", "mkv", 97560},
		{"mkv-append-split-opus.mkv", "mkv", 144000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.strict != tc.held || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the presented timeline is %d",
					r.total, r.wlErr, r.strict, r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealMatroskaEncoderStamps: ffmpeg stamps ENCODER at segment scope (Lavf)
// and at track scope (Lavc) in every Matroska file it writes; a stream copy
// (`ffmpeg -c copy` of a LAME MP3 or an opusenc Opus) keeps the source's
// encoder at track scope instead. waxlabel reads one ENCODER value, the
// copy's own encoder where there is one, and warns inherited-encoder of each
// stamp, its key set, with no conflict; the mapper makes the stamps notes.
func TestRealMatroskaEncoderStamps(t *testing.T) {
	for _, tc := range []struct {
		name, hint, encoder string
		stamps              int
	}{
		{"mka-length-opus.webm", "webm", "Lavf62.3.100", 2},
		{"mka-copy-lame.mka", "mka", "LAME3.101", 1},
		{"webm-copy-opusenc.webm", "webm", "opusenc from opus-tools 0.2", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := realFile(t, tc.name)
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
			if got := values(doc.Tags(), tag.Encoder); stamps != tc.stamps || !slices.Equal(got, []string{tc.encoder}) {
				t.Errorf("waxlabel reads ENCODER %q and warns of %d stamps; want %q and %d", got, stamps, tc.encoder, tc.stamps)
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
// (ezstream) changes rate and channel count where its playlist does: both
// readers count a link of another rate as the samples a conversion to the
// first link's rate delivers for it, rounded up, and the engine converts it
// so. waxlabel still reads the first link's tags alone, and says so.
func TestRealChainedOggLength(t *testing.T) {
	for _, tc := range []struct {
		path, hint string // the file, from the repository's root
		held       int64
	}{
		{"container/ogg/testdata/chained-vorbis.ogg", "ogg", 15435},
		{"container/ogg/testdata/chained-opus.opus", "opus", 33600},
		{"container/ogg/testdata/chained-flac.oga", "oga", 6400},
		{"container/ogg/testdata/ezstream-vorbis.ogg", "ogg", 197904},
		{"container/ogg/testdata/ezstream-opus.opus", "opus", 120000},
		{"container/ogg/testdata/ezstream-mono-vorbis.ogg", "ogg", 125685},
		{"container/ogg/testdata/ezstream-mono-opus.opus", "opus", 240000},
		{"oracletest/testdata/real/chained-ezstream-rates.ogg", "ogg", 132808},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			r := readReal(t, repoFile(t, tc.path), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held || r.strict != tc.held ||
				r.decodeErr != nil || !r.warns(waxlabel.WarnChainedStream) {
				t.Errorf("waxlabel reads %d (%v), chained %v; the engine probes %d and decodes %d (%v); the links hold %d",
					r.total, r.wlErr, r.warns(waxlabel.WarnChainedStream), r.strict, r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealLiquidsoapOgg: liquidsoap's Ogg file outputs. Each link of an Opus
// file reopened per track ends with a page of no packets one granule past
// the page before; its Ogg FLAC output ends a link in a page whose body is
// missing, the next link starting inside it, which fails its CRC; its Opus
// output over several tracks opens with a link of headers alone. Both readers
// play what the links hold, as ffmpeg does, and waxlabel takes the file's
// properties from the first link that holds audio.
func TestRealLiquidsoapOgg(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		held       int64
	}{
		{"opus-liquidsoap.opus", "opus", 13440},
		{"oga-liquidsoap.oga", "oga", 55700},
		{"opus-liquidsoap-file.opus", "opus", 34560},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), tc.hint)
			if r.wlErr != nil || int64(r.total) != tc.held || r.warns(waxlabel.WarnNoAudioFrames) || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), no-audio %v; the engine decodes %d (%v); the links hold %d",
					r.total, r.wlErr, r.warns(waxlabel.WarnNoAudioFrames), r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealXingCountsPastItsFrames: GStreamer's xingmux (the MP3 profile of
// GNOME's rippers) counts its own Xing frame, and a piece mp3splt 2.6.2 cuts
// from a LAME file counts a frame past its own, neither vouched for by a
// LAME or libav extension. Both readers measure the frames, as mpg123 and
// ffmpeg play them.
func TestRealXingCountsPastItsFrames(t *testing.T) {
	for _, tc := range []struct {
		name string
		held int64
	}{{"mp3-xingmux.mp3", 46080}, {"mp3-mp3splt.mp3", 42671}} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "mp3")
			if r.wlErr != nil || int64(r.total) != tc.held || r.decoded != tc.held || r.strict != tc.held {
				t.Errorf("waxlabel reads %d (%v), the engine probes %d and decodes %d (%v); the frames hold %d",
					r.total, r.wlErr, r.strict, r.decoded, r.decodeErr, tc.held)
			}
		})
	}
}

// TestRealMP4Producers: fdkaac's default (qaac's too) states its gapless
// trims in iTunSMPB alone, with no edit list, as GStreamer plays it (ffmpeg
// takes off the delay alone, 45056); MP4Box imports ADTS HE-AAC and HE-AACv2
// signalling no SBR or PS, as ffmpeg's copy of the same streams reads;
// GStreamer's fragmented Opus states its first sample short by the pre-skip
// with no edit list, and ffmpeg's single-file fMP4 HLS has an edit from
// media time 0, both of the 60408 samples their encoder was given. Both
// readers read the rate, channels and samples that play.
func TestRealMP4Producers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rate, ch int
		held     int64
	}{
		{"m4a-itunsmpb-fdkaac.m4a", 44100, 2, 44113},
		{"m4a-mp4box-hev1.m4a", 44100, 2, 49152},
		{"m4a-mp4box-hev2.m4a", 48000, 2, 49152},
		{"m4a-copy-hev1.m4a", 44100, 2, 49152},
		{"m4a-copy-hev2.m4a", 48000, 2, 49152},
		{"mp4-opus-gst-frag.mp4", 48000, 2, 60408},
		{"m4s-opus-hls.m4s", 48000, 2, 60408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := readReal(t, realFile(t, tc.name), "mp4")
			rate, ch := r.wlFormat()
			if r.wlErr != nil || rate != tc.rate || ch != tc.ch || int64(r.total) != tc.held {
				t.Errorf("waxlabel reads %d Hz %d ch, %d samples (%v); want %d Hz %d ch, %d", rate, ch, r.total, r.wlErr, tc.rate, tc.ch, tc.held)
			}
			if r.rate != tc.rate || r.ch != tc.ch || r.decoded != tc.held || r.strict != tc.held || r.decodeErr != nil {
				t.Errorf("the engine reads %d Hz %d ch, probes %d and decodes %d (%v); want %d Hz %d ch, %d",
					r.rate, r.ch, r.strict, r.decoded, r.decodeErr, tc.rate, tc.ch, tc.held)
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

// TestRealRadioRipMidFrame: curl recording an Icecast MP3, AAC or HE-AAC
// mount starts at whatever byte the server sends first, and so does
// streamripper's single-file mode. Both readers play from the first whole
// frame, as mpg123 and faad do, and say what is ahead of it: the engine as
// damage, which leaves waxlabel's word for it, that the bytes are preserved, a
// note of the mapper's.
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
			rate, ch := r.wlFormat()
			if r.wlErr != nil || int64(r.total) != tc.held || !r.warns(waxlabel.WarnLeadingBytes) || r.decoded != tc.held || r.decodeErr != nil {
				t.Errorf("waxlabel reads %d (%v), leading-bytes %v; the engine decodes %d (%v); the whole frames hold %d",
					r.total, r.wlErr, r.warns(waxlabel.WarnLeadingBytes), r.decoded, r.decodeErr, tc.held)
			}
			if rate != r.rate || ch != r.ch {
				t.Errorf("waxlabel reads %d Hz %d ch, the engine %d Hz %d ch", rate, ch, r.rate, r.ch)
			}
			info, err := label.New().Read(t.Context(), container.BytesSource(realFile(t, tc.name)), tc.hint, meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			lead := func(s string) bool { return strings.Contains(s, "leading-bytes") }
			if slices.ContainsFunc(info.Warnings, lead) || !slices.ContainsFunc(info.Notes, lead) {
				t.Errorf("the mapper warns %q and notes %q; want the leading bytes a note", info.Warnings, info.Notes)
			}
		})
	}
}

// TestRealGStreamerTags: GStreamer's mp4mux and qtmux put a file's tags and
// cover in the sound track's own udta. Both readers read the same tags there,
// in a file cut inside that cover the ones ahead of it, and the movie's own
// values first in one a tagger has edited since. The cover comes with the
// mapper's.
func TestRealGStreamerTags(t *testing.T) {
	for _, tc := range []struct {
		path, title string
		covers      int
	}{
		{"container/mp4/testdata/gst-trak-tags.m4a", "Song", 1},
		{"container/mp4/testdata/gst-trak-tags-frag.m4a", "Song", 1},
		{"container/mp4/testdata/gst-trak-tags-retagged.m4a", "New Song", 1},
		{"oracletest/testdata/real/cut-gst-in-trak-cover.m4a", "Song", 0},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			raw := repoFile(t, tc.path)
			doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
			if err != nil {
				t.Fatal(err)
			}
			info, err := format.Probe(t.Context(), container.BytesSource(raw), "m4a", nil)
			if err != nil {
				t.Fatal(err)
			}
			wl := map[string][]string{}
			for k, v := range doc.Tags().All() {
				wl[string(k)] = v
			}
			if !maps.EqualFunc(wl, info.Tags, slices.Equal) || !slices.Equal(wl["TITLE"], []string{tc.title}) || !slices.Equal(wl["ARTIST"], []string{"Band"}) {
				t.Errorf("waxlabel reads %v\nthe engine %v; want the title %q and the artist Band", wl, info.Tags, tc.title)
			}
			mapped, err := label.New().Read(t.Context(), container.BytesSource(raw), "m4a", meta.ReadOptions{Pictures: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(mapped.Pictures) != tc.covers || mapped.HasPictures != (tc.covers > 0) {
				t.Errorf("the mapper reads %d pictures, want %d", len(mapped.Pictures), tc.covers)
			}
		})
	}
}

// TestRealCopiedSurroundWMA: ffmpeg's stream copy of a 5.1 WMA Pro file names
// the codec in a WAVEFORMATEXTENSIBLE. Both readers read it as its source, and
// its length as the frames play it, where ffmpeg states its last packet's end.
func TestRealCopiedSurroundWMA(t *testing.T) {
	r := readReal(t, repoFile(t, "container", "asf", "testdata", "copy-pro-51.wma"), "wma")
	rate, ch := r.wlFormat()
	if r.wlErr != nil || r.doc.Properties().Tracks[0].Codec != "WMA Pro" || rate != 44100 || ch != 6 || r.total != 16384 {
		t.Errorf("waxlabel reads %d Hz %d ch, %d samples (%v); want WMA Pro at 44100 Hz, 6 ch, 16384", rate, ch, r.total, r.wlErr)
	}
	if r.rate != 44100 || r.ch != 6 || r.decoded != 16384 || r.decodeErr != nil {
		t.Errorf("the engine reads %d Hz %d ch and decodes %d (%v); want 44100 Hz, 6 ch, 16384", r.rate, r.ch, r.decoded, r.decodeErr)
	}
}
