package waxflow

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"reflect"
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
	med, err := Concat([]ConcatSource{{Track: track, Open: open}, {Track: track, Open: open}}, ConcatOptions{Crossfade: x})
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
	med, err := Concat([]ConcatSource{{Track: track, Open: open}, {Track: track, Open: open}}, ConcatOptions{Crossfade: x})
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

// TestConcatTrackCrossfadeRefusals pins every crossfade refusal, and pins them
// through both entry points.
//
// The funnel is the claim under test rather than the messages. ConcatTrack is
// where a crossfade is checked, and Concat resolves through it, so a request
// that cannot be planned must be one that cannot be run: if the two ever
// disagree, a plan promises a length no run delivers, which is the prefix-sum
// desync. Asserting both is what makes that structural rather than a comment.
func TestConcatTrackCrossfadeRefusals(t *testing.T) {
	// The memory cap in the envelope's own terms: X*ch <= 4 Mi, which for
	// stereo is 2 Mi frames.
	const stereoCap = maxCrossfadeBytes / (2 * 4)
	for _, tc := range []struct {
		name  string
		lens  []int64
		x     int64
		want  bool
		names string
	}{
		{name: "zero is a butt-join", lens: []int64{1000, 1000}, x: 0},
		{name: "the ordinary declick", lens: []int64{1000, 1000}, x: 256},
		{name: "negative", lens: []int64{1000, 1000}, x: -1, want: true, names: "-1"},
		// Equality is legal at both bounds, and both are worth pinning: an
		// off-by-one in either refuses a request that fits exactly.
		{name: "fit exactly, two members", lens: []int64{256, 256}, x: 256},
		{name: "fit exactly, three members", lens: []int64{256, 512, 256}, x: 256},
		{name: "one short, edge member", lens: []int64{255, 256}, x: 256, want: true, names: "255"},
		{name: "one short, middle member", lens: []int64{256, 511, 256}, x: 256, want: true, names: "511"},
		// N=1 has no seam, so it passes for free rather than by special case:
		// its only member is both first and last and carries no zone at all.
		{name: "a single member never blends", lens: []int64{1}, x: stereoCap},
		{name: "the memory cap, exactly", lens: []int64{stereoCap, stereoCap}, x: stereoCap},
		{name: "one sample past the cap", lens: []int64{1 << 24, 1 << 24}, x: stereoCap + 1, want: true, names: "2097153"},
		// The cap is checked by dividing, never by multiplying: x*channels*4
		// wraps an int64 long before a number this size fails any comparison,
		// and a wrapped product compares small and is accepted. Neither the
		// check nor its message may touch the product, which is why the
		// message quotes no byte count.
		//
		// The members are absurd on purpose, and they are what makes this row
		// test the cap rather than the fit rule. Nothing in the tree bounds a
		// member's declared length above, so a header can say 2^62 samples;
		// with members that long, a 2^61 crossfade passes the fit rule
		// honestly and arrives at the cap as the only thing standing between
		// it and a multiply that overflows to zero.
		{name: "a crossfade whose byte count would overflow", lens: []int64{1 << 62, 1 << 62},
			x: 1 << 61, want: true, names: "2305843009213693952"},
		// A zero-length member is refused by name at mint time, where a client
		// can still act, rather than surfacing as a blend against nothing.
		{name: "a zero-length member", lens: []int64{0, 1000}, x: 256, want: true, names: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks := make([]container.Track, len(tc.lens))
			members := make([]ConcatSource, len(tc.lens))
			for i, l := range tc.lens {
				tracks[i] = container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: l, SamplesExact: true, Default: true}
				members[i] = fixedMember(stereo48, l)
			}
			opts := ConcatOptions{Crossfade: tc.x}
			_, planErr := ConcatTrack(tracks, opts)
			med, runErr := Concat(members, opts)
			if runErr == nil {
				med.Close()
			}
			if (planErr != nil) != tc.want {
				t.Fatalf("ConcatTrack error = %v, want refusal = %v", planErr, tc.want)
			}
			if (runErr != nil) != tc.want {
				t.Fatalf("Concat error = %v, want refusal = %v; the plan said %v. "+
					"ConcatTrack is the single funnel, so the two cannot disagree", runErr, tc.want, planErr)
			}
			// The number the caller has to act on is the one they set, or the
			// one that did not fit. A refusal they cannot locate is one they
			// answer by guessing.
			if tc.want && !strings.Contains(planErr.Error(), tc.names) {
				t.Errorf("the refusal does not name %s, so a caller cannot tell which member or which number is the problem: %v",
					tc.names, planErr)
			}
		})
	}
}

// TestConcatCrossfadeStartsOverlap pins the arithmetic that the naive prefix
// sum gets wrong.
//
// starts and lens are separate facts once members overlap, and the trap is the
// last hop: the last member has no tail zone, so subtracting X on every hop
// leaves the timeline X short of the length its own track declares. That is a
// tail 404, and it is invisible until the last segment of a stream.
func TestConcatCrossfadeStartsOverlap(t *testing.T) {
	const x = 256
	lens := []int64{1000, 2000, 3000}
	members := make([]ConcatSource, len(lens))
	tracks := make([]container.Track, len(lens))
	for i, l := range lens {
		members[i] = fixedMember(stereo48, l)
		tracks[i] = container.Track{Codec: codec.PCM, Fmt: stereo48, Samples: l, SamplesExact: true, Default: true}
	}
	med, err := Concat(members, ConcatOptions{Crossfade: x})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	c := med.(*concat)

	// Member i begins where the previous one's tail zone does: X before it
	// ends, because that region is the same region.
	wantStarts := []int64{0, 1000 - x, 1000 - x + 2000 - x, 6000 - 2*x}
	for i, want := range wantStarts {
		if c.starts[i] != want {
			t.Errorf("starts[%d] = %d, want %d", i, c.starts[i], want)
		}
	}
	// lens is untouched by the overlap: a member is as long as it is, wherever
	// it sits. Conflating the two is what the second field exists to prevent.
	for i, want := range lens {
		if c.lens[i] != want {
			t.Errorf("lens[%d] = %d, want %d; a member's length is not the distance to the next one's start", i, c.lens[i], want)
		}
	}
	env, err := ConcatTrack(tracks, ConcatOptions{Crossfade: x})
	if err != nil {
		t.Fatal(err)
	}
	if c.starts[len(lens)] != env.Samples {
		t.Fatalf("the walk ends at %d and the track declares %d: the plan and the run disagree about "+
			"how long this timeline is, which is the tail 404 the exact-length walk exists to prevent",
			c.starts[len(lens)], env.Samples)
	}
}

// TestConcatBoundaries pins the exported boundary contract A17 puts on the
// wire, so a consumer built on it is not surprised when a crossfade lands.
// OffsetSamples is an actual timeline position and DurationSamples is the raw
// per-member length: at X=0 they tile (offset[i+1] == offset[i] + duration[i]),
// and under a crossfade of X they OVERLAP by exactly X.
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

	t.Run("crossfade overlaps", func(t *testing.T) {
		const x = 256
		bounds, _, err := ConcatBoundaries(tracks, ConcatOptions{Crossfade: x})
		if err != nil {
			t.Fatal(err)
		}
		// Durations stay the raw per-member lengths, untouched by the blend.
		for i, l := range lens {
			if bounds[i].DurationSamples != l {
				t.Errorf("boundaries[%d].DurationSamples = %d, want the raw %d", i, bounds[i].DurationSamples, l)
			}
		}
		for i := 0; i+1 < len(bounds); i++ {
			end := bounds[i].OffsetSamples + bounds[i].DurationSamples
			if end <= bounds[i+1].OffsetSamples {
				t.Errorf("member %d ends at %d and member %d starts at %d; a crossfade shares that region, so they must overlap",
					i, end, i+1, bounds[i+1].OffsetSamples)
			}
			if got, want := bounds[i+1].OffsetSamples, end-x; got != want {
				t.Errorf("member %d starts at %d, want %d (X before the previous member's end)", i+1, got, want)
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
		if _, _, err := ConcatBoundaries(tracks, ConcatOptions{Crossfade: -1}); err == nil {
			t.Error("a negative crossfade returned no error")
		}
		// Longer than the shortest member (1000 samples): refused by
		// checkCrossfade inside concatLayout, which the wrapper must relay.
		if _, _, err := ConcatBoundaries(tracks, ConcatOptions{Crossfade: 100000}); err == nil {
			t.Error("a crossfade longer than the shortest member returned no error")
		}
	})
}

// TestCrossfadeSamples pins the seconds-to-envelope-samples conversion the wire
// depends on: a crossfade is spelled in seconds because a caller cannot know the
// envelope rate, and the plan and the run agree only if they both convert it the
// same way, on that rate.
func TestCrossfadeSamples(t *testing.T) {
	mk := func(f audio.Format, samples int64) container.Track {
		return container.Track{Codec: codec.PCM, Fmt: f, Samples: samples, SamplesExact: true, Default: true}
	}
	// Long members, so the fit rule never intrudes on the conversion itself.
	stereo := []container.Track{mk(stereo48, 1<<30), mk(stereo48, 1<<30)}
	// A 44.1 kHz member beside a 48 kHz one: the envelope rate is the maximum,
	// 48 kHz, so the crossfade is counted on 48 kHz and not on either member's
	// own rate.
	mixed := []container.Track{mk(stereo44, 1<<30), mk(stereo48, 1<<30)}

	t.Run("counts on the envelope rate", func(t *testing.T) {
		got, err := CrossfadeSamples(stereo, 0.5)
		if err != nil {
			t.Fatal(err)
		}
		if got != 24000 {
			t.Errorf("0.5 s at 48 kHz = %d samples, want 24000", got)
		}
		if got, _ := CrossfadeSamples(mixed, 0.5); got != 24000 {
			t.Errorf("0.5 s of a mixed-rate timeline = %d, want 24000 (the 48 kHz envelope), not 22050", got)
		}
	})

	t.Run("a non-positive seconds is a butt-join", func(t *testing.T) {
		for _, sec := range []float64{0, -1, -0.001} {
			if got, err := CrossfadeSamples(stereo, sec); err != nil || got != 0 {
				t.Errorf("CrossfadeSamples(%v) = (%d, %v), want (0, nil): a non-positive crossfade is a butt-join", sec, got, err)
			}
		}
		// A butt-join needs no envelope, so an empty timeline is not an error
		// on this path: it is the members the render will refuse, not here.
		if got, err := CrossfadeSamples(nil, 0); err != nil || got != 0 {
			t.Errorf("CrossfadeSamples(nil, 0) = (%d, %v), want (0, nil)", got, err)
		}
	})

	t.Run("rounds to the nearest sample", func(t *testing.T) {
		// 100.7 and 100.2 samples' worth of seconds at 48 kHz: the round is what
		// keeps the plan and the run from splitting on a sub-sample.
		if got, _ := CrossfadeSamples(stereo, 100.7/48000); got != 101 {
			t.Errorf("100.7 samples rounded to %d, want 101", got)
		}
		if got, _ := CrossfadeSamples(stereo, 100.2/48000); got != 100 {
			t.Errorf("100.2 samples rounded to %d, want 100", got)
		}
	})

	t.Run("an absurd seconds clamps rather than wraps", func(t *testing.T) {
		// The refusal is checkCrossfade's, so the converter must hand it a value
		// too large to blend rather than a silently wrapped small one.
		if got, err := CrossfadeSamples(stereo, 1e300); err != nil || got != math.MaxInt64 {
			t.Errorf("CrossfadeSamples(1e300) = (%d, %v), want (MaxInt64, nil)", got, err)
		}
	})

	t.Run("surfaces the layout refusal for a blend", func(t *testing.T) {
		// A crossfade needs an envelope, so an unbuildable timeline is refused
		// here rather than read as a zero count.
		if _, err := CrossfadeSamples(nil, 0.5); err == nil {
			t.Error("a crossfade of an empty timeline returned no error")
		}
	})
}

// TestConcatButtJoinTakesNoBound pins the zero-copy claim at the only level it
// is observable.
//
// A bound costs a right-sized audio.Get and a CopyFrames, because Cap() ==
// Stride and a buffer has no sub-buffer view. Computed unconditionally, the
// bound would put the last chunk of every member of every butt-joined timeline
// through that copy: today's timelines, all of them, paying for a feature none
// of them use. bound() returning -1 is what makes X=0 take today's path
// structurally, and this is the assertion that it does.
func TestConcatButtJoinTakesNoBound(t *testing.T) {
	med, err := Concat([]ConcatSource{
		fixedMember(stereo48, 5000),
		fixedMember(stereo48, 5000),
	}, ConcatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	c := med.(*concat)

	buf := audio.Get(stereo48, 1024)
	defer audio.Put(buf)
	for {
		// Checked before every read, including the reads that straddle both
		// seams, which is where a computed bound would bite.
		if got := c.bound(); got != -1 {
			t.Fatalf("bound() = %d at member %d local %d; a butt-joined timeline has no tail zone anywhere, "+
				"so it must have no bound to compute", got, c.cur, c.local)
		}
		if c.blend != nil {
			t.Fatalf("a butt-joined timeline captured a blend buffer at member %d", c.cur)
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
		t.Fatal("a butt-joined timeline held a blend buffer at the end of the stream")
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
