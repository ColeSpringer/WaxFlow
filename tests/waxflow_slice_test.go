package waxflow_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/pcm"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// sliceOf opens raw and bounds it to [from, to). The Media owns the opened
// source, so closing the slice closes everything.
func sliceOf(t *testing.T, e *waxflow.Engine, raw []byte, from, to int64) format.Media {
	t.Helper()
	med, err := e.OpenStream(container.BytesSource(raw), "wav")
	if err != nil {
		t.Fatal(err)
	}
	sl, err := waxflow.Slice(med, from, to)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	return sl
}

// TestSliceSplitRoundTrip is M24a's gate, and it proves two things with one
// assertion: a split at arbitrary cut points is sample-exact, and Concat is
// Slice's inverse.
//
// One continuous signal is cut into pieces at cut points that are on no
// convenient boundary, each piece is encoded to FLAC through its own slice,
// then every piece is decoded and concatenated back. The result must be the
// original bit for bit. A transient at any piece's sample 0, a lost or
// repeated sample at any cut, or an off-by-one in the window arithmetic all
// fail here.
//
// FLAC at the source rate is the case that matters and the reason this is
// exact rather than nearly exact: the chain has no resampler and no
// limiter, so there is no state to prime and each piece's sample 0 is the
// source's sample from, bit for bit.
func TestSliceSplitRoundTrip(t *testing.T) {
	const frames = 200000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(44100, 2, audio.DefaultLayout(2))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 4242)
	raw := wavFrom(t, cfg, whole)

	// Cut points on no convenient boundary: not chunk-aligned, not
	// frame-aligned, and one of them landing at a CD frame offset the way a
	// real CUE sheet's would (588 samples per frame at 44100).
	cuts := []int64{0, 33 * 588, 45197, 118_000, 176_543, frames}
	e := waxflow.New()

	pieces := make([][]byte, 0, len(cuts)-1)
	for i := 0; i+1 < len(cuts); i++ {
		from, to := cuts[i], cuts[i+1]
		sl := sliceOf(t, e, raw, from, to)
		if got := sl.Info().Default().Samples; got != to-from {
			sl.Close()
			t.Fatalf("piece %d promises %d samples, want %d", i, got, to-from)
		}
		var out bytes.Buffer
		_, err := e.TranscodeMedia(context.Background(), sl, &out, waxflow.TranscodeOptions{Format: "flac"})
		sl.Close()
		if err != nil {
			t.Fatalf("piece %d: %v", i, err)
		}
		pieces = append(pieces, out.Bytes())
	}

	// Rejoin. Probing each piece and wiring it as a timeline member is
	// exactly what a caller with a split album does.
	members := make([]waxflow.ConcatSource, len(pieces))
	for i, p := range pieces {
		info, err := e.Probe(context.Background(), container.BytesSource(p), "flac", nil)
		if err != nil {
			t.Fatal(err)
		}
		members[i] = waxflow.ConcatSource{
			Track: info.Default(),
			Open:  func() (format.Media, error) { return e.OpenStream(container.BytesSource(p), "flac") },
		}
	}
	joined, err := waxflow.Concat(members, waxflow.ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer joined.Close()
	if got := joined.Info().Default().Samples; got != frames {
		t.Fatalf("the rejoined timeline promises %d samples, want %d", got, frames)
	}
	got := drainMedia(t, joined, frames)
	defer audio.Put(got)
	equalPCM(t, whole, got)
}

// TestSliceWindow pins the window arithmetic directly: the span's sample 0
// is the source's sample from, and it delivers exactly to-from samples.
func TestSliceWindow(t *testing.T) {
	const frames = 40000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 2, audio.DefaultLayout(2))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 77)
	raw := wavFrom(t, cfg, whole)
	e := waxflow.New()

	for _, tc := range []struct {
		name     string
		from, to int64
	}{
		{"interior", 9001, 27333},
		{"from the top", 0, 12345},
		{"to the end", 31000, frames},
		{"the whole thing", 0, frames},
		{"one sample", 1234, 1235},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sl := sliceOf(t, e, raw, tc.from, tc.to)
			defer sl.Close()
			want := audio.Get(f, int(tc.to-tc.from))
			defer audio.Put(want)
			want.N = int(tc.to - tc.from)
			audio.CopyFrames(want, 0, whole, int(tc.from), want.N)

			got := drainMedia(t, sl, int(tc.to-tc.from))
			defer audio.Put(got)
			if got.N != int(tc.to-tc.from) {
				t.Fatalf("span delivered %d samples, want %d", got.N, tc.to-tc.from)
			}
			equalPCM(t, want, got)
		})
	}
}

// TestSliceEndTrimNeedsNoSeek is F3's case, and it pins a property worth
// keeping: a span that only trims the end never seeks, so it works over a
// source that cannot seek at all.
func TestSliceEndTrimNeedsNoSeek(t *testing.T) {
	const frames = 20000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 3)
	raw := wavFrom(t, cfg, whole)

	e := waxflow.New()
	med, err := e.OpenStream(container.BytesSource(raw), "wav")
	if err != nil {
		t.Fatal(err)
	}
	sl, err := waxflow.Slice(unseekableMedia{med}, 0, 5000)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	defer sl.Close()
	got := drainMedia(t, sl, 5000)
	defer audio.Put(got)
	if got.N != 5000 {
		t.Fatalf("end trim delivered %d samples, want 5000", got.N)
	}
	want := audio.Get(f, 5000)
	defer audio.Put(want)
	want.N = 5000
	audio.CopyFrames(want, 0, whole, 0, 5000)
	equalPCM(t, want, got)
}

// unseekableMedia hides SeekSample behind a refusal, so a test can prove a
// path never reaches for it.
type unseekableMedia struct{ format.Media }

func (unseekableMedia) SeekSample(context.Context, int64) (int64, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestSliceSeek(t *testing.T) {
	const frames = 40000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 2, audio.DefaultLayout(2))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 5150)
	raw := wavFrom(t, cfg, whole)
	e := waxflow.New()

	const from, to = 10000, 30000
	sl := sliceOf(t, e, raw, from, to)
	defer sl.Close()

	// A seek inside the window is relative to the window, and lands there
	// exactly: the sample read after it is the source's from+target.
	landed, err := sl.SeekSample(context.Background(), 4000)
	if err != nil {
		t.Fatal(err)
	}
	if landed != 4000 {
		t.Fatalf("seek landed at %d, want 4000 on the span's own timeline", landed)
	}
	buf := audio.Get(f, 16)
	defer audio.Put(buf)
	if err := sl.ReadChunk(buf); err != nil {
		t.Fatal(err)
	}
	if buf.Pos != 4000 {
		t.Errorf("chunk after seek is stamped %d, want 4000", buf.Pos)
	}
	want := audio.Get(f, 16)
	defer audio.Put(want)
	want.N = buf.N
	audio.CopyFrames(want, 0, whole, from+4000, buf.N)
	equalPCM(t, want, buf)

	// Past the window's end lands at its end, as a Media does at the end of
	// a file, and reads nothing more.
	landed, err = sl.SeekSample(context.Background(), 999999)
	if err != nil {
		t.Fatal(err)
	}
	if landed != to-from {
		t.Fatalf("a seek past the span landed at %d, want its end %d", landed, to-from)
	}
	if err := sl.ReadChunk(buf); err != io.EOF {
		t.Errorf("reading past the span's end = %v, want io.EOF", err)
	}
}

func TestSliceRejects(t *testing.T) {
	const frames = 10000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 1)
	raw := wavFrom(t, cfg, whole)
	e := waxflow.New()

	for _, tc := range []struct {
		name     string
		from, to int64
		want     string
	}{
		{"negative start", -1, 100, "negative span start"},
		{"inverted", 500, 100, "ends before it starts"},
		{"bad sentinel", 0, -7, "want a sample offset"},
		{"start past the end", frames + 1, -1, "past the source's"},
		{"end past the end", 0, frames + 1, "past the source's"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			med, err := e.OpenStream(container.BytesSource(raw), "wav")
			if err != nil {
				t.Fatal(err)
			}
			defer med.Close()
			_, err = waxflow.Slice(med, tc.from, tc.to)
			if err == nil {
				t.Fatalf("Slice(%d, %d) succeeded, want an error mentioning %q", tc.from, tc.to, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestSliceShortSourceFails pins the enforcement half of a bounded span: a
// span declares a length, a plan promises a segment count built from it, so
// a source that ends early has to fail loudly rather than deliver a short
// stream and a tail of 404s.
func TestSliceShortSourceFails(t *testing.T) {
	const frames = 10000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 9)
	raw := wavFrom(t, cfg, whole)

	e := waxflow.New()
	med, err := e.OpenStream(container.BytesSource(raw), "wav")
	if err != nil {
		t.Fatal(err)
	}
	// A Media that lies: its headers promise the full length, but it stops
	// early. That is the mismatched-CUE-sheet case, arrived at from the
	// other side.
	sl, err := waxflow.Slice(&truncatedMedia{Media: med, at: 4000}, 0, frames)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	defer sl.Close()

	buf := audio.Get(f, audio.StandardChunk)
	defer audio.Put(buf)
	for {
		err := sl.ReadChunk(buf)
		if err == nil {
			continue
		}
		if err == io.EOF {
			t.Fatal("a span whose source ended early returned io.EOF; it must fail rather than deliver a short stream")
		}
		if !strings.Contains(err.Error(), "holds less audio than its headers declare") {
			t.Fatalf("error = %v, want it to name the mismatch", err)
		}
		// The bytes were fetched fine; the file ending short of what it
		// declares is damage, the same answer container.ShortRead gives.
		if got := waxerr.CodeOf(err); got != waxerr.CodeMalformedInput {
			t.Fatalf("code = %s, want %s: a source that ended early is damage, not an I/O failure",
				got, waxerr.CodeMalformedInput)
		}
		return
	}
}

// TestSliceBlindSpanOutrunningItsSourceIsABadRequest pins the other cause an
// early end can have. A source that declared no total, or only an advisory
// one, gave SpanTrack nothing to check the cut points against, so when the
// audio runs out inside the span the file has not lied about anything: the
// cut list is what reached past it, and nobody measured first. Blaming the
// file there would send a user to re-rip a healthy disc.
func TestSliceBlindSpanOutrunningItsSourceIsABadRequest(t *testing.T) {
	const frames = 10000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 9)
	raw := wavFrom(t, cfg, whole)

	for _, tc := range []struct {
		name     string
		samples  int64
		advisory bool
	}{
		{"unknown total", -1, false},
		{"advisory total", frames, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := waxflow.New()
			med, err := e.OpenStream(container.BytesSource(raw), "wav")
			if err != nil {
				t.Fatal(err)
			}
			declaring := &declaringMedia{Media: med, samples: tc.samples, advisory: tc.advisory}
			sl, err := waxflow.Slice(&truncatedMedia{Media: declaring, at: 4000}, 0, frames)
			if err != nil {
				med.Close()
				t.Fatal(err)
			}
			defer sl.Close()

			buf := audio.Get(f, audio.StandardChunk)
			defer audio.Put(buf)
			for {
				err := sl.ReadChunk(buf)
				if err == nil {
					continue
				}
				if err == io.EOF {
					t.Fatal("a span whose source ended early returned io.EOF")
				}
				if got := waxerr.CodeOf(err); got != waxerr.CodeInvalidRequest {
					t.Fatalf("code = %s, want %s: the source declared nothing it could have lied about",
						got, waxerr.CodeInvalidRequest)
				}
				if !strings.Contains(err.Error(), "never checked against a measured length") {
					t.Fatalf("error = %v, want it to say the cut points went unchecked", err)
				}
				return
			}
		})
	}
}

// TestSliceOpenSpanOfAnExactSourceThatEndsEarlyFails: an open span over a
// length its source stands behind fails a short delivery, with a code naming
// whose length was wrong: a decode count is internal, a file's claim malformed.
func TestSliceOpenSpanOfAnExactSourceThatEndsEarlyFails(t *testing.T) {
	const frames, from, at = 10000, 1000, 4000
	const want = "ended 4000 samples into a span that declared 9000"
	raw, _ := ratedWAV(t, 48000, 1, frames, 9)
	e := waxflow.New()
	for _, tc := range []struct {
		name string
		// source dresses the truncated WAV as the origin of its length.
		source func(short format.Media) format.Media
		code   waxerr.Code
	}{
		{"a declared exact length", func(m format.Media) format.Media { return m }, waxerr.CodeMalformedInput},
		{"a measure counted by decoding", func(m format.Media) format.Media {
			return measuredAs(t, &declaringMedia{Media: m, samples: frames, advisory: true}, countedLen(frames))
		}, waxerr.CodeInternal},
		{"a decode count behind a wrapper", func(m format.Media) format.Media {
			return struct{ format.Media }{measuredAs(t, m, countedLen(frames))}
		}, waxerr.CodeInternal},
		{"a measure found by seeking past the end", func(m format.Media) format.Media {
			return measuredAs(t, &declaringMedia{Media: m, samples: frames}, measuredLen(frames))
		}, waxerr.CodeMalformedInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.source(shortWAV(t, e, raw, at))
			sl, err := waxflow.Slice(src, from, waxflow.ToEnd)
			if err != nil {
				src.Close()
				t.Fatal(err)
			}
			defer sl.Close()
			_, err = readToFailure(t, sl)
			wantShort(t, err, tc.code, want)
		})
	}

	// The golden's sample table counts 960 samples a packet and its Opus
	// packets hold 480, so the seek route measures past what a read delivers:
	// how far past depends on where its pre-rolled landing falls.
	t.Run("a measure read off a sample table", func(t *testing.T) {
		open := opener(t, filepath.Join("..", "container", "mp4", "testdata", "golden", "golden-progressive-opus.mp4"), "mp4")
		first := open()
		track, err := waxflow.MeasureLength(t.Context(), first)
		first.Close()
		if err != nil {
			t.Fatal(err)
		}
		if track.Samples <= from {
			t.Fatalf("the golden measures %d samples, want a length past the span's start %d", track.Samples, from)
		}
		if held := readLength(t, open()); held >= track.Samples {
			t.Fatalf("a read of the golden delivers %d of its measured %d; this cell needs one that runs short",
				held, track.Samples)
		}
		sl, err := waxflow.SliceMeasured(context.Background(), open(), track, from, waxflow.ToEnd)
		if err != nil {
			t.Fatal(err)
		}
		defer sl.Close()
		n, err := readToFailure(t, sl)
		wantShort(t, err, waxerr.CodeMalformedInput,
			fmt.Sprintf("ended %d samples into a span that declared %d", n, track.Samples-from))
	})
}

// TestSliceShortOfADecodedCountIsInternal: a bounded span declares its own
// arithmetic, but a source ending inside it is judged by where the source's
// total came from, as an open span's is. Counted by decoding the very source
// that then delivered less, the shortfall is the engine's own.
func TestSliceShortOfADecodedCountIsInternal(t *testing.T) {
	const frames, at = 10000, 4000
	raw, _ := ratedWAV(t, 48000, 1, frames, 9)
	src := measuredAs(t, &declaringMedia{Media: shortWAV(t, waxflow.New(), raw, at),
		samples: frames, advisory: true}, countedLen(frames))
	sl, err := waxflow.Slice(src, 1000, 9000)
	if err != nil {
		src.Close()
		t.Fatal(err)
	}
	defer sl.Close()
	_, err = readToFailure(t, sl)
	wantShort(t, err, waxerr.CodeInternal, "ended 4000 samples into a span that declared 8000")
}

// TestSliceOpenSpanOfAnUnverifiedSourceEndsQuietly: a source that does not
// stand behind its total gives an open span no length to hold it to, so the
// span ends where the audio does, as the unsliced source would.
func TestSliceOpenSpanOfAnUnverifiedSourceEndsQuietly(t *testing.T) {
	const frames, from, at = 10000, 1000, 4000

	// An MP3's Xing count is declared, never verified at open.
	t.Run("a Xing count", func(t *testing.T) {
		raw := truncatedMP3(t, 100)
		whole, err := format.Open(container.BytesSource(raw), "mp3", nil)
		if err != nil {
			t.Fatal(err)
		}
		held, err := waxflow.MeasureLength(t.Context(), whole)
		whole.Close()
		if err != nil {
			t.Fatal(err)
		}
		sl, _ := openCountedSlice(t, raw, from, waxflow.ToEnd)
		declared := sl.Info().Default().Samples
		if held.Samples-from >= declared {
			sl.Close()
			t.Fatalf("the span declares %d and the file holds %d past its start; this cell needs a short source",
				declared, held.Samples-from)
		}
		if got, want := readLength(t, sl), held.Samples-from; got != want {
			t.Errorf("the span delivered %d samples, want the %d the file holds", got, want)
		}
	})

	raw, _ := ratedWAV(t, 48000, 1, frames, 9)
	e := waxflow.New()
	for _, tc := range []struct {
		name     string
		samples  int64
		advisory bool
	}{
		{"an advisory total", frames, true},
		{"an unknown total", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &declaringMedia{Media: shortWAV(t, e, raw, at), samples: tc.samples, advisory: tc.advisory}
			sl, err := waxflow.Slice(src, from, waxflow.ToEnd)
			if err != nil {
				src.Close()
				t.Fatal(err)
			}
			if got := readLength(t, sl); got != at {
				t.Errorf("the span delivered %d samples, want the %d the source holds past its start", got, at)
			}
		})
	}
}

// TestSliceOpenSpanAllowsAnOverDeliveringSource: an open span is held against
// a shortfall only, so a source that delivers past its measure ends cleanly.
// The source is a fragmented recording measured while it was being written,
// two fragments in, and read once it had grown to four: the measure is exact
// for what it counted, and the file has more.
func TestSliceOpenSpanAllowsAnOverDeliveringSource(t *testing.T) {
	const from = 1000
	raw, err := os.ReadFile(repoPath("container", "mp4", "testdata", "frag300-aac.m4a"))
	if err != nil {
		t.Fatal(err)
	}
	var moofs []int
	for off, size := 0, 0; off+8 <= len(raw); off += size {
		if size = int(binary.BigEndian.Uint32(raw[off:])); size < 8 {
			t.Fatalf("a box of %d bytes at %d", size, off)
		}
		if string(raw[off+4:off+8]) == "moof" {
			moofs = append(moofs, off)
		}
	}
	if len(moofs) < 3 {
		t.Fatalf("%d moofs, want at least three", len(moofs))
	}
	e := waxflow.New()
	open := func(b []byte) format.Media {
		t.Helper()
		med, err := e.OpenStream(container.BytesSource(b), "")
		if err != nil {
			t.Fatal(err)
		}
		return med
	}
	first := open(raw[:moofs[2]]) // the recording so far: whole fragments
	measured, err := waxflow.MeasureLength(t.Context(), first)
	first.Close()
	if err != nil {
		t.Fatal(err)
	}
	src := measuredAs(t, open(raw), measured)
	sl, err := waxflow.Slice(src, from, waxflow.ToEnd)
	if err != nil {
		src.Close()
		t.Fatal(err)
	}
	span := sl.Info().Default()
	if !span.SamplesExact {
		sl.Close()
		t.Fatalf("the span's length is not exact (%+v); this cell needs one the source stands behind", span)
	}
	if got := readLength(t, sl); got <= span.Samples {
		t.Errorf("the span delivered %d of the %d it declared; this cell needs a source that delivers past its measure",
			got, span.Samples)
	}
}

// shortWAV opens raw, a WAV, as a Media whose stream stops after at delivered
// samples while riff still declares the whole length, exactly.
func shortWAV(t *testing.T, e *waxflow.Engine, raw []byte, at int64) format.Media {
	t.Helper()
	med, err := e.OpenStream(container.BytesSource(raw), "wav")
	if err != nil {
		t.Fatal(err)
	}
	return &truncatedMedia{Media: med, at: at}
}

// readToFailure reads med until it fails and returns the samples it delivered
// first and the error. A clean end fails the test: it is the short stream a
// length the source stood behind rules out.
func readToFailure(t *testing.T, med format.Media) (int64, error) {
	t.Helper()
	n, err := readCount(med)
	if err == nil {
		t.Fatalf("the stream ended cleanly after %d samples; a short delivery must fail", n)
	}
	return n, err
}

// wantShort checks that err refuses a short delivery with code and names the
// counts in want.
func wantShort(t *testing.T, err error, code waxerr.Code, want string) {
	t.Helper()
	if got := waxerr.CodeOf(err); got != code {
		t.Errorf("code = %s, want %s: %v", got, code, err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to say %q", err, want)
	}
}

// measuredLen is a measure of n samples; countedLen one MeasureLength counted
// by decoding.
func measuredLen(n int64) container.Track { return container.Track{Samples: n} }
func countedLen(n int64) container.Track  { return container.Track{Samples: n, SamplesCounted: true} }

// TestMeasureLengthMarksADecodeCount: only a length MeasureLength counted by
// decoding is marked so, the mark a short span reads its code from. One a
// walk settles is not, though it was advisory until walked.
func TestMeasureLengthMarksADecodeCount(t *testing.T) {
	const frames = 10000
	raw, _ := ratedWAV(t, 48000, 1, frames, 9)
	for _, tc := range []struct {
		name    string
		dress   func(format.Media) format.Media
		counted bool
	}{
		{"an advisory length", func(m format.Media) format.Media {
			return &declaringMedia{Media: m, samples: frames, advisory: true}
		}, true},
		{"one a walk settles", func(m format.Media) format.Media {
			return &settlingMedia{declaringMedia{Media: m, samples: frames, advisory: true}}
		}, false},
		{"one the open settled", func(m format.Media) format.Media { return m }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			med := tc.dress(openBytes(t, raw, "wav"))
			defer med.Close()
			tr, err := waxflow.MeasureLength(t.Context(), med)
			if err != nil {
				t.Fatal(err)
			}
			if tr.Samples != frames || tr.SamplesCounted != tc.counted {
				t.Errorf("%d samples, counted %v; want %d, counted %v", tr.Samples, tr.SamplesCounted, frames, tc.counted)
			}
		})
	}
}

// declaringMedia reports a total of its own in place of the source's, exact
// or advisory as its fields say.
type declaringMedia struct {
	format.Media
	samples         int64
	exact, advisory bool
}

func (m *declaringMedia) Info() *format.Info {
	in := *m.Media.Info()
	in.Tracks = slices.Clone(in.Tracks)
	for i := range in.Tracks {
		tr := &in.Tracks[i]
		tr.Samples, tr.SamplesExact, tr.SamplesAdvisory = m.samples, m.exact, m.advisory
	}
	return &in
}

// settlingMedia is a declaringMedia whose walk makes its total exact, as a
// WMA v1/v2 frame walk settles ASF's rounded duration.
type settlingMedia struct{ declaringMedia }

func (m *settlingMedia) Walk(context.Context) error {
	m.exact, m.advisory = true, false
	return nil
}

func (m *settlingMedia) Walked() bool { return m.exact }

// truncatedMedia ends the stream early while its Info still promises the
// full length. It stops once it has delivered at samples, wherever a seek put
// it first.
type truncatedMedia struct {
	format.Media
	at   int64
	seen int64
}

func (m *truncatedMedia) ReadChunk(dst *audio.Buffer) error {
	if m.seen >= m.at {
		return io.EOF
	}
	if err := m.Media.ReadChunk(dst); err != nil {
		return err
	}
	if left := m.at - m.seen; int64(dst.N) > left {
		dst.N = int(left)
	}
	m.seen += int64(dst.N)
	return nil
}

// flakyMedia refuses its first seeks and then behaves. A source that cannot
// seek right now (a ranged request dropped, a sidecar index rejected
// mid-stream) is the case a span's lazy start has to survive: the start is
// the one thing standing between a read and the wrong audio.
type flakyMedia struct {
	format.Media
	fails int // seeks left to refuse; a negative refuses every one
}

func (m *flakyMedia) SeekSample(ctx context.Context, target int64) (int64, error) {
	if m.fails != 0 {
		m.fails--
		return 0, errors.New("waxflow_test: the source refused a seek")
	}
	return m.Media.SeekSample(ctx, target)
}

// TestSliceFailedStartDeliversNothing pins that a span whose positioning
// failed answers no read with samples anyway.
//
// The failure it catches is silent and total. A span that marks itself
// started before the seek that can fail reports the error exactly once, and
// then reads on from wherever the source happens to sit, which is its own
// sample 0: every sample after that is the wrong audio carrying a position
// the span does not hold, and nothing downstream can tell.
func TestSliceFailedStartDeliversNothing(t *testing.T) {
	const frames, from = 20000, 1000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 24)
	raw := wavFrom(t, cfg, whole)

	e := waxflow.New()
	med, err := e.OpenStream(container.BytesSource(raw), "wav")
	if err != nil {
		t.Fatal(err)
	}
	sl, err := waxflow.Slice(&flakyMedia{Media: med, fails: -1}, from, 5000)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	defer sl.Close()

	buf := audio.Get(f, 8)
	defer audio.Put(buf)
	if err := sl.ReadChunk(buf); err == nil {
		t.Fatal("a span whose seek failed delivered a chunk")
	}
	// The second read is the whole point. The first one reported the
	// failure; a span that took the failure for a position hands this one the
	// source's sample 0, stamped as the window's.
	if err := sl.ReadChunk(buf); err == nil {
		t.Fatalf("the read after a failed seek delivered %d samples stamped %d; "+
			"the span was never positioned, so it has no samples to give", buf.N, buf.Pos)
	}
}

// TestSliceFailedStartRetries pins the other half of the same choice: the
// window's start is one fixed target for the life of the Media, so a source
// that refuses one seek and then answers leaves the span able to reach it,
// and the audio the next read delivers is the window's own.
func TestSliceFailedStartRetries(t *testing.T) {
	const frames, from = 20000, 1000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(48000, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 25)
	raw := wavFrom(t, cfg, whole)

	e := waxflow.New()
	med, err := e.OpenStream(container.BytesSource(raw), "wav")
	if err != nil {
		t.Fatal(err)
	}
	sl, err := waxflow.Slice(&flakyMedia{Media: med, fails: 1}, from, 5000)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	defer sl.Close()

	buf := audio.Get(f, 8)
	defer audio.Put(buf)
	if err := sl.ReadChunk(buf); err == nil {
		t.Fatal("a span whose seek failed delivered a chunk")
	}
	if err := sl.ReadChunk(buf); err != nil {
		t.Fatalf("a span did not re-attempt its start after a failed seek: %v", err)
	}
	if buf.Pos != 0 {
		t.Errorf("chunk is stamped %d, want the window's sample 0", buf.Pos)
	}
	// What it delivers is the window's sample 0, not the source's: the seek
	// that never succeeded cannot be what a read reads past.
	want := audio.Get(f, 8)
	defer audio.Put(want)
	want.N = buf.N
	audio.CopyFrames(want, 0, whole, from, buf.N)
	equalPCM(t, want, buf)
}

// chapteredMedia gives a Media a chapter list, which the WAV a test can build
// has no form for. Slice reads the list off Info and nothing else, so this is
// the whole of what it takes to put one in front of a span.
type chapteredMedia struct {
	format.Media
	info format.Info
}

func (m *chapteredMedia) Info() *format.Info { return &m.info }

// TestSliceChapters pins that a span rebases the source's chapters onto its
// own timeline: shifted so the window starts at zero, clipped to the window,
// and with everything outside it gone.
//
// Forwarded chapters fail nowhere and are wrong everywhere downstream. A
// consumer reads the list off Info and writes it into what it produces, so a
// split job stamps every piece of an album with the whole album's chapters,
// at the times they sat at in a file the piece is not.
func TestSliceChapters(t *testing.T) {
	const rate = 48000
	// The bounded cases all cut [1s, 3s) out of a 4.16 s source.
	const from, to = 1 * rate, 3 * rate
	ms := func(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

	cases := []struct {
		name     string
		from, to int64
		in, want []container.Chapter
	}{
		{
			name: "shifted, clipped, and dropped",
			from: from, to: to,
			in: []container.Chapter{
				{Start: 0, End: ms(600), Title: "before"},
				{Start: ms(600), End: ms(1400), Title: "front"},
				{Start: ms(1400), End: ms(2000), Title: "inside"},
				{Start: ms(2000), End: ms(3400), Title: "back"},
				{Start: ms(3400), End: ms(4000), Title: "after"},
			},
			// The straddlers keep their titles and the part of their range
			// the window holds; what lies wholly outside is not the span's.
			want: []container.Chapter{
				{Start: 0, End: ms(400), Title: "front"},
				{Start: ms(400), End: ms(1000), Title: "inside"},
				{Start: ms(1000), End: ms(2000), Title: "back"},
			},
		},
		{
			// The window's bounds are exclusive at the far end, exactly as
			// the span's samples are.
			name: "the edges are the window's own",
			from: from, to: to,
			in: []container.Chapter{
				{Start: 0, End: ms(1000), Title: "ends where the window starts"},
				{Start: ms(1000), End: ms(2000), Title: "starts where the window starts"},
				{Start: ms(3000), End: ms(3500), Title: "starts where the window ends"},
			},
			want: []container.Chapter{
				{Start: 0, End: ms(1000), Title: "starts where the window starts"},
			},
		},
		{
			// A zero End is the start-only form: it stays zero, because what
			// a consumer resolves it against (the next chapter, the end of
			// the stream) is already this span's own.
			name: "start-only chapters keep their open end",
			from: from, to: to,
			in: []container.Chapter{
				{Start: 0, Title: "one"},
				{Start: ms(2000), Title: "two"},
			},
			want: []container.Chapter{
				{Start: 0, Title: "one"},
				{Start: ms(1000), Title: "two"},
			},
		},
		{
			// Where a start-only chapter ends is the next one's start, which
			// is what decides whether it reaches the window at all: "one" is
			// over at 500 ms and the window has none of it, while "two" runs
			// to the end of the stream and holds the whole window.
			name: "a start-only chapter the next one ends before the window",
			from: from, to: to,
			in: []container.Chapter{
				{Start: 0, Title: "one"},
				{Start: ms(500), Title: "two"},
			},
			want: []container.Chapter{
				{Start: 0, Title: "two"},
			},
		},
		{
			// The open form holds the source to no length of its own, so it
			// clips nothing at the far end either.
			name: "an open window clips only its front",
			from: from, to: waxflow.ToEnd,
			in: []container.Chapter{
				{Start: 0, End: ms(600), Title: "before"},
				{Start: ms(600), End: ms(1400), Title: "front"},
				{Start: ms(1400), End: ms(2000), Title: "inside"},
				{Start: ms(2000), End: ms(3400), Title: "back"},
				{Start: ms(3400), End: ms(4000), Title: "after"},
			},
			want: []container.Chapter{
				{Start: 0, End: ms(400), Title: "front"},
				{Start: ms(400), End: ms(1000), Title: "inside"},
				{Start: ms(1000), End: ms(2400), Title: "back"},
				{Start: ms(2400), End: ms(3000), Title: "after"},
			},
		},
	}
	// The start-only form at the window's edges. Two chapters sharing the
	// window's start make the first one empty, and it is still inside: a
	// span from the top of a file lists what a probe of it lists. One that
	// runs out exactly at the window's start is still outside.
	cases = append(cases,
		struct {
			name     string
			from, to int64
			in, want []container.Chapter
		}{
			name: "a start-only tie at the window start survives",
			from: 0, to: to,
			in: []container.Chapter{
				{Start: 0, Title: "empty"},
				{Start: 0, Title: "first"},
				{Start: ms(1400), Title: "inside"},
			},
			want: []container.Chapter{
				{Start: 0, Title: "empty"},
				{Start: 0, Title: "first"},
				{Start: ms(1400), Title: "inside"},
			},
		},
		struct {
			name     string
			from, to int64
			in, want []container.Chapter
		}{
			name: "a start-only chapter ending at the window start is outside",
			from: from, to: to,
			in: []container.Chapter{
				{Start: ms(600), Title: "before"},
				{Start: ms(1000), Title: "at"},
				{Start: ms(1400), Title: "inside"},
			},
			want: []container.Chapter{
				{Start: 0, Title: "at"},
				{Start: ms(400), Title: "inside"},
			},
		},
	)

	const frames = 200_000
	cfg := pcm.Config{Bits: 16}
	f := cfg.PCMFormat(rate, 1, audio.DefaultLayout(1))
	whole := audio.Get(f, frames)
	defer audio.Put(whole)
	whole.N = frames
	synth(whole, 26)
	raw := wavFrom(t, cfg, whole)
	e := waxflow.New()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			med, err := e.OpenStream(container.BytesSource(raw), "wav")
			if err != nil {
				t.Fatal(err)
			}
			info := *med.Info()
			info.Chapters = tc.in
			sl, err := waxflow.Slice(&chapteredMedia{Media: med, info: info}, tc.from, tc.to)
			if err != nil {
				med.Close()
				t.Fatal(err)
			}
			defer sl.Close()
			if got := sl.Info().Chapters; !slices.Equal(got, tc.want) {
				t.Errorf("chapters =\n\t%+v\nwant\n\t%+v", got, tc.want)
			}
		})
	}
}

// TestSliceForwardsLiveWarnings pins the wrapper's half of the live-warning
// rule: a span copies its media's Info once and refreshes the two live lists
// from it on every call, so damage the read reaches inside the window shows
// through the span the way it shows on the media.
func TestSliceForwardsLiveWarnings(t *testing.T) {
	clean, err := os.ReadFile(repoPath("testdata", "sine-untagged.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	e := waxflow.New()
	med, err := e.OpenStream(container.BytesSource(testutil.ZeroMiddle(clean, 2048)), "mp3")
	if err != nil {
		t.Fatal(err)
	}
	sl, err := waxflow.Slice(med, 1152, waxflow.ToEnd)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	defer sl.Close()
	info := sl.Info()
	if len(info.Warnings) != 0 {
		t.Fatalf("warnings at open = %v, want none: the head is clean", info.Warnings)
	}
	audio.Put(drainMedia(t, sl, 30000))
	if again := sl.Info(); again != info {
		t.Fatal("the span handed out a different *Info after the read")
	}
	if !slices.ContainsFunc(info.Warnings, func(s string) bool { return strings.Contains(s, "unparsable bytes skipped") }) {
		t.Errorf("warnings after the read = %v, want the skipped bytes forwarded from the media", info.Warnings)
	}
}

// walkCounter wraps a Media and counts the deferred walks run through it. It
// is how a cell tells "the span confirmed its length" from "the span was
// exact already": both end with the right number, and only one reads the file.
type walkCounter struct {
	format.Media
	walks int
}

func (w *walkCounter) Walk(ctx context.Context) error {
	w.walks++
	return format.WalkMedia(ctx, w.Media)
}

func (w *walkCounter) Walked() bool { return format.MediaWalked(w.Media) }

// truncatedMP3 is sine-cbr128.mp3 with n bytes taken off its tail: its Xing
// frame count still declares 22050 samples and the frames no longer hold them.
// It is the one shape a header on an unpatchable destination must not commit
// to (see the confirmable-length rule in waxflow.go).
func truncatedMP3(t *testing.T, n int) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	return raw[:len(raw)-n]
}

// openCountedSlice opens raw through a walk counter and bounds it to
// [from, to), returning the span and the counter.
func openCountedSlice(t *testing.T, raw []byte, from, to int64) (format.Media, *walkCounter) {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	wc := &walkCounter{Media: med}
	sl, err := waxflow.Slice(wc, from, to)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	return sl, wc
}

// TestSliceConfirmsItsOwnLength: an open-ended span of a source whose total is
// a declaration (an MP3's Xing count) confirms that total before a header
// commits to it.
//
// The destination is what makes it necessary. On a pipe the WAV header is the
// length, written first and never revisited, so projecting a declared count the
// frames cannot fill fails at End with the whole body already on the wire. The
// span is not a file, so nothing about it answers format.Walker; what it
// answers is format.LengthConfirmer, which runs the inner walk and re-derives
// the window from what it found.
func TestSliceConfirmsItsOwnLength(t *testing.T) {
	const from = 1000
	raw := truncatedMP3(t, 100)
	e := waxflow.New()

	// The numbers this rests on, read off the file rather than assumed.
	whole, _ := openCountedSlice(t, raw, 0, waxflow.ToEnd)
	declared := whole.Info().Default().Samples
	if err := whole.(format.LengthConfirmer).ConfirmLength(context.Background()); err != nil {
		t.Fatal(err)
	}
	held := whole.Info().Default().Samples
	whole.Close()
	if held >= declared {
		t.Fatalf("the fixture holds %d of its declared %d; this cell needs a truncated source", held, declared)
	}

	t.Run("a destination that cannot be patched", func(t *testing.T) {
		sl, wc := openCountedSlice(t, raw, from, waxflow.ToEnd)
		defer sl.Close()
		var out bytes.Buffer
		res, err := e.TranscodeMedia(context.Background(), sl, &out,
			waxflow.TranscodeOptions{Format: "wav"})
		if err != nil {
			t.Fatalf("the span's projection was not confirmed: %v", err)
		}
		if want := held - from; res.Samples != want {
			t.Errorf("the run delivered %d samples, want %d", res.Samples, want)
		}
		if got := probeTrack(t, out.Bytes(), "wav").Samples; got != res.Samples {
			t.Errorf("the header declares %d samples, the run delivered %d", got, res.Samples)
		}
		if got := sl.Info().Default().Samples; got != held-from {
			t.Errorf("the span reports %d samples, want the confirmed %d", got, held-from)
		}
		if wc.walks != 1 {
			t.Errorf("the inner media was walked %d times, want exactly one", wc.walks)
		}
	})

	t.Run("a destination that can be patched", func(t *testing.T) {
		sl, wc := openCountedSlice(t, raw, from, waxflow.ToEnd)
		defer sl.Close()
		out := &memWS{}
		res, err := e.TranscodeMedia(context.Background(), sl, out,
			waxflow.TranscodeOptions{Format: "wav"})
		if err != nil {
			t.Fatal(err)
		}
		if want := held - from; res.Samples != want {
			t.Errorf("the run delivered %d samples, want %d", res.Samples, want)
		}
		if got := probeTrack(t, out.Buf, "wav").Samples; got != res.Samples {
			t.Errorf("the patched header declares %d samples, the run delivered %d", got, res.Samples)
		}
		// Nothing confirms a length a muxer can go back and fix: the header
		// is a draft there, so the walk is a read this run does not owe.
		if wc.walks != 0 {
			t.Errorf("the inner media was walked %d times on a seekable destination, want none", wc.walks)
		}
	})
}

// TestSliceRefusesAWindowTheConfirmedSourceCannotCover: a span whose start lies
// between the declared total and the real one is a cut list that does not
// describe this file. The confirmation is where that is found, which is before
// the muxer writes anything.
func TestSliceRefusesAWindowTheConfirmedSourceCannotCover(t *testing.T) {
	raw := truncatedMP3(t, 100)
	whole, _ := openCountedSlice(t, raw, 0, waxflow.ToEnd)
	declared := whole.Info().Default().Samples
	if err := whole.(format.LengthConfirmer).ConfirmLength(context.Background()); err != nil {
		t.Fatal(err)
	}
	held := whole.Info().Default().Samples
	whole.Close()

	from := (held + declared) / 2
	if from <= held || from > declared {
		t.Fatalf("no start lies between the held %d and the declared %d", held, declared)
	}
	sl, _ := openCountedSlice(t, raw, from, waxflow.ToEnd)
	defer sl.Close()
	var out bytes.Buffer
	_, err := waxflow.New().TranscodeMedia(context.Background(), sl, &out,
		waxflow.TranscodeOptions{Format: "wav"})
	if err == nil {
		t.Fatal("the run finished over a window the source cannot cover")
	}
	if code := waxerr.CodeOf(err); code != waxerr.CodeMalformedInput {
		t.Errorf("code = %v, want %v: %v", code, waxerr.CodeMalformedInput, err)
	}
	if out.Len() != 0 {
		t.Errorf("%d bytes were written before the refusal; it must come before Begin", out.Len())
	}
}

// TestSliceConfirmsAnIntactSourceOnce: the same path over an intact file
// confirms the declared count rather than changing it, reads the payload once,
// and delivers the whole window.
func TestSliceConfirmsAnIntactSourceOnce(t *testing.T) {
	const from = 1000
	raw := truncatedMP3(t, 0)
	sl, wc := openCountedSlice(t, raw, from, waxflow.ToEnd)
	defer sl.Close()
	declared := sl.Info().Default().Samples

	var out bytes.Buffer
	res, err := waxflow.New().TranscodeMedia(context.Background(), sl, &out,
		waxflow.TranscodeOptions{Format: "wav"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Samples != declared {
		t.Errorf("the run delivered %d samples, the span declared %d", res.Samples, declared)
	}
	if got := probeTrack(t, out.Bytes(), "wav").Samples; got != declared {
		t.Errorf("the header declares %d samples, want the declared %d", got, declared)
	}
	if wc.walks != 1 {
		t.Errorf("the inner media was walked %d times, want exactly one", wc.walks)
	}
}
