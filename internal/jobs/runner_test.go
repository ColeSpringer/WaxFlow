package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/pcm"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/riff"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/admission"
	"github.com/colespringer/waxflow/internal/meta"
	"github.com/colespringer/waxflow/internal/outshape"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/internal/ulid"
	"github.com/colespringer/waxflow/source"
	"github.com/colespringer/waxflow/waxerr"
)

const fixtureWAV = "sine-s16.wav"

// copyFixture copies a repo testdata file into dir under the same name.
func copyFixture(t *testing.T, dir, name string) {
	t.Helper()
	b, err := os.ReadFile(testutil.PkgFile("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// openRoots opens a single-root resolver named lib over dir.
func openRoots(t *testing.T, dir string) *source.Roots {
	t.Helper()
	res, err := source.OpenRoots([]source.Root{{Name: "lib", Path: dir}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Close() })
	return res
}

// openLib builds a library root holding the small sine fixture and pins
// its source identity, the setup every job request needs.
func openLib(t *testing.T) (res *source.Roots, ref, srcID string) {
	t.Helper()
	root := t.TempDir()
	copyFixture(t, root, fixtureWAV)
	res = openRoots(t, root)
	ref = "lib/" + fixtureWAV
	return res, ref, pinID(t, res, ref)
}

// pinID resolves ref once and returns its identity in the canonical
// size-mtimeNS form, the value a creating server would pin.
func pinID(t *testing.T, res source.Resolver, ref string) string {
	t.Helper()
	src, err := res.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	return src.ID.String()
}

// openRunner opens a runner with test defaults filled in. Close is
// registered as a cleanup; calling it again earlier is harmless.
func openRunner(t *testing.T, cfg Config) *Runner {
	t.Helper()
	r, err := Open(withTestDefaults(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

// openUnstartedRunner is openRunner without its workers, so a job created on
// its store stays queued until the test calls start. A started runner gives
// no such hold: its worker claims before it first parks, so a job created
// after Open can run without a kick.
func openUnstartedRunner(t *testing.T, cfg Config) *Runner {
	t.Helper()
	r, err := newRunner(withTestDefaults(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

// withTestDefaults fills in the engine and slot count a test leaves unset.
func withTestDefaults(cfg Config) Config {
	if cfg.Engine == nil {
		cfg.Engine = waxflow.New()
	}
	if cfg.Slots == 0 {
		cfg.Slots = 1
	}
	return cfg
}

func transcodeReq(ref, srcID string) Request {
	return Request{Type: TypeTranscode, Src: source.Ref(ref), SourceID: srcID, Params: outshape.Params{Format: "flac", FLACLevel: -1}}
}

func analyzeReq(ref, srcID string) Request {
	return Request{Type: TypeAnalyze, Src: source.Ref(ref), SourceID: srcID}
}

// soleOutput returns the single product of a job that has exactly one. Most
// job types do, and asserting it here rather than indexing at each call site
// is what keeps a test that meant "the output" from silently reading the first
// of several.
func soleOutput(t *testing.T, j *Job) *Output {
	t.Helper()
	if len(j.Outputs) != 1 {
		t.Fatalf("job has %d outputs, want exactly 1", len(j.Outputs))
	}
	return &j.Outputs[0]
}

// waitJob polls until the job reaches want, failing fast when it lands
// on a different terminal state instead of timing out on it.
func waitJob(t *testing.T, r *Runner, id string, want State) *Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		j, ok := r.Get(id)
		if !ok {
			t.Fatalf("job %s disappeared while waiting for %s", id, want)
		}
		if j.State == want {
			return j
		}
		if j.State.Terminal() {
			t.Fatalf("job %s reached %s (error %+v), want %s", id, j.State, j.Error, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for job %s to reach %s (still %s)", id, want, j.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitFor polls cond with a deadline; what names the thing that never
// happened.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// recv reads one subscription event with a deadline.
func recv(t *testing.T, ch <-chan *Job) (*Job, bool) {
	t.Helper()
	select {
	case j, ok := <-ch:
		return j, ok
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a subscription event")
		return nil, false
	}
}

// saturatedPool returns a live pool held full plus its release. Running
// jobs block inside their per-chunk progress hook while the pool is
// saturated, so a held pool is the deterministic stand-in for a long
// encode: the job reaches running and stays there until release.
func saturatedPool(t *testing.T) (*admission.Pools, func()) {
	t.Helper()
	p := admission.New(1)
	release, ok := p.AcquireLive()
	if !ok {
		t.Fatal("could not saturate the live pool")
	}
	t.Cleanup(release)
	return p, release
}

// writeLongWAV renders several seconds of sine into dir as long.wav. A
// job over it spans many decode chunks, so progress broadcasts fire and
// mid-run cancellation has room to land.
func writeLongWAV(t *testing.T, dir string) (ref string) {
	t.Helper()
	f := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	const frames = 5 * 44100
	buf := testutil.Sine(f, frames, 997, 0.5)
	defer audio.Put(buf)
	enc, err := pcm.NewEncoder(pcm.Config{Encoding: pcm.SignedInt, Bits: 16}, f)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	mux := riff.NewMuxer(&out, nil)
	track := container.Track{Codec: codec.PCM, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: int64(frames), Default: true}
	if err := mux.Begin([]container.Track{track}); err != nil {
		t.Fatal(err)
	}
	emit := func(p codec.Packet) error { return mux.WritePacket(container.Packet{Track: 0, Packet: p}) }
	if err := enc.Encode(buf, emit); err != nil {
		t.Fatal(err)
	}
	trailer, err := enc.Finish(emit)
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.End(trailer); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "long.wav"), out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return "lib/long.wav"
}

// writeSilenceWAV renders a 44.1k stereo WAV alternating a -6 dBFS tone and
// true digital zero at hard cuts, returning the ref and the spans it
// contains by construction.
func writeSilenceWAV(t *testing.T, dir string) (ref string, want []waxflow.SilenceSpan) {
	t.Helper()
	const rate = 44100
	f := audio.Format{Rate: rate, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	// 1 s tone, 1 s silence, 1 s tone, 2 s silence, 1 s tone.
	regions := []struct {
		silent bool
		frames int
	}{{false, rate}, {true, rate}, {false, rate}, {true, 2 * rate}, {false, rate}}

	frames := 0
	for _, r := range regions {
		frames += r.frames
	}
	buf := audio.Get(f, frames)
	defer audio.Put(buf)
	buf.N = frames
	at := 0
	for _, r := range regions {
		if !r.silent {
			for i := range r.frames {
				v := int32(0.5 * 32767 * math.Sin(2*math.Pi*997*float64(at+i)/rate))
				for c := range f.Channels {
					buf.I[c*buf.Stride+at+i] = v
				}
			}
		} else {
			want = append(want, waxflow.SilenceSpan{From: int64(at), To: int64(at + r.frames)})
		}
		at += r.frames
	}

	enc, err := pcm.NewEncoder(pcm.Config{Encoding: pcm.SignedInt, Bits: 16}, f)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	mux := riff.NewMuxer(&out, nil)
	track := container.Track{Codec: codec.PCM, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: int64(frames), Default: true}
	if err := mux.Begin([]container.Track{track}); err != nil {
		t.Fatal(err)
	}
	emit := func(p codec.Packet) error { return mux.WritePacket(container.Packet{Track: 0, Packet: p}) }
	if err := enc.Encode(buf, emit); err != nil {
		t.Fatal(err)
	}
	trailer, err := enc.Finish(emit)
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.End(trailer); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "silence.wav"), out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return "lib/silence.wav", want
}

// writeUndeclaredADTS writes an ADTS stream into dir under name, long enough
// to split, and reports the ref plus what a walk of it measures.
//
// ADTS is the genuine absent-length source: its frames carry no total anywhere
// and nothing short of counting them answers the question. A FLAC whose
// STREAMINFO total is 0 used to serve here and no longer can, because the open
// settles such a file from its closing frame.
//
// Concatenating the fixture is how the length is reached: ADTS frames are
// self-delimiting, so a repeated stream is one longer stream.
func writeUndeclaredADTS(t *testing.T, dir, name string, repeats int) (ref string, real int64) {
	t.Helper()
	one, err := os.ReadFile(filepath.Join("..", "..", "container", "adts", "testdata", "stereo.aac"))
	if err != nil {
		t.Fatal(err)
	}
	raw := bytes.Repeat(one, repeats)
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	e := waxflow.New()
	info, err := e.Probe(context.Background(), container.BytesSource(raw), "aac", nil)
	if err != nil {
		t.Fatal(err)
	}
	if track := info.Default(); track.Samples >= 0 {
		t.Fatalf("the fixture declares %d samples; this cell needs a source with no length at all",
			track.Samples)
	}
	med, err := e.OpenStream(container.BytesSource(raw), "aac")
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if err := med.(format.Walker).Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	return "lib/" + name, med.Info().Default().Samples
}

// writeDoubledMP3 writes an under-declaring MP3 into dir under name, and
// reports the ref, the count its leading tag declares, and the raw samples the
// file really holds.
//
// The file is a Xing-tagged MP3 twice over whose tag counts the frames of one
// copy and the bytes of both (testutil.UnderDeclaredMP3), and nothing in the
// format checks a frame count, so the header claims half of what the frames
// decode to. The second copy's own tag frame is an ordinary silent MPEG frame
// to every reader downstream of it.
func writeDoubledMP3(t *testing.T, dir, name string) (ref string, declared, real int64) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	doubled := testutil.UnderDeclaredMP3(t, raw)
	if err := os.WriteFile(filepath.Join(dir, name), doubled, 0o644); err != nil {
		t.Fatal(err)
	}
	e := waxflow.New()
	info, err := e.Probe(context.Background(), container.BytesSource(doubled), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	track := info.Default()
	if track.Samples < 0 || track.SamplesExact || track.SamplesAdvisory {
		t.Fatalf("the fixture's length is %d (exact %v advisory %v); this cell needs a declared "+
			"count nothing verified", track.Samples, track.SamplesExact, track.SamplesAdvisory)
	}
	declared = track.Samples

	// What the frames really decode to, which the walk settles: the declared
	// audio plus everything past it, which the LAME trims turn into padding.
	med, err := e.OpenStream(container.BytesSource(doubled), "mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if w, ok := med.(format.Walker); ok {
		if err := w.Walk(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	walked := med.Info().Default()
	return "lib/" + name, declared, walked.Samples + walked.Padding
}

// measureTrack is the daemon's MeasureTrack hook without its memo:
// waxflow.MeasureLength over a fresh open, as server.measureSamples does.
func measureTrack() func(context.Context, *source.File) (container.Track, error) {
	eng := waxflow.New()
	return func(ctx context.Context, src *source.File) (container.Track, error) {
		med, err := eng.OpenStream(src, src.Ext)
		if err != nil {
			return container.Track{}, err
		}
		defer med.Close()
		return waxflow.MeasureLength(ctx, med)
	}
}

// TestSplitFillsAnAbsentLength covers the source a split has no number for at
// all: an ADTS stream, whose frames state no total anywhere.
//
// Nothing bounds such a split unless it measures. waxflow.SpanTrack bounds an
// explicit span end against the declared length and a track that declares
// nothing has none, so every cut is accepted however far past the end it sits,
// and the job dies on the piece that cannot exist with the pieces before it
// already written. Measuring is what turns that into a refusal.
func TestSplitFillsAnAbsentLength(t *testing.T) {
	// The fixture declares nothing and holds real samples; a cut past real is
	// the one nothing but a measurement can catch. 27 copies of the ADTS
	// fixture run past the cut with room for a second piece.
	const cut, repeats = int64(50_000), 27

	t.Run("it splits, and reports a real percent rather than an unknown one", func(t *testing.T) {
		root := t.TempDir()
		ref, real := writeUndeclaredADTS(t, root, "undeclared.aac", repeats)
		res := openRoots(t, root)
		pools, release := saturatedPool(t)
		r := openRunner(t, Config{
			Dir: t.TempDir(), Resolver: res, Pools: pools, MeasureTrack: measureTrack(),
		})

		j, err := r.Create(Request{
			Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
			Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{cut},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		waitJob(t, r, j.ID, StateRunning)
		ch, cancelSub, ok := r.Subscribe(j.ID)
		if !ok {
			t.Fatal("Subscribe: job not found")
		}
		defer cancelSub()
		if snap, open := recv(t, ch); !open || snap.State != StateRunning {
			t.Fatalf("initial snapshot = %+v, want a running job", snap)
		}

		release()
		var seen int
		for {
			s, open := recv(t, ch)
			if !open {
				break
			}
			if s.State != StateRunning || s.Progress == nil {
				continue
			}
			seen++
			// The filled length is what the bar is drawn against: unmeasured,
			// this job knows no total and can only report an unknown percent
			// for its whole duration.
			if s.Progress.Total != real {
				t.Fatalf("progress total = %d, want the measured %d", s.Progress.Total, real)
			}
			if s.Progress.Percent < 0 {
				t.Fatalf("progress percent = %v, want a real one: the length was measured",
					s.Progress.Percent)
			}
		}
		if seen == 0 {
			t.Fatal("no running snapshot carried progress")
		}

		done := waitJob(t, r, j.ID, StateDone)
		if len(done.Outputs) != 2 {
			t.Fatalf("split produced %d outputs, want 2", len(done.Outputs))
		}
		if got, want := done.Outputs[1].Samples, real-cut; got != want {
			t.Errorf("last piece = %d samples, want %d", got, want)
		}
	})

	t.Run("a cut past the real end is refused before any piece is written", func(t *testing.T) {
		root := t.TempDir()
		ref, real := writeUndeclaredADTS(t, root, "undeclared.aac", repeats)
		past := real + 1000
		res := openRoots(t, root)
		dir := t.TempDir()
		r := openRunner(t, Config{Dir: dir, Resolver: res, MeasureTrack: measureTrack()})

		j, err := r.Create(Request{
			Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
			Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{cut, past},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		failed := waitJob(t, r, j.ID, StateFailed)
		// Not fatal: the state of the directory below is the harm, and it is
		// worth reporting even when the job failed for the wrong reason.
		// Unmeasured this fails with the same code but deep in the encode
		// ("the source ended 170500 samples into a span that declared
		// 171500"), which is the shape of a bad cut list discovered far too
		// late rather than refused.
		if failed.Error == nil || failed.Error.Code != string(waxerr.CodeInvalidRequest) {
			t.Errorf("error = %+v, want %s: an impossible cut is a bad request, not a broken source",
				failed.Error, waxerr.CodeInvalidRequest)
		}

		// The refusal lands at the funnel, before the loop, so a cut list that
		// cannot be cut costs no pieces. Unmeasured, the cut past the end is
		// accepted, the pieces before it are written, and the piece that runs
		// off the end of the audio fails the job with them already on disk: a
		// failed job is terminal, so nothing ever sweeps them.
		entries, err := os.ReadDir(filepath.Join(dir, j.ID))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != jobFile {
				t.Errorf("the refused split left %q in the job directory; the pieces before the "+
					"impossible one were written before anything noticed", e.Name())
			}
		}
	})
}

// TestSplitRefusesAnUnderDeclaredCutConsistently pins the other half of the
// rule: a declared length is not overridden, however wrong it is.
//
// The source really holds more than it says, and those samples stay
// unaddressable, which is what a lying header buys. The point is that every
// layer says so alike: the server refuses this cut at creation against the
// declared length, this refuses it at run against the same number, and
// waxflow.SpanTrack would refuse the span for the same reason a layer further
// down. A measurement here would overrule only the first two, and the caller
// would trade a 400 for a 201 that fails at run.
//
// The source is an MP3 rather than a FLAC, and the difference is the whole
// reason the rule still has something to govern. A FLAC's STREAMINFO total is
// verified against the frames at open, in both directions, so it cannot reach
// here under-declaring; an MP3's Xing frame count is not, and a tag that
// counts fewer frames than its own byte count spans holds more than it says.
func TestSplitRefusesAnUnderDeclaredCutConsistently(t *testing.T) {
	const cut = int64(30_000)
	root := t.TempDir()
	ref, declared, real := writeDoubledMP3(t, root, "under.mp3")
	// The cut has to fall in the gap between the lie and the truth, or this
	// pins nothing: past the declared end, but over audio that is really there.
	if cut <= declared || cut >= real {
		t.Fatalf("cut %d must fall between the declared %d and the real %d", cut, declared, real)
	}
	res := openRoots(t, root)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: measureTrack()})

	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{cut},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	failed := waitJob(t, r, j.ID, StateFailed)
	if failed.Error == nil || failed.Error.Code != string(waxerr.CodeInvalidRequest) {
		t.Fatalf("error = %+v, want %s", failed.Error, waxerr.CodeInvalidRequest)
	}

	// The message names the declared length, which is the number the API's own
	// refusal quotes: the two answers have to be the same answer.
	msg := failed.Error.Message
	if !strings.Contains(msg, strconv.FormatInt(declared, 10)) {
		t.Errorf("error %q does not name the declared %d", msg, declared)
	}
	if strings.Contains(msg, strconv.FormatInt(real, 10)) {
		t.Errorf("error %q names the measured %d: a declared length is not overridden", msg, real)
	}
	// And it is the cut funnel's own refusal, not a span error from three
	// layers down. Measuring here would widen SplitSpans past the header and
	// leave waxflow.Slice to refuse the same cut on the same number anyway:
	// the caller would still be told no, so only the layer that says it would
	// change, and SplitSpans is where every rule about a cut list lives.
	if !strings.HasPrefix(msg, "jobs: cut ") {
		t.Errorf("error %q is not the cut funnel's: SplitSpans stopped holding the cut list to "+
			"the length the run cuts against", msg)
	}
}

// TestSplitNeverReportsAnEmptyPiece: a WMA cut at 22510 needs a seek into the
// file's last frame, and the piece behind it holds its 18 samples. A landing
// taken from the stamps used to land past them, and the piece came up empty;
// the runner's refusal of an empty piece stays as the guard for a seek that
// lands past the audio.
func TestSplitNeverReportsAnEmptyPiece(t *testing.T) {
	root := t.TempDir()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wma"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sine.wma"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	res := openRoots(t, root)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: measureTrack()})
	j, err := r.Create(Request{
		Type: TypeSplit, Src: "lib/sine.wma", SourceID: pinID(t, res, "lib/sine.wma"),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{22510},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	var done *Job
	waitFor(t, "the split to finish", func() bool {
		done, _ = r.Get(j.ID)
		return done.State.Terminal()
	})
	if done.State != StateDone {
		t.Fatalf("job ended %s: %+v", done.State, done.Error)
	}
	if len(done.Outputs) != 2 || done.Outputs[1].Samples != 18 {
		t.Errorf("the split finished with outputs %+v, want a second piece of 18 samples", done.Outputs)
	}
}

// countedMeasure is measureTrack with its calls counted and over added to every
// length it reports. An over-measure stands in for a source that delivers short
// of what was measured.
func countedMeasure(over int64) (func(context.Context, *source.File) (container.Track, error), *atomic.Int64) {
	measure := measureTrack()
	calls := new(atomic.Int64)
	return func(ctx context.Context, src *source.File) (container.Track, error) {
		calls.Add(1)
		track, err := measure(ctx, src)
		track.Samples += over
		return track, err
	}, calls
}

// measuredSamples is the length the honest hook reports for ref.
func measuredSamples(t *testing.T, res source.Resolver, ref string) int64 {
	t.Helper()
	src, err := res.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	track, err := measureTrack()(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	return track.Samples
}

// TestSplitHoldsAnUnverifiedLastPieceToAMeasure: an MP3's Xing count is
// declared and never verified, so the open last piece is held to a measure of
// its own, and a source that ends short of it fails the job instead of writing
// the piece short. The cuts are still checked against the declaration.
func TestSplitHoldsAnUnverifiedLastPieceToAMeasure(t *testing.T) {
	const cut, over = int64(10_000), int64(1000)
	root := t.TempDir()
	copyFixture(t, root, "sine-cbr128.mp3")
	ref := "lib/sine-cbr128.mp3"
	res := openRoots(t, root)
	measured := measuredSamples(t, res, ref)
	hook, calls := countedMeasure(over)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: hook})

	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{cut},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	failed := waitJob(t, r, j.ID, StateFailed)
	if n := calls.Load(); n != 1 {
		t.Errorf("the hook ran %d times, want once for the last piece", n)
	}
	// The source walks to its own count, so the length came from its headers.
	if failed.Error == nil || failed.Error.Code != string(waxerr.CodeMalformedInput) {
		t.Fatalf("error = %+v, want %s", failed.Error, waxerr.CodeMalformedInput)
	}
	want := fmt.Sprintf("ended %d samples into a span that declared %d", measured-cut, measured+over-cut)
	if !strings.Contains(failed.Error.Message, want) {
		t.Errorf("error %q does not say %q", failed.Error.Message, want)
	}
}

// TestSplitOfAnUnderDeclaredMP3MeetsItsMeasure is the honest twin: the doubled
// MP3's reader files its second copy as trailing padding, so the measure
// agrees with what the last piece delivers and the split succeeds.
func TestSplitOfAnUnderDeclaredMP3MeetsItsMeasure(t *testing.T) {
	const cut = int64(10_000)
	root := t.TempDir()
	ref, declared, _ := writeDoubledMP3(t, root, "doubled.mp3")
	if cut >= declared {
		t.Fatalf("cut %d must fall inside the declared %d", cut, declared)
	}
	res := openRoots(t, root)
	measured := measuredSamples(t, res, ref)
	hook, _ := countedMeasure(0)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: hook})

	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{cut},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	if len(done.Outputs) != 2 {
		t.Fatalf("split produced %d outputs, want 2", len(done.Outputs))
	}
	if got, want := done.Outputs[1].Samples, measured-cut; got != want {
		t.Errorf("last piece = %d samples, want %d: the measured %d less the cut", got, want, measured)
	}
}

// TestSplitOfAnExactSourceMeasuresNothing: a length the header stands behind
// is the measure already, so no piece asks the hook for one.
func TestSplitOfAnExactSourceMeasuresNothing(t *testing.T) {
	root := t.TempDir()
	copyFixture(t, root, fixtureWAV)
	ref := "lib/" + fixtureWAV
	res := openRoots(t, root)
	hook, calls := countedMeasure(0)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: hook})

	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{1000},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if done := waitJob(t, r, j.ID, StateDone); len(done.Outputs) != 2 {
		t.Fatalf("split produced %d outputs, want 2", len(done.Outputs))
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the hook ran %d times over an exact source, want none", n)
	}
}

// writeShortMP3 writes sine-cbr128.mp3 less its last 100 bytes into dir under
// name, and reports the ref and the count its Xing frame still declares.
func writeShortMP3(t *testing.T, dir, name string) (ref string, declared int64) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	short := raw[:len(raw)-100]
	if err := os.WriteFile(filepath.Join(dir, name), short, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := waxflow.New().Probe(context.Background(), container.BytesSource(short), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	return "lib/" + name, info.Default().Samples
}

// TestSplitOfAnOverDeclaredMP3MeetsItsMeasure: the truncated MP3 declares more
// than it holds, so a last piece held to the declaration would fail. Held to
// the measure, the split succeeds.
func TestSplitOfAnOverDeclaredMP3MeetsItsMeasure(t *testing.T) {
	const cut = int64(10_000)
	root := t.TempDir()
	ref, declared := writeShortMP3(t, root, "short.mp3")
	res := openRoots(t, root)
	measured := measuredSamples(t, res, ref)
	if measured >= declared {
		t.Fatalf("the fixture measures %d of its declared %d; this cell needs one that holds less", measured, declared)
	}
	hook, _ := countedMeasure(0)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: hook})

	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{cut},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	if len(done.Outputs) != 2 {
		t.Fatalf("split produced %d outputs, want 2", len(done.Outputs))
	}
	if got, want := done.Outputs[1].Samples, measured-cut; got != want {
		t.Errorf("last piece = %d samples, want %d: the measured %d less the cut", got, want, measured)
	}
}

// TestSplitSkippingItsLastPieceMeasuresNothing: the last piece's own measure is
// taken only for a piece the split writes.
func TestSplitSkippingItsLastPieceMeasuresNothing(t *testing.T) {
	root := t.TempDir()
	copyFixture(t, root, "sine-cbr128.mp3")
	ref := "lib/sine-cbr128.mp3"
	res := openRoots(t, root)
	hook, calls := countedMeasure(0)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, MeasureTrack: hook})

	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
		Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{10_000}, Skip: []int{1},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if done := waitJob(t, r, j.ID, StateDone); len(done.Outputs) != 1 {
		t.Fatalf("split produced %d outputs, want the 1 it does not skip", len(done.Outputs))
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the hook ran %d times for a skipped last piece, want none", n)
	}
}

// TestSplitRefusesALastPieceItsMeasureLeavesEmpty: a measure at or before the
// last cut leaves that piece nothing, so the source holds less than its
// headers declare and the split refuses before it writes any piece.
func TestSplitRefusesALastPieceItsMeasureLeavesEmpty(t *testing.T) {
	root := t.TempDir()
	ref, declared := writeShortMP3(t, root, "short.mp3")
	res := openRoots(t, root)
	measured := measuredSamples(t, res, ref)
	if measured >= declared {
		t.Fatalf("the fixture measures %d of its declared %d; this cell needs one that holds less", measured, declared)
	}
	for _, tc := range []struct {
		name string
		cut  int64
	}{
		{"a cut at the measured end", measured},
		{"a cut past it", (measured + declared) / 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := openRunner(t, Config{Dir: dir, Resolver: res, MeasureTrack: measureTrack()})
			j, err := r.Create(Request{
				Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
				Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: []int64{tc.cut},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			failed := waitJob(t, r, j.ID, StateFailed)
			if failed.Error == nil || failed.Error.Code != string(waxerr.CodeMalformedInput) {
				t.Errorf("error = %+v, want %s", failed.Error, waxerr.CodeMalformedInput)
			}
			entries, err := os.ReadDir(filepath.Join(dir, j.ID))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Name() != jobFile {
					t.Errorf("the refused split left %q in the job directory", e.Name())
				}
			}
		})
	}
}

// TestSilenceJobEndToEnd drives the whole A12 path: an analyze job asks for
// the map, the runner writes it into the job directory as an output file
// rather than onto the job, and the job carries only the summary.
func TestSilenceJobEndToEnd(t *testing.T) {
	root := t.TempDir()
	ref, want := writeSilenceWAV(t, root)
	res := openRoots(t, root)
	srcID := pinID(t, res, ref)
	dir := t.TempDir()
	r := openRunner(t, Config{Dir: dir, Resolver: res})

	req := analyzeReq(ref, srcID)
	req.Silence = true
	j, err := r.Create(req)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, r, j.ID, StateDone)

	// The loudness half is unaffected by asking for the map.
	if done.Analysis == nil || done.Analysis.IntegratedLUFS == nil {
		t.Fatal("silence analyze lost the loudness measurement")
	}
	s := done.Analysis.Silence
	if s == nil {
		t.Fatal("done silence analyze has no summary")
	}
	if s.Version == "" {
		t.Error("summary carries no detector version; a caller's cache cannot tell when the map went stale")
	}
	if s.Spans != len(want) {
		t.Errorf("summary spans = %d, want %d", s.Spans, len(want))
	}
	if s.ThresholdDB != waxflow.DefaultSilenceThresholdDB {
		t.Errorf("summary thresholdDb = %v, want the default %v", s.ThresholdDB, waxflow.DefaultSilenceThresholdDB)
	}
	if s.MinSeconds != waxflow.DefaultSilenceMinDuration.Seconds() {
		t.Errorf("summary minSeconds = %v, want the default %v", s.MinSeconds, waxflow.DefaultSilenceMinDuration.Seconds())
	}
	if s.TotalSeconds < 2.9 || s.TotalSeconds > 3.1 {
		t.Errorf("summary totalSeconds = %v, want ~3 (a 1 s and a 2 s silence)", s.TotalSeconds)
	}
	// The fixture's silences are clean, so almost nothing is dropped by
	// length: this is the healthy side of the DroppedSeconds diagnostic.
	if s.DroppedSeconds > 0.05 {
		t.Errorf("summary droppedSeconds = %v, want ~0 for clean digital silence", s.DroppedSeconds)
	}

	// The map is an output file, not an inline field: job.json is broadcast
	// whole on every progress event, so a 4800-span map cannot live there.
	out := soleOutput(t, done)
	if out.File != silenceMapFile {
		t.Errorf("output file = %q, want %q", out.File, silenceMapFile)
	}
	if out.MediaType != "application/json" {
		t.Errorf("output mediaType = %q, want application/json", out.MediaType)
	}
	if out.Samples != 0 || out.Rate != 0 {
		t.Errorf("output samples/rate = %d/%d, want 0/0: the map is not audio", out.Samples, out.Rate)
	}

	var doc SilenceMap
	raw, err := os.ReadFile(filepath.Join(dir, j.ID, silenceMapFile))
	if err != nil {
		t.Fatalf("reading the map: %v", err)
	}
	if int64(len(raw)) != out.Bytes {
		t.Errorf("map is %d bytes, output claims %d", len(raw), out.Bytes)
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing the map: %v", err)
	}
	if doc.Rate != 44100 {
		t.Errorf("map rate = %d, want 44100", doc.Rate)
	}
	if len(doc.Spans) != len(want) {
		t.Fatalf("map has %d spans, want %d: %+v", len(doc.Spans), len(want), doc.Spans)
	}
	const tol = 44100 / 1000 // 1 ms
	for i, w := range want {
		got := doc.Spans[i]
		if abs64(got.FromSample-w.From) > tol || abs64(got.ToSample-w.To) > tol {
			t.Errorf("span %d = [%d,%d), want ~[%d,%d)", i, got.FromSample, got.ToSample, w.From, w.To)
		}
		// Both spellings must agree, which is the point of carrying both:
		// the samples are exact and the seconds are the convenience.
		if wantSec := float64(got.FromSample) / 44100; math.Abs(got.FromSeconds-wantSec) > 1e-9 {
			t.Errorf("span %d fromSeconds = %v, want %v (it must match fromSample)", i, got.FromSeconds, wantSec)
		}
		if wantSec := float64(got.ToSample) / 44100; math.Abs(got.ToSeconds-wantSec) > 1e-9 {
			t.Errorf("span %d toSeconds = %v, want %v (it must match toSample)", i, got.ToSeconds, wantSec)
		}
	}
}

// TestBareAnalyzeMapsNoSilence pins that the map is opt-in: an analyze job
// that did not ask for one is byte-identical to what it always was.
func TestBareAnalyzeMapsNoSilence(t *testing.T) {
	root := t.TempDir()
	ref, _ := writeSilenceWAV(t, root)
	res := openRoots(t, root)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res})

	j, err := r.Create(analyzeReq(ref, pinID(t, res, ref)))
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	if done.Analysis.Silence != nil {
		t.Error("a bare analyze job grew a silence summary")
	}
	if len(done.Outputs) != 0 {
		t.Errorf("a bare analyze job grew an output: %+v", done.Outputs)
	}
}

// TestSilenceCloneIsIndependent pins clone's new pointer branch: the
// summary is a pointer, so a shallow copy would share it with the store's
// live job and let a handed-out snapshot mutate underneath its reader.
func TestSilenceCloneIsIndependent(t *testing.T) {
	j := &Job{Analysis: &Analysis{Silence: &SilenceSummary{Spans: 3}}}
	c := j.clone()
	if c.Analysis.Silence == j.Analysis.Silence {
		t.Fatal("clone shares the silence summary pointer with the original")
	}
	c.Analysis.Silence.Spans = 99
	if j.Analysis.Silence.Spans != 3 {
		t.Errorf("mutating the clone changed the original: Spans = %d, want 3", j.Analysis.Silence.Spans)
	}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// fixtureM4B is the chaptered m4b fixture; the MP4 demuxer parses its three
// markers off the header, with no metadata mapper involved.
const fixtureM4B = "chapters.m4b"

// fixtureM4BChapters are that fixture's own titles, in order.
var fixtureM4BChapters = []string{"Intro", "Middle", "Coda"}

// chapterMapper is a metadata mapper that reports the chapters it was built
// with and writes nothing, standing in for an injected tag library. Its Apply
// is never reached by these tests (the MP4 path embeds at the muxer instead),
// so it does no work.
type chapterMapper struct{ chapters []container.Chapter }

func (m chapterMapper) Read(context.Context, container.Source, string, meta.ReadOptions) (*meta.Info, error) {
	return &meta.Info{Chapters: m.chapters}, nil
}

func (m chapterMapper) Apply(context.Context, string, *meta.Info, []container.Tag) error { return nil }

// transcodedChapterTitles transcodes the chaptered fixture under the given
// mapper (nil for an embedder that wires none) and returns the chapter titles
// the finished output actually carries.
//
// It reads them back off the written file rather than off the job, which is
// the whole point: the field being set on an options struct proves nothing
// about the bytes a client downloads.
func transcodedChapterTitles(t *testing.T, m meta.Mapper) []string {
	t.Helper()
	root := t.TempDir()
	copyFixture(t, root, fixtureM4B)
	res := openRoots(t, root)
	ref := "lib/" + fixtureM4B
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Meta: m})

	j, err := r.Create(Request{
		Type: TypeTranscode, Src: source.Ref(ref), SourceID: pinID(t, res, ref), Params: outshape.Params{Format: "alac"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	out := soleOutput(t, done)
	raw, err := os.ReadFile(r.OutputPath(done, 0))
	if err != nil {
		t.Fatalf("reading the output: %v", err)
	}
	info, err := format.Probe(context.Background(), bytes.NewReader(raw), out.Container, nil)
	if err != nil {
		t.Fatalf("probing the output: %v", err)
	}
	titles := make([]string, len(info.Chapters))
	for i, ch := range info.Chapters {
		titles[i] = ch.Title
	}
	return titles
}

// TestTranscodeEmbedsChaptersWithoutMapper pins the write path's own chapter
// source, and it is the write half of the defect format.Info.Chapters was
// added to fix.
//
// The read half (GET /probe) got its fallback and the write half did not, so a
// server embedded by anyone who injects no metadata mapper transcoded a
// chaptered audiobook into a chapterless file: the mapper route reaches a
// transcode only through the CLI's injected mapper, while the demuxer had the
// markers parsed off the header the whole time. Config.Meta is nil here for
// exactly that reason; it is the configuration that was broken.
func TestTranscodeEmbedsChaptersWithoutMapper(t *testing.T) {
	got := transcodedChapterTitles(t, nil)
	if !slices.Equal(got, fixtureM4BChapters) {
		t.Errorf("output chapters = %v, want %v: a daemon with no metadata mapper wrote a chapterless output",
			got, fixtureM4BChapters)
	}
}

// TestTranscodeChapterPrecedence pins which source wins when both have
// something to say, and pins it to the answer GET /probe gives (server's
// ProbeJSON): the mapper's chapters win when it read any, the container's are
// the fallback. Read and write must not disagree about which source wins, or a
// caller probes a file and then transcodes it into different chapters.
func TestTranscodeChapterPrecedence(t *testing.T) {
	t.Run("a mapper that read chapters wins", func(t *testing.T) {
		// Deliberately not the fixture's own, so this cannot pass by both
		// sources happening to agree.
		mapped := []container.Chapter{
			{Start: 0, End: time.Second, Title: "One"},
			{Start: time.Second, End: 2 * time.Second, Title: "Two"},
		}
		got := transcodedChapterTitles(t, chapterMapper{chapters: mapped})
		if want := []string{"One", "Two"}; !slices.Equal(got, want) {
			t.Errorf("output chapters = %v, want the mapper's %v", got, want)
		}
	})

	t.Run("a mapper that read none falls back to the container's", func(t *testing.T) {
		got := transcodedChapterTitles(t, chapterMapper{})
		if !slices.Equal(got, fixtureM4BChapters) {
			t.Errorf("output chapters = %v, want the container's %v: a wired mapper that "+
				"knows no chapter form must not erase the ones the demuxer parsed", got, fixtureM4BChapters)
		}
	})
}

// TestSplitProgressAt pins the piece-to-job progress mapping, the arithmetic
// the split's bar is built out of. It is a pure function so the rules can be
// stated exactly, rather than inferred from whichever chunk boundaries an
// encoder happened to land on.
func TestSplitProgressAt(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		base, span, done, pieceTotal int64
		want                         int64
	}{
		{"the start of an untouched piece", 100, 400, 0, 400, 100},
		{"halfway through a piece", 100, 400, 200, 400, 300},
		{"a finished piece lands on its end", 100, 400, 400, 400, 500},
		// The bar is on the source's timeline, so a piece that doubles its
		// sample count on the way out still covers its own span and no more.
		{"an upsampling piece stays inside its span", 100, 400, 400, 800, 300},
		{"a downsampling piece still reaches its end", 100, 400, 200, 200, 500},
		// A projection the encode overshoots must not push into the next piece.
		{"an overshot projection clamps to the span", 100, 400, 500, 400, 500},
		// Both are the "nothing declares a length" case; the start is all
		// that can be told honestly.
		{"an unknown piece total reports the start", 100, 400, 999, 0, 100},
		{"an open-ended span reports the start", 100, -1, 999, 400, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := splitProgressAt(tc.base, tc.span, tc.done, tc.pieceTotal); got != tc.want {
				t.Errorf("splitProgressAt(base %d, span %d, done %d, pieceTotal %d) = %d, want %d",
					tc.base, tc.span, tc.done, tc.pieceTotal, got, tc.want)
			}
		})
	}
}

// TestSplitJobProgressIsOnTheSourceTimeline pins that a split's progress
// measures the split.
//
// It reported the piece index against the piece count, recomputed identically
// on every chunk, so each 250 ms window broadcast a byte-identical Progress:
// a store update, a clone, and an SSE frame per window, all carrying a number
// that had not changed, for the whole duration of every piece. The unit is the
// tell, and it is what this pins: a bar in samples of the source cannot be the
// old constant, which counted pieces.
func TestSplitJobProgressIsOnTheSourceTimeline(t *testing.T) {
	root := t.TempDir()
	ref := writeLongWAV(t, root)
	res := openRoots(t, root)
	srcID := pinID(t, res, ref)
	pools, release := saturatedPool(t)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Pools: pools})

	// The long fixture is 5 s at 44100; the cuts are interior points, so
	// these three make four pieces of deliberately uneven length.
	const srcSamples = 5 * 44100
	cuts := []int64{1 * 44100, 2 * 44100, 4 * 44100}
	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: srcID, Params: outshape.Params{Format: "flac", FLACLevel: -1}, Cuts: cuts,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitJob(t, r, j.ID, StateRunning)
	ch, cancelSub, ok := r.Subscribe(j.ID)
	if !ok {
		t.Fatal("Subscribe: job not found")
	}
	defer cancelSub()
	if snap, open := recv(t, ch); !open || snap.State != StateRunning {
		t.Fatalf("initial snapshot = %+v, want a running job", snap)
	}

	release()
	var seen []Progress
	for {
		s, open := recv(t, ch)
		if !open {
			break
		}
		if s.State == StateRunning && s.Progress != nil {
			seen = append(seen, *s.Progress)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no running snapshot carried progress")
	}
	for i, p := range seen {
		if p.Total != srcSamples {
			t.Errorf("progress %d total = %d, want the source's %d samples: a split's bar "+
				"counts the source, not its %d pieces", i, p.Total, srcSamples, len(cuts)+1)
		}
		if p.Done < 0 || p.Done > srcSamples {
			t.Errorf("progress %d done = %d, outside the source's [0,%d]", i, p.Done, srcSamples)
		}
		if i > 0 && p.Done < seen[i-1].Done {
			t.Errorf("progress %d went backwards: done %d after %d", i, p.Done, seen[i-1].Done)
		}
	}
	// The pieces' own encodes report inside each piece; a value on a boundary
	// alone is the split stepping between pieces.
	bounds := append([]int64{0, srcSamples}, cuts...)
	if !slices.ContainsFunc(seen, func(p Progress) bool { return !slices.Contains(bounds, p.Done) }) {
		t.Errorf("every progress value sat on a piece boundary (%v): no piece reported its own encode", seen)
	}

	done := waitJob(t, r, j.ID, StateDone)
	if len(done.Outputs) != len(cuts)+1 {
		t.Errorf("split produced %d outputs, want %d", len(done.Outputs), len(cuts)+1)
	}
}

// TestMergeJobReportsTranscodeProgress pins that a merge's encode reports its
// progress, strictly between the start and the end: the measure phase reports
// on its own, so a merge whose encode reported nothing still moves the bar.
func TestMergeJobReportsTranscodeProgress(t *testing.T) {
	root := t.TempDir()
	refs := []source.Ref{
		source.Ref(writeMergeWAV(t, root, "m0.wav", 48000)),
		source.Ref(writeMergeWAV(t, root, "m1.wav", 48000)),
	}
	pools, release := saturatedPool(t)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: openRoots(t, root), MeasureTrack: measureTrack(), Pools: pools})
	j, err := r.Create(Request{Type: TypeMerge, Srcs: refs, Params: outshape.Params{Format: "flac"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitJob(t, r, j.ID, StateRunning)
	ch, cancelSub, ok := r.Subscribe(j.ID)
	if !ok {
		t.Fatal("Subscribe: job not found")
	}
	defer cancelSub()
	if snap, open := recv(t, ch); !open || snap.State != StateRunning {
		t.Fatalf("initial snapshot = %+v, want a running job", snap)
	}

	release()
	var seen []Progress
	for {
		s, open := recv(t, ch)
		if !open {
			break
		}
		if s.State == StateRunning && s.Progress != nil {
			seen = append(seen, *s.Progress)
		}
	}
	if !slices.ContainsFunc(seen, func(p Progress) bool {
		return p.Phase == "transcode" && p.Done > 0 && p.Done < p.Total
	}) {
		t.Errorf("no transcode progress inside the merge's run: %v", seen)
	}
	waitJob(t, r, j.ID, StateDone)
}

// pictureMapper is a mapper whose source carries one front cover.
type pictureMapper struct{ pic meta.Picture }

func (m pictureMapper) Read(context.Context, container.Source, string, meta.ReadOptions) (*meta.Info, error) {
	return &meta.Info{HasPictures: true, Pictures: []meta.Picture{m.pic}}, nil
}

func (m pictureMapper) Apply(context.Context, string, *meta.Info, []container.Tag) error { return nil }

// TestTranscodeJobEmbedsTheFrontPicture pins that a transcode job's output
// carries the source's front cover. The mapper's Apply writes nothing, so the
// cover can only have come from the encode.
func TestTranscodeJobEmbedsTheFrontPicture(t *testing.T) {
	res, ref, srcID := openLib(t)
	pic := meta.Picture{MIME: "image/png", Front: true, Data: []byte("\x89PNG\r\n\x1a\nthe front cover of this job")}
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Meta: pictureMapper{pic: pic}})
	j, err := r.Create(Request{Type: TypeTranscode, Src: source.Ref(ref), SourceID: srcID, Params: outshape.Params{Format: "aac"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	raw, err := os.ReadFile(r.OutputPath(done, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, pic.Data) {
		t.Error("the output does not carry the source's front cover")
	}
}

// TestMP4OutputsAreNamedByTheirExtension pins that a product is named with the
// file's extension rather than the container's name.
//
// The two part company across the whole mp4 family, which is the family an
// audiobook merge defaults to: alac's row declares no extension of its own, so
// the container name wrote out.alac, and progressive is not a second container
// but the row's own MP4 with its boxes flattened, so it wrote out.progressive.
// Neither is a file a player opens.
//
// The wire field is checked beside the name on purpose: it goes on carrying
// the container, and only the filename takes the extension.
func TestMP4OutputsAreNamedByTheirExtension(t *testing.T) {
	for _, tc := range []struct {
		name          string
		container     string
		wantContainer string
	}{
		{"a default mp4 row is not named for its row", "", "alac"},
		{"a flattened mp4 is not named for its override", "progressive", "progressive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, ref, srcID := openLib(t)
			dir := t.TempDir()
			r := openRunner(t, Config{Dir: dir, Resolver: res})

			j, err := r.Create(Request{
				Type: TypeTranscode, Src: source.Ref(ref), SourceID: srcID,
				Params: outshape.Params{Format: "alac", Container: tc.container},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			done := waitJob(t, r, j.ID, StateDone)

			out := soleOutput(t, done)
			if out.File != "out.m4a" {
				t.Errorf("output file = %q, want out.m4a", out.File)
			}
			if _, err := os.Stat(filepath.Join(dir, j.ID, "out.m4a")); err != nil {
				t.Errorf("no out.m4a on disk: %v", err)
			}
			if out.Container != tc.wantContainer {
				t.Errorf("Output.Container = %q, want %q: the field names the container, and the "+
					"extension is derived from it rather than replacing it", out.Container, tc.wantContainer)
			}
		})
	}

	// The split names its pieces at its own call site, so it gets its own
	// check: the index varies, the extension does not.
	t.Run("every piece of a split", func(t *testing.T) {
		root := t.TempDir()
		ref := writeLongWAV(t, root)
		res := openRoots(t, root)
		dir := t.TempDir()
		r := openRunner(t, Config{Dir: dir, Resolver: res})

		j, err := r.Create(Request{
			Type: TypeSplit, Src: source.Ref(ref), SourceID: pinID(t, res, ref),
			Params: outshape.Params{Format: "alac"}, Cuts: []int64{2 * 44100},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		done := waitJob(t, r, j.ID, StateDone)
		if len(done.Outputs) != 2 {
			t.Fatalf("split produced %d outputs, want 2", len(done.Outputs))
		}
		for i, out := range done.Outputs {
			want := fmt.Sprintf("out.%d.m4a", i)
			if out.File != want {
				t.Errorf("piece %d file = %q, want %q", i, out.File, want)
			}
			if _, err := os.Stat(filepath.Join(dir, j.ID, want)); err != nil {
				t.Errorf("no %s on disk: %v", want, err)
			}
		}
	})
}

func TestTranscodeJobEndToEnd(t *testing.T) {
	res, ref, srcID := openLib(t)
	dir := t.TempDir()
	r := openRunner(t, Config{Dir: dir, Resolver: res})

	j, err := r.Create(transcodeReq(ref, srcID))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !ulid.Valid(j.ID) {
		t.Errorf("Create id %q is not a valid ulid", j.ID)
	}
	if j.State != StateQueued {
		t.Errorf("Create state = %s, want %s", j.State, StateQueued)
	}

	done := waitJob(t, r, j.ID, StateDone)
	out := soleOutput(t, done)
	if out.Container != "flac" {
		t.Errorf("Output.Container = %q, want flac", out.Container)
	}
	if out.File != "out.flac" {
		t.Errorf("Output.File = %q, want out.flac", out.File)
	}
	if out.Samples <= 0 {
		t.Errorf("Output.Samples = %d, want > 0", out.Samples)
	}
	if out.MediaType == "" {
		t.Error("Output.MediaType is empty")
	}
	if done.Started == nil || done.Finished == nil {
		t.Errorf("done job is missing timestamps: started %v, finished %v", done.Started, done.Finished)
	}

	outPath := filepath.Join(dir, j.ID, out.File)
	if p := r.OutputPath(done, 0); p != outPath {
		t.Errorf("OutputPath = %q, want %q", p, outPath)
	}
	fi, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("output file: %v", err)
	}
	if fi.Size() != out.Bytes {
		t.Errorf("output file is %d bytes, Output.Bytes says %d", fi.Size(), out.Bytes)
	}

	// job.json round-trips: the persisted document is the wire shape.
	raw, err := os.ReadFile(filepath.Join(dir, j.ID, jobFile))
	if err != nil {
		t.Fatalf("reading job.json: %v", err)
	}
	var onDisk Job
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("unmarshaling job.json: %v", err)
	}
	if onDisk.SchemaVersion != SchemaVersion || onDisk.ID != j.ID {
		t.Errorf("job.json names %q schema %d, want %q schema %d",
			onDisk.ID, onDisk.SchemaVersion, j.ID, SchemaVersion)
	}
	if onDisk.State != StateDone {
		t.Errorf("job.json state = %s, want %s", onDisk.State, StateDone)
	}
	if len(onDisk.Outputs) != 1 || onDisk.Outputs[0] != *out {
		t.Errorf("job.json outputs = %+v, want [%+v]", onDisk.Outputs, out)
	}
}

func TestAnalyzeJobEndToEnd(t *testing.T) {
	// The R128 integrated gate needs 400 ms blocks, so this test measures
	// the synthesized multi-second sine, not the tiny repo fixture.
	root := t.TempDir()
	ref := writeLongWAV(t, root)
	res := openRoots(t, root)
	srcID := pinID(t, res, ref)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res})

	j, err := r.Create(analyzeReq(ref, srcID))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	a := done.Analysis
	if a == nil {
		t.Fatal("done analyze has no analysis")
	}
	// The fixture is a loud sine, so integrated loudness must gate in
	// as a finite number, never the silence null.
	if a.IntegratedLUFS == nil {
		t.Fatal("IntegratedLUFS is nil, want a finite measurement")
	}
	if math.IsInf(*a.IntegratedLUFS, 0) || math.IsNaN(*a.IntegratedLUFS) {
		t.Errorf("IntegratedLUFS = %v, want finite", *a.IntegratedLUFS)
	}
	if a.Samples <= 0 {
		t.Errorf("Analysis.Samples = %d, want > 0", a.Samples)
	}
	if a.DurationSeconds <= 0 {
		t.Errorf("Analysis.DurationSeconds = %v, want > 0", a.DurationSeconds)
	}
	if a.Rate <= 0 {
		t.Errorf("Analysis.Rate = %d, want > 0", a.Rate)
	}
	if len(done.Outputs) != 0 {
		t.Errorf("analyze job grew an output: %+v", done.Outputs)
	}
}

func TestSourceChangedFails(t *testing.T) {
	res, ref, _ := openLib(t)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res})

	// A well-formed identity that cannot match the fixture: the job must
	// refuse to transcode bytes other than the ones it was created over.
	j, err := r.Create(transcodeReq(ref, "1-1"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	failed := waitJob(t, r, j.ID, StateFailed)
	if failed.Error == nil {
		t.Fatal("failed job has no error")
	}
	if failed.Error.Code != string(waxerr.CodeSourceChanged) {
		t.Errorf("Error.Code = %q, want %q", failed.Error.Code, waxerr.CodeSourceChanged)
	}
	if failed.Finished == nil {
		t.Error("failed job has no finished time")
	}
}

func TestDeleteMidRun(t *testing.T) {
	root := t.TempDir()
	ref := writeLongWAV(t, root)
	res := openRoots(t, root)
	srcID := pinID(t, res, ref)
	pools, _ := saturatedPool(t)
	dir := t.TempDir()
	r := openRunner(t, Config{Dir: dir, Resolver: res, Pools: pools})

	j, err := r.Create(transcodeReq(ref, srcID))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ch, cancelSub, ok := r.Subscribe(j.ID)
	if !ok {
		t.Fatal("Subscribe: job not found")
	}
	t.Cleanup(cancelSub)

	// The held pool keeps the job pinned in running, so waiting on the
	// subscription for the running snapshot cannot race its completion.
	for {
		s, open := recv(t, ch)
		if !open {
			t.Fatal("subscription closed before the job ran")
		}
		if s.State == StateRunning {
			break
		}
	}
	// Wait for the output file before deleting: it proves the worker is
	// past its last file creation and parked in the progress hook, so
	// Delete's RemoveAll cannot race a concurrent create (a real window;
	// deleting between the claim and the output open can strand the job
	// directory on disk until the next boot sweeps it).
	waitFor(t, "output file creation", func() bool {
		_, err := os.Stat(filepath.Join(dir, j.ID, "out.flac"))
		return err == nil
	})

	if err := r.Delete(j.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	var last *Job
	for {
		s, open := recv(t, ch)
		if !open {
			break
		}
		last = s
	}
	if last == nil || last.State != StateCanceled {
		t.Fatalf("last subscription event = %+v, want a canceled snapshot", last)
	}
	if _, ok := r.Get(j.ID); ok {
		t.Error("Get after Delete still finds the job")
	}
	if err := r.Delete(j.ID); waxerr.CodeOf(err) != waxerr.CodeNotFound {
		t.Errorf("second Delete: code %q, want %q", waxerr.CodeOf(err), waxerr.CodeNotFound)
	}
	// The worker may still be unwinding, but nothing recreates the
	// directory once the record is gone.
	waitFor(t, "job dir removal", func() bool {
		_, err := os.Stat(filepath.Join(dir, j.ID))
		return os.IsNotExist(err)
	})
}

func TestSubscribeSemantics(t *testing.T) {
	t.Run("terminal job yields one snapshot then close", func(t *testing.T) {
		res, ref, srcID := openLib(t)
		r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res})
		j, err := r.Create(analyzeReq(ref, srcID))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		waitJob(t, r, j.ID, StateDone)

		ch, cancelSub, ok := r.Subscribe(j.ID)
		if !ok {
			t.Fatal("Subscribe: job not found")
		}
		defer cancelSub()
		snap, open := recv(t, ch)
		if !open {
			t.Fatal("channel closed before the snapshot")
		}
		if snap.State != StateDone {
			t.Errorf("snapshot state = %s, want %s", snap.State, StateDone)
		}
		if _, open := recv(t, ch); open {
			t.Error("terminal subscription delivered a second event, want close")
		}
	})

	t.Run("unknown id", func(t *testing.T) {
		res, _, _ := openLib(t)
		r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res})
		if _, _, ok := r.Subscribe("01ARZ3NDEKTSV4RRFFQ69G5FAV"); ok {
			t.Error("Subscribe on an unknown id reported ok")
		}
	})

	t.Run("running job streams progress", func(t *testing.T) {
		root := t.TempDir()
		ref := writeLongWAV(t, root)
		res := openRoots(t, root)
		srcID := pinID(t, res, ref)
		pools, release := saturatedPool(t)
		r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Pools: pools})

		j, err := r.Create(transcodeReq(ref, srcID))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		waitJob(t, r, j.ID, StateRunning)
		ch, cancelSub, ok := r.Subscribe(j.ID)
		if !ok {
			t.Fatal("Subscribe: job not found")
		}
		defer cancelSub()
		snap, open := recv(t, ch)
		if !open || snap.State != StateRunning {
			t.Fatalf("initial snapshot = %+v, want a running job", snap)
		}

		release()
		var sawProgress bool
		var last *Job
		for {
			s, open := recv(t, ch)
			if !open {
				break
			}
			last = s
			if s.State == StateRunning && s.Progress != nil {
				sawProgress = true
				if s.Progress.Phase != "transcode" {
					t.Errorf("Progress.Phase = %q, want transcode", s.Progress.Phase)
				}
			}
		}
		if !sawProgress {
			t.Error("no running snapshot carried progress")
		}
		if last == nil || last.State != StateDone {
			t.Fatalf("last subscription event = %+v, want done", last)
		}
	})
}

func TestFIFOSingleSlot(t *testing.T) {
	root := t.TempDir()
	ref := writeLongWAV(t, root)
	res := openRoots(t, root)
	srcID := pinID(t, res, ref)
	pools, release := saturatedPool(t)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Pools: pools, Slots: 1})

	first, err := r.Create(transcodeReq(ref, srcID))
	if err != nil {
		t.Fatalf("Create first: %v", err)
	}
	waitJob(t, r, first.ID, StateRunning)
	second, err := r.Create(transcodeReq(ref, srcID))
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}

	// One slot, one worker, and it is inside the first job: the second
	// cannot have been claimed.
	got, ok := r.Get(second.ID)
	if !ok {
		t.Fatal("Get second: not found")
	}
	if got.State != StateQueued {
		t.Errorf("second job state = %s while the first runs, want %s", got.State, StateQueued)
	}
	if n := r.Running(); n != 1 {
		t.Errorf("Running = %d, want 1", n)
	}

	release()
	firstDone := waitJob(t, r, first.ID, StateDone)
	secondDone := waitJob(t, r, second.ID, StateDone)
	if firstDone.Finished == nil || secondDone.Started == nil {
		t.Fatal("done jobs are missing timestamps")
	}
	if secondDone.Started.Before(*firstDone.Finished) {
		t.Errorf("second started %v before first finished %v", secondDone.Started, firstDone.Finished)
	}
}

// A second start would run a second pool past Slots, the bound
// TestFIFOSingleSlot pins at one worker; it panics instead.
func TestASecondStartPanics(t *testing.T) {
	r := openRunner(t, Config{Dir: t.TempDir()})
	defer func() {
		if recover() == nil {
			t.Error("a second start did not panic")
		}
	}()
	r.start()
}

// failingMapper counts Apply calls and fails each one, so a post-pass that
// should have been skipped shows up twice: in the count, and as the failure
// in the job's warnings. The count is the load-bearing half: the real mapper
// now rewrites a .wv or .ape fine, so a wrongly-run pass over one would
// succeed and warn nothing.
type failingMapper struct{ calls int }

func (m *failingMapper) Read(context.Context, container.Source, string, meta.ReadOptions) (*meta.Info, error) {
	return &meta.Info{Tags: map[string][]string{"TITLE": {"job"}}}, nil
}

func (m *failingMapper) Apply(context.Context, string, *meta.Info, []container.Tag) error {
	m.calls++
	return waxerr.New(waxerr.CodeUnsupportedFormat, "meta: output not taggable")
}

// TestWavPackJobSkipsPostPass pins the third call site of the embeds-tags
// rule. The CLI's transcode and split both skip the mapping post-pass for the
// outputs whose muxer wrote the tags itself; the job runner gated only on
// MP4, so every wavpack job ran the post-pass, which in the days the mapper
// could not identify a .wv finished with the failure in its warnings. The
// mock's call count is what detects that regression today. The tags still
// have to arrive, which is the other half of the claim: skipping the pass is
// only correct because the mux already did it.
func TestWavPackJobSkipsPostPass(t *testing.T) {
	res, ref, srcID := openLib(t)
	m := &failingMapper{}
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Meta: m})

	j, err := r.Create(Request{
		Type: TypeTranscode, Src: source.Ref(ref), SourceID: srcID,
		Params: outshape.Params{Format: "wavpack"}, Loudness: "analyze",
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	if m.calls != 0 {
		t.Errorf("the post-pass ran %d times on a format whose muxer writes its own tags", m.calls)
	}
	for _, w := range done.Warnings {
		if strings.Contains(w, "post-pass") {
			t.Errorf("job warned %q", w)
		}
	}
	// And the measured loudness reaches both the job and the file: the
	// analysis carries the measurement, the file the projection the muxer
	// could take at Begin.
	if done.Analysis == nil || done.Analysis.ReplayGainTrackGain == "" {
		t.Fatalf("analysis: %+v", done.Analysis)
	}
	raw, err := os.ReadFile(r.OutputPath(done, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("REPLAYGAIN_TRACK_GAIN")) {
		t.Error("wavpack output carries no ReplayGain, and no post-pass can add it later")
	}
}

// TestLoudnessAnalyzeNonMP4OmitsPlaceholders pins the placeholder
// gating: only the MP4 path patches ReplayGain placeholders after the
// encode, so a non-MP4 output must never embed them at the muxer. With
// no mapper wired there is no post-pass to replace them, which is
// exactly the configuration that used to ship unity ReplayGain.
func TestLoudnessAnalyzeNonMP4OmitsPlaceholders(t *testing.T) {
	res, ref, srcID := openLib(t)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res})

	j, err := r.Create(Request{
		Type: TypeTranscode, Src: source.Ref(ref), SourceID: srcID,
		Params: outshape.Params{Format: "flac"}, Loudness: "analyze",
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, r, j.ID, StateDone)
	if done.Analysis == nil || done.Analysis.ReplayGainTrackGain == "" {
		t.Fatalf("analysis: %+v", done.Analysis)
	}
	raw, err := os.ReadFile(r.OutputPath(done, 0))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("REPLAYGAIN")) {
		t.Fatal("non-MP4 output embeds ReplayGain placeholders with no post-pass to patch them")
	}
}

// taggingMapper reads tags from every source and keeps what each finished
// output was tagged with.
type taggingMapper struct {
	tags map[string][]string

	mu      sync.Mutex
	applied []map[string][]string
}

func (m *taggingMapper) Read(context.Context, container.Source, string, meta.ReadOptions) (*meta.Info, error) {
	return &meta.Info{Tags: m.tags}, nil
}

func (m *taggingMapper) Apply(_ context.Context, _ string, info *meta.Info, _ []container.Tag) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applied = append(m.applied, info.Tags)
	return nil
}

// TestSplitJobLeavesTheMaskOfADownmix: the speakers ffmpeg and flac name for a
// 5.1 FLAC's channels are true of pieces of those channels, and false of the
// stereo a job asks for.
func TestSplitJobLeavesTheMaskOfADownmix(t *testing.T) {
	const mask = "WAVEFORMATEXTENSIBLE_CHANNEL_MASK"
	for _, tc := range []struct {
		channels int
		held     bool
	}{{0, true}, {2, false}} {
		root := t.TempDir()
		copyFixture(t, root, "sine-5_1-s16.flac")
		res := openRoots(t, root)
		m := &taggingMapper{tags: map[string][]string{"ALBUM": {"a"}, mask: {"0x3f"}}}
		r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Meta: m})
		const ref = "lib/sine-5_1-s16.flac"
		j, err := r.Create(Request{
			Type: TypeSplit, Src: ref, SourceID: pinID(t, res, ref),
			Params: outshape.Params{Format: "flac", FLACLevel: -1, Channels: tc.channels}, Cuts: []int64{2000},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, r, j.ID, StateDone)
		m.mu.Lock()
		if len(m.applied) != 2 {
			t.Fatalf("%d channels: %d pieces tagged, want 2", tc.channels, len(m.applied))
		}
		for i, tags := range m.applied {
			if _, held := tags[mask]; held != tc.held || !slices.Equal(tags["ALBUM"], []string{"a"}) {
				t.Errorf("%d channels asked for: piece %d is tagged %v; want %s held %v", tc.channels, i, tags, mask, tc.held)
			}
		}
		m.mu.Unlock()
	}
}

// TestSplitSkipWritesTheRest: a skipped piece is neither written nor counted.
// The outputs are the written pieces in order and are named by that order,
// which is the index /result takes, so a note about out.1 is about the
// second file a client can fetch. The progress bar runs over the written
// samples alone: counted, a skipped piece the size of a game's data track
// would open the bar at 80 percent and then crawl.
func TestSplitSkipWritesTheRest(t *testing.T) {
	root := t.TempDir()
	ref := writeLongWAV(t, root)
	res := openRoots(t, root)
	srcID := pinID(t, res, ref)
	pools, release := saturatedPool(t)
	r := openRunner(t, Config{Dir: t.TempDir(), Resolver: res, Pools: pools})

	// Four pieces of the 5 s fixture, the first and third skipped, so the
	// split writes [1 s, 2 s) and [4 s, 5 s).
	const written = 2 * 44100
	j, err := r.Create(Request{
		Type: TypeSplit, Src: source.Ref(ref), SourceID: srcID, Params: outshape.Params{Format: "flac", FLACLevel: -1},
		Cuts: []int64{1 * 44100, 2 * 44100, 4 * 44100}, Skip: []int{0, 2},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitJob(t, r, j.ID, StateRunning)
	ch, cancelSub, ok := r.Subscribe(j.ID)
	if !ok {
		t.Fatal("Subscribe: job not found")
	}
	defer cancelSub()
	if snap, open := recv(t, ch); !open || snap.State != StateRunning {
		t.Fatalf("initial snapshot = %+v, want a running job", snap)
	}
	release()
	var seen []Progress
	for {
		s, open := recv(t, ch)
		if !open {
			break
		}
		if s.State == StateRunning && s.Progress != nil {
			seen = append(seen, *s.Progress)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no running snapshot carried progress")
	}
	for i, p := range seen {
		if p.Total != written {
			t.Errorf("progress %d total = %d, want the %d written samples", i, p.Total, written)
		}
		if p.Done < 0 || p.Done > written {
			t.Errorf("progress %d done = %d, outside [0,%d]", i, p.Done, written)
		}
		if i > 0 && p.Done < seen[i-1].Done {
			t.Errorf("progress %d went backwards: done %d after %d", i, p.Done, seen[i-1].Done)
		}
	}

	done := waitJob(t, r, j.ID, StateDone)
	if len(done.Outputs) != 2 {
		t.Fatalf("split produced %d outputs, want the 2 written pieces: %+v", len(done.Outputs), done.Outputs)
	}
	for i, out := range done.Outputs {
		if want := fmt.Sprintf("out.%d.flac", i); out.File != want {
			t.Errorf("output %d file = %q, want %q: outputs are named by their own index", i, out.File, want)
		}
		if out.Samples != 44100 {
			t.Errorf("output %d holds %d samples, want 44100", i, out.Samples)
		}
	}
}
