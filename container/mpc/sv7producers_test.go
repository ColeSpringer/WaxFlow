package mpc_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// The SV7 shapes mppenc 1.16 writes outside a plain file encode, from
// codec/musepack's generator: to stdout redirected to a file and to a pipe,
// from a WAV declaring no length (stdout-file-*, stdout-pipe-*), streams
// whose trailer ends a word (aligned-*), a quiet tail coded in three bands
// (quiet-tail-sv7.mpc), and a header an APEv2 tag overwrote
// (tag-over-header-sv7.mpc). What mppenc writes in each is recorded in
// docs/notes/musepack-encoder-output.md.

// withHeader is raw, an SV7 stream at its start, with its header's frame
// count and last-frame count rewritten: what mppenc writes to a file for the
// same input (fact 2).
func withHeader(raw []byte, frames uint32, last int) []byte {
	out := bytes.Clone(raw)
	binary.LittleEndian.PutUint32(out[4:], frames)
	w5 := binary.LittleEndian.Uint32(out[20:])
	binary.LittleEndian.PutUint32(out[20:], w5&^(0x7FF<<20)|uint32(last)<<20)
	return out
}

// noted reports whether ws holds a note, not damage, containing sub.
func noted(ws []container.Warning, sub string) bool {
	for _, w := range ws {
		if w.Kind == container.Note && strings.Contains(w.Msg, sub) {
			return true
		}
	}
	return false
}

// sameAsReference checks got, an engine decode trimmed to its track, against
// libmpcdec's decode of raw, bit for bit: most samples of a quiet tail are
// smaller than a tolerance would be.
func sameAsReference(t *testing.T, name string, raw []byte, got []float32) {
	t.Helper()
	if !testutil.HaveMPCTools(t) {
		return
	}
	path := filepath.Join(t.TempDir(), "counted.mpc")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	ref := testutil.MPCDecodeRaw(t, path)
	if len(ref) != len(got) {
		t.Errorf("%s: libmpcdec decodes %d samples, the engine %d", name, len(ref)/2, len(got)/2)
		return
	}
	for i := range got {
		if got[i] != ref[i] {
			t.Errorf("%s: sample %d is %g, libmpcdec's %g", name, i, got[i], ref[i])
			return
		}
	}
}

// trimmedDecode is the decode of d's track, its delay and flush trimmed.
func trimmedDecode(t *testing.T, d *mpc.Demuxer) []float32 {
	t.Helper()
	tr := d.Tracks()[0]
	raw := decodeAll(t, d)
	from, to := int(tr.Delay)*2, int(tr.Delay+tr.Samples)*2
	if to > len(raw) {
		t.Fatalf("the decode holds %d samples, short of the %d stated", len(raw)/2-int(tr.Delay), tr.Samples)
	}
	return raw[from:to]
}

// TestAnUnfinishedStdoutHeaderIsNoDamage: from a WAV declaring no length,
// mppenc's stdout output to a file a shell opened write-only holds the true
// frame count and a last-frame count of 1152; to a pipe it holds the
// placeholder frame count, 31250 frames a hertz, and 1152 (fact 2). The
// stream after the header is the file output's in both. Both are read as the
// header mppenc writes to a file, the frames and the count behind the last
// one: the length the source had, a note Strict takes, nothing truncated,
// the decode of the stream with its header finished, which is libmpcdec's.
func TestAnUnfinishedStdoutHeaderIsNoDamage(t *testing.T) {
	for _, c := range []struct {
		name string
		last int
		note string
	}{
		{"stdout-file-300-sv7.mpc", 300, "the header says the last frame holds 1152 samples, the stream says 300"},
		{"stdout-file-1000-sv7.mpc", 1000, "the header says the last frame holds 1152 samples, the stream says 1000"},
		{"stdout-pipe-300-sv7.mpc", 300, "the header counts 1378125000 frames, mppenc's placeholder for an input of unknown length; the 31 frames walked to the trailer stand for its count"},
		{"stdout-pipe-1000-sv7.mpc", 1000, "the header counts 1378125000 frames, mppenc's placeholder for an input of unknown length; the 31 frames walked to the trailer stand for its count"},
	} {
		raw := fixture(t, c.name)
		want := int64(30*musepack.FrameLength + c.last)
		d, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
		if err != nil {
			t.Errorf("%s: Strict refused it: %v", c.name, err)
			continue
		}
		if tr := d.Tracks()[0]; tr.Samples != want || !tr.SamplesExact || d.TruncatedSamples(0) != 0 || d.DamageCount() != 0 {
			t.Errorf("%s: %d samples (exact %v), %d truncated, %d damage; want %d exact and none", c.name, tr.Samples, tr.SamplesExact, d.TruncatedSamples(0), d.DamageCount(), want)
		}
		if !noted(d.Warnings(), c.note) {
			t.Errorf("%s: warnings %v, want the note %q", c.name, d.Warnings(), c.note)
		}
		finished := withHeader(raw, 31, c.last)
		got := trimmedDecode(t, d)
		if fin := trimmedDecode(t, open(t, finished, true)); !slices.Equal(got, fin) {
			t.Errorf("%s: decodes %d samples, the stream with its header finished %d, or other ones", c.name, len(got)/2, len(fin)/2)
		}
		sameAsReference(t, c.name, finished, got)
	}
}

// TestEverySV7RatesPlaceholder: mppenc's pipe output from an input of
// unknown length counts 31250 frames a hertz for a WAV, at each of the four
// rates, or 75 times 44100 for raw PCM, which it reads at 44.1 kHz only, and
// a whole last frame (docs/notes/musepack-encoder-output.md, facts 2 and 3).
// Ahead of fewer frames and a trailer, each reads as a header that counts
// none. A count one off them, 75 frames a hertz at another rate, or a last
// frame counted short, is a header's own count, which the stream does not
// reach.
func TestEverySV7RatesPlaceholder(t *testing.T) {
	raw := fixture(t, "stdout-pipe-300-sv7.mpc")
	for freq, rate := range musepack.Rates[:4] {
		atRate := bytes.Clone(raw)
		w2 := binary.LittleEndian.Uint32(atRate[8:])
		binary.LittleEndian.PutUint32(atRate[8:], w2&^(3<<16)|uint32(freq)<<16)
		for _, c := range []struct {
			frames      int64
			last        int
			placeholder bool
		}{
			{31250 * int64(rate), 1152, true},
			{75 * int64(rate), 1152, rate == 44100},
			{31250*int64(rate) + 1, 1152, false},
			{75*int64(rate) - 1, 1152, false},
			{31250 * int64(rate), 1151, false},
		} {
			b := withHeader(atRate, uint32(c.frames), c.last)
			_, err := mpc.NewDemuxer(container.BytesSource(b), &container.DemuxerOptions{Strict: true})
			d := open(t, b, false)
			tr := d.Tracks()[0]
			switch {
			case c.placeholder && (err != nil || tr.Samples != 30*musepack.FrameLength+300):
				t.Errorf("%d Hz, %d frames: %d samples (Strict: %v), want the placeholder read as no count", rate, c.frames, tr.Samples, err)
			case !c.placeholder && (err == nil || d.TruncatedSamples(0) == 0):
				t.Errorf("%d Hz, %d frames, %d in the last: Strict took it, %d truncated; want the header's count, not reached", rate, c.frames, c.last, d.TruncatedSamples(0))
			}
		}
	}
}

// TestAWordAlignedTrailerEnd: where the last-frame count, or the decay frame
// behind it, ends on a word's end, mppenc writes one more zero word, so the
// zeros run a whole word (fact 4). The stream is whole there, its header
// uncounted or mppenc's placeholder, and plays its count, which the header's
// does not match.
func TestAWordAlignedTrailerEnd(t *testing.T) {
	for _, c := range []struct {
		name string
		last int
	}{
		{"aligned-count-sv7.mpc", 226},
		{"aligned-decay-sv7.mpc", 721},
	} {
		raw := fixture(t, c.name)
		finished := withHeader(raw, 21, c.last)
		want := trimmedDecode(t, open(t, finished, true))
		sameAsReference(t, c.name, finished, want)
		for shape, b := range map[string][]byte{"as written": raw, "uncounted": testutil.SV7Uncounted(raw)} {
			if !mpc.Whole(b) {
				t.Errorf("%s, %s: not whole", c.name, shape)
			}
			d := open(t, b, false)
			if tr := d.Tracks()[0]; tr.Samples != 20*musepack.FrameLength+int64(c.last) {
				t.Errorf("%s, %s: %d samples, want %d", c.name, shape, tr.Samples, 20*musepack.FrameLength+c.last)
			}
			if got := trimmedDecode(t, d); !slices.Equal(got, want) {
				t.Errorf("%s, %s: decodes %d samples, the stream with its header finished %d, or other ones", c.name, shape, len(got)/2, len(want)/2)
			}
		}
	}
}

// TestAQuietTailIsNoTrailer: a silent frame in three bands is 14 bits, so
// its length field reads as a whole last frame's count of 0 and a decay
// frame's length of 28679 bits, and over the last 28710 bits of a long
// silent tail one such frame's reading ends where the stream does. The walk
// takes the frames that go on from it to the trailer the encoder wrote.
func TestAQuietTailIsNoTrailer(t *testing.T) {
	const frames, last = 889, 226
	raw := fixture(t, "quiet-tail-sv7.mpc")
	finished := withHeader(raw, frames, last)
	want := trimmedDecode(t, open(t, finished, true))
	sameAsReference(t, "quiet-tail-sv7.mpc", finished, want)
	for shape, b := range map[string][]byte{"as written": raw, "uncounted": testutil.SV7Uncounted(raw)} {
		if !mpc.Whole(b) {
			t.Errorf("%s: not whole", shape)
		}
		d := open(t, b, false)
		if tr := d.Tracks()[0]; tr.Samples != (frames-1)*musepack.FrameLength+last || d.TotalForTest() != frames {
			t.Errorf("%s: %d samples in %d frames, want %d in %d", shape, tr.Samples, d.TotalForTest(), (frames-1)*musepack.FrameLength+last, frames)
		}
		if got := trimmedDecode(t, d); !slices.Equal(got, want) {
			t.Errorf("%s: decodes %d samples, the stream with its header finished %d, or other ones", shape, len(got)/2, len(want)/2)
		}
	}
}

// TestACutQuietTailReadsItsFrames: cut short inside its quiet tail, with
// zeros behind the cut or not, the stream's frames read as a trailer at the
// cut, and run on from it to the cut. That is a stream cut short: the walk
// takes every frame present, as it does where the header counts them, and
// the same samples arrive.
func TestACutQuietTailReadsItsFrames(t *testing.T) {
	raw := fixture(t, "quiet-tail-sv7.mpc")
	finished := withHeader(raw, 889, 226)
	for _, cut := range []int{len(raw) - 8, len(raw) - 200, len(raw) - 1000} {
		for _, pad := range []int{0, 37} {
			want := slices.Concat(finished[:cut], make([]byte, pad))
			wantPkts := readAll(t, open(t, want, false))
			for shape, b := range map[string][]byte{"as written": raw, "uncounted": testutil.SV7Uncounted(raw)} {
				b = slices.Concat(b[:cut], make([]byte, pad))
				if mpc.Whole(b) {
					t.Errorf("%s, cut at %d, %d zeros behind: whole", shape, cut, pad)
				}
				d := open(t, b, false)
				got := readAll(t, d)
				if len(got) != len(wantPkts) || d.Tracks()[0].Samples != open(t, want, false).Tracks()[0].Samples {
					t.Errorf("%s, cut at %d, %d zeros behind: %d packets, %d samples; the finished header's %d and %d",
						shape, cut, pad, len(got), d.Tracks()[0].Samples, len(wantPkts), open(t, want, false).Tracks()[0].Samples)
					continue
				}
				for i := range got {
					if !bytes.Equal(got[i].Data, wantPkts[i].Data) {
						t.Errorf("%s, cut at %d, %d zeros behind: packet %d differs", shape, cut, pad, i)
						break
					}
				}
			}
		}
	}
}

// TestATagOverTheHeaderIsRefused: mppenc run with a tag option to stdout
// redirected to a file writes its APEv2 tag at offset 22, over the header's
// last two bytes and the stream's first, so the header's last-frame count
// reads 1284, more than a frame holds (fact 5). libmpcdec refuses the stream
// (streaminfo.c), and so does the engine, Strict or not.
func TestATagOverTheHeaderIsRefused(t *testing.T) {
	raw := fixture(t, "tag-over-header-sv7.mpc")
	if !bytes.Equal(raw[22:30], []byte("APETAGEX")) {
		t.Fatalf("the fixture's header holds %q at 22, not the tag", raw[22:30])
	}
	for _, strict := range []bool{false, true} {
		_, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: strict})
		if waxerr.CodeOf(err) != waxerr.CodeMalformedInput || !strings.Contains(err.Error(), "1284 samples in the last frame") {
			t.Errorf("strict %v: the open returned %v, want the last-frame count refused", strict, err)
		}
	}
	if _, ok := mpc.FindStart(raw); ok {
		t.Error("FindStart confirmed the stream")
	}
	if mpc.Whole(raw) {
		t.Error("Whole took the stream the demuxer refuses")
	}
}

// TestADayOfAudioIsCounted: 75 times 44100 frames, a whole last frame, is
// what mppenc's pipe output states for raw PCM, and a day of audio at 44.1
// kHz too. A stream that holds that many frames is counted by its header,
// with no Note. Cut short it is read as the pipe output it almost surely is,
// as a WAV placeholder cut short is: the count is no claim, and only what the
// frames walked leave out is accounted as lost.
func TestADayOfAudioIsCounted(t *testing.T) {
	const frames = 75 * 44100
	const samples = frames * musepack.FrameLength
	frame := randomFrame(9, 8)
	raw := buildSV7Of(sv7Header{frames: frames, maxBand: 20, gapless: true, last: musepack.FrameLength},
		frames, func(int) sv7Frame { return frame }, musepack.FrameLength, &frame)
	d := open(t, raw, true)
	if tr := d.Tracks()[0]; tr.Samples != samples || !tr.SamplesExact || d.TotalForTest() != frames+1 || len(d.Warnings()) != 0 {
		t.Errorf("whole: %d samples in %d frames, warnings %v; want %d in %d and none", tr.Samples, d.TotalForTest(), d.Warnings(), int64(samples), frames+1)
	}
	if !mpc.Whole(raw) {
		t.Error("whole: not Whole")
	}
	cut := raw[:len(raw)/3]
	d = open(t, cut, false)
	if tr := d.Tracks()[0]; tr.Samples != d.TotalForTest()*musepack.FrameLength-musepack.SynthDelay || d.TruncatedSamples(0) >= musepack.FrameLength ||
		!hasWarning(d.Warnings(), "placeholder for an input of unknown length, and the") {
		t.Errorf("cut short: %d samples in %d frames and %d truncated, warnings %v; want the placeholder no claim", tr.Samples, d.TotalForTest(), d.TruncatedSamples(0), d.Warnings())
	}
	if mpc.Whole(cut) {
		t.Error("cut short: Whole")
	}
}

// TestAWAVPlaceholderCutShortIsNoClaim: mppenc's WAV placeholder, 10,000
// hours, cut short states no length, as the raw one does: the stream warns,
// and nothing near that is accounted as lost.
func TestAWAVPlaceholderCutShortIsNoClaim(t *testing.T) {
	raw := fixture(t, "stdout-pipe-300-sv7.mpc")
	cut := raw[:len(raw)*2/3]
	d := open(t, cut, false)
	if !hasWarning(d.Warnings(), "placeholder for an input of unknown length, and the") || d.TruncatedSamples(0) >= musepack.FrameLength {
		t.Errorf("%d samples, %d truncated, warnings %v; want the placeholder warned of and no frame accounted as lost", d.Tracks()[0].Samples, d.TruncatedSamples(0), d.Warnings())
	}
	if _, err := mpc.NewDemuxer(container.BytesSource(cut), &container.DemuxerOptions{Strict: true}); err == nil {
		t.Error("Strict took the stream cut short")
	}
}

// TestACountNeedsElevenBits: a stream whose header counts no frames, or holds
// the placeholder, cut 8 bits into the 11-bit count behind its last frame
// ends in no trailer: Whole and the demuxer agree it is cut short.
func TestACountNeedsElevenBits(t *testing.T) {
	// The last frame ends at bit 536, 8 bits short of a word's end.
	frames := []sv7Frame{randomFrame(1, 100), randomFrame(2, 100), randomFrame(3, 76)}
	for _, count := range []uint32{0, 31250 * 44100} {
		raw := buildSV7(sv7Header{frames: count, maxBand: 20, gapless: true, last: musepack.FrameLength}, frames, 300, nil)
		cut := raw[:544/8]
		if !mpc.Whole(raw) || mpc.Whole(cut) {
			t.Errorf("header count %d: Whole %v whole, %v cut 8 bits into the count", count, mpc.Whole(raw), mpc.Whole(cut))
		}
		noTrailer := func(ws []container.Warning) bool {
			return hasWarning(ws, "walked to the stream's end") || hasWarning(ws, "walked end in no trailer")
		}
		if d := open(t, raw, false); noTrailer(d.Warnings()) || d.Tracks()[0].Samples != 2*1152+300 {
			t.Errorf("header count %d, whole: %d samples, warnings %v", count, d.Tracks()[0].Samples, d.Warnings())
		}
		if d := open(t, cut, false); !noTrailer(d.Warnings()) {
			t.Errorf("header count %d, cut: warnings %v, want no trailer found", count, d.Warnings())
		}
	}
}

// TestACountPastTheThresholdNeedsItsDecayFrame: a count above 671 has a
// decay frame behind it (docs/notes/musepack-encoder-output.md, fact 4), so a
// stream cut where only the high zero bits of that frame's length follow the
// count, to the end of its word, is cut short: Whole and the demuxer agree,
// whether the header counts no frames or holds the placeholder.
func TestACountPastTheThresholdNeedsItsDecayFrame(t *testing.T) {
	// The last frame ends at bit 496, the count 5 bits short of a word's end.
	frames := []sv7Frame{randomFrame(1, 100), randomFrame(2, 100), randomFrame(3, 36)}
	decay := randomFrame(4, 120)
	for _, count := range []uint32{0, 31250 * 44100} {
		raw := buildSV7(sv7Header{frames: count, maxBand: 20, gapless: true, last: musepack.FrameLength}, frames, 700, &decay)
		cut := raw[:512/8]
		if !mpc.Whole(raw) || mpc.Whole(cut) {
			t.Errorf("header count %d: Whole %v whole, %v cut behind the count", count, mpc.Whole(raw), mpc.Whole(cut))
		}
		ws := open(t, cut, false).Warnings()
		if !hasWarning(ws, "walked to the stream's end") && !hasWarning(ws, "walked end in no trailer") {
			t.Errorf("header count %d, cut: warnings %v, want no trailer found", count, ws)
		}
	}
}

// TestWholeAgreesWithTheDemuxerAcrossTheTrailer: mppenc's pipe output in each
// class of fact 4, a count of up to 671, one past it with its decay frame, a
// count ending on a word's end and a decay frame ending on one, cut at every
// byte of its last 64 and at every word back across the decay frame, is
// whole exactly where the demuxer reads it with no damage, and cut short the
// placeholder is no claim.
func TestWholeAgreesWithTheDemuxerAcrossTheTrailer(t *testing.T) {
	for _, name := range []string{"stdout-pipe-300-sv7.mpc", "stdout-pipe-1000-sv7.mpc", "aligned-count-sv7.mpc", "aligned-decay-sv7.mpc"} {
		raw := fixture(t, name)
		for _, cut := range trailerCuts(len(raw)) {
			b := raw[:len(raw)-cut]
			d := open(t, b, false)
			if mpc.Whole(b) != (d.DamageCount() == 0) || d.TruncatedSamples(0) >= musepack.FrameLength {
				t.Errorf("%s less %d bytes: Whole %v, %d truncated, warnings %v", name, cut, mpc.Whole(b), d.TruncatedSamples(0), d.Warnings())
			}
		}
	}
}

// trailerCuts is how many bytes to cut off a stream of n bytes to reach every
// place its trailer can be cut: every byte of the last 64, then every fourth
// back across the largest decay frame (5120 bytes), or to the stream's head.
func trailerCuts(n int) []int {
	var cuts []int
	for cut := 0; cut < min(n-32, 64+5120); cut++ {
		if cut <= 64 || cut%4 == 0 {
			cuts = append(cuts, cut)
		}
	}
	return cuts
}

// TestWholeAgreesWithTheDemuxerOnPipeOutputs: mppenc's pipe output from a WAV
// of unknown length, at every rate and many lengths, whole and cut across its
// trailer (trailerCuts), is whole exactly where the demuxer reads it with no
// damage; cut short, the placeholder is no claim. So is the raw-PCM
// placeholder.
func TestWholeAgreesWithTheDemuxerOnPipeOutputs(t *testing.T) {
	if !testutil.HaveMPCTools(t) {
		t.Skip("needs the " + testutil.MPCToolsDescription())
	}
	dir := t.TempDir()
	encode := func(rate, n int, raw bool) []byte {
		fm := audio.Format{Type: audio.Int, BitDepth: 16, Rate: rate, Channels: 2, Layout: audio.DefaultLayout(2)}
		b := testutil.Sine(fm, n, 440, 0.7)
		s := make([]int32, 2*n)
		for c := range 2 {
			for i, v := range b.ChanI(c) {
				s[2*i+c] = v
			}
		}
		audio.Put(b)
		path := filepath.Join(dir, fmt.Sprintf("%d-%d.wav", rate, n))
		testutil.WriteWAV(t, path, fm, s)
		w, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if raw {
			path += ".raw"
			w = w[44:]
		} else {
			binary.LittleEndian.PutUint32(w[4:], 0xFFFFFFFF)
			binary.LittleEndian.PutUint32(w[40:], 0xFFFFFFFF)
		}
		if err := os.WriteFile(path, w, 0o644); err != nil {
			t.Fatal(err)
		}
		return testutil.MPPEncodeStdout(t, path)
	}
	check := func(name string, enc []byte) {
		for _, cut := range trailerCuts(len(enc)) {
			b := enc[:len(enc)-cut]
			d := open(t, b, false)
			if mpc.Whole(b) != (d.DamageCount() == 0) || cut > 0 && d.TruncatedSamples(0) >= musepack.FrameLength {
				t.Errorf("%s cut by %d: Whole %v, %d samples, %d truncated, warnings %v", name, cut, mpc.Whole(b), d.Tracks()[0].Samples, d.TruncatedSamples(0), d.Warnings())
			}
		}
	}
	for _, rate := range musepack.Rates[:4] {
		for n := 1000; n < 40000; n += 1777 {
			check(fmt.Sprintf("%d Hz, %d samples", rate, n), encode(rate, n, false))
		}
	}
	check("raw PCM, 20000 samples", encode(44100, 20000, true))
}

// sv7FrameEnds is where each frame of raw, an SV7 stream at its start, ends,
// as the frames chain from the first to the last whole one.
func sv7FrameEnds(raw []byte) []int64 {
	bits := int64(len(raw)) / 4 * 32
	var ends []int64
	for pos := int64(200); pos+20 <= bits; {
		n := sv7Field(raw, pos, 20)
		if n < 8 || n > 40960 || pos+20+n > bits {
			break
		}
		pos += 20 + n
		ends = append(ends, pos)
	}
	return ends
}

// TestAFalseCountIsNoTrailer: a pipe output cut on a word's end 11 bits past
// a frame's end leaves the top of the next frame's length field where the
// count would sit, a count of a few samples, with no zero bit behind it. An
// encoder always writes one, so that is a stream cut short: Whole and the
// demuxer say so, with the header uncounted too.
func TestAFalseCountIsNoTrailer(t *testing.T) {
	found := 0
	for _, name := range []string{"stdout-pipe-300-sv7.mpc", "stdout-pipe-1000-sv7.mpc", "aligned-count-sv7.mpc", "aligned-decay-sv7.mpc", "quiet-tail-sv7.mpc"} {
		raw := fixture(t, name)
		ends := sv7FrameEnds(raw)
		for _, end := range ends[:len(ends)-1] {
			if (end+11)%32 != 0 || sv7Field(raw, end, 11) == 0 || sv7Field(raw, end, 11) > 671 {
				continue
			}
			found++
			cut := raw[:(end+11)/8]
			for shape, b := range map[string][]byte{"as written": cut, "uncounted": testutil.SV7Uncounted(cut)} {
				ws := open(t, b, false).Warnings()
				if mpc.Whole(b) || !hasWarning(ws, "walked to the stream's end") && !hasWarning(ws, "walked end in no trailer") {
					t.Errorf("%s cut at bit %d, %s: Whole %v, warnings %v", name, end+11, shape, mpc.Whole(b), ws)
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("no frame of the fixtures ends 11 bits short of a word's end ahead of a short count")
	}
}

// TestAStreamCutInsideAWordIsCut: mppenc writes whole words, so a stream
// whose data ends 1 to 3 bytes into the word its trailer ends in, or the
// zero word behind it, was cut there. It warns, Strict refuses, Whole says
// so, and every sample still plays, the header counting its frames or not.
func TestAStreamCutInsideAWordIsCut(t *testing.T) {
	for _, c := range []struct {
		name   string
		frames uint32
		last   int
	}{{"aligned-count-sv7.mpc", 21, 226}, {"aligned-decay-sv7.mpc", 21, 721}, {"stdout-pipe-300-sv7.mpc", 31, 300}} {
		pipe := fixture(t, c.name)
		want := int64(c.frames-1)*musepack.FrameLength + int64(c.last)
		for shape, raw := range map[string][]byte{"pipe": pipe, "counted": withHeader(pipe, c.frames, c.last)} {
			if !mpc.Whole(raw) {
				t.Fatalf("%s, %s: not whole", c.name, shape)
			}
			for k := 1; k <= 3; k++ {
				b := slices.Concat(raw, make([]byte, k))
				if c.name == "aligned-count-sv7.mpc" {
					b = raw[:len(raw)-k] // into the zero word
				}
				d := open(t, b, false)
				_, err := mpc.NewDemuxer(container.BytesSource(b), &container.DemuxerOptions{Strict: true})
				if mpc.Whole(b) || err == nil || !hasWarning(d.Warnings(), "into a word") {
					t.Errorf("%s, %s, %d bytes into a word: Whole %v, Strict %v, warnings %v", c.name, shape, k, mpc.Whole(b), err, d.Warnings())
				}
				if shape == "counted" && (d.Tracks()[0].Samples != want || d.TruncatedSamples(0) != 0) {
					t.Errorf("%s, counted, %d bytes into a word: %d samples, %d truncated; want all %d", c.name, k, d.Tracks()[0].Samples, d.TruncatedSamples(0), want)
				}
			}
		}
	}
}

// TestWholeAgreesWithTheDemuxerOnCountedStreams: a true-gapless stream whose
// header counts its frames, cut at every byte across its trailer, is whole
// exactly where the demuxer reads it with no damage: one cut short of its
// decay frame, or its count, is not.
func TestWholeAgreesWithTheDemuxerOnCountedStreams(t *testing.T) {
	for name, raw := range map[string][]byte{
		"decay-sv7.mpc":            fixture(t, "decay-sv7.mpc"),
		"stdout-file-1000-sv7.mpc": fixture(t, "stdout-file-1000-sv7.mpc"),
		"piped-sv7.mpc":            fixture(t, "piped-sv7.mpc"),
		"aligned-count, counted":   withHeader(fixture(t, "aligned-count-sv7.mpc"), 21, 226),
		"aligned-decay, counted":   withHeader(fixture(t, "aligned-decay-sv7.mpc"), 21, 721),
	} {
		disagree := 0
		for _, cut := range trailerCuts(len(raw)) {
			b := raw[:len(raw)-cut]
			if mpc.Whole(b) != (open(t, b, false).DamageCount() == 0) {
				disagree++
			}
		}
		if disagree > 0 {
			t.Errorf("%s: Whole and the demuxer disagree on %d cuts", name, disagree)
		}
	}
}

// TestATaggedPipeOutputIsWhole: mppenc's pipe output with a tag carries it
// behind the stream (fact 5). Whole peels it as the demuxer does, so the
// stream is whole, and the demuxer reads it with no damage, its tag with it.
func TestATaggedPipeOutputIsWhole(t *testing.T) {
	tag := apeTag(t, "Piped")
	if string(tag[:8]) != "APETAGEX" {
		t.Fatal("the tag has no header record")
	}
	for _, name := range []string{"stdout-pipe-300-sv7.mpc", "aligned-count-sv7.mpc", "aligned-decay-sv7.mpc"} {
		raw := slices.Concat(fixture(t, name), tag)
		want := open(t, fixture(t, name), false).Tracks()[0].Samples
		if !mpc.Whole(raw) {
			t.Errorf("%s tagged: not whole", name)
		}
		d := open(t, raw, false)
		if tr := d.Tracks()[0]; tr.Samples != want || d.DamageCount() != 0 || d.Tags()["TITLE"] == nil {
			t.Errorf("%s tagged: %d samples, tags %v, warnings %v", name, tr.Samples, d.Tags(), d.Warnings())
		}
	}
}

// footerOnlyTag is an APEv2 tag holding one title with no header record: its
// items, then the footer.
func footerOnlyTag(title string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(title)))
	b = append(append(append(b, 0, 0, 0, 0), "Title\x00"...), title...)
	items := len(b)
	b = append(b, "APETAGEX"...)
	b = binary.LittleEndian.AppendUint32(b, 2000)
	b = binary.LittleEndian.AppendUint32(b, uint32(items+32))
	b = binary.LittleEndian.AppendUint32(b, 1)
	return append(b, make([]byte, 12)...)
}

// id3v1Tag is an ID3v1 tag holding one title.
func id3v1Tag(title string) []byte {
	b := make([]byte, 128)
	copy(b, "TAG")
	copy(b[3:], title)
	return b
}

// TestAQuietTailEndsWhereItsChainDoes: every quiet frame of quiet-tail-sv7
// reads as a count of 0 and a decay frame running far ahead, so a place
// hundreds of frames short of the stream's end can read as the trailer. Real
// frames chain on from it, so it is no end: the stream ends where its chain
// does, all 889 frames, clean where only tags follow its trailer, else cut
// there.
func TestAQuietTailEndsWhereItsChainDoes(t *testing.T) {
	const frames = 889
	q := fixture(t, "quiet-tail-sv7.mpc")
	for _, c := range []struct {
		name  string
		raw   []byte
		clean bool
		title string
	}{
		{"a footer-only APEv2 tag", slices.Concat(q, footerOnlyTag("Piped")), true, "Piped"},
		{"an APEv2 tag", slices.Concat(q, apeTag(t, "Piped")), true, "Piped"},
		{"an ID3v1 tag", slices.Concat(q, id3v1Tag("Piped")), true, ""},
		{"4 zero bytes", slices.Concat(q, make([]byte, 4)), false, ""},
		{"4 zero bytes and an ID3v1 tag", slices.Concat(q, make([]byte, 4), id3v1Tag("Piped")), false, ""},
		{"4 zero bytes and a footer pointing at offset 60", slices.Concat(q, make([]byte, 4), footerAt(60, len(q)+4)), false, ""},
	} {
		d := open(t, c.raw, false)
		if d.TotalForTest() != frames || (d.DamageCount() == 0) != c.clean || c.title != "" && !slices.Equal(d.Tags()["TITLE"], []string{c.title}) {
			t.Errorf("%s: %d frames, tags %v, warnings %v; want %d, clean %v", c.name, d.TotalForTest(), d.Tags(), d.Warnings(), frames, c.clean)
		}
	}
	// Zeros of every length behind it: every frame, and whole exactly where
	// the demuxer reads it clean.
	for n := 0; n <= 260; n++ {
		b := slices.Concat(q, make([]byte, n))
		d := open(t, b, false)
		if d.TotalForTest() != frames || mpc.Whole(b) != (d.DamageCount() == 0) {
			t.Errorf("%d zero bytes behind: %d frames, Whole %v, warnings %v", n, d.TotalForTest(), mpc.Whole(b), d.Warnings())
		}
	}
}

// footerAt is an APEv2 footer, no items, placing its tag at offset at of a
// file whose footer starts at end.
func footerAt(at, end int) []byte {
	b := []byte("APETAGEX")
	b = binary.LittleEndian.AppendUint32(b, 2000)
	b = binary.LittleEndian.AppendUint32(b, uint32(end+32-at))
	return append(b, make([]byte, 16)...)
}

// TestAWordAlignedTrailerCutByItsZeroWord: aligned-decay-sv7's decay frame
// ends a word, and the whole zero word behind it is what tells it from a cut
// there: without it the stream is cut, Whole and the demuxer agree.
func TestAWordAlignedTrailerCutByItsZeroWord(t *testing.T) {
	raw := fixture(t, "aligned-decay-sv7.mpc")
	b := raw[:len(raw)-4]
	if d := open(t, b, false); mpc.Whole(b) || d.DamageCount() != 2 {
		t.Errorf("less its zero word: Whole %v, warnings %v", mpc.Whole(b), d.Warnings())
	}
}
