package waxflow

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/waxerr"
)

// fixedMedia is a member with a format and a length and no audio: the
// structural tests below are about which nodes a timeline builds, not about
// samples, which tests/waxflow_timeline_test.go covers end to end.
type fixedMedia struct {
	info  *format.Info
	track container.Track
	pos   int64
}

func newFixedMedia(f audio.Format, samples int64) *fixedMedia {
	track := container.Track{Codec: codec.PCM, Fmt: f, Samples: samples, SamplesExact: true, Default: true}
	return &fixedMedia{
		info:  &format.Info{Container: "fixed", Tracks: []container.Track{track}},
		track: track,
	}
}

func (m *fixedMedia) Info() *format.Info { return m.info }
func (m *fixedMedia) Close() error       { return nil }

func (m *fixedMedia) ReadChunk(dst *audio.Buffer) error {
	left := m.track.Samples - m.pos
	if left <= 0 {
		return io.EOF
	}
	dst.N = int(min(left, int64(dst.Cap())))
	dst.Pos = m.pos
	dst.Discont = false
	m.pos += int64(dst.N)
	return nil
}

func (m *fixedMedia) SeekSample(ctx context.Context, target int64) (int64, error) {
	m.pos = min(target, m.track.Samples)
	return m.pos, nil
}

func fixedMember(f audio.Format, samples int64) ConcatSource {
	return ConcatSource{
		Track: container.Track{Codec: codec.PCM, Fmt: f, Samples: samples, SamplesExact: true, Default: true},
		Open:  func() (format.Media, error) { return newFixedMedia(f, samples), nil },
	}
}

var (
	stereo48 = audio.Format{Rate: 48000, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	stereo44 = audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	mono48   = audio.Format{Rate: 48000, Channels: 1, Layout: audio.DefaultLayout(1), Type: audio.Int, BitDepth: 16}
	// The surround pair the widening rule divides: 5.1's rear is a back pair,
	// and the 6.1 default's is a back center plus a side pair, so a 5.1 member
	// beside a 6.1-shaped one has nowhere to put BL and BR.
	surround48 = audio.Format{Rate: 48000, Channels: 6, Layout: audio.DefaultLayout(6), Type: audio.Int, BitDepth: 16}
	sixOne48   = audio.Format{Rate: 48000, Channels: 7, Layout: audio.DefaultLayout(7), Type: audio.Int, BitDepth: 16}
)

// openFirst forces the first member open so the wiring is observable.
func openFirst(t *testing.T, c *concat) {
	t.Helper()
	buf := audio.Get(c.fmt, 128)
	defer audio.Put(buf)
	if err := c.ReadChunk(buf); err != nil {
		t.Fatalf("first ReadChunk: %v", err)
	}
}

// TestConcatUniformIsZeroCopy pins what ConcatTrack claims of the common
// case: a member whose format already equals the envelope is read straight
// through, with no normalization chain between the member and the caller's
// buffer. A gapless album is one master at one rate, so this is the case
// that matters, and it costs nothing structurally rather than by luck.
//
// It is an internal test because the claim is internal. From outside, a
// uniform member's chain would be an *empty* chain, which delegates straight
// to its source stage and yields identical samples, so no black-box
// assertion can tell the two apart. The difference is that the uniform case
// never builds one.
func TestConcatUniformIsZeroCopy(t *testing.T) {
	med, err := Concat([]ConcatSource{
		fixedMember(stereo48, 1000),
		fixedMember(stereo48, 2000),
	}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	c := med.(*concat)
	if c.fmt != stereo48 {
		t.Fatalf("envelope %v, want %v", c.fmt, stereo48)
	}
	openFirst(t, c)
	if c.chain != nil {
		t.Fatal("a uniform member built a normalization chain; it must be read straight through")
	}
}

// TestConcatMixedBuildsChain is the other half of the claim above: a member
// that does not match the envelope does get a chain, so the zero-copy test
// is passing for the right reason rather than because nothing is ever
// normalized.
func TestConcatMixedBuildsChain(t *testing.T) {
	med, err := Concat([]ConcatSource{
		fixedMember(stereo44, 1000),
		fixedMember(stereo48, 2000),
	}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	c := med.(*concat)
	openFirst(t, c)
	if c.chain == nil {
		t.Fatal("a 44.1 kHz member of a 48 kHz timeline was read without a resampler")
	}
	if got := c.chain.Format(); got != c.fmt {
		t.Fatalf("the normalization chain emits %v, the envelope is %v", got, c.fmt)
	}
}

// TestConcatTrackEnvelope pins the envelope rule itself: the maximum of
// every axis, so no member loses information reaching it.
func TestConcatTrackEnvelope(t *testing.T) {
	float48 := audio.Format{Rate: 48000, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Float, BitDepth: 32}
	deep96 := audio.Format{Rate: 96000, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 24}

	for _, tc := range []struct {
		name string
		in   []audio.Format
		want audio.Format
	}{
		{"uniform keeps the format", []audio.Format{stereo48, stereo48}, stereo48},
		{"mono in a stereo queue widens to stereo", []audio.Format{mono48, stereo48}, stereo48},
		{"stereo in a surround queue widens to 5.1", []audio.Format{stereo48, surround48}, surround48},
		{"the higher rate wins", []audio.Format{stereo44, stereo48}, stereo48},
		{"the deeper word wins", []audio.Format{stereo48, deep96}, deep96},
		{"any float member makes the envelope float", []audio.Format{stereo48, float48}, float48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks := make([]container.Track, len(tc.in))
			for i, f := range tc.in {
				tracks[i] = container.Track{Codec: codec.PCM, Fmt: f, Samples: 48000}
			}
			env, err := ConcatTrack(tracks, ConcatOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if env.Fmt != tc.want {
				t.Fatalf("envelope %v, want %v", env.Fmt, tc.want)
			}
			if env.Delay != 0 || env.Padding != 0 {
				t.Fatalf("synthetic track carries trims (delay %d, padding %d); "+
					"format.Media already delivered trimmed PCM, so a downstream consumer would trim twice",
					env.Delay, env.Padding)
			}
			if !env.SamplesExact {
				t.Fatal("the summed length is enforced, so it must not be advertised as advisory")
			}
		})
	}
}

// TestConcatTrackChannelsSetsTheEnvelope pins ConcatOptions.Channels: it
// replaces the maximum rule on that one axis and leaves the others alone, in
// both directions.
func TestConcatTrackChannelsSetsTheEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []audio.Format
		ch   int
		want audio.Format
	}{
		{"a channel count folds the envelope", []audio.Format{surround48, stereo48}, 2, stereo48},
		{"a channel count widens it", []audio.Format{stereo48, mono48}, 6, surround48},
		{"a member already at the count is untouched", []audio.Format{stereo48, stereo48}, 2, stereo48},
		{"the other axes keep their maxima", []audio.Format{surround48, stereo44}, 1, mono48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks := make([]container.Track, len(tc.in))
			for i, f := range tc.in {
				tracks[i] = container.Track{Codec: codec.PCM, Fmt: f, Samples: 48000}
			}
			env, err := ConcatTrack(tracks, ConcatOptions{Channels: tc.ch})
			if err != nil {
				t.Fatal(err)
			}
			if env.Fmt != tc.want {
				t.Fatalf("envelope %v, want %v", env.Fmt, tc.want)
			}
		})
	}
}

// TestConcatTrackHasItsMembersSpeakers: a timeline is laid out as its widest
// members are, so an album in 4.0, or a WAV one in 5.1(side), joins as one in
// 5.1 does, and a narrower member is placed among those speakers.
func TestConcatTrackHasItsMembersSpeakers(t *testing.T) {
	const front = audio.FrontLeft | audio.FrontRight
	in := func(l audio.ChannelMask) audio.Format {
		return audio.Format{Rate: 48000, Channels: l.Count(), Layout: l, Type: audio.Int, BitDepth: 16}
	}
	four0 := in(front | audio.FrontCenter | audio.BackCenter)
	three0 := in(audio.DefaultLayout(3))
	side51 := in(front | audio.FrontCenter | audio.LowFrequency | audio.SideLeft | audio.SideRight)
	for _, tc := range []struct {
		name string
		in   []audio.Format
		ch   int
		want audio.Format
	}{
		{"4.0", []audio.Format{four0, four0}, 0, four0},
		{"4.0 at its own count", []audio.Format{four0, four0}, 4, four0},
		{"stereo beside 4.0", []audio.Format{stereo48, four0}, 0, four0},
		{"mono beside 4.0", []audio.Format{four0, mono48}, 0, four0},
		// The count's own convention, quad, has no place for a center.
		{"3.0 beside 4.0", []audio.Format{three0, four0}, 0, four0},
		{"stereo beside 5.1(side)", []audio.Format{side51, stereo48}, 0, side51},
	} {
		t.Run(tc.name, func(t *testing.T) {
			members := make([]ConcatSource, len(tc.in))
			for i, f := range tc.in {
				members[i] = fixedMember(f, 1000)
			}
			med, err := Concat(members, ConcatOptions{Channels: tc.ch})
			if err != nil {
				t.Fatal(err)
			}
			defer med.Close()
			if got := med.Info().Default().Fmt; got != tc.want {
				t.Fatalf("envelope %v %v, want %v %v", got, got.Layout, tc.want, tc.want.Layout)
			}
			c := med.(*concat)
			for i := range members {
				if _, err := c.SeekSample(context.Background(), int64(i)*1000); err != nil {
					t.Fatal(err)
				}
				openFirst(t, c)
				if c.chain != nil && c.chain.Format() != tc.want {
					t.Errorf("member %d is placed as %v, the envelope is %v", i, c.chain.Format().Layout, tc.want.Layout)
				}
			}
		})
	}
}

// TestConcatTrackRefusesAWidthItCannotReach: a width is refused at plan time,
// which is the only place that can name the member, rather than one member
// into the run.
func TestConcatTrackRefusesAWidthItCannotReach(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []audio.Format
		ch   int
		want error
		says string
	}{
		{"a fold the gain table has no answer for", []audio.Format{surround48, stereo48}, 7,
			waxerr.ErrUnsupportedFormat, "member 0"},
		{"a count with no layout convention", []audio.Format{stereo48, stereo48}, 9,
			waxerr.ErrUnsupportedFormat, "no layout convention for 9 channels"},
		{"a negative count", []audio.Format{stereo48, stereo48}, -1,
			waxerr.ErrInvalidRequest, "negative timeline channel count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks := make([]container.Track, len(tc.in))
			for i, f := range tc.in {
				tracks[i] = container.Track{Codec: codec.PCM, Fmt: f, Samples: 48000}
			}
			_, err := ConcatTrack(tracks, ConcatOptions{Channels: tc.ch})
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("error %q does not say %q", err, tc.says)
			}
		})
	}
}

// TestConcatFoldsTheWiderMemberInItsOwnChain is the structural half of the
// claim ConcatOptions.Channels makes: the fold is a node in the member's own
// chain, so it happens before the member meets its siblings, and a member
// already at the width still builds nothing.
func TestConcatFoldsTheWiderMemberInItsOwnChain(t *testing.T) {
	med, err := Concat([]ConcatSource{
		fixedMember(surround48, 1000),
		fixedMember(stereo48, 2000),
	}, ConcatOptions{Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	c := med.(*concat)
	if c.fmt != stereo48 {
		t.Fatalf("envelope %v, want %v", c.fmt, stereo48)
	}
	openFirst(t, c)
	if c.chain == nil {
		t.Fatal("a 5.1 member of a stereo timeline was read without a fold")
	}
	if got := c.chain.Format(); got != c.fmt {
		t.Fatalf("the fold chain emits %v, the envelope is %v", got, c.fmt)
	}
	// Advance to the second member, which is already at the width.
	if _, err := c.SeekSample(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	openFirst(t, c)
	if c.chain != nil {
		t.Fatal("a member already at the timeline's width built a chain; it must be read straight through")
	}
}

// TestConcatTrackTreatsAnUndeclaredLayoutTheSameWayTwice: audio.Format.Valid
// accepts a zero mask, and both layout rules have to read it the same way.
// The widening rule resolves it through DefaultLayout the way dsp.NewChain
// does; the equal-count rule used to compare the raw zero, so the same member
// was accepted below the envelope's width and refused at it.
func TestConcatTrackTreatsAnUndeclaredLayoutTheSameWayTwice(t *testing.T) {
	bare := stereo48
	bare.Layout = 0
	if err := bare.Valid(); err != nil {
		t.Fatalf("a zero mask is meant to be a valid format: %v", err)
	}
	for _, tc := range []struct {
		name  string
		other audio.Format
	}{
		{"at the envelope's width", stereo48},
		{"below it", surround48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ConcatTrack([]container.Track{
				{Codec: codec.PCM, Fmt: bare, Samples: 48000},
				{Codec: codec.PCM, Fmt: tc.other, Samples: 48000},
			}, ConcatOptions{}); err != nil {
				t.Errorf("a member with no declared layout was refused: %v", err)
			}
		})
	}
}

// TestConcatTrackRefusesAnUnplaceableMember is the other side of the widening
// rule, and it is refused at plan time rather than minutes into a decode:
// concatLayout is the single funnel, so what a plan accepts is what a run can
// build. The message names the member, which is the only thing a caller with a
// queue of files can act on.
func TestConcatTrackRefusesAnUnplaceableMember(t *testing.T) {
	_, err := ConcatTrack([]container.Track{
		{Codec: codec.PCM, Fmt: surround48, Samples: 48000},
		{Codec: codec.PCM, Fmt: sixOne48, Samples: 48000},
	}, ConcatOptions{})
	if !errors.Is(err, waxerr.ErrUnsupportedFormat) {
		t.Fatalf("ConcatTrack = %v, want unsupported", err)
	}
	for _, want := range []string{"member 0", "BL|BR"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// TestConcatTrackRejectsUnmeasured pins the mint's obligation: a member with
// no declared length cannot be summed, so a timeline cannot be planned from
// one. The mint measures instead of estimating, and this is what makes that
// non-optional.
func TestConcatTrackRejectsUnmeasured(t *testing.T) {
	_, err := ConcatTrack([]container.Track{
		{Codec: codec.PCM, Fmt: stereo48, Samples: 48000},
		{Codec: codec.PCM, Fmt: stereo48, Samples: -1},
	}, ConcatOptions{})
	if err == nil {
		t.Fatal("a member with an unknown length planned a timeline")
	}
}

// seekFailMedia fails its first seek and then behaves: a transient I/O error
// on a real file looks like this from Concat's side, and it is the shape that
// lets the recovery below mean something.
// The flag is shared across opens, not per instance: a failed seek closes the
// member, so a per-instance flag would be reset by the very reopen the
// recovery depends on and the fake would never stop failing.
type seekFailMedia struct {
	*fixedMedia
	failed *bool
}

func (m *seekFailMedia) SeekSample(ctx context.Context, target int64) (int64, error) {
	if !*m.failed {
		*m.failed = true
		return 0, waxerr.New(waxerr.CodeSourceUnreadable, "seek failed")
	}
	return m.fixedMedia.SeekSample(ctx, target)
}

// TestConcatFailedSeekDoesNotDesync pins what a half-done seek must not do.
//
// A seek moves several things the position depends on (which member is open,
// its chain, where its media sits), so a failure part way through leaves pos
// describing where the stream used to be while the media sits somewhere else.
// Reading on from there would hand back real samples under positions they do
// not have, which is the worst shape of bug a timeline can have: silent, and
// wrong by exactly the amount nobody measured. Closing the member is not
// enough on its own, because the next read would reopen it and deliver from
// its start under the same stale pos.
func TestConcatFailedSeekDoesNotDesync(t *testing.T) {
	failed := false
	open := func() (format.Media, error) {
		return &seekFailMedia{fixedMedia: newFixedMedia(stereo48, 1000), failed: &failed}, nil
	}
	med, err := Concat([]ConcatSource{
		{Track: container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: 1000, SamplesExact: true, Default: true}, Open: open},
		{Track: container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: 1000, SamplesExact: true, Default: true}, Open: open},
	}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()

	buf := audio.Get(stereo48, 128)
	defer audio.Put(buf)
	if err := med.ReadChunk(buf); err != nil {
		t.Fatal(err)
	}
	if _, err := med.SeekSample(context.Background(), 1500); err == nil {
		t.Fatal("a seek onto a member that cannot seek reported success")
	}
	// The read must fail rather than deliver samples stamped with the
	// position the timeline held before the seek moved it.
	if err := med.ReadChunk(buf); err == nil {
		t.Fatalf("reading after a failed seek delivered %d samples at position %d; "+
			"the timeline no longer knows where it is", buf.N, buf.Pos)
	}
	// A seek that succeeds puts it back in a known state, so the latch is not
	// a one-way door: the timeline is recoverable, not poisoned.
	if _, err := med.SeekSample(context.Background(), 0); err != nil {
		t.Fatalf("seeking back to the top after a failed seek: %v", err)
	}
	if err := med.ReadChunk(buf); err != nil {
		t.Fatalf("reading after a recovering seek: %v", err)
	}
	if buf.Pos != 0 {
		t.Fatalf("the recovered read starts at %d, want 0", buf.Pos)
	}
}

// shortSeekMedia lands before the ask. A format.Media lands short in exactly
// one case, a target past its real end, so a member landing short of its own
// body's end holds less audio than its headers declare: the truncated-file
// case, reached here through a caller's Open the way stallMedia below is.
type shortSeekMedia struct{ *fixedMedia }

func (m *shortSeekMedia) SeekSample(ctx context.Context, target int64) (int64, error) {
	return m.fixedMedia.SeekSample(ctx, max(target-100, 0))
}

// TestConcatCrossfadeRefusesAShortSeekLanding pins the one precondition the
// blend's whole overflow argument rests on: capture begins at the body's end.
//
// captureTail sizes its buffer at X and reads the member's rest to io.EOF,
// which is safe only because blend.N == local-(L-X) throughout, so count's
// ceiling is the buffer's. A member that lands short of the body starts the
// capture early, and then the identity is false: the member has more than X
// frames left, count never fires (local stays under L), and CopyFrames writes
// past the buffer's stride. audio.CopyFrames bounds offsets by Stride as a
// contract on its caller rather than a check, so the overrun corrupts each
// channel into the next one's region and panics on the last -- silent for
// every channel but one.
//
// A seek into the zone is the only way in, because that is the only path that
// reaches captureTail from a member seek rather than from bound() == 0.
func TestConcatCrossfadeRefusesAShortSeekLanding(t *testing.T) {
	const n, x = 1000, 256
	open := func() (format.Media, error) { return &shortSeekMedia{newFixedMedia(stereo48, n)}, nil }
	track := container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: n, SamplesExact: true, Default: true}
	med, err := Concat([]ConcatSource{{Track: track, Open: open}, {Track: track, Open: open}}, ConcatOptions{Crossfades: []int64{x}})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()

	// Ten frames into member 1's head zone, which is member 0's tail: reaching
	// it opens member 0 and seeks it to its body's end, and this member lands
	// 100 frames short of that.
	_, err = med.SeekSample(context.Background(), n-x+10)
	if err == nil {
		t.Fatal("a member that landed short of its own crossfade zone captured a tail anyway; " +
			"the blend buffer is sized at exactly the zone, so the extra frames run past it")
	}
	// A member holding less audio than its headers declare is damage, not a
	// fetch that failed.
	if got := waxerr.CodeOf(err); got != waxerr.CodeMalformedInput {
		t.Errorf("code = %s, want %s", got, waxerr.CodeMalformedInput)
	}
	// The latch is the existing contract and it still holds: a failed seek
	// leaves the timeline unpositioned rather than reading on from nowhere.
	buf := audio.Get(stereo48, 128)
	defer audio.Put(buf)
	// The latch's own refusal, not any error: a silent io.EOF would pass a
	// nil check.
	if err := med.ReadChunk(buf); err == nil || !strings.Contains(err.Error(), "position is unknown") {
		t.Fatalf("reading after the refused seek: err = %v, want the unpositioned latch", err)
	}
}

// longSeekMedia lands past the ask, which the Media contract permits: a
// stream whose first sync point lies beyond the target starts there.
type longSeekMedia struct{ *fixedMedia }

func (m *longSeekMedia) SeekSample(ctx context.Context, target int64) (int64, error) {
	return m.fixedMedia.SeekSample(ctx, target+100)
}

// TestConcatCrossfadeRefusesALandingPastTheBody pins seekBody's refusal and
// its code. A landing inside the member's own tail zone means the member has
// no sync point where its declared length says its body is: the file does not
// match its headers, which is damage rather than a read that failed.
func TestConcatCrossfadeRefusesALandingPastTheBody(t *testing.T) {
	const n, x = 1000, 256
	open := func() (format.Media, error) { return &longSeekMedia{newFixedMedia(stereo48, n)}, nil }
	track := container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: n, SamplesExact: true, Default: true}
	med, err := Concat([]ConcatSource{{Track: track, Open: open}, {Track: track, Open: open}}, ConcatOptions{Crossfades: []int64{x}})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()

	// Fifty frames before member 0's body ends: the landing is fifty past
	// it, inside the tail zone.
	_, err = med.SeekSample(context.Background(), n-x-50)
	if err == nil {
		t.Fatal("a member that landed inside its own crossfade zone was positioned there anyway")
	}
	if !strings.Contains(err.Error(), "before its crossfade zone") {
		t.Fatalf("error = %v, want seekBody's refusal", err)
	}
	if got := waxerr.CodeOf(err); got != waxerr.CodeMalformedInput {
		t.Errorf("code = %s, want %s", got, waxerr.CodeMalformedInput)
	}
	buf := audio.Get(stereo48, 128)
	defer audio.Put(buf)
	// The latch's own refusal, not any error: a silent io.EOF would pass a
	// nil check.
	if err := med.ReadChunk(buf); err == nil || !strings.Contains(err.Error(), "position is unknown") {
		t.Fatalf("reading after the refused seek: err = %v, want the unpositioned latch", err)
	}
}

// stallMedia breaks the Stage contract: it returns no frames and no error,
// where the contract says io.EOF is the only empty answer.
type stallMedia struct{ *fixedMedia }

func (m *stallMedia) ReadChunk(dst *audio.Buffer) error {
	dst.N = 0
	return nil
}

// TestConcatSeekPreRollRefusesAStalledMember pins the guard on the one loop
// here that has no context to cancel against. A member's Open is a caller's
// function returning a caller's Media, so the Stage contract is theirs to
// break; a member that never progresses would otherwise spin this loop
// forever, holding a live admission slot nothing can reclaim. It must be an
// error, and the test would hang rather than fail without the guard, which is
// the point.
func TestConcatSeekPreRollRefusesAStalledMember(t *testing.T) {
	// A 44.1 kHz member in a 48 kHz timeline: the mismatch is what puts a
	// chain in front of the member, which is what makes the seek pre-roll
	// (and this loop) run at all.
	stall := ConcatSource{
		Track: container.Track{Codec: codec.PCM, Fmt: stereo44, Samples: 44100, SamplesExact: true, Default: true},
		Open:  func() (format.Media, error) { return &stallMedia{newFixedMedia(stereo44, 44100)}, nil },
	}
	med, err := Concat([]ConcatSource{stall, fixedMember(stereo48, 48000)}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()

	done := make(chan error, 1)
	go func() {
		_, err := med.SeekSample(context.Background(), 5000)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a member that returns no samples and no error seeked successfully")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the seek pre-roll never returned: a member that makes no progress spins the loop forever")
	}
}

// TestConcatTrackCrossfadeRefusals pins every crossfade refusal through both
// entry points: a list that cannot be planned is one that cannot be run. Each
// refusal names the seam or the member it is about, which in a long queue is
// the one thing a caller cannot work out alone.
func TestConcatTrackCrossfadeRefusals(t *testing.T) {
	const stereoCap = maxCrossfadeBytes / (2 * 4)
	for _, tc := range []struct {
		name     string
		lens     []int64
		fades    []int64
		channels int      // ConcatOptions.Channels, over stereo members
		want     []string // in the refusal; nil for a list that fits
	}{
		{name: "no list is a butt-join", lens: []int64{1000, 1000}},
		{name: "nor an empty one", lens: []int64{1000, 1000}, fades: []int64{}},
		{name: "nor zeros", lens: []int64{1000, 1000}, fades: []int64{0}},
		{name: "the ordinary declick", lens: []int64{1000, 1000}, fades: []int64{256}},
		{name: "a fade at one seam of two", lens: []int64{1000, 1000, 1000}, fades: []int64{0, 256}},

		{name: "a list short of a seam", lens: []int64{1000, 1000, 1000}, fades: []int64{256},
			want: []string{"1 crossfades", "3 members"}},
		{name: "a list with a seam too many", lens: []int64{1000, 1000}, fades: []int64{0, 0},
			want: []string{"2 crossfades", "2 members"}},
		{name: "a fade for a lone member", lens: []int64{1000}, fades: []int64{256},
			want: []string{"1 crossfades", "1 members"}},

		{name: "negative", lens: []int64{1000, 1000, 1000}, fades: []int64{256, -1},
			want: []string{"members 1 and 2", "-1"}},

		// Equality is legal at both bounds, where an off-by-one in either would
		// refuse a request that fits exactly.
		{name: "fit exactly, two members", lens: []int64{256, 256}, fades: []int64{256}},
		{name: "fit exactly, two widths in the middle", lens: []int64{256, 640, 384}, fades: []int64{256, 384}},
		{name: "one short, the first member", lens: []int64{255, 256}, fades: []int64{256},
			want: []string{"member 0 is 255 samples"}},
		{name: "one short, the last member", lens: []int64{1000, 256, 383}, fades: []int64{0, 384},
			want: []string{"member 1 is 256 samples"}},
		{name: "one short, the last member alone", lens: []int64{1000, 1000, 383}, fades: []int64{0, 384},
			want: []string{"member 2 is 383 samples"}},
		{name: "one short, both of a member's zones", lens: []int64{256, 639, 384}, fades: []int64{256, 384},
			want: []string{"member 1 is 639 samples", "256", "384"}},
		// A zero-length member is refused by name while a client can still act,
		// and only where something fades into it.
		{name: "a zero-length member that fades", lens: []int64{0, 1000}, fades: []int64{256},
			want: []string{"member 0 is 0 samples"}},
		{name: "a zero-length member that does not", lens: []int64{0, 1000, 1000}, fades: []int64{0, 256}},

		{name: "the memory cap, exactly", lens: []int64{stereoCap, stereoCap}, fades: []int64{stereoCap}},
		{name: "one sample past the cap", lens: []int64{1 << 26, 1 << 26, 1 << 26}, fades: []int64{stereoCap, stereoCap + 1},
			want: []string{"members 1 and 2", "8388609", "8388608"}},
		{name: "past the cap at the members' own width, folded to mono", lens: []int64{1 << 26, 1 << 26}, fades: []int64{stereoCap + 1},
			channels: 1, want: []string{"8388608", "2 channels"}},
		// Members this long pass the fit rule at any fade, so only the cap
		// stands before a byte count that wraps an int64. The check divides.
		{name: "a crossfade whose byte count would overflow", lens: []int64{1 << 62, 1 << 62},
			fades: []int64{1 << 61}, want: []string{"2305843009213693952"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks := make([]container.Track, len(tc.lens))
			members := make([]ConcatSource, len(tc.lens))
			for i, l := range tc.lens {
				tracks[i] = container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: l, SamplesExact: true, Default: true}
				members[i] = fixedMember(stereo48, l)
			}
			opts := ConcatOptions{Crossfades: tc.fades, Channels: tc.channels}
			_, planErr := ConcatTrack(tracks, opts)
			med, runErr := Concat(members, opts)
			if runErr == nil {
				med.Close()
			}
			if (planErr != nil) != (tc.want != nil) || (runErr != nil) != (tc.want != nil) {
				t.Fatalf("ConcatTrack answers %v and Concat %v, want refusal = %v from both", planErr, runErr, tc.want != nil)
			}
			if tc.want == nil {
				return
			}
			if got := waxerr.CodeOf(planErr); got != waxerr.CodeInvalidRequest {
				t.Errorf("code = %s, want %s", got, waxerr.CodeInvalidRequest)
			}
			for _, want := range tc.want {
				if !strings.Contains(planErr.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, planErr)
				}
			}
		})
	}
}

// TestConcatCrossfadeStartsOverlap: each member begins its own seam's fade
// before the one ahead of it ends, a zero seam's at its end, and the last
// member carries no fade out, so the walk ends where the track says. A member
// is as long as it is wherever it sits, which is why lens is its own field.
func TestConcatCrossfadeStartsOverlap(t *testing.T) {
	lens := []int64{1000, 2000, 3000, 500}
	fades := []int64{256, 0, 100}
	members := make([]ConcatSource, len(lens))
	tracks := make([]container.Track, len(lens))
	for i, l := range lens {
		members[i] = fixedMember(stereo48, l)
		tracks[i] = members[i].Track
	}
	med, err := Concat(members, ConcatOptions{Crossfades: fades})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	c := med.(*concat)
	if want := []int64{0, 744, 2744, 5644, 6144}; !slices.Equal(c.starts, want) {
		t.Errorf("starts = %v, want %v", c.starts, want)
	}
	if !slices.Equal(c.lens, lens) {
		t.Errorf("lens = %v, want the members' own %v", c.lens, lens)
	}
	env, err := ConcatTrack(tracks, ConcatOptions{Crossfades: fades})
	if err != nil {
		t.Fatal(err)
	}
	if c.starts[len(lens)] != env.Samples {
		t.Errorf("the walk ends at %d and the track declares %d", c.starts[len(lens)], env.Samples)
	}
}

// TestConcatOwnsItsCrossfades: a caller that reuses its list after building a
// timeline moves nothing in it.
func TestConcatOwnsItsCrossfades(t *testing.T) {
	fades := []int64{64}
	med, err := Concat([]ConcatSource{fixedMember(stereo48, 1000), fixedMember(stereo48, 1000)}, ConcatOptions{Crossfades: fades})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	fades[0] = 500
	buf := audio.Get(stereo48, 4096)
	defer audio.Put(buf)
	var n int64
	for {
		err := med.ReadChunk(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n += int64(buf.N)
	}
	if want := med.Info().Default().Samples; n != want || n != 2000-64 {
		t.Errorf("the timeline read %d samples and declares %d, want %d", n, want, 2000-64)
	}
}

// TestConcatBoundaries pins the exported boundary contract the wire carries.
// OffsetSamples is an actual timeline position and DurationSamples is the raw
// per-member length: they tile where a seam does not fade, and overlap by
// exactly the fade where it does.
func TestConcatBoundaries(t *testing.T) {
	lens := []int64{1000, 2000, 3000}
	tracks := make([]container.Track, len(lens))
	for i, l := range lens {
		tracks[i] = container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: l, SamplesExact: true, Default: true}
	}

	t.Run("butt-join tiles", func(t *testing.T) {
		bounds, env, err := ConcatBoundaries(tracks, ConcatOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if env.Rate != 48000 {
			t.Fatalf("envelope rate %d, want 48000", env.Rate)
		}
		if bounds[0].OffsetSamples != 0 {
			t.Fatalf("boundaries[0].OffsetSamples = %d, want 0", bounds[0].OffsetSamples)
		}
		for i, l := range lens {
			if bounds[i].DurationSamples != l {
				t.Errorf("boundaries[%d].DurationSamples = %d, want %d", i, bounds[i].DurationSamples, l)
			}
		}
		for i := 0; i+1 < len(bounds); i++ {
			if got, want := bounds[i+1].OffsetSamples, bounds[i].OffsetSamples+bounds[i].DurationSamples; got != want {
				t.Errorf("without a crossfade member %d starts at %d, want %d (the previous one's end): the members must tile",
					i+1, got, want)
			}
		}
	})

	t.Run("each seam overlaps by its own crossfade", func(t *testing.T) {
		fades := []int64{256, 0}
		bounds, _, err := ConcatBoundaries(tracks, ConcatOptions{Crossfades: fades})
		if err != nil {
			t.Fatal(err)
		}
		// Durations stay the raw per-member lengths, untouched by the blend.
		for i, l := range lens {
			if bounds[i].DurationSamples != l {
				t.Errorf("boundaries[%d].DurationSamples = %d, want the raw %d", i, bounds[i].DurationSamples, l)
			}
		}
		for i, x := range fades {
			if got := bounds[i].OffsetSamples + bounds[i].DurationSamples - bounds[i+1].OffsetSamples; got != x {
				t.Errorf("members %d and %d overlap by %d, want their seam's %d", i, i+1, got, x)
			}
		}
	})

	t.Run("offsets and durations are at the envelope rate", func(t *testing.T) {
		// A 44.1 kHz member of a 48 kHz timeline is reported at its resampled
		// length, so a consumer never has to know a member's own rate: both the
		// offset and the duration sit on the envelope's clock.
		mixed := []container.Track{
			{Codec: codec.PCM, Fmt: stereo44, Samples: 44100, SamplesExact: true, Default: true},
			{Codec: codec.PCM, Fmt: stereo48, Samples: 48000, SamplesExact: true, Default: true},
		}
		bounds, env, err := ConcatBoundaries(mixed, ConcatOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if env.Rate != 48000 {
			t.Fatalf("envelope rate %d, want 48000", env.Rate)
		}
		want := concatMemberSamples(mixed[0], env)
		if bounds[0].DurationSamples != want {
			t.Fatalf("the 44.1 kHz member reports %d samples, want its 48 kHz length %d", bounds[0].DurationSamples, want)
		}
		if bounds[1].OffsetSamples != want {
			t.Fatalf("member 1 starts at %d, want %d (the resampled member 0 length)", bounds[1].OffsetSamples, want)
		}
	})

	t.Run("surfaces concatLayout's refusals", func(t *testing.T) {
		// The funnel is only as honest as its error path: a caller handed
		// (nil, {}, nil) for an unbuildable timeline would read a zero envelope
		// and no boundaries as success. concatLayout refuses these; the wrapper
		// must not swallow the refusal.
		if _, _, err := ConcatBoundaries(nil, ConcatOptions{}); err == nil {
			t.Error("an empty timeline returned no error")
		}
		if _, _, err := ConcatBoundaries(tracks, ConcatOptions{Crossfades: []int64{0, -1}}); err == nil {
			t.Error("a negative crossfade returned no error")
		}
		// Longer than the member it leaves (1000 samples), which checkCrossfades
		// refuses inside concatShape and the wrapper must relay.
		if _, _, err := ConcatBoundaries(tracks, ConcatOptions{Crossfades: []int64{1001, 0}}); err == nil {
			t.Error("a crossfade longer than its member returned no error")
		}
	})
}

// fitTrack is a measured PCM member of samples frames at rate and channels.
func fitTrack(rate, channels int, samples int64) container.Track {
	return container.Track{Codec: codec.PCM, Samples: samples, SamplesExact: true, Default: true,
		Fmt: audio.Format{Rate: rate, Channels: channels, Layout: audio.DefaultLayout(channels), Type: audio.Int, BitDepth: 24}}
}

// TestFitCrossfades pins what a fade asked for in seconds becomes: that many
// samples at the rate the timeline runs at, cut to half of either member and
// to the longest blend it can hold. The queues are ones a daemon is asked for.
func TestFitCrossfades(t *testing.T) {
	song := func(rate, channels int) container.Track { return fitTrack(rate, channels, int64(rate)*200) }
	inf := math.Inf(1)
	interlude, hour := fitTrack(44100, 2, 441000), fitTrack(48000, 2, 48000*3600)
	window, err := SpanTrack(song(44100, 2), 44100, 44100*9)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		tracks  []container.Track
		seconds []float64
		want    []int64
	}{
		{"seconds at the rate", []container.Track{song(48000, 2), song(48000, 2)}, []float64{0.5}, []int64{24000}},
		{"the envelope's rate, not the member's", []container.Track{song(44100, 2), song(48000, 2)}, []float64{0.5}, []int64{24000}},
		{"rounded up", []container.Track{song(48000, 2), song(48000, 2)}, []float64{100.7 / 48000}, []int64{101}},
		{"rounded down", []container.Track{song(48000, 2), song(48000, 2)}, []float64{100.2 / 48000}, []int64{100}},
		{"each seam its own", []container.Track{song(48000, 2), song(48000, 2), song(48000, 2), song(48000, 2)},
			[]float64{0, 6, 1.5}, []int64{0, 288000, 72000}},

		{"an interlude that carries them", []container.Track{song(44100, 2), interlude, song(44100, 2)},
			[]float64{4, 4}, []int64{176400, 176400}},
		{"an interlude shorter than its two fades", []container.Track{song(44100, 2), interlude, song(44100, 2)},
			[]float64{12, 6}, []int64{220500, 220500}},
		{"a short track at the head", []container.Track{interlude, song(44100, 2)}, []float64{8}, []int64{220500}},
		{"a short track at the end", []container.Track{song(44100, 2), interlude}, []float64{8}, []int64{220500}},
		{"an odd length", []container.Track{fitTrack(48000, 2, 1001), song(48000, 2)}, []float64{1}, []int64{500}},
		{"a window, by its own length", []container.Track{song(44100, 2), window}, []float64{12}, []int64{4 * 44100}},
		{"a resampled member, by its length on the timeline", []container.Track{fitTrack(44100, 2, 44100), song(48000, 2)},
			[]float64{12}, []int64{24000}},

		{"24/192 stereo", []container.Track{song(44100, 2), song(192000, 2), song(44100, 2)}, []float64{12, 12}, []int64{2304000, 2304000}},
		{"24/96 5.1", []container.Track{song(44100, 2), song(96000, 6)}, []float64{12}, []int64{1152000}},
		{"24/192 5.1", []container.Track{song(44100, 2), song(192000, 6)}, []float64{12}, []int64{2304000}},
		{"24/192 7.1, past what it can hold", []container.Track{song(44100, 2), song(44100, 2), song(192000, 8)},
			[]float64{12, 1}, []int64{2097152, 192000}},

		{"as long as fits", []container.Track{song(48000, 2), fitTrack(48000, 2, 48000)}, []float64{inf}, []int64{24000}},
		{"as long as it can hold", []container.Track{hour, hour}, []float64{inf}, []int64{maxCrossfadeBytes / 8}},
		{"seconds past any count", []container.Track{hour, hour}, []float64{1e300}, []int64{maxCrossfadeBytes / 8}},

		{"an empty member fades on neither side", []container.Track{song(48000, 2), fitTrack(48000, 2, 0), song(48000, 2), song(48000, 2)},
			[]float64{6, 6, 6}, []int64{0, 0, 288000}},
		{"nothing left is no list", []container.Track{song(48000, 2), fitTrack(48000, 2, 1)}, []float64{6}, nil},
		{"too short to be a sample", []container.Track{song(48000, 2), song(48000, 2)}, []float64{1e-9}, nil},
		{"nothing asked is no list", []container.Track{song(48000, 2), song(48000, 2)}, []float64{0}, nil},
		{"a lone member", []container.Track{song(48000, 2)}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FitCrossfades(tc.tracks, tc.seconds)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
				t.Fatalf("FitCrossfades(%v) = %v, want %v", tc.seconds, got, tc.want)
			}
			// Whatever the output folds them to, the timeline takes the answer.
			for _, channels := range []int{0, 1, 2} {
				if _, err := ConcatTrack(tc.tracks, ConcatOptions{Crossfades: got, Channels: channels}); err != nil {
					t.Errorf("at Channels %d the timeline refuses what was fitted to it: %v", channels, err)
				}
			}
		})
	}
}

// TestFitCrossfadesRefuses pins what is an error rather than a shorter fade.
func TestFitCrossfadesRefuses(t *testing.T) {
	song := fitTrack(48000, 2, 48000*200)
	unmeasured := song
	unmeasured.Samples = -1
	two := []container.Track{song, song}
	for _, tc := range []struct {
		name    string
		tracks  []container.Track
		seconds []float64
		want    string
	}{
		{"negative", []container.Track{song, song, song}, []float64{1, -1}, "members 1 and 2"},
		{"not a number", two, []float64{math.NaN()}, "members 0 and 1"},
		{"a seam short", []container.Track{song, song, song}, []float64{1}, "3 members"},
		{"a seam too many", two, []float64{0, 0}, "2 members"},
		{"no members", nil, []float64{1}, "0 members"},
		{"a member nobody measured", []container.Track{song, unmeasured}, []float64{1}, "member 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FitCrossfades(tc.tracks, tc.seconds)
			if waxerr.CodeOf(err) != waxerr.CodeInvalidRequest || got != nil {
				t.Fatalf("FitCrossfades = %v, %v; want %s", got, err, waxerr.CodeInvalidRequest)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal does not say %q: %v", tc.want, err)
			}
		})
	}
	// With no fade asked for, what the members are is nobody's question yet.
	if got, err := FitCrossfades([]container.Track{song, unmeasured}, []float64{0}); got != nil || err != nil {
		t.Errorf("FitCrossfades of no fade = %v, %v; want nil, nil", got, err)
	}
}

// TestFitCrossfadesAlwaysFits: whatever the queue, the timeline takes the
// answer, no fade is longer than was asked for, and one that is shorter is
// half a member or the most the timeline holds.
func TestFitCrossfadesAlwaysFits(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 12))
	rates, widths := []int{8000, 44100, 48000, 96000, 192000}, []int{1, 2, 6, 8}
	for range 3000 {
		tracks := make([]container.Track, 1+rng.IntN(6))
		for i := range tracks {
			// From nothing to ten minutes, as often short as long.
			tracks[i] = fitTrack(rates[rng.IntN(len(rates))], widths[rng.IntN(len(widths))], int64(math.Exp(rng.Float64()*18.5))-1)
		}
		seconds := make([]float64, len(tracks)-1)
		for i := range seconds {
			if rng.IntN(3) > 0 {
				seconds[i] = rng.Float64() * 20
			}
		}
		fades, err := FitCrossfades(tracks, seconds)
		if err != nil {
			t.Fatal(err)
		}
		copts := ConcatOptions{Crossfades: fades}
		if _, err := ConcatTrack(tracks, copts); err != nil {
			t.Fatalf("%v over %v fitted to %v, which the timeline refuses: %v", seconds, tracks, fades, err)
		}
		bounds, env, err := ConcatBoundaries(tracks, copts)
		if err != nil {
			t.Fatal(err)
		}
		most := maxCrossfadeBytes / (4 * int64(env.Channels))
		for i, x := range fades {
			asked := int64(math.Round(seconds[i] * float64(env.Rate)))
			if want := min(asked, most, bounds[i].DurationSamples/2, bounds[i+1].DurationSamples/2); x != want {
				t.Fatalf("seam %d of %v over %v fades %d samples, want %d", i, seconds, tracks, x, want)
			}
		}
	}
}

// TestConcatButtJoinTakesNoBound pins the zero-copy claim at the only level it
// is observable. A bound sends the chunk that reaches it through a right-sized
// buffer and a copy, so a member whose next seam does not fade has none, in a
// timeline that blends elsewhere too.
func TestConcatButtJoinTakesNoBound(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fades []int64
		bound []int // the members that end in a fade
	}{
		{"nothing fades", nil, nil},
		{"zeros", []int64{0, 0, 0}, nil},
		{"one seam fades", []int64{0, 512, 0}, []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			med, err := Concat([]ConcatSource{
				fixedMember(stereo48, 5000), fixedMember(stereo48, 5000), fixedMember(stereo48, 5000), fixedMember(stereo48, 5000),
			}, ConcatOptions{Crossfades: tc.fades})
			if err != nil {
				t.Fatal(err)
			}
			defer med.Close()
			c := med.(*concat)
			buf := audio.Get(stereo48, 1024)
			defer audio.Put(buf)
			bounded := map[int]bool{}
			for {
				// Before every read, those that straddle a seam included. A blend
				// in flight bounds its own zone, whatever the member's next seam.
				if c.blend == nil && c.bound() != -1 {
					bounded[c.cur] = true
				}
				err := c.ReadChunk(buf)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if c.blend != nil {
				t.Error("a blend buffer is still held at the end of the stream")
			}
			if got := slices.Sorted(maps.Keys(bounded)); !slices.Equal(got, tc.bound) {
				t.Errorf("members %v read under a bound, want %v", got, tc.bound)
			}
		})
	}
}

// TestConcatTrackRejectsUnconventionalLayout pins the one envelope case the
// mix node cannot reach. It mixes to audio.DefaultLayout, so that has to be
// the envelope's layout, and a member already at the envelope's channel
// count runs no mix and keeps its own. Rather than relabel its channels
// (calling a back-left speaker front-right), the timeline says so.
func TestConcatTrackRejectsUnconventionalLayout(t *testing.T) {
	odd := audio.Format{Rate: 48000, Channels: 2, Layout: audio.FrontLeft | audio.BackLeft, Type: audio.Int, BitDepth: 16}
	_, err := ConcatTrack([]container.Track{
		{Codec: codec.PCM, Fmt: stereo48, Samples: 48000},
		{Codec: codec.PCM, Fmt: odd, Samples: 48000},
	}, ConcatOptions{})
	if err == nil {
		t.Fatal("a member laid out for other speakers joined a timeline silently")
	}
}

// A span confirms its own length, and is deliberately not a Walker: the two
// interfaces answer different questions and a span's answers differ. Only half
// of this can be a compile-time assertion, since Go cannot state that a type
// does *not* implement an interface.
var _ format.LengthConfirmer = (*slice)(nil)

// TestSliceIsNotAWalker is the other half. format.Walker is the per-file view,
// which a consumer (the daemon's job gate) reads as "one file I can measure";
// forwarding it through a span would make that answer wrong for every span.
func TestSliceIsNotAWalker(t *testing.T) {
	f := audio.Format{Rate: 48000, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	med, err := Slice(newFixedMedia(f, 1000), 100, ToEnd)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := med.(format.Walker); ok {
		t.Error("a slice implements format.Walker; a job gate would read a span as a file it can measure")
	}
	if _, ok := med.(format.LengthConfirmer); !ok {
		t.Error("a slice does not implement format.LengthConfirmer")
	}
}

// TestRescaleIsOutputOverInput: the chain's ratio is l over m, output over
// input, and a count crosses it that way round (satmath.MulDivRound has the
// rounding and the saturation).
func TestRescaleIsOutputOverInput(t *testing.T) {
	if got := rescale(4096, 160, 147); got != 4458 { // 44.1 kHz to 48 kHz
		t.Errorf("rescale(4096, 160, 147) = %d, want 4458", got)
	}
	if got := rescale(4096, 1, 1); got != 4096 {
		t.Errorf("rescale(4096, 1, 1) = %d, want 4096", got)
	}
}

// failOnceMedia fails one read and reads on after it, as a packet that does
// not decode fails a read without ending the stream.
type failOnceMedia struct {
	*fixedMedia
	reads, failAt int
}

func (m *failOnceMedia) ReadChunk(dst *audio.Buffer) error {
	if m.reads++; m.reads == m.failAt {
		return waxerr.New(waxerr.CodeMalformedInput, "a packet that does not decode")
	}
	return m.fixedMedia.ReadChunk(dst)
}

// TestSliceReportsAFailureOnTheReadThatCrossesItsStart: a chunk that crosses
// the window's sample 0 from the headroom is read in two parts, and a failure
// in the second is the read's own failure. Swallowing it would lose an error
// the inner media reports once, and leave every sample after it stamped as if
// nothing had been dropped. The span stands at its sample 0 afterwards, where
// the inner media does, and still ends at its own end.
func TestSliceReportsAFailureOnTheReadThatCrossesItsStart(t *testing.T) {
	const from, to = 10_000, 60_000
	inner := &failOnceMedia{fixedMedia: newFixedMedia(stereo48, 100_000), failAt: 2}
	sl, err := newSlice(context.Background(), inner, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sl.SeekSample(context.Background(), -1000); err != nil {
		t.Fatal(err)
	}
	buf := audio.Get(stereo48, audio.StandardChunk)
	defer audio.Put(buf)
	if err := sl.ReadChunk(buf); waxerr.CodeOf(err) != waxerr.CodeMalformedInput {
		t.Fatalf("the read across sample 0 returned %v with %d frames, want the inner read's failure", err, buf.N)
	}
	var n int64
	for first := true; ; first = false {
		err := sl.ReadChunk(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if first && buf.Pos != 0 {
			t.Fatalf("the read after the failure is stamped %d, want the window's sample 0", buf.Pos)
		}
		n += int64(buf.N)
	}
	if n != to-from {
		t.Fatalf("the span delivered %d samples after the failure, want its own %d", n, to-from)
	}
	if inner.pos != to {
		t.Fatalf("the inner media stands at %d, want the window's end %d: the span read past itself", inner.pos, to)
	}
}

// TestSliceCrossesItsStartInOneChunk: the two parts are one chunk to the
// caller, as full as any other, and a source that ends exactly at the
// window's sample 0 delivers its headroom and then ends.
func TestSliceCrossesItsStartInOneChunk(t *testing.T) {
	sl, err := newSlice(context.Background(), newFixedMedia(stereo48, 100_000), 10_000, 60_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sl.SeekSample(context.Background(), -1000); err != nil {
		t.Fatal(err)
	}
	buf := audio.Get(stereo48, audio.StandardChunk)
	defer audio.Put(buf)
	if err := sl.ReadChunk(buf); err != nil || buf.N != buf.Cap() || buf.Pos != -1000 {
		t.Fatalf("the chunk across sample 0: %d of %d frames at %d (%v), want a full one at -1000", buf.N, buf.Cap(), buf.Pos, err)
	}

	// The window is empty: its source ends where it begins.
	end, err := newSlice(context.Background(), newFixedMedia(stereo48, 10_000), 10_000, ToEnd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := end.SeekSample(context.Background(), -1000); err != nil {
		t.Fatal(err)
	}
	if err := end.ReadChunk(buf); err != nil || buf.N != 1000 {
		t.Fatalf("the headroom of an empty window read %d frames (%v), want its 1000", buf.N, err)
	}
	if err := end.ReadChunk(buf); err != io.EOF {
		t.Fatalf("the read after it returned %v, want the end", err)
	}
}

// TestConcatTruncationSaturates: a header can declare any length, so each
// member's count may already be the largest there is, and their sum stays it
// rather than wrapping into a negative one.
func TestConcatTruncationSaturates(t *testing.T) {
	member := func() ConcatSource {
		m := fixedMember(stereo48, 1000)
		m.Open = func() (format.Media, error) {
			med := newFixedMedia(stereo48, 1000)
			med.info.Truncated = math.MaxInt64
			return med, nil
		}
		return m
	}
	med, err := Concat([]ConcatSource{member(), member()}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	buf := audio.Get(stereo48, audio.StandardChunk)
	defer audio.Put(buf)
	for {
		if err := med.ReadChunk(buf); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if got := med.Info().Truncated; got != math.MaxInt64 {
		t.Fatalf("Truncated is %d over two members that each declare the most there is", got)
	}
}

// TestAnalyzeGroupTruncationSaturates: the group's total is its members',
// each of which may be the most a header can declare.
func TestAnalyzeGroupTruncationSaturates(t *testing.T) {
	member := func() GroupMember {
		med := newFixedMedia(stereo48, 4800)
		med.info.Truncated = math.MaxInt64
		return GroupMember{Media: med}
	}
	res, err := New().AnalyzeGroup(context.Background(), []GroupMember{member(), member()}, AnalyzeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Group.TruncatedSamples; got != math.MaxInt64 {
		t.Fatalf("the group's TruncatedSamples is %d over two members that each declare the most there is", got)
	}
}

// fillInfo sets every field reachable from v to a non-zero value, so nothing
// a copy leaves out can hide behind a zero.
func fillInfo(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fillInfo(s.Index(0))
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillInfo(k)
		fillInfo(e)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillInfo(v.Elem())
	case reflect.Struct:
		for _, f := range v.Fields() {
			if f.CanSet() {
				fillInfo(f)
			}
		}
	}
}

// liveMedia is a fixedMedia whose Info carries every live field set, with a
// Lost that grows by one with each chunk read, since a wrapper that counts
// its own deliveries reports the growth and not the number.
type liveMedia struct{ *fixedMedia }

func (m *liveMedia) ReadChunk(dst *audio.Buffer) error {
	err := m.fixedMedia.ReadChunk(dst)
	if err == nil {
		m.info.Lost++
	}
	return err
}

// TestEveryWrapperCarriesEveryLiveField: format.Info.AdoptLive defines which
// of a Media's fields a read keeps current. A span and a measured Media adopt
// them and then restate one or two, and a timeline builds each from its
// members by hand, so a field that joins the set could read as zero on any of
// them with nothing failing. The set is read off AdoptLive itself, so this
// holds for a field that does not exist yet.
func TestEveryWrapperCarriesEveryLiveField(t *testing.T) {
	var full, adopted format.Info
	fillInfo(reflect.ValueOf(&full).Elem())
	adopted.AdoptLive(&full)
	var live []string
	for field, v := range reflect.ValueOf(adopted).Fields() {
		if !v.IsZero() {
			live = append(live, field.Name)
		}
	}
	if len(live) < 5 {
		t.Fatalf("AdoptLive copies %v, fewer fields than the five this was written against", live)
	}
	source := func() *liveMedia {
		m := &liveMedia{newFixedMedia(stereo48, 20_000)}
		m.info.AdoptLive(&full)
		return m
	}
	measured := source().track
	measured.SamplesCounted = true // a different claim, so the wrapper is built
	wrappers := map[string]func() (format.Media, error){
		"a measured Media": func() (format.Media, error) { return MeasuredMedia(source(), measured) },
		"a span":           func() (format.Media, error) { return Slice(source(), 0, ToEnd) },
		"a timeline": func() (format.Media, error) {
			m := fixedMember(stereo48, 20_000)
			m.Open = func() (format.Media, error) { return source(), nil }
			return Concat([]ConcatSource{m}, ConcatOptions{})
		},
	}
	for name, open := range wrappers {
		t.Run(name, func(t *testing.T) {
			med, err := open()
			if err != nil {
				t.Fatal(err)
			}
			defer med.Close()
			if _, ok := med.(*liveMedia); ok {
				t.Fatal("the wrapper was not built; this cell reads the source directly")
			}
			buf := audio.Get(stereo48, audio.StandardChunk)
			defer audio.Put(buf)
			// Read into the stream, and stop with the source still open: a
			// timeline reports its open member and its closed ones by two
			// different routes, and the open one is the live one.
			for range 2 {
				if err := med.ReadChunk(buf); err != nil {
					t.Fatal(err)
				}
			}
			info := reflect.ValueOf(*med.Info())
			for _, name := range live {
				if info.FieldByName(name).IsZero() {
					t.Errorf("Info.%s is zero through the wrapper, and its source's is not", name)
				}
			}
		})
	}
}

// seekCountingMedia is a Media whose seek moves its own Lost, as one that
// counted a pre-roll it discarded would.
type seekCountingMedia struct{ *fixedMedia }

func (m *seekCountingMedia) SeekSample(ctx context.Context, target int64) (int64, error) {
	m.info.Lost += 500
	return m.fixedMedia.SeekSample(ctx, target)
}

// TestASeekCountsNothingForItsCaller: a seek delivers nothing, so what a
// source counted while it positioned itself is no part of what a span over it
// delivered, nor of what a run that began at that seek wrote. Every Media in
// the tree keeps its own count still in a seek (tests/TestSeekCountsNothing);
// this holds the two callers to the same rule over one that does not.
func TestASeekCountsNothingForItsCaller(t *testing.T) {
	sl, err := newSlice(context.Background(), &seekCountingMedia{newFixedMedia(stereo48, 100_000)}, 1000, 50_000)
	if err != nil {
		t.Fatal(err)
	}
	buf := audio.Get(stereo48, audio.StandardChunk)
	defer audio.Put(buf)
	for _, target := range []int64{0, 20_000, 5, -500} {
		if err := sl.ReadChunk(buf); err != nil {
			t.Fatal(err)
		}
		if _, err := sl.SeekSample(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		if got := sl.Info().Lost; got != 0 {
			t.Fatalf("a span's Lost is %d after a seek to %d over a source that counted 500 in each", got, target)
		}
	}

	res, err := New().TranscodeMedia(context.Background(), &seekCountingMedia{newFixedMedia(stereo48, 100_000)},
		&bytes.Buffer{}, TranscodeOptions{Format: "wav", FromSample: 40_000})
	if err != nil {
		t.Fatal(err)
	}
	if res.LostSamples != 0 {
		t.Fatalf("a run from sample 40000 reports %d lost samples its source counted in the seek there", res.LostSamples)
	}
}
