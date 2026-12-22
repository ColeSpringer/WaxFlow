package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/jobs"
	"github.com/colespringer/waxflow/internal/sign"
	"github.com/colespringer/waxflow/internal/timeline"
	"github.com/colespringer/waxflow/source"
	"github.com/colespringer/waxflow/waxerr"
)

// timelineOptions is the ConcatOptions every timeline this server plans or
// runs is built with, in one place because ConcatOptions' own convention says
// the plan and the run must be handed the same one. crossfade is in envelope
// samples, already converted from the wire's seconds (waxflow.CrossfadeSamples).
//
// A crossfade is a rendering option, not a timeline-identity input.
// It rides the signed HLS descriptor and the mint request beside from/to/format,
// and the tl= digest and the timeline store are untouched: the digest covers the
// members alone, so two renders of one timeline that differ only by crossfade
// share a digest and are separated downstream by the cache key (crossfadeVersion,
// which timelineVersions already emits when the crossfade is nonzero). The plan
// and the run agree because both read one signed descriptor and convert it here
// the same way, which is the property storing the samples would have bought,
// obtained instead by signing the descriptor.
//
// The default is still a butt-join: an omitted crossfade is 0, exactly what a
// gapless album needs and what every pre-crossfade caller got.
//
// This one leaves Channels at 0. A render knows its output and must build the
// timeline at the width it delivers, which is timelineOptionsFor's job; the
// three callers left here are the ones with no output to resolve against (the
// mint, which passes the request's crossfade) or no use for the width (the two
// TTL sites, which read the envelope's length, and a length is rate-only).
//
// Every render, a merge job's included, builds through
// waxflow.Engine.ConcatOptionsFor, the one place the profile, the crossfade and
// the width meet; a merge passes crossfade 0, because nothing on the wire asks
// it to blend.
func (s *Server) timelineOptions(crossfade int64) waxflow.ConcatOptions {
	return waxflow.ConcatOptions{Profile: s.profile, Crossfade: crossfade}
}

// timelineOptionsFor is timelineOptions for a render, where the output is
// known: it converts the wire's crossfade seconds and resolves the width the
// transcode delivers, both on the members' fixed formats, so a plan and a run
// handed the same tracks and the same opts build the same ConcatOptions.
//
// The width is the half timelineOptions cannot supply. A timeline must be built
// at the width it is delivered at, or each member's fold is the envelope's
// rather than its own (waxflow.ConcatOptions.Channels), and which width a lossy
// row delivers is the engine's to say (waxflow.Engine.TimelineChannels). It
// answers 0 for a queue that needs no per-member conversion, which is most of
// them, so this is timelineOptions plus a crossfade for nearly every render.
// The profile is opts', which every render's opts carry as s.profile.
//
// Three sites keep the width-0 timelineOptions and are not oversights: the mint
// has no output to resolve against, and the two TTL sites read only the
// envelope's length, which is rate-only and so cannot move with the width. The
// crossfade bound is unaffected either way, because checkCrossfade bounds on the
// widest member rather than on the timeline's own width.
func (s *Server) timelineOptionsFor(tracks []container.Track, xfadeSeconds float64,
	opts waxflow.TranscodeOptions) (waxflow.ConcatOptions, error) {
	crossfade, err := waxflow.CrossfadeSamples(tracks, xfadeSeconds)
	if err != nil {
		return waxflow.ConcatOptions{}, err
	}
	return s.eng.ConcatOptionsFor(tracks, crossfade, opts)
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
// be non-negative and finite. Whether a crossfade fits its timeline (the
// shortest member, the pool buffer) is checkCrossfade's call inside
// ConcatTrack, which needs the members measured, and whether a segment is
// short enough is the engine's when it plans; this is what a handler can
// refuse before resolving or measuring anything.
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
	refs, spans, err := timelineRefs(body)
	if err != nil {
		s.writeError(w, err)
		return
	}
	// The cheap early guard, before anything is resolved or measured: a negative
	// or non-finite crossfade is refused now. Whether it actually fits the members
	// is checkCrossfade's call at mint, which needs them measured, so an oversized
	// crossfade shares the sync/async split below with an un-concatenatable queue:
	// a 400 on the synchronous path but a failed job on the 202 path, one input
	// with two failure modes by cache warmth. That asymmetry is inherent to
	// deferring the measure, not new to the crossfade: a member window's fit
	// against the measured source (SpanTrack's refusal) splits the same way,
	// while its internal sense (timelineRefs above) is refused on both paths.
	if err := checkSeconds("crossfadeSeconds", body.CrossfadeSeconds); err != nil {
		s.writeError(w, err)
		return
	}
	srcs, err := s.resolveAll(r.Context(), refs)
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
		j, err := s.jobs.Create(jobs.Request{Type: jobs.TypeTimeline, Srcs: refs,
			Spans: jobSpans(spans), CrossfadeSeconds: body.CrossfadeSeconds})
		if err != nil {
			s.writeError(w, err)
			return
		}
		s.writeJSON(w, http.StatusAccepted, j)
		return
	}
	// The handles are already open and identity-checked, so the mint reuses
	// them rather than resolving every member a second time.
	tl, err := s.mintTimelineFrom(r.Context(), srcs, spans, body.CrossfadeSeconds, nil)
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
// pipeline binds the server's base context. crossfadeSeconds and spans are
// the request's, carried on the job so the 202 path shapes the same duration
// and boundaries, and mints the same digest, the 201 fast path returns.
func (s *Server) mintTimelineJob(ctx context.Context, refs []source.Ref, spans []jobs.MemberSpan, crossfadeSeconds float64, progress func(done, total int64)) (*jobs.Timeline, error) {
	if err := s.checkTimelines(); err != nil {
		return nil, err
	}
	sps, err := spansFromJob(len(refs), spans)
	if err != nil {
		return nil, err
	}
	return s.mintTimeline(ctx, refs, sps, crossfadeSeconds, progress)
}

// checkMemberWindow is the wire-level sanity check on one member's window,
// parseSpan's sibling for the timeline body, with one deliberate divergence:
// to == 0 is valid here (the open end, one spelling with absent under
// omitempty), where the query form refuses to=0 because an absent parameter
// already spells it. The full case table: from < 0 refused; to < 0 refused;
// to > 0 && to <= from refused (which covers to == from); to == 0 valid;
// from == 0 valid, so {0, 0} is the whole file and digests identically to an
// unwindowed member. Whether the window fits the measured source is
// SpanTrack's call at mint, refuse-don't-clamp as everywhere.
func checkMemberWindow(i int, from, to int64) error {
	bad := func(format string, args ...any) error {
		return waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf(format, args...))
	}
	switch {
	case from < 0:
		return bad("member %d: from %d: want a non-negative sample offset on the source timeline", i, from)
	case to < 0:
		return bad("member %d: to %d: want a non-negative sample offset on the source timeline", i, to)
	case to > 0 && to <= from:
		return bad("member %d: span [%d, %d) ends before it starts", i, from, to)
	}
	return nil
}

// narrowMemberTrack applies member i's window to its measured track, in one
// place for the mint (mintTimelineFrom) and the per-request resolve
// (resolveMember) so the two refuse identically. SpanTrack refusals are
// wrapped to name the member, because a thousand-member queue's caller needs
// to know which window does not describe its source.
//
// The zero-sample refusal closes the one shape that passes both
// checkMemberWindow and SpanTrack, {from: measured length, to: 0}: no window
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

// timelineRefs validates the body and flattens it to source references plus
// per-member windows, index-aligned (the zero span is the whole file).
func timelineRefs(body TimelineRequest) ([]source.Ref, []span, error) {
	bad := func(format string, args ...any) ([]source.Ref, []span, error) {
		return nil, nil, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf(format, args...))
	}
	switch {
	case len(body.Srcs) == 0:
		return bad("srcs is required: a timeline needs at least one member")
	case len(body.Srcs) > timeline.MaxMembers:
		return bad("%d members is past the %d-member bound; a timeline is a play queue, not a library",
			len(body.Srcs), timeline.MaxMembers)
	}
	refs := make([]source.Ref, len(body.Srcs))
	spans := make([]span, len(body.Srcs))
	for i, m := range body.Srcs {
		if m.Src == "" {
			return bad("member %d has no src", i)
		}
		if err := checkMemberWindow(i, m.From, m.To); err != nil {
			return nil, nil, err
		}
		refs[i] = m.Src
		spans[i] = span{from: m.From, to: m.To}
	}
	return refs, spans, nil
}

// jobSpans converts the parsed windows for a timeline job's request, nil when
// no member is narrowed: a whole-file queue's job document stays byte-identical
// to a pre-window one, the same stability omitempty buys the stored timeline.
func jobSpans(spans []span) []jobs.MemberSpan {
	narrowed := false
	for _, sp := range spans {
		if sp.narrowed() {
			narrowed = true
			break
		}
	}
	if !narrowed {
		return nil
	}
	out := make([]jobs.MemberSpan, len(spans))
	for i, sp := range spans {
		out[i] = jobs.MemberSpan{From: sp.from, To: sp.to}
	}
	return out
}

// spansFromJob converts a job's member spans back to the mint's own, re-running
// checkMemberWindow: job.json is durable state a hand edit can reach, and a
// negative To must fail the job loudly rather than slide into SpanTrack's ToEnd.
// A non-empty list must match Srcs member for member, refused otherwise in the
// same loud voice. The titles precedent tolerates a length mismatch by design,
// and that is right for cosmetic titles and wrong for identity-bearing spans,
// where misalignment would window the wrong members.
func spansFromJob(members int, spans []jobs.MemberSpan) ([]span, error) {
	if len(spans) == 0 {
		return nil, nil
	}
	if len(spans) != members {
		return nil, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf(
			"timeline job carries %d spans for %d members; spans are index-aligned with srcs, all or none",
			len(spans), members))
	}
	out := make([]span, len(spans))
	for i, sp := range spans {
		if err := checkMemberWindow(i, sp.From, sp.To); err != nil {
			return nil, err
		}
		out[i] = span{from: sp.From, to: sp.To}
	}
	return out, nil
}

// mintTimeline resolves the references and mints. It is the job's entry
// point, which has only the references the request was created from; the
// handler has open handles already and calls mintTimelineFrom directly.
func (s *Server) mintTimeline(ctx context.Context, refs []source.Ref, spans []span, crossfadeSeconds float64, progress func(done, total int64)) (*jobs.Timeline, error) {
	srcs, err := s.resolveAll(ctx, refs)
	if err != nil {
		return nil, err
	}
	defer closeAll(srcs)
	return s.mintTimelineFrom(ctx, srcs, spans, crossfadeSeconds, progress)
}

// mintTimelineFrom probes and measures every member, then stores the timeline
// and reports what it named. The caller owns the handles; progress may be nil,
// and spans may be nil (every member its whole file) or index-aligned with
// srcs, already sanity-checked by checkMemberWindow.
//
// It is the one path both the fast handler and the job run through, so a
// timeline minted either way is the same timeline: the digest is a function
// of the members alone, and the duration and boundaries come from the same
// concatLayout the stream will later plan through (ConcatBoundaries here,
// ConcatTrack in the segment plan, one funnel).
//
// crossfadeSeconds shapes the reported duration and boundaries only. It is a
// rendering option, not part of the members that make the digest, so the store
// is untouched and two mints of one queue at different crossfades name one tl=;
// see timelineOptions. A client that mints with a crossfade must render with the
// same one, since the boundaries it reads back reflect the value passed here.
// A member's window is the opposite: it narrows the member's track before
// anything downstream reads it, and it joins the stored member and the digest,
// as declared (To 0 stays 0 rather than resolving to the measured end, so the
// mint stays pure of measurement and the same body names the same digest).
func (s *Server) mintTimelineFrom(ctx context.Context, srcs []*source.File, spans []span, crossfadeSeconds float64, progress func(done, total int64)) (*jobs.Timeline, error) {
	members := make([]timeline.Member, len(srcs))
	tracks := make([]container.Track, len(srcs))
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
		var sp span
		if spans != nil {
			sp = spans[i]
		}
		if track, err = narrowMemberTrack(i, track, sp); err != nil {
			return nil, err
		}
		tracks[i] = track
		members[i] = timeline.Member{Src: source.Ref(f.Ref), ID: f.ID.String(), From: sp.from, To: sp.to}
		if progress != nil {
			progress(int64(i+1), int64(len(srcs)))
		}
	}
	// The wire spells the crossfade in seconds; convert it on the measured
	// members, whose formats fix the envelope rate the blend is counted on. A
	// crossfade too long for the shortest member (or the pool buffer) is refused
	// by ConcatBoundaries below, which is checkCrossfade's 400 on the sync path
	// and a failed job on the async one.
	crossfade, err := waxflow.CrossfadeSamples(tracks, crossfadeSeconds)
	if err != nil {
		return nil, err
	}
	// Planning the envelope now is what makes a mint mean something: a queue
	// whose members cannot be concatenated (one shorter than its crossfade,
	// say) fails here rather than at the first segment request. Members laid out
	// for other speakers than each other's are a render's to refuse, since an
	// output that folds each on its own joins them. The boundaries fall out of
	// the same walk, so the response can report where each member lands with no
	// extra measurement.
	boundaries, env, err := waxflow.ConcatBoundaries(tracks, s.timelineOptions(crossfade))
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
// since the measure's ceiling is past the last one). A fragmented MP4 joined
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

// resolveAll resolves every reference, closing what it opened if any fails.
func (s *Server) resolveAll(ctx context.Context, refs []source.Ref) ([]*source.File, error) {
	srcs := make([]*source.File, 0, len(refs))
	for _, ref := range refs {
		f, err := s.resolver.Resolve(ctx, string(ref))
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
