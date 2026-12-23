package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/jobs"
	"github.com/colespringer/waxflow/internal/sign"
	"github.com/colespringer/waxflow/internal/timeline"
	"github.com/colespringer/waxflow/source"
	"github.com/colespringer/waxflow/waxerr"
)

// memberCrossfades is the crossfade at each seam of a timeline of members, in
// samples: what each asks for on the way into the next, fitted to the two. The
// mint reports it and every render plans with it over the same tracks, so the
// boundaries a client holds are the ones that play.
func memberCrossfades(members []memberSource) ([]int64, error) {
	// A hand-edited job may hold no member at all, which is the engine's to
	// refuse.
	seconds := make([]float64, max(len(members)-1, 0))
	for i := range seconds {
		seconds[i] = members[i].CrossfadeSeconds
	}
	return waxflow.FitCrossfades(memberTracks(members), seconds)
}

// timelineBoundaries is where each member plays on the timeline they make and
// the format that is measured on: the mint's answer, and the length a URL's
// lifetime is sized from. The width an output folds the members to moves
// neither, so none is needed here.
func timelineBoundaries(members []memberSource) ([]waxflow.MemberBoundary, audio.Format, error) {
	fades, err := memberCrossfades(members)
	if err != nil {
		return nil, audio.Format{}, err
	}
	return waxflow.ConcatBoundaries(memberTracks(members), waxflow.ConcatOptions{Crossfades: fades})
}

// timelineOptionsFor is the ConcatOptions a render of members to opts is
// planned and run with: their crossfades, and the width the output delivers,
// which each member is folded to on its own before it meets the others
// (waxflow.Engine.ConcatOptionsFor).
func (s *Server) timelineOptionsFor(members []memberSource, opts waxflow.TranscodeOptions) (waxflow.ConcatOptions, error) {
	fades, err := memberCrossfades(members)
	if err != nil {
		return waxflow.ConcatOptions{}, err
	}
	return s.eng.ConcatOptionsFor(memberTracks(members), fades, opts)
}

// checkTimelines refuses a timeline on a daemon with no timeline store.
func (s *Server) checkTimelines() error {
	if s.timelines == nil {
		return waxerr.New(waxerr.CodeUnsupportedFormat, "multi-source timelines are not enabled on this daemon")
	}
	return nil
}

// readExpiry is the expiry a timeline read extends the store to, and the one an
// HLS read signs its child URLs with: the signed URL's own exp (unix seconds,
// 0 when key-authed), else what a default-TTL URL for seconds of audio would
// carry, rounded up to the hour. The rounding is what lets a key-authed
// session's reads extend the stored timeline once an hour rather than rewrite
// it on every request.
func readExpiry(exp int64, seconds float64) time.Time {
	if exp > 0 {
		return time.Unix(exp, 0)
	}
	return time.Now().Add(sign.DefaultTTLFor(seconds)).Truncate(time.Hour).Add(time.Hour)
}

// checkSeconds is the cheap early guard on a wire duration, name's: it must
// be non-negative and finite, which a handler can refuse before resolving or
// measuring anything. How much of a crossfade its members carry, and whether a
// segment is short enough, are the engine's to say.
func checkSeconds(name string, x float64) error {
	if x < 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return waxerr.New(waxerr.CodeInvalidRequest,
			fmt.Sprintf("%s %g must be non-negative and finite", name, x))
	}
	return nil
}

// parseSeconds reads the wire duration name from v, by checkSeconds' rule.
// Absent is 0; present and empty is refused, naming what omitting it gives
// (hint). strconv.ParseFloat reads "NaN" and "Inf", which is why the value
// is checked and not only the spelling.
func parseSeconds(name, hint, v string, present bool) (float64, error) {
	if !present {
		return 0, nil
	}
	if v == "" {
		return 0, waxerr.New(waxerr.CodeInvalidRequest,
			fmt.Sprintf("%s is present but empty; omit it %s", name, hint))
	}
	x, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf("%s %q: want seconds", name, v))
	}
	if err := checkSeconds(name, x); err != nil {
		return 0, err
	}
	return x, nil
}

// handleTimelineCreate serves POST /hls/timeline: it resolves and probes the
// queue's members, stores them under the digest that is their identity, and
// answers with the digest a tl= parameter names.
//
// It answers 201 with the digest, or 202 with a job when the mint would be
// slow enough to be worth one (see timelineNeedsJob). The split exists
// because a timeline's positions are a prefix sum, so every member's length
// must be measured rather than trusted, and for the formats whose demuxer has
// to scan the whole file to find its end, a long cold queue is more work than
// a request should hold open. A timeout would not help: it would only turn a
// slow album into an album that cannot be timelined at all, which is the
// functional gap the job avoids.
//
// Both answers carry the same values, so a client's two paths converge: the
// finished job's timeline field is this response's body.
func (s *Server) handleTimelineCreate(w http.ResponseWriter, r *http.Request) {
	var body TimelineRequest
	if err := decodeJSONBody(w, r, &body); err != nil {
		s.writeError(w, err)
		return
	}
	// A member's window and crossfade are held to internal sense here, on both
	// paths. Whether a window fits its source takes a measure, so one that does
	// not is a 400 on the synchronous path and a failed job on the 202 one.
	members, err := timelineMembers(body)
	if err != nil {
		s.writeError(w, err)
		return
	}
	srcs, err := s.resolveAll(r.Context(), members)
	if err != nil {
		s.writeError(w, err)
		return
	}
	defer closeAll(srcs)

	slow, err := s.timelineNeedsJob(srcs)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if slow && s.jobs != nil {
		// A daemon with no jobs API falls through and measures inline. That
		// is the honest degradation: the work is the same either way, and
		// refusing would turn a slow album into an album that cannot be
		// timelined at all, which is the failure this split exists to avoid.
		refs := make([]source.Ref, len(members))
		for i, m := range members {
			refs[i] = m.Src
		}
		j, err := s.jobs.Create(jobs.Request{Type: jobs.TypeTimeline, Srcs: refs, Spans: jobSpans(members)})
		if err != nil {
			s.writeError(w, err)
			return
		}
		s.writeJSON(w, http.StatusAccepted, j)
		return
	}
	// The handles are already open and identity-checked, so the mint reuses
	// them rather than resolving every member a second time.
	tl, err := s.mintTimelineFrom(r.Context(), srcs, members, nil)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, TimelineResponse{
		SchemaVersion:   1,
		Tl:              tl.Tl,
		Members:         tl.Members,
		DurationSeconds: tl.DurationSeconds,
		EnvelopeRate:    tl.EnvelopeRate,
		Boundaries:      tl.Boundaries,
	})
}

// mintTimelineJob is the runner's MintTimeline hook. It binds the job's own
// context, which is the runner's and not a request's, exactly as a live
// pipeline binds the server's base context. It has only the references the
// request was created from, so it resolves them again, where the handler has
// open handles already.
func (s *Server) mintTimelineJob(ctx context.Context, refs []source.Ref, spans []jobs.MemberSpan, progress func(done, total int64)) (*jobs.Timeline, error) {
	if err := s.checkTimelines(); err != nil {
		return nil, err
	}
	members, err := membersFromJob(refs, spans)
	if err != nil {
		return nil, err
	}
	srcs, err := s.resolveAll(ctx, members)
	if err != nil {
		return nil, err
	}
	defer closeAll(srcs)
	return s.mintTimelineFrom(ctx, srcs, members, progress)
}

// checkMember is the sanity check on member i's window and crossfade, for the
// request body and for a job's stored list alike. It is parseSpan's sibling
// with one deliberate divergence: to == 0 is valid here (the open end, one
// spelling with absent under omitempty), where the query form refuses to=0
// because an absent parameter already spells it. Whether the window fits the
// measured source is SpanTrack's call at mint.
func checkMember(i int, m timeline.Member) error {
	bad := func(format string, args ...any) error {
		return waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf(format, args...))
	}
	switch {
	case m.From < 0:
		return bad("member %d: from %d: want a non-negative sample offset on the source timeline", i, m.From)
	case m.To < 0:
		return bad("member %d: to %d: want a non-negative sample offset on the source timeline", i, m.To)
	case m.To > 0 && m.To <= m.From:
		return bad("member %d: span [%d, %d) ends before it starts", i, m.From, m.To)
	}
	return checkSeconds(fmt.Sprintf("member %d: crossfadeSeconds", i), m.CrossfadeSeconds)
}

// narrowMemberTrack applies member i's window to its measured track, in one
// place for the mint (mintTimelineFrom) and the per-request resolve
// (resolveMember) so the two refuse identically. SpanTrack refusals are
// wrapped to name the member, because a thousand-member queue's caller needs
// to know which window does not describe its source.
//
// The zero-sample refusal closes the one shape that passes both
// checkMember and SpanTrack, {from: measured length, to: 0}: no window
// may put zero samples into ConcatBoundaries, segment planning, and memberAt,
// which is an unpinned degenerate state. It fires only for a narrowed member
// on purpose, and the scope is a decision rather than an accident: a
// degenerate whole-file source (an empty file) keeps its pre-existing
// behavior, and /stream's rung 3 deliberately serves an empty span as a valid
// empty stream, so zero is a timeline-member rule, not a SpanTrack one.
func narrowMemberTrack(i int, track container.Track, sp span) (container.Track, error) {
	if !sp.narrowed() {
		return track, nil
	}
	out, err := waxflow.SpanTrack(track, sp.from, sp.end())
	if err != nil {
		return container.Track{}, waxerr.Annotate(fmt.Sprintf("member %d", i), err)
	}
	if out.Samples == 0 {
		return container.Track{}, waxerr.New(waxerr.CodeInvalidRequest,
			fmt.Sprintf("member %d: window is empty on this source", i))
	}
	return out, nil
}

// timelineMembers validates the body and returns its members as the store
// holds them, short of the identities mintTimelineFrom reads off the opened
// sources. The last member fades into nothing, and a client may set every
// member alike, so what the last one says is dropped here, before a job or the
// digest sees it.
func timelineMembers(body TimelineRequest) ([]timeline.Member, error) {
	bad := func(format string, args ...any) ([]timeline.Member, error) {
		return nil, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf(format, args...))
	}
	switch {
	case len(body.Srcs) == 0:
		return bad("srcs is required: a timeline needs at least one member")
	case len(body.Srcs) > timeline.MaxMembers:
		return bad("%d members is past the %d-member bound; a timeline is a play queue, not a library",
			len(body.Srcs), timeline.MaxMembers)
	}
	members := make([]timeline.Member, len(body.Srcs))
	for i, m := range body.Srcs {
		if m.Src == "" {
			return bad("member %d has no src", i)
		}
		members[i] = timeline.Member{Src: m.Src, From: m.From, To: m.To, CrossfadeSeconds: m.CrossfadeSeconds}
		if err := checkMember(i, members[i]); err != nil {
			return nil, err
		}
	}
	members[len(members)-1].CrossfadeSeconds = 0
	return members, nil
}

// jobSpans is the members' windows and crossfades as a timeline job carries
// them, nil when no member has either.
func jobSpans(members []timeline.Member) []jobs.MemberSpan {
	spans := make([]jobs.MemberSpan, len(members))
	plain := true
	for i, m := range members {
		spans[i] = jobs.MemberSpan{From: m.From, To: m.To, CrossfadeSeconds: m.CrossfadeSeconds}
		plain = plain && spans[i] == jobs.MemberSpan{}
	}
	if plain {
		return nil
	}
	return spans
}

// membersFromJob is a timeline job's members back from its references and
// jobSpans, checked again: job.json is durable state a hand edit can reach. A
// list that is not one per member is refused, since a misaligned one would
// window the wrong members.
func membersFromJob(refs []source.Ref, spans []jobs.MemberSpan) ([]timeline.Member, error) {
	if len(spans) != 0 && len(spans) != len(refs) {
		return nil, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf(
			"timeline job carries %d spans for %d members; spans are index-aligned with srcs, all or none",
			len(spans), len(refs)))
	}
	members := make([]timeline.Member, len(refs))
	for i, ref := range refs {
		members[i].Src = ref
		if len(spans) == 0 {
			continue
		}
		members[i].From, members[i].To, members[i].CrossfadeSeconds = spans[i].From, spans[i].To, spans[i].CrossfadeSeconds
		if err := checkMember(i, members[i]); err != nil {
			return nil, err
		}
	}
	return members, nil
}

// mintTimelineFrom probes and measures every member, then stores the timeline
// and reports what it named. members are srcs' own, in order and checked, and
// get their identities here. The caller owns the handles; progress may be nil.
//
// It is the one path both the fast handler and the job run through, so a
// timeline minted either way is the same timeline. The digest is a function of
// the members as they were declared: a To of 0 and a crossfade too long to
// apply stay what they are, so the mint stays pure of measurement and one body
// names one digest.
func (s *Server) mintTimelineFrom(ctx context.Context, srcs []*source.File, members []timeline.Member, progress func(done, total int64)) (*jobs.Timeline, error) {
	measured := make([]memberSource, len(srcs))
	for i, f := range srcs {
		if err := ctx.Err(); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeCanceled, "minting a timeline canceled", err)
		}
		// The exact length is what a timeline needs and what makes this
		// possibly slow: a member whose headers cannot declare one is
		// decoded to its end here, once, and memoized by identity.
		track, err := s.trackFor(ctx, f, true)
		if err != nil {
			return nil, err
		}
		m := &members[i]
		if track, err = narrowMemberTrack(i, track, span{from: m.From, to: m.To}); err != nil {
			return nil, err
		}
		m.ID = f.ID.String()
		measured[i] = memberSource{Track: track, CrossfadeSeconds: m.CrossfadeSeconds}
		if progress != nil {
			progress(int64(i+1), int64(len(srcs)))
		}
	}
	// Planning the envelope now is what makes a mint mean something: a queue
	// whose members cannot be concatenated fails here rather than at the first
	// segment request. Members laid out for other speakers than each other's
	// are a render's to refuse, since an output that folds each on its own
	// joins them. The boundaries fall out of the same walk, so the response can
	// report where each member lands with no extra measurement.
	boundaries, env, err := timelineBoundaries(measured)
	if err != nil {
		return nil, err
	}
	duration := timelineSeconds(boundaries, env.Rate)
	// The store's rule is that a timeline outlives every URL minted against
	// it. No URL exists yet, so the floor is what a default-TTL URL for this
	// much audio would carry; /sign and every segment read extend it from
	// there.
	digest, err := s.timelines.Put(members, time.Now().Add(sign.DefaultTTLFor(duration)))
	if err != nil {
		return nil, err
	}
	return &jobs.Timeline{
		Tl:              digest,
		Members:         len(members),
		DurationSeconds: duration,
		EnvelopeRate:    env.Rate,
		Boundaries:      boundaries,
	}, nil
}

// timelineSeconds is how long a timeline plays. It ends where its last member
// does, which carries no tail zone: offset and duration sum to the total
// waxflow.ConcatTrack projects.
func timelineSeconds(boundaries []waxflow.MemberBoundary, rate int) float64 {
	last := boundaries[len(boundaries)-1] // ConcatBoundaries refuses an empty queue
	return DurationSeconds(last.OffsetSamples+last.DurationSamples, rate)
}

// timelineNeedsJob reports whether minting these members would be slow
// enough to be worth a job rather than a handler.
//
// Whether a member must be measured and whether measuring it is slow are
// different questions, and they are easy to run together. Every member whose
// length is not authoritative is measured, always, because a timeline's
// prefix sum cannot survive a wrong one; that is not what this asks. This
// asks what the measuring costs, and the answer is not "a decode": an
// exact-length walk is a demuxer walk plus one frame, and where the demuxer
// can find its end from a table (FLAC's seek table, WAV's data chunk size, an
// Ogg last page, an mp4 stts) or by bisection (FLAC, WavPack, Ogg) it is
// well under a millisecond for a three-minute track.
//
// What is slow is a member whose demuxer deferred a walk of the payload and
// has not run it: a frame index to build (MP3, bare or in a WAV or AIFF-C;
// ADTS), or a cluster walk behind an advisory length (a Matroska file, whose
// Opus or Vorbis track no longer settles at open either; its Cues do not help,
// since they give the container's clock, not samples). A fragmented MP4 joined
// that list, and its verdict moved with it: its length comes from a segment
// index or a header duration, neither of which is a measurement, so it now
// mints through a job where it used to mint inline. That is the cheaper of
// the two, not the more expensive one, and the job is a moof-header walk
// rather than the per-seek payload sweep the inline mint used to pay in
// trackFor. A progressive MP4 defers nothing and is still cheap. An ASF
// member is slow either way: a WMA v1/v2 track walks its packets to count
// frames, and a Pro, Voice or Lossless track names its positions in
// milliseconds, so no walk or seek can answer exactly and the measure is a
// decode, which is the one cost this gate was written to keep out of a
// request. The mark is the file's own answer through format.Walker, whose
// doc says why it is a method and not a method set: slow is "not exact and
// not yet walked". container.Indexer is not consulted; it means only what its
// doc says, an index worth persisting. A demuxer that confirms its length at
// open implements neither, and its absence reads as cheap.
func (s *Server) timelineNeedsJob(srcs []*source.File) (bool, error) {
	for _, f := range srcs {
		if s.trackIsExact(f) {
			continue // already measured: the memo answers for free
		}
		// Opening is a header read, so asking is cheap even when the answer
		// is that the answer is expensive. It has to be an open rather than a
		// probe: the walk state is on the media, not on the track.
		med, err := s.eng.OpenStream(f, f.Ext)
		if err != nil {
			return false, err
		}
		info := med.Info()
		track := info.Default()
		walked := format.MediaWalked(med)
		if track.SamplesExact {
			// Nothing walks in a constructor, so this is a length the headers
			// settled rather than one this open paid for. Memoizing it is still
			// worth the line: without it the mint reopens the same file to be
			// told a number already in hand.
			s.trackCache.put(identityString(f.Ref, f.ID), track, info.Tags)
		}
		med.Close()
		// Advisory beside not-walked, because measuring is expensive for two
		// different reasons and the gate has to know about both. A deferred
		// walk is a whole-file pass; a rounded length the walk cannot settle
		// (an ASF track whose codec counts no frames) is decoded (see
		// waxflow.MeasureLength). Without this arm a cold timeline over a WMA
		// Pro file minted inline and paid for that decode inside the request.
		if !track.SamplesExact && (!walked || track.SamplesAdvisory) {
			return true, nil
		}
	}
	return false, nil
}

// resolveAll resolves every member's source, closing what it opened if any
// fails.
func (s *Server) resolveAll(ctx context.Context, members []timeline.Member) ([]*source.File, error) {
	srcs := make([]*source.File, 0, len(members))
	for _, m := range members {
		f, err := s.resolver.Resolve(ctx, string(m.Src))
		if err != nil {
			closeAll(srcs)
			return nil, err
		}
		srcs = append(srcs, f)
	}
	return srcs, nil
}

func closeAll(srcs []*source.File) {
	for _, f := range srcs {
		f.Close()
	}
}
