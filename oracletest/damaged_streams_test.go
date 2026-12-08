package oracletest

// Damaged raw streams both readers read past: a WavPack stream whose last
// block's marker is damaged and that states no total, a Musepack SV7 stream
// whose header counts no frames, and Ogg streams with page-shaped bytes whose
// checksum fails in front of or among their pages. Each row requires both
// readers to name the stream's format and agree on its length, waxlabel's
// duration against the samples the engine decodes, apart by a deficit the
// row names, or names the reader that refuses.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	waxlabel "github.com/colespringer/waxlabel"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

// bothRead is what both readers make of one file: waxlabel's format and
// duration, and the engine's container, codec, rate and decoded samples.
type bothRead struct {
	format    waxlabel.Format
	dur       time.Duration
	err       error
	container string
	codec     codec.ID
	rate      int
	samples   int64
	nativeErr error
}

func readBoth(t *testing.T, raw []byte, hint string) bothRead {
	t.Helper()
	var r bothRead
	doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
	switch {
	case err != nil:
		r.err = err
	case len(doc.Properties().Tracks) == 0:
		r.format, r.err = doc.Format(), errors.New("no tracks")
	default:
		r.format, r.dur = doc.Format(), doc.Properties().Tracks[0].Duration
	}
	med, err := format.Open(container.BytesSource(raw), hint, nil)
	if err != nil {
		r.nativeErr = err
		return r
	}
	defer med.Close()
	info := med.Info()
	r.container, r.codec, r.rate = info.Container, info.Default().Codec, info.Default().Fmt.Rate
	dst := audio.Get(info.Default().Fmt, audio.StandardChunk)
	defer audio.Put(dst)
	for {
		err := med.ReadChunk(dst)
		r.samples += int64(dst.N)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.nativeErr = err
			}
			return r
		}
	}
}

// formatOf is waxlabel's name for what the engine opened.
func formatOf(name string, id codec.ID) waxlabel.Format {
	switch {
	case name == "wavpack":
		return waxlabel.FormatWavPack
	case name == "musepack":
		return waxlabel.FormatMusepack
	case name == "ogg" && id == codec.Vorbis:
		return waxlabel.FormatOggVorbis
	case name == "ogg" && id == codec.Opus:
		return waxlabel.FormatOggOpus
	case name == "ogg" && id == codec.FLAC:
		return waxlabel.FormatOggFLAC
	}
	return waxlabel.FormatUnknown
}

// agree fails t unless both readers name the stream's format and waxlabel's
// duration lies deficit from the engine's samples, within 1ms.
func agree(t *testing.T, r bothRead, deficit time.Duration, why string) {
	t.Helper()
	if r.err != nil || r.nativeErr != nil {
		t.Fatalf("waxlabel read %v (%v), the engine %s (%v)", r.format, r.err, r.container, r.nativeErr)
	}
	if want := formatOf(r.container, r.codec); want == waxlabel.FormatUnknown || r.format != want {
		t.Errorf("waxlabel names %v, the engine opened %s %s", r.format, r.container, r.codec)
	}
	native := time.Duration(math.Round(float64(r.samples) / float64(r.rate) * float64(time.Second)))
	if off := r.dur - native - deficit; off < -time.Millisecond || off > time.Millisecond {
		t.Errorf("waxlabel reads %v, the engine decodes %d samples, %v: apart by %v, want %v within 1ms %s",
			r.dur, r.samples, native, r.dur-native, deficit, why)
	}
}

// TestDamagedWavPackLastBlockWithNoTotal: a stream that states no total and
// whose last block's marker is damaged is as long as its blocks, that one
// among them, to both readers.
func TestDamagedWavPackLastBlockWithNoTotal(t *testing.T) {
	stereo := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	wav, _ := synthWAV(t, stereo, 30000)
	var piped bytes.Buffer
	if _, err := waxflow.New().Transcode(context.Background(), container.BytesSource(wav), "", &piped, waxflow.TranscodeOptions{Format: "wavpack"}); err != nil {
		t.Fatal(err)
	}
	mono := repoFile(t, "container", "wv", "testdata", "seek-mono.wv")
	blocks, end := wvBlocks(t, mono)
	noTotal := bytes.Clone(mono[:end])
	for _, off := range blocks {
		binary.LittleEndian.PutUint32(noTotal[off+12:], 0xFFFFFFFF)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		last int // the last audio block's index
		// deficit is how far waxlabel's length lies from the engine's, and
		// why: a named entry that fails when either side moves.
		deficit time.Duration
		why     string
	}{
		{"the engine's, to a pipe", piped.Bytes(), -1, 0, ""},
		// The reference encoder's: a sample-free block closes the stream.
		// waxlabel takes a damaged block's stated size only where it lands
		// on a block the damaged one leads into, which a sample-free block
		// is not, so its stream ends in front of the damaged block; the
		// engine reads it, its size landing on a whole block and its samples
		// passing their CRC.
		{"the reference encoder's", noTotal, len(blocks) - 2, -250 * time.Millisecond,
			"(waxlabel ends the stream at a damaged last block a sample-free block closes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offs, _ := wvBlocks(t, tc.raw)
			k := tc.last
			if k < 0 {
				k = len(offs) - 1
			}
			raw := bytes.Clone(tc.raw)
			copy(raw[offs[k]:], "xxxx")
			clean, damaged := readBoth(t, tc.raw, "wv"), readBoth(t, raw, "wv")
			agree(t, damaged, tc.deficit, tc.why)
			if damaged.samples != clean.samples {
				t.Errorf("the engine decodes %d samples, %d with the marker whole", damaged.samples, clean.samples)
			}
		})
	}
}

// TestUncountedMusepackSV7: a header that counts no frames reads as the
// header that counts them, to both readers, and both read the length the
// reference decoder (libmpcdec r475) plays: the frames less what the last one
// lacks where the stream is true-gapless, else less the synthesis delay. The
// decay fixture's last frame is whole and the frame behind it long, as a
// loud ending at a high quality makes it; written with both of its last
// frame's counts as 0, which libmpcdec plays the same, the walk stops at that
// count and the frame behind it, not at a frame read from their bits.
func TestUncountedMusepackSV7(t *testing.T) {
	for _, name := range []string{"seek-sv7.mpc", "gapless-sv7.mpc", "decay-sv7.mpc"} {
		raw := repoFile(t, "container", "mpc", "testdata", name)
		shapes := map[string][]byte{"": raw}
		if name == "decay-sv7.mpc" {
			shapes[", counted 0"] = testutil.SV7CountedZero(t, raw)
		}
		for shape, counted := range shapes {
			t.Run(name+shape, func(t *testing.T) {
				c, u := readBoth(t, counted, "mpc"), readBoth(t, testutil.SV7Uncounted(counted), "mpc")
				agree(t, c, 0, "")
				agree(t, u, 0, "")
				if clean := readBoth(t, raw, "mpc"); c.samples != clean.samples || u.samples != clean.samples || u.dur != c.dur {
					t.Errorf("uncounted: waxlabel %v, the engine %d samples; counted: %v and %d; as written %d",
						u.dur, u.samples, c.dur, c.samples, clean.samples)
				}
			})
		}
	}
}

// TestOggBehindABadFirstPageCopy: a page-shaped copy of an Ogg stream's
// first page whose checksum fails, ahead of the stream, is no stream: both
// readers read the stream behind it, as long as it is alone.
func TestOggBehindABadFirstPageCopy(t *testing.T) {
	for _, name := range []string{"golden-vorbis.ogg", "golden-opus.opus", "golden-flac.oga"} {
		t.Run(name, func(t *testing.T) {
			raw := repoFile(t, "container", "ogg", "testdata", name)
			first := 27 + int(raw[26])
			for _, n := range raw[27 : 27+int(raw[26])] {
				first += int(n)
			}
			bad := bytes.Clone(raw[:first])
			bad[len(bad)-1] ^= 0x55
			r := readBoth(t, slices.Concat(bad, raw), "ogg")
			agree(t, r, 0, "")
			if clean := readBoth(t, raw, "ogg"); r.samples != clean.samples || r.dur != clean.dur {
				t.Errorf("waxlabel %v, the engine %d samples; the stream alone %v and %d", r.dur, r.samples, clean.dur, clean.samples)
			}
		})
	}
}

// TestOggWithABadPageAmongTheHeaders: bytes shaped as a page of the stream
// whose checksum fails, behind its first page, are passed over by both
// readers, which read the stream as long as it is without them.
func TestOggWithABadPageAmongTheHeaders(t *testing.T) {
	for _, name := range []string{"golden-vorbis.ogg", "golden-opus.opus", "golden-flac.oga"} {
		t.Run(name, func(t *testing.T) {
			raw := repoFile(t, "container", "ogg", "testdata", name)
			end := func(off int) int {
				e := off + 27 + int(raw[off+26])
				for _, n := range raw[off+27 : off+27+int(raw[off+26])] {
					e += int(n)
				}
				return e
			}
			first := end(0)
			bad := bytes.Clone(raw[first:end(first)])
			bad[22] ^= 0x33
			r := readBoth(t, slices.Concat(raw[:first], bad, raw[first:]), "ogg")
			agree(t, r, 0, "")
			if clean := readBoth(t, raw, "ogg"); r.samples != clean.samples || r.dur != clean.dur {
				t.Errorf("waxlabel %v, the engine %d samples; the stream alone %v and %d", r.dur, r.samples, clean.dur, clean.samples)
			}
		})
	}
}

// TestOggWithAHeaderPageDamagedInPlace: the page behind the stream's first,
// which holds its other headers, its checksum failing. FLAC decodes without
// the metadata blocks it held, and both readers read the stream as long as
// it is whole, as ffmpeg decodes it. Opus and Vorbis require the comment
// header it held: named entries, the engine refusing the stream as ffmpeg
// does, while waxlabel, which reads a page whatever its checksum, reads it
// whole. With the page's body damaged in place of its checksum, waxlabel
// refuses both too.
func TestOggWithAHeaderPageDamagedInPlace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refused string // what the engine's refusal names, "" for none
	}{
		{"golden-flac.oga", ""},
		{"ref-flac.oga", ""},
		{"golden-opus.opus", "not OpusTags"},
		{"golden-vorbis.ogg", "comment header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := repoFile(t, "container", "ogg", "testdata", tc.name)
			first := 27 + int(raw[26])
			for _, n := range raw[27 : 27+int(raw[26])] {
				first += int(n)
			}
			damaged := bytes.Clone(raw)
			damaged[first+22] ^= 0x33
			r, clean := readBoth(t, damaged, "ogg"), readBoth(t, raw, "ogg")
			if tc.refused != "" {
				if r.err != nil || r.dur != clean.dur || r.nativeErr == nil || !strings.Contains(r.nativeErr.Error(), tc.refused) {
					t.Errorf("waxlabel read %v (%v) of %v, the engine %v; want waxlabel reading it whole and the engine refusing, naming %q",
						r.dur, r.err, clean.dur, r.nativeErr, tc.refused)
				}
				return
			}
			agree(t, r, 0, "")
			if r.samples != clean.samples || r.dur != clean.dur {
				t.Errorf("waxlabel %v, the engine %d samples; the stream whole %v and %d", r.dur, r.samples, clean.dur, clean.samples)
			}
		})
	}
}
