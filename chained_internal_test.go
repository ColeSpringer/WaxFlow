package waxflow

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/dsp/gain"
	"github.com/colespringer/waxflow/dsp/mix"
	"github.com/colespringer/waxflow/dsp/resample"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/waxerr"
)

// TestTheCopyRungsDeclineAChainedTrack: a chained Ogg file's later links
// open with their own codec configuration, which no muxer carries, so the
// copy and cut rungs decline the track for the transcode rung, and a copy
// handed one anyway refuses at the first packet that carries one. The first
// link alone is the control: every rung takes it.
func TestTheCopyRungsDeclineAChainedTrack(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("container", "ogg", "testdata", "chained-opus.opus"))
	if err != nil {
		t.Fatal(err)
	}
	// The first link is the 4348 bytes in front of the second's first page.
	for _, c := range []struct {
		name    string
		raw     []byte
		chained bool
	}{{"the first link alone", raw[:4348], false}, {"the chain", raw, true}} {
		demux, info, err := format.OpenDemuxer(container.BytesSource(c.raw), "opus", nil)
		if err != nil {
			t.Fatal(err)
		}
		track := info.Default()
		if (track.Chained > 0) != c.chained {
			t.Fatalf("%s: the track chains %d links", c.name, track.Chained)
		}
		e := New()
		for _, cont := range []string{"", "mka", "webm"} {
			plan, err := e.PlanRemux(track, TranscodeOptions{Format: "opus", Container: cont})
			if err != nil || (plan == nil) != c.chained {
				t.Errorf("%s: PlanRemux to %q planned %v (%v)", c.name, cont, plan != nil, err)
			}
		}
		asked := false
		seg, err := e.PlanRemuxSegments(track, TranscodeOptions{Format: "opus"}, 4, func() (int, error) {
			asked = true
			return 960, nil
		})
		if err != nil || (seg == nil) != c.chained || c.chained && asked {
			t.Errorf("%s: PlanRemuxSegments planned %v, grid asked %v (%v)", c.name, seg != nil, asked, err)
		}
		_, _, err = CutTrack(track, TranscodeOptions{Format: "opus"}, []Span{{From: 0, To: 4800}}, 960)
		if c.chained && waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !c.chained && err != nil {
			t.Errorf("%s: CutTrack answered %v", c.name, err)
		}
		_, err = copyPackets(t.Context(), demux, track.ID, true, holeFill{}, func(container.Packet) error { return nil })
		if c.chained && waxerr.CodeOf(err) != waxerr.CodeInternal || !c.chained && err != nil {
			t.Errorf("%s: the copy answered %v", c.name, err)
		}
	}
}

// chainIndexCache keeps one sidecar.
type chainIndexCache struct {
	blob         []byte
	loads, saves int
}

func (c *chainIndexCache) Load(container.Source) []byte { c.loads++; return c.blob }
func (c *chainIndexCache) Save(_ container.Source, blob []byte) {
	c.saves++
	c.blob = blob
}
func (c *chainIndexCache) Drop(container.Source) { c.blob = nil }

// TestAChainedOggKeepsItsLinkTable: a chained Ogg file's link table is the
// index a walk builds, which the engine keeps beside the file, so the next
// open states the walked length at once and seeks without a walk.
func TestAChainedOggKeepsItsLinkTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("container", "ogg", "testdata", "chained-opus.opus"))
	if err != nil {
		t.Fatal(err)
	}
	cache := &chainIndexCache{}
	e := New(WithIndexCache(cache))
	first, err := e.OpenStream(container.BytesSource(raw), "opus")
	if err != nil {
		t.Fatal(err)
	}
	want, err := MeasureLength(t.Context(), first)
	first.Close()
	if err != nil {
		t.Fatal(err)
	}
	if cache.saves != 1 {
		t.Fatalf("saves = %d, want the walked link table saved", cache.saves)
	}
	med, err := e.OpenStream(container.BytesSource(raw), "opus")
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if tr := med.Info().Default(); !format.MediaWalked(med) || !tr.SamplesExact || tr.Samples != want.Samples || tr.Chained != 1 {
		t.Errorf("a warm open reports %d (exact %v, walked %v, %d chained), the walk %d",
			tr.Samples, tr.SamplesExact, format.MediaWalked(med), tr.Chained, want.Samples)
	}
}

// chainFixture is a file of container/ogg's testdata, where the chained
// fixtures and the Icecast rips are made and described.
func chainFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("container", "ogg", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestAChainedOggKeysOnItsConversion: a chained Vorbis or Opus track keys on
// the conversion a later link of another rate or channel count plays through
// (format.ConformVersions) from its open on, whether or not one of its links
// turns out to convert, in a plan of its own and as a timeline's member, in
// pipeline order: right behind the decoder, which the conversion follows. A
// single stream does not, and neither does a chained Ogg FLAC track, whose
// links never convert.
func TestAChainedOggKeysOnItsConversion(t *testing.T) {
	conv := []string{resample.HQ.Version(), mix.Version, gain.LimiterVersion}
	// The conversion's terms, right behind the track's decoder term.
	var dec string
	keyed := func(versions []string) bool {
		i := slices.Index(versions, dec)
		return i >= 0 && len(versions) >= i+1+len(conv) && slices.Equal(versions[i+1:i+1+len(conv)], conv)
	}
	e := New()
	opts := TranscodeOptions{Format: "flac"}
	for _, c := range []struct {
		name, hint string
		keyed      bool
	}{
		{"ezstream-opus.opus", "opus", true},
		{"chained-vorbis.ogg", "ogg", true},
		{"golden-opus.opus", "opus", false},
		{"chained-flac.oga", "oga", false},
	} {
		med, err := format.Open(container.BytesSource(chainFixture(t, c.name)), c.hint, nil)
		if err != nil {
			t.Fatal(err)
		}
		dec = format.DecoderVersion(med.Info().Default().Codec)
		plan, err := e.PlanTranscode(med.Info().Default(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if keyed(plan.Versions) != c.keyed {
			t.Errorf("%s: the open's plan keys on %v, want the conversion's terms %v", c.name, plan.Versions, c.keyed)
		}
		// A member is measured first, as a timeline needs its length.
		if err := format.WalkMedia(context.Background(), med); err != nil {
			t.Fatal(err)
		}
		tl, err := e.PlanTranscodeTimeline([]container.Track{med.Info().Default()}, ConcatOptions{}, opts)
		if err != nil {
			t.Fatal(err)
		}
		if keyed(tl.Versions) != c.keyed {
			t.Errorf("%s: a timeline of it keys on %v, want the conversion's terms %v", c.name, tl.Versions, c.keyed)
		}
		med.Close()
	}
}

// TestAChainOfLinksOfOtherWidthsRefusesAnotherWidth: a chained source whose
// links differ in width plays each converted to its first link's, so every
// run-side entry point refuses a conversion of its width, as a mixed-width
// timeline's is refused (ADR-0010), once the walk the refusal owes has met
// those links; at its own width it plays every link. A chain of one width
// converts after the same walk, and a conversion of nothing walks nothing.
func TestAChainOfLinksOfOtherWidthsRefusesAnotherWidth(t *testing.T) {
	e := New()
	ctx := context.Background()
	open := func(name, hint string) format.Media {
		t.Helper()
		med, err := e.OpenStream(container.BytesSource(chainFixture(t, name)), hint)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { med.Close() })
		return med
	}
	refused := func(what string, err error) {
		t.Helper()
		if waxerr.CodeOf(err) != waxerr.CodeInvalidRequest || !strings.Contains(err.Error(), "links of different channel counts") {
			t.Errorf("%s of the rip to mono answered %v, want the refusal naming its links' widths", what, err)
		}
	}
	// A stereo rip with a mono link in it.
	const rip, played = "ezstream-opus.opus", 120000
	_, err := e.TranscodeMedia(ctx, open(rip, "opus"), io.Discard, TranscodeOptions{Format: "wav", Channels: 1})
	refused("a transcode", err)
	_, err = e.TranscodeSegmentsMedia(ctx, open(rip, "opus"), TranscodeOptions{Format: "opus", Channels: 1},
		SegmentedOptions{SegmentSamples: 48000}, func(mp4.Segment) error { return nil })
	refused("a segmented transcode", err)
	_, err = e.AnalyzeMedia(ctx, open(rip, "opus"), AnalyzeOptions{Channels: 1})
	refused("an analysis", err)

	for _, ch := range []int{0, 2} {
		res, err := e.TranscodeMedia(ctx, open(rip, "opus"), io.Discard, TranscodeOptions{Format: "wav", Channels: ch})
		if err != nil || res.Samples != played {
			t.Errorf("the rip asked for %d channels delivered %v (%v), want its %d samples", ch, res, err, played)
		}
	}
	// A chain of mono links, widened.
	if _, err := e.TranscodeMedia(ctx, open("chained-opus.opus", "opus"), io.Discard, TranscodeOptions{Format: "wav", Channels: 2}); err != nil {
		t.Errorf("a chain of one width asked for stereo answered %v", err)
	}
	med := open(rip, "opus")
	for _, ch := range []int{0, 2} {
		if err := refuseMixedWidthConversion(ctx, med, med.Info().Default(), ch); err != nil || format.MediaWalked(med) {
			t.Errorf("a conversion to %d channels of a stereo rip answered %v, walked %v; want nothing, and no walk",
				ch, err, format.MediaWalked(med))
		}
	}
}

// TestASpanOfAChainedOggKeysAndRefusesAsItsSource: a span of a chained
// Vorbis or Opus source keeps the source's chained count (SpanTrack), so its
// plan keys on the conversion a later link plays through, and a conversion
// of its width is refused as its source's is, once the span has confirmed
// its source's links through a walk of it. A progressive run and an HLS
// segment run of a span of the stereo rip with a mono link, asked for mono,
// are refused, and at two channels both play.
func TestASpanOfAChainedOggKeysAndRefusesAsItsSource(t *testing.T) {
	e := New()
	ctx := context.Background()
	const rip, from, to = "ezstream-opus.opus", 10000, 100000
	open := func() format.Media {
		t.Helper()
		med, err := e.OpenStream(container.BytesSource(chainFixture(t, rip)), "opus")
		if err != nil {
			t.Fatal(err)
		}
		sl, err := Slice(med, from, to)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sl.Close() })
		return sl
	}
	track := open().Info().Default()
	conv := []string{resample.HQ.Version(), mix.Version, gain.LimiterVersion}
	for _, opts := range []TranscodeOptions{{Format: "flac"}, {Format: "opus"}} {
		plan, err := e.PlanTranscode(track, opts)
		if err != nil {
			t.Fatal(err)
		}
		seg, err := e.PlanSegments(track, opts, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, vs := range [][]string{plan.Versions, seg.Versions} {
			for _, v := range conv {
				if !slices.Contains(vs, v) {
					t.Errorf("a span's %s plan keys on %v, without %s", opts.Format, vs, v)
				}
			}
		}
	}

	segments := func(ch int) (*SegmentedResult, error) {
		return e.TranscodeSegmentsMedia(ctx, open(), TranscodeOptions{Format: "opus", Channels: ch},
			SegmentedOptions{SegmentSamples: 48000}, func(mp4.Segment) error { return nil })
	}
	for _, c := range []struct {
		what string
		run  func(ch int) (int64, error)
	}{
		{"a transcode", func(ch int) (int64, error) {
			res, err := e.TranscodeMedia(ctx, open(), io.Discard, TranscodeOptions{Format: "wav", Channels: ch})
			if err != nil {
				return 0, err
			}
			return res.Samples, nil
		}},
		{"an HLS segment run", func(ch int) (int64, error) {
			res, err := segments(ch)
			if err != nil {
				return 0, err
			}
			return res.Samples, nil
		}},
	} {
		if _, err := c.run(1); waxerr.CodeOf(err) != waxerr.CodeInvalidRequest || !strings.Contains(err.Error(), "links of different channel counts") {
			t.Errorf("%s of the span to mono answered %v, want the refusal naming its links' widths", c.what, err)
		}
		for _, ch := range []int{0, 2} {
			if n, err := c.run(ch); err != nil || n <= 0 {
				t.Errorf("%s of the span at %d channels delivered %d samples (%v)", c.what, ch, n, err)
			}
		}
	}
}

// TestATimelineOfAMixedWidthChainRefusesAnotherWidth: a timeline whose
// member is a chain with links of different widths is mixed-width, as one
// with a member of another declared width is, so converting it to another
// width is refused, naming that member: rebuilding it at the delivered width
// would only fold the member's converted links again. The member is opened
// and walked for the question, which a conversion alone asks. At the
// timeline's own width it plays.
func TestATimelineOfAMixedWidthChainRefusesAnotherWidth(t *testing.T) {
	e := New()
	ctx := context.Background()
	member := func(name, hint string) ConcatSource {
		t.Helper()
		raw := chainFixture(t, name)
		med, err := e.OpenStream(container.BytesSource(raw), hint)
		if err != nil {
			t.Fatal(err)
		}
		// A member is measured first, as a timeline needs its length.
		if err := format.WalkMedia(ctx, med); err != nil {
			t.Fatal(err)
		}
		track := med.Info().Default()
		med.Close()
		return ConcatSource{Track: track, Open: func() (format.Media, error) {
			return e.OpenStream(container.BytesSource(raw), hint)
		}}
	}
	// The stereo rip with a mono link in it, and a plain stereo stream.
	rip, plain := member("ezstream-opus.opus", "opus"), member("golden-opus.opus", "opus")
	timeline := func() format.Media {
		t.Helper()
		med, err := Concat([]ConcatSource{rip, plain}, ConcatOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { med.Close() })
		return med
	}
	if !format.MediaMixedWidth(timeline()) {
		t.Error("the timeline does not count its mixed-width member")
	}
	_, err := e.TranscodeMedia(ctx, timeline(), io.Discard, TranscodeOptions{Format: "wav", Channels: 1})
	if waxerr.CodeOf(err) != waxerr.CodeInvalidRequest || !strings.Contains(err.Error(), "timeline member 0 chains links of different channel counts") {
		t.Errorf("the timeline asked for mono answered %v, want the refusal naming member 0", err)
	}
	want := rip.Track.Samples + plain.Track.Samples
	for _, ch := range []int{0, 2} {
		res, err := e.TranscodeMedia(ctx, timeline(), io.Discard, TranscodeOptions{Format: "wav", Channels: ch})
		if err != nil || res.Samples != want {
			t.Errorf("the timeline at %d channels delivered %v (%v), want %d samples", ch, res, err, want)
		}
	}
	// A timeline of chains of one width converts.
	uniform := member("chained-opus.opus", "opus")
	med, err := Concat([]ConcatSource{uniform, uniform}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if _, err := e.TranscodeMedia(ctx, med, io.Discard, TranscodeOptions{Format: "wav", Channels: 2}); err != nil {
		t.Errorf("a timeline of chains of one width asked for stereo answered %v", err)
	}
}

// measuredMember is a timeline member of a file of the repository, measured
// as a timeline needs its length: walked, so a chain's track says whether its
// links differ in width.
func measuredMember(t *testing.T, e *Engine, path, hint string) ConcatSource {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	med, err := e.OpenStream(container.BytesSource(raw), hint)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	track, err := MeasureLength(context.Background(), med)
	if err != nil {
		t.Fatal(err)
	}
	return ConcatSource{Track: track, Open: func() (format.Media, error) {
		return e.OpenStream(container.BytesSource(raw), hint)
	}}
}

// TestATimelineThatConvertsAMixedWidthChainIsRefused: a timeline that
// converts a member chain whose links differ in width at all is refused,
// naming the member: delivered at one channel, a timeline of the stereo rip
// with a mono link and a mono file is built at one channel, which folds the
// rip, and with it its already widened mono link. The run refuses it from
// the member's track, and from the member itself where its track does not
// say, as for a source that reaches the run unwalked. At two channels the
// same timeline plays.
func TestATimelineThatConvertsAMixedWidthChainIsRefused(t *testing.T) {
	e := New()
	ctx := context.Background()
	rip := measuredMember(t, e, filepath.Join("container", "ogg", "testdata", "ezstream-opus.opus"), "opus")
	mono := measuredMember(t, e, filepath.Join("testdata", "sine-mono-s16.flac"), "flac")
	if !rip.Track.LinkWidthsDiffer {
		t.Fatal("the measured rip does not say its links differ in width")
	}
	unsaid := rip
	unsaid.Track.LinkWidthsDiffer, unsaid.Track.LinkWidthsKnown = false, false
	for _, c := range []struct {
		name string
		rip  ConcatSource
	}{{"its track says so", rip}, {"its track does not say", unsaid}} {
		for _, ch := range []int{0, 1} {
			med, err := Concat([]ConcatSource{c.rip, mono}, ConcatOptions{Channels: 1})
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.TranscodeMedia(ctx, med, io.Discard, TranscodeOptions{Format: "wav", Channels: ch})
			med.Close()
			if waxerr.CodeOf(err) != waxerr.CodeInvalidRequest || !strings.Contains(err.Error(), "timeline member 0 chains links of different channel counts") {
				t.Errorf("%s: the timeline built at one channel, asked for %d, answered %v; want the refusal naming member 0",
					c.name, ch, err)
			}
		}
	}
	med, err := Concat([]ConcatSource{rip, mono}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	res, err := e.TranscodeMedia(ctx, med, io.Discard, TranscodeOptions{Format: "wav", Channels: 2})
	if want := rip.Track.Samples + resample.OutputLen(mono.Track.Samples, mono.Track.Fmt.Rate, rip.Track.Fmt.Rate); err != nil || res.Samples != want {
		t.Errorf("the timeline at two channels delivered %v (%v), want %d samples", res, err, want)
	}
}

// TestAMeasuredUniformChainIsNotWalkedAgain: a timeline that normalizes a
// chained member whose track a walk measured takes the track's answer, one
// width, and opens nothing to ask the member again: an HLS timeline runs the
// guard for every segment.
func TestAMeasuredUniformChainIsNotWalkedAgain(t *testing.T) {
	e := New()
	chain := measuredMember(t, e, filepath.Join("container", "ogg", "testdata", "liquidsoap-chain.opus"), "opus")
	mono := measuredMember(t, e, filepath.Join("testdata", "sine-mono-s16.flac"), "flac")
	if chain.Track.Chained == 0 || !chain.Track.LinkWidthsKnown || chain.Track.LinkWidthsDiffer {
		t.Fatalf("the measured chain states Chained %d, widths known %v, differing %v; want a chain of one width, measured",
			chain.Track.Chained, chain.Track.LinkWidthsKnown, chain.Track.LinkWidthsDiffer)
	}
	opens := 0
	open := chain.Open
	chain.Open = func() (format.Media, error) { opens++; return open() }
	med, err := Concat([]ConcatSource{chain, mono}, ConcatOptions{Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	in := med.Info().Default()
	before := opens
	if err := refuseMixedWidthConversion(context.Background(), med, in, 1); err != nil {
		t.Fatalf("a timeline of a chain of one width refused: %v", err)
	}
	if opens != before {
		t.Errorf("the guard opened the measured member %d times, want none", opens-before)
	}
}

// TestAPlanRefusesWhatTheRunRefusesOfAMixedWidthChain: a walk records on the
// track that a chain's links differ in width (container.Track.LinkWidthsDiffer),
// so the plans refuse what the run refuses, with its words: a single source's
// plan converting its width, and a timeline's converting such a member, by
// its normalization or the timeline's conversion, as TimelineChannels does.
// At the chain's own width they plan, and a chain of one width plans as it
// did.
func TestAPlanRefusesWhatTheRunRefusesOfAMixedWidthChain(t *testing.T) {
	e := New()
	rip := measuredMember(t, e, filepath.Join("container", "ogg", "testdata", "ezstream-opus.opus"), "opus")
	uniform := measuredMember(t, e, filepath.Join("container", "ogg", "testdata", "chained-opus.opus"), "opus")
	mono := measuredMember(t, e, filepath.Join("testdata", "sine-mono-s16.flac"), "flac")
	const source, member = "this source chains links of different channel counts", "timeline member 0 chains links of different channel counts"
	refused := func(what string, err error, want string) {
		t.Helper()
		if waxerr.CodeOf(err) != waxerr.CodeInvalidRequest || !strings.Contains(err.Error(), want) {
			t.Errorf("%s answered %v, want the refusal %q", what, err, want)
		}
	}
	mono1 := TranscodeOptions{Format: "opus", Channels: 1}
	_, err := e.PlanTranscode(rip.Track, mono1)
	refused("a plan of the rip at mono", err, source)
	_, err = e.PlanSegments(rip.Track, mono1, 2)
	refused("a segment plan of the rip at mono", err, source)
	span, err := SpanTrack(rip.Track, 1000, 50000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.PlanTranscode(span, mono1)
	refused("a plan of a span of the rip at mono", err, source)
	for _, opts := range []TranscodeOptions{{Format: "opus"}, {Format: "opus", Channels: 2}} {
		if _, err := e.PlanTranscode(rip.Track, opts); err != nil {
			t.Errorf("a plan of the rip at its own width answered %v", err)
		}
	}
	if _, err := e.PlanTranscode(uniform.Track, TranscodeOptions{Format: "opus", Channels: 2}); err != nil {
		t.Errorf("a plan of a chain of one width, widened, answered %v", err)
	}

	tracks := []container.Track{rip.Track, mono.Track}
	_, err = e.TimelineChannels(tracks, mono1)
	refused("TimelineChannels at mono", err, member)
	_, err = e.PlanTranscodeTimeline(tracks, ConcatOptions{Channels: 1}, mono1)
	refused("a timeline plan built at one channel", err, member)
	_, err = e.PlanSegmentsTimeline(tracks, ConcatOptions{Channels: 1}, mono1, 2)
	refused("a timeline segment plan built at one channel", err, member)
	_, err = e.PlanTranscodeTimeline(tracks, ConcatOptions{}, mono1)
	refused("a timeline plan converted to mono", err, member)
	stereo := TranscodeOptions{Format: "opus", Channels: 2}
	if ch, err := e.TimelineChannels(tracks, stereo); err != nil || ch != 0 {
		t.Errorf("TimelineChannels at stereo answered %d (%v), want 0", ch, err)
	}
	if _, err := e.PlanTranscodeTimeline(tracks, ConcatOptions{}, stereo); err != nil {
		t.Errorf("a timeline plan at stereo answered %v", err)
	}
}
