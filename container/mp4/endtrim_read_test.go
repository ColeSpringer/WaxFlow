package mp4_test

// The delivery half of the end-trim and cut-fragment cells, read through
// format, which the package's own tests cannot import; the demuxer's half is
// in endtrim_test.go.

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// The fixtures are ffmpeg 8.0.1 over one second of a sine, with
// SIG = -f lavfi -i sine=frequency=440:duration=1:sample_rate=44100:
//
//	ffmpeg SIG -c:a aac -b:a 64k -movflags frag_keyframe+empty_moov frag-aac.m4a
//	ffmpeg SIG -c:a aac -b:a 64k -movflags frag_keyframe+empty_moov+delay_moov \
//	    -f mp4 pipe:1 > frag-aac-delaymoov.mp4
//	ffmpeg SIG -c:a aac -b:a 64k -movflags frag_keyframe -frag_duration 500000 hybrid-aac.m4a
//	ffmpeg SIG -c:a aac -b:a 64k -f ismv frag-aac.ismv
//	ffmpeg SIG -c:a libmp3lame -b:a 64k -movflags frag_keyframe+empty_moov frag-mp3.mp4
//	ffmpeg SIG -c:a aac -b:a 64k -use_editlist 0 noelst-aac.m4a
//	ffmpeg SIG -c:a aac -b:a 64k -movflags frag_keyframe+empty_moov+default_base_moof \
//	    -frag_duration 300000 frag300-aac.m4a
//	ffmpeg -f lavfi -i sine=frequency=440:duration=1:sample_rate=48000 \
//	    -c:a libopus -b:a 64k -movflags frag_keyframe+empty_moov frag-opus.mp4
//
// No edit list covers any of their tails, so ffmpeg states the end trim as a
// short last sample duration: 68 of an AAC frame's 1024, 277 of an MP3
// frame's 1152, 312 of an Opus packet's 960. The delay_moov one's edit states
// the priming (1024) and no length, and the Opus one has no edit list at all,
// so its front trim is the 312 its dOps box names. The ismv times its samples
// in 10 MHz ticks, 232199 and 232200 to an AAC frame.
//
// The FuzzDemux corpus entries are the same recipes at duration=0.1:
// endtrim-ismv, -noelst and -opus as above, -cut frag300's at -frag_duration
// 30000 cut to two thirds, -elst-unknown delay_moov's with its edit list's
// segment_duration set to all ones, and -dashdelay the AAC recipe at
// -movflags +dash+delay_moov.
var endTrimFixtures = []struct {
	name           string
	delay, samples int64
	fragmented     bool
}{
	{name: "frag-aac.m4a", samples: 45124, fragmented: true},
	{name: "frag-aac-delaymoov.mp4", delay: 1024, samples: 44100, fragmented: true},
	{name: "hybrid-aac.m4a", samples: 45124, fragmented: true},
	{name: "frag-aac.ismv", samples: 45124, fragmented: true},
	{name: "frag-mp3.mp4", samples: 45205, fragmented: true},
	{name: "noelst-aac.m4a", samples: 45124},
	{name: "frag300-aac.m4a", samples: 45124, fragmented: true},
	{name: "frag-opus.mp4", delay: 312, samples: 48000, fragmented: true},
}

// TestShortLastSampleIsTrimmedOnEveryRead: a last sample whose stated
// duration is short of its frame decodes to the frame, and the read trims it
// to the duration, walked or not, from the top or from a seek, so the length
// a strict probe measures is the one every read delivers. Before, only a read
// after a walk was capped there, and a plain read delivered the whole frame:
// frag-aac.m4a probed 45124 and decoded 46080. The ismv's length is the tick
// sum rescaled once; rescaling each 232199-tick frame on its own counted 1023
// samples a frame and probed 45104. The Opus movie, which states its pre-skip
// in dOps alone, delivered the pre-skip as audio.
func TestShortLastSampleIsTrimmedOnEveryRead(t *testing.T) {
	for _, tc := range endTrimFixtures {
		t.Run(tc.name, func(t *testing.T) {
			raw := readFixture(t, tc.name)

			info, err := format.Probe(context.Background(), container.BytesSource(raw), "", &format.Options{Strict: true})
			if err != nil {
				t.Fatalf("strict probe: %v", err)
			}
			tr := info.Default()
			if tr.Samples != tc.samples || tr.Delay != tc.delay {
				t.Errorf("strict probe: Samples %d Delay %d, want %d and %d", tr.Samples, tr.Delay, tc.samples, tc.delay)
			}
			if tc.fragmented && !tr.SamplesExact {
				t.Error("strict probe: a walked fragmented length is exact")
			}

			info, err = format.Probe(context.Background(), container.BytesSource(raw), "", nil)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if tr := info.Default(); tc.fragmented && (tr.Samples != -1 || !tr.TrimsUnread) {
				t.Errorf("probe: Samples %d TrimsUnread %v; a fragmented end trim is read by the walk", tr.Samples, tr.TrimsUnread)
			} else if !tc.fragmented && tr.Samples != tc.samples {
				t.Errorf("probe: Samples %d, want %d", tr.Samples, tc.samples)
			}

			plain := decodeAll(t, raw, false, 0)
			if int64(len(plain)) != tc.samples*int64(tr.Fmt.Channels) {
				t.Fatalf("a plain read delivered %d samples, want %d", len(plain)/tr.Fmt.Channels, tc.samples)
			}
			if walked := decodeAll(t, raw, true, 0); len(walked) != len(plain) {
				t.Errorf("a walked read delivered %d samples, a plain one %d", len(walked)/tr.Fmt.Channels, len(plain)/tr.Fmt.Channels)
			}
			const tail = 300
			sought := decodeAll(t, raw, false, tc.samples-tail)
			if len(sought) != tail*tr.Fmt.Channels {
				t.Fatalf("a read from %d delivered %d samples, want %d", tc.samples-tail, len(sought)/tr.Fmt.Channels, tail)
			}
			if i := firstApart(sought, plain[len(plain)-len(sought):]); i >= 0 {
				t.Errorf("a read from %d differs from the plain read at %d", tc.samples-tail, i)
			}
		})
	}
}

// TestCutFragmentPlaysItsWholeSamples: a fragmented movie cut short, as a
// killed recording or an interrupted download leaves one, plays the samples
// whose bytes lie whole ahead of the cut and says so in a Damage warning, as
// a cut progressive table does. It used to fail the read at the cut fragment
// ("fragment sample runs past end of source"), and a single-fragment movie cut
// anywhere played nothing. ffmpeg plays the same samples: 28 frames of the
// first, 27 of the second.
func TestCutFragmentPlaysItsWholeSamples(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		want       int64
	}{
		{"three fragments, the last cut", "frag300-aac.m4a", 28 * 1024},
		{"one fragment, cut", "frag-aac.m4a", 27 * 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whole := readFixture(t, tc.file)
			cut := whole[:len(whole)*2/3]

			got := decodeAll(t, cut, false, 0)
			if int64(len(got)) != tc.want {
				t.Fatalf("the cut file delivered %d samples, want %d", len(got), tc.want)
			}
			if i := firstApart(got, decodeAll(t, whole, false, 0)[:len(got)]); i >= 0 {
				t.Errorf("the cut file's read differs from the whole file's at %d", i)
			}

			med := openMedia(t, cut)
			defer med.Close()
			if err := format.WalkMedia(context.Background(), med); err != nil {
				t.Fatalf("walk: %v", err)
			}
			if tr := med.Info().Default(); tr.Samples != tc.want || !tr.SamplesExact {
				t.Errorf("walked: Samples %d exact %v, want %d exact", tr.Samples, tr.SamplesExact, tc.want)
			}
			var named bool
			for _, w := range med.Info().Warnings {
				named = named || strings.Contains(w, "runs past the end of the source")
			}
			if !named {
				t.Errorf("no warning names the cut: %v", med.Info().Warnings)
			}

			const tail = 500
			if sought := decodeAll(t, cut, false, tc.want-tail); len(sought) != tail {
				t.Errorf("a read from %d delivered %d samples, want %d", tc.want-tail, len(sought), tail)
			}

			if _, err := format.Probe(context.Background(), container.BytesSource(cut), "", &format.Options{Strict: true}); !errors.Is(err, waxerr.ErrMalformedInput) {
				t.Errorf("a strict probe of the cut file = %v, want malformed", err)
			}
		})
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func openMedia(t *testing.T, raw []byte) format.Media {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "", nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return med
}

// decodeAll reads raw to its end, walked first or not, from a seek to from
// when it is positive, and returns the interleaved samples. A read that fails
// fails the test.
func decodeAll(t *testing.T, raw []byte, walk bool, from int64) []float32 {
	t.Helper()
	med := openMedia(t, raw)
	defer med.Close()
	if walk {
		if err := format.WalkMedia(context.Background(), med); err != nil {
			t.Fatalf("walk: %v", err)
		}
	}
	if from > 0 {
		landed, err := med.SeekSample(context.Background(), from)
		if err != nil || landed != from {
			t.Fatalf("seek to %d landed at %d: %v", from, landed, err)
		}
	}
	f := med.Info().Default().Fmt
	buf := audio.Get(f, audio.StandardChunk)
	defer audio.Put(buf)
	var out []float32
	for {
		err := med.ReadChunk(buf)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("read after %d samples: %v", len(out)/f.Channels, err)
		}
		out = append(out, buf.F[:buf.N*f.Channels]...)
	}
}

// firstApart is the first index where a and b differ by more than a decode
// begun at a seek may (an AAC decode converges to within float rounding), -1
// for none.
func firstApart(a, b []float32) int {
	for i := range min(len(a), len(b)) {
		if math.Abs(float64(a[i]-b[i])) > 1e-6 {
			return i
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b))
	}
	return -1
}

// TestIndexedLengthAtOpenIsTheRead: a fragmented movie whose length the open
// takes from a segment index states what a read delivers, before any walk,
// and a strict probe (which walks) agrees. The index counts the raw run with
// the front trim in it where no edit is applied to it, and the open takes the
// trim off: Opus +dash, whose delay is the pre-skip its dOps box names, opened
// 312 samples long. ffmpeg's +dash beside +delay_moov's edit counts the raw
// run too, where its +global_sidx does not, and the two are told apart by
// the first fragment. Each file is ffmpeg 8.0.1 over a second of a sine,
// generated here.
func TestIndexedLengthAtOpenIsTheRead(t *testing.T) {
	for _, tc := range []struct {
		name, codec string
		rate        int
		flags       string
	}{
		{"opus +dash", "libopus", 48000, "+dash"},
		{"opus +dash+delay_moov", "libopus", 48000, "+dash+delay_moov"},
		{"opus +global_sidx+delay_moov", "libopus", 48000, "frag_keyframe+empty_moov+default_base_moof+delay_moov+global_sidx"},
		{"aac +dash+delay_moov", "aac", 44100, "+dash+delay_moov"},
		{"aac +global_sidx+delay_moov", "aac", 44100, "frag_keyframe+empty_moov+default_base_moof+delay_moov+global_sidx"},
		{"mp3 +dash+delay_moov", "libmp3lame", 44100, "+dash+delay_moov"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f.mp4")
			testutil.FFmpegGenerateDuration(t, path, 1, tc.rate, 1, tc.codec, "-movflags", tc.flags)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			med := openMedia(t, raw)
			opened := med.Info().Default()
			med.Close()
			if opened.Samples < 0 {
				t.Fatal("the open states no length; this cell needs one read off the index")
			}
			if got := int64(len(decodeAll(t, raw, false, 0))); got != opened.Samples {
				t.Errorf("the open states %d samples (delay %d), a read delivers %d", opened.Samples, opened.Delay, got)
			}
			info, err := format.Probe(context.Background(), container.BytesSource(raw), "", &format.Options{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Default().Samples; got != opened.Samples {
				t.Errorf("a strict probe states %d samples, the open %d", got, opened.Samples)
			}
		})
	}
}
