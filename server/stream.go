package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/dsp/gain"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/cache"
	"github.com/colespringer/waxflow/internal/hls"
	"github.com/colespringer/waxflow/source"
	"github.com/colespringer/waxflow/waxerr"
)

// handleStream serves GET/HEAD /stream: auth, parameter parsing, source
// identity, then the decision ladder: direct play, transmux, transcode, all
// via the cache. A tl URL serves a minted timeline instead.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	reqStart := time.Now()
	s.applyCORS(w, r)

	q := r.URL.Query()
	sigAuthed, err := s.playbackAuth(r, q)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if q.Has("tl") {
		s.serveTimelineStream(w, r, q, sigAuthed, reqStart)
		return
	}
	req, err := s.prepareSource(r.Context(), q, sigAuthed)
	if err != nil {
		s.writeError(w, err)
		return
	}
	defer req.Close()

	// Ladder rung 1: the source already satisfies the request, so serve
	// the original bytes: zero CPU, full range support.
	if directPlayable(req) {
		s.serveDirect(w, r, req, reqStart)
		return
	}
	if err := s.planTranscode(r.Context(), req); err != nil {
		s.writeError(w, err)
		return
	}
	plan := req.plan

	key := s.newKey("stream", rungName(req.rung()), identityString(req.p.src, req.src.ID), req.canonical, plan.Versions)
	meta := cache.Meta{
		Ref:      source.Ref(req.p.src).Text(),
		Identity: req.src.ID.String(),
		Params:   req.canonical,
		// The entry's payload is named out.<Ext>, and the output table answers
		// what file form these bytes are; the plan's container name only ever
		// coincided with one. An operator copying out.progressive from the
		// cache to play it has the same problem the download did. Entries
		// carry their own Ext in meta.json, so a name written before this
		// still resolves to itself.
		Ext:         waxflow.OutputExt(req.opts.Format, req.opts.Container),
		ContentType: plan.MediaType,
		Samples:     plan.Samples,
		Rate:        plan.Format.Rate,
	}
	s.serveViaCache(w, r, key, meta, plan, s.sourcePipeline(req), reqStart)
}

// serveViaCache serves a planned transcode through the cache: the complete
// entry under key when there is one, else a live read of the entry in flight,
// starting p under a live slot to fill it when nothing is.
func (s *Server) serveViaCache(w http.ResponseWriter, r *http.Request, key cache.Key, meta cache.Meta,
	plan *waxflow.TranscodePlan, p pipeline, reqStart time.Time) {
	// HEAD never spawns a pipeline: headers come from the plan, or from
	// cache metadata when the entry is already complete.
	if r.Method == http.MethodHead {
		if c := s.store.Lookup(key); c != nil {
			s.serveCached(w, r, c, key, reqStart)
			return
		}
		s.liveHeaders(w, plan)
		w.WriteHeader(http.StatusOK)
		return
	}

	for range 3 {
		// Fast path: complete entry, own descriptor, full range support.
		// Lookup owns all hit/miss accounting (store counters feed both
		// /cache/stats and /metrics), so no separate bookkeeping here.
		if c := s.store.Lookup(key); c != nil {
			s.serveCached(w, r, c, key, reqStart)
			return
		}
		// Not cached, so the response would be a live transcode. Range
		// policy (RFC 9110 permission to ignore): Safari and AVPlayer
		// attach "bytes=0-" to essentially every media request, so that
		// gets the plain 200 full stream; a nonzero offset cannot be
		// honored live and gets 416 plus a hint, before any pipeline
		// spawns. No Content-Range rides along: RFC 9110's
		// unsatisfied-range form is "*/" complete-length with digits
		// required, and a live transcode has no complete length to state.
		if rng := r.Header.Get("Range"); rng != "" && !isZeroRange(rng) {
			w.Header().Set("Accept-Ranges", "none")
			s.writeEnvelope(w, http.StatusRequestedRangeNotSatisfiable, waxerr.CodeInvalidRequest,
				"live transcodes are not byte-addressable; seek with t= seconds (or HLS, once available)")
			return
		}
		// The flight result is the in-flight entry to attach to, or nil
		// meaning the entry completed and the caller should re-run its
		// own Lookup (each request needs its own file descriptor;
		// sharing one across responses would race on Seek).
		entry, err := s.fl.Do(string(key), func() (*cache.Entry, error) {
			if e := s.store.InFlight(key); e != nil {
				return e, nil
			}
			if s.store.Contains(key) {
				return nil, nil // raced a completion; the caller re-looks-up
			}
			release, ok := s.pools.AcquireLive()
			if !ok {
				s.met.AdmissionRejects.Add(1)
				return nil, waxerr.New(waxerr.CodeOverloaded, "live transcode slots are full")
			}
			// The slot must not leak if anything below panics before the
			// pipeline goroutine takes ownership of release.
			armed := false
			defer func() {
				if !armed {
					release()
				}
			}()
			entry, err := s.store.Begin(key, meta)
			if err != nil {
				// Cache volume unusable from the start: ring-fed
				// client-only streaming, never a dead request.
				s.log.Warn("cache unavailable, session is ring-fed", "key", key, "err", err)
				s.met.Degradations.Add(1)
				entry = cache.NewMemEntry(s.cfg.RingBytes, meta)
			}
			s.startPipeline(s.baseCtx, entry, p, release, false)
			armed = true
			return entry, nil
		})
		if err != nil {
			s.writeError(w, err)
			return
		}
		if entry == nil {
			continue // completed under us: re-run the Lookup
		}
		if gate := s.hooks.afterFlight; gate != nil {
			gate()
		}
		reader, err := entry.NewReader()
		if err != nil {
			// The entry died between Do and attach. A pipeline failure
			// carries the real error (a source deleted or changed under
			// us): surface it instead of respawning doomed pipelines. An
			// abandoned one only lost its readers, so this request starts
			// the encode afresh.
			if ferr := entry.Err(); ferr != nil && !errors.Is(ferr, cache.ErrAbandoned) {
				s.writeError(w, ferr)
				return
			}
			continue // released, abandoned, or unjoinable after completion: retry
		}
		s.serveLive(w, r, reader, plan, true, reqStart)
		return
	}
	s.writeError(w, waxerr.New(waxerr.CodeInternal, "stream slot flapping"))
}

// rung names which step of the decision ladder a pipeline runs, so the run
// executes the bytes the plan chose and the cache key was computed for. Direct
// play never reaches a pipeline, so it has no member here: only the three rungs
// that spawn one do.
type rung int

const (
	rungTranscode rung = iota // rung 3: decode, DSP, encode.
	rungRemux                 // rung 2: rewrite the container around the source's packets.
	rungCut                   // between the two: move a span of the source's packets.
)

// rung reports which ladder rung planTranscode chose for this request. It reads
// the two plan pointers the shared back half set, so the pipeline cannot drift
// from the plan the cache key and response headers were built from.
func (req *streamRequest) rung() rung { return rungOf(req.remux != nil, req.cut != nil) }

// rungOf is the rung a plan took, from which of its two copy plans is set. A
// plan holds at most one.
func rungOf(remux, cut bool) rung {
	switch {
	case remux:
		return rungRemux
	case cut:
		return rungCut
	default:
		return rungTranscode
	}
}

// pipeline is one run to start into a cache entry: run writes the stream to
// dst and returns a non-nil result whenever its error is nil, and ref and rung
// name it in the log lines.
type pipeline struct {
	ref  string
	rung rung
	run  func(ctx context.Context, dst io.Writer) (*waxflow.TranscodeResult, error)
}

// sourcePipeline is the run that serves a planned single-source request. It
// captures values, never req.src: the run outlives the request's handle.
func (s *Server) sourcePipeline(req *streamRequest) pipeline {
	ref, id, hint := req.p.src, req.src.ID, req.src.Ext
	opts, tags, sp, r, cut, track := req.opts, req.tags, req.p.span, req.rung(), req.cut, req.track
	return pipeline{ref: ref, rung: r, run: func(ctx context.Context, dst io.Writer) (*waxflow.TranscodeResult, error) {
		// The pipeline owns its own source handle; the request's closes
		// with the handler.
		src, err := s.resolver.Resolve(ctx, ref)
		if err != nil {
			return nil, err
		}
		defer src.Close()
		if src.ID != id {
			return nil, waxerr.New(waxerr.CodeSourceChanged, "source changed while starting the pipeline")
		}
		return s.transcodeSpan(ctx, src, hint, dst, opts, tags, sp, r, cut, track)
	}}
}

// startPipeline runs p into entry on its own goroutine. Live pipelines pass
// the server's base context, not the request's: a client leaving does not end
// an encode another may join, and the entry abandons it once every reader has
// been gone for LiveIdleGrace. Sync one-shots pass their request context to
// die with it.
func (s *Server) startPipeline(ctx context.Context, entry *cache.Entry, p pipeline, release func(), sync bool) {
	if !s.startWork() {
		// No writer runs, so failing the entry here keeps it single-writer.
		entry.Fail(waxerr.New(waxerr.CodeOverloaded, "the daemon is shutting down"))
		release()
		return
	}
	if sync {
		s.met.SessionsSync.Add(1)
	} else {
		s.met.SessionsLive.Add(1)
	}
	s.met.SessionsActive.Add(1)
	// An abandon gives the slot back and stops the run at once, even a run
	// stalled where it cannot see the stop.
	ctx, cancel := context.WithCancelCause(ctx)
	entry.OnAbandon(func() {
		release()
		cancel(cache.ErrAbandoned)
	})
	go func() {
		defer s.wg.Done()
		// The slot goes back before the session stops counting, so no active
		// sessions means a free slot.
		defer s.met.SessionsActive.Add(-1)
		defer release()
		defer cancel(nil)

		var dst io.Writer = entry
		if wrap := s.hooks.pipelineDst; wrap != nil {
			dst = wrap(entry)
		}
		res, err := p.run(ctx, dst)
		if err == nil {
			err = entry.Complete(res.Samples)
		}
		switch {
		case errors.Is(entry.Err(), cache.ErrAbandoned):
			// The entry's word, whatever the run surfaced on its way out.
			entry.Fail(cache.ErrAbandoned)
			if !sync {
				s.met.AbandonedLive.Add(1)
			}
			s.log.Info("pipeline abandoned", "src", source.Ref(p.ref), "rung", rungName(p.rung), "err", err)
		case err != nil:
			level, why := stopReason(ctx, err)
			s.log.Log(ctx, level, "pipeline "+why, "src", source.Ref(p.ref), "rung", rungName(p.rung), "err", err)
			entry.Fail(err)
		default:
			// After Complete: promotion failures (rename, meta write) also
			// degrade, and they must count too.
			if entry.FileBacked() && entry.Degraded() {
				s.met.Degradations.Add(1)
			}
			s.log.Debug("pipeline finished", "src", source.Ref(p.ref), "rung", rungName(p.rung),
				"samples", res.Samples, "clipped", res.ClippedSamples, "truePeak", res.TruePeak,
				"degraded", entry.Degraded())
		}
	}()
}

// stopReason grades why a pipeline or variant worker stopped, for its log
// line: a run nobody was left to read, or one that was canceled, is routine.
// ctx is the run's own. A progressive pipeline asks its entry whether it was
// abandoned first.
func stopReason(ctx context.Context, err error) (slog.Level, string) {
	switch {
	case errors.Is(context.Cause(ctx), hls.ErrIdle):
		return slog.LevelInfo, "abandoned"
	case ctx.Err() != nil || waxerr.CodeOf(err) == waxerr.CodeCanceled:
		return slog.LevelDebug, "canceled"
	default:
		return slog.LevelWarn, "failed"
	}
}

// rungName spells the decision ladder's rung for a log line, so a session can
// be filtered by which one served it. Direct play never reaches a pipeline (it
// serves the file straight from the handler), so only the three that do are
// named here; waxflow_direct_play_total counts the other.
func rungName(r rung) string {
	switch r {
	case rungRemux:
		return "remux"
	case rungCut:
		return "cut"
	default:
		return "transcode"
	}
}

// transcodeSpan runs the request's chosen rung, bounding the source to the
// request's span when it has one.
//
// r selects the ladder rung the plan already decided: it is passed rather than
// re-derived so the bytes served are the ones the cache key and the response
// headers were computed for. A remux never has a span (rung 2 declines them,
// since cutting at an arbitrary sample means cutting mid-packet); the cut always
// has one (it is the span's own rung); a plain transcode may have either.
//
// A request with no span takes Engine.Transcode untouched, which is not
// merely an optimization: it keeps every existing progressive stream on the
// exact path it has always taken, so nothing about the common case depends
// on the span machinery being right.
//
// A spanned transcode opens the stream itself so it can wrap the Media, since
// Transcode's convenience of opening and closing internally is the one
// thing a wrapper cannot borrow. The slice owns the Media and closes it,
// which is why only the slice is deferred here.
//
// opts.FromSample stays the seek, and it is now the seek within the span:
// the sliced Media addresses from 0 at the span's start, so the same
// arithmetic that served t= on a whole file serves t= inside a virtual
// track with no special case.
func (s *Server) transcodeSpan(ctx context.Context, src *source.File, hint string, dst io.Writer,
	opts waxflow.TranscodeOptions, tags []container.Tag, sp span, r rung, cut *waxflow.CutPlan,
	planned container.Track) (*waxflow.TranscodeResult, error) {
	run := waxflow.WithTags(tags)
	switch r {
	case rungRemux:
		// planned is the track the remux was planned from, measured where
		// the plan needed a measure, so the run walks no file for it.
		s.met.Remuxes.Add(1)
		return s.eng.Remux(ctx, src, hint, dst, opts, run, waxflow.WithMeasured(planned))
	case rungCut:
		// The single-window progressive cut: the span is one [from, to) range,
		// so the run is always one Span. The plan carries the grid and measured
		// track it was computed from, so the boundaries the run snaps to and the
		// length its init segment writes are the keyed ones.
		s.met.Cuts.Add(1)
		return s.eng.CutStream(ctx, src, hint, dst, opts,
			[]waxflow.Span{{From: sp.from, To: sp.end()}}, cut.Grid, cut.Source, run)
	}
	if !sp.narrowed() {
		// The plan's measure is not pushed onto the run here, and the asymmetry
		// with the spanned branch below is the whole of why: there the measure
		// feeds waxflow.Slice, which bounds delivery to it, and here nothing
		// would. waxflow.MeasuredMedia only changes what a media *declares*, so
		// on its own it turns the projection into a promise only the read can
		// keep: a measure that missed the decode by a sample would be written
		// into a header it cannot patch and die at End, after the 200 and the
		// first bytes have gone out, with the cache entry permanently failed.
		// The measure agrees with the decode, whether it decodes the source
		// or, for WMA v1/v2, counts frames from the packet headers
		// (sine-s16.wma measures and decodes 22528), but nothing here rests
		// on that.
		//
		// So an unspanned run reads what the file holds and projects from the
		// media's own declaration, as it always did. The cost is that an
		// advisory source's streamed output carries a placeholder size rather
		// than an exact one; X-Content-Duration still advertises the measure,
		// and the body still holds what the source holds.
		return s.eng.Transcode(ctx, src, hint, dst, opts, run)
	}
	// The plan validated the window against the measured total (prepareSource
	// measures on the span branch), so the run slices against the same number
	// rather than the freshly opened header's advisory one (waxflow.SliceMeasured).
	// A memo hit rather than a second walk, exactly as the cut planner's
	// trackFor is.
	track, err := s.trackFor(ctx, src, true)
	if err != nil {
		return nil, err
	}
	med, err := s.eng.OpenStream(src, hint)
	if err != nil {
		return nil, err
	}
	sl, err := waxflow.SliceMeasured(ctx, med, track, sp.from, sp.end())
	if err != nil {
		return nil, err
	}
	defer sl.Close()
	return s.eng.TranscodeMedia(ctx, sl, dst, opts, run)
}

// serveDirect is ladder rung 1: the original bytes with full range
// support, strong identity ETag, and conditional-request handling via
// http.ServeContent.
func (s *Server) serveDirect(w http.ResponseWriter, r *http.Request, req *streamRequest, reqStart time.Time) {
	s.met.DirectPlays.Add(1)
	w.Header().Set("Content-Type", format.MediaTypeFor(req.info.Container))
	w.Header().Set("ETag", `"`+s.directETag("stream", req.src)+`"`)
	setDurationHeader(w, req.track.Samples, req.track.Fmt.Rate)
	s.met.TTFB.Observe(time.Since(reqStart).Seconds())
	http.ServeContent(w, r, "", req.src.ModTime(), req.src.ReadSeeker())
}

// serveCached serves a completed cache entry: real Content-Length, full
// RFC 7233 ranges, strong ETag (the cache key), If-None-Match for free.
func (s *Server) serveCached(w http.ResponseWriter, r *http.Request, c *cache.Cached, key cache.Key, reqStart time.Time) {
	defer c.File.Close()
	w.Header().Set("Content-Type", c.Meta.ContentType)
	w.Header().Set("ETag", `"`+string(key)+`"`)
	setDurationHeader(w, c.Meta.Samples, c.Meta.Rate)
	s.met.TTFB.Observe(time.Since(reqStart).Seconds())
	http.ServeContent(w, r, "", c.ModTime, c.File)
}

// liveHeaders are the transcode-shape response headers: chunked, not
// byte-addressable, with duration and size hints for players.
func (s *Server) liveHeaders(w http.ResponseWriter, plan *waxflow.TranscodePlan) {
	h := w.Header()
	h.Set("Content-Type", plan.MediaType)
	h.Set("Accept-Ranges", "none")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // reverse proxies must not buffer TTFA away
	setDurationHeader(w, plan.Samples, plan.Format.Rate)
	if plan.EstimatedBytes >= 0 {
		h.Set("X-Estimated-Content-Length", fmt.Sprint(plan.EstimatedBytes))
	}
}

// serveLive streams a read-behind reader: burst-then-pace delivery (when
// paced), per-chunk write deadlines, first flush at the first mux write.
// The status line waits for the priming read, so a pipeline that fails
// before producing a byte yields its real error code instead of a
// truncated 200.
func (s *Server) serveLive(w http.ResponseWriter, r *http.Request, reader *cache.Reader, plan *waxflow.TranscodePlan, paced bool, reqStart time.Time) {
	defer reader.Close()

	// A client that disconnects mid-read must unblock the reader; the
	// pipeline runs on unless the idle grace passes with nobody reading.
	stop := context.AfterFunc(r.Context(), func() { reader.Close() })
	defer stop()

	buf := make([]byte, 64<<10)
	n, err := reader.Read(buf)
	if n == 0 && err != nil && err != io.EOF {
		if r.Context().Err() != nil {
			return // client gone before the first byte
		}
		s.writeError(w, err)
		return
	}

	s.liveHeaders(w, plan)
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	// Bytes per second: PCM derives it from the per-sample byte cost, a
	// compressed CBR stream (MP3) from its fixed bit rate. Without this
	// fallback the primary streaming format would never be paced.
	byteRate := float64(plan.BytesPerFrame * plan.Format.Rate)
	if byteRate == 0 && plan.BitRate > 0 {
		byteRate = float64(plan.BitRate) / 8
	}
	if !paced {
		byteRate = 0 // disables pace() below
	}
	burstBytes := int64(s.cfg.PaceBurst.Seconds() * byteRate)
	start := time.Now()
	var sent int64
	first := true

	for {
		if n > 0 {
			if first {
				s.met.TTFB.Observe(time.Since(reqStart).Seconds())
				first = false
			}
			rc.SetWriteDeadline(time.Now().Add(writeStallTimeout))
			if _, werr := w.Write(buf[:n]); werr != nil {
				// Said as the read side says it: a client found gone by a write
				// left just the same.
				if errors.Is(werr, os.ErrDeadlineExceeded) {
					s.log.Debug("client stalled past the write deadline", "err", werr)
				} else {
					s.log.Debug("client left mid-stream", "err", werr)
				}
				return
			}
			rc.Flush()
			sent += int64(n)
			s.pace(r.Context(), sent, burstBytes, byteRate, start)
		}
		switch {
		case err == io.EOF:
			return
		case err != nil:
			// Headers are long gone; the truncated body is the signal. Only the
			// request's AfterFunc closes the reader mid-loop, so a done context
			// means the client left.
			if r.Context().Err() != nil {
				s.log.Debug("client left mid-stream", "err", err)
				return
			}
			s.log.Warn("live stream truncated", "err", err)
			return
		}
		n, err = reader.Read(buf)
	}
}

// pace enforces burst-then-cap delivery: protects limited home uplinks
// from track-skippers pulling whole files into client buffers. Factor 0
// disables.
func (s *Server) pace(ctx context.Context, sent, burstBytes int64, byteRate float64, start time.Time) {
	factor := s.cfg.PaceFactor
	if factor <= 0 || byteRate <= 0 || sent <= burstBytes {
		return
	}
	target := time.Duration(float64(sent-burstBytes) / (byteRate * factor) * float64(time.Second))
	sleep := target - time.Since(start)
	if sleep <= 0 {
		return
	}
	t := time.NewTimer(sleep)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// idxCache adapts the sidecar store to waxflow.IndexCache: blobs key by
// source identity (ADR-0003: ref plus size plus mtimeNS), so an edited
// file misses and its stale index ages out of the store.
type idxCache struct {
	store *cache.IdxStore
}

func (c *idxCache) Load(src container.Source) []byte {
	f, ok := src.(*source.File)
	if !ok {
		return nil // uploads and test sources: nothing durable to key on
	}
	return c.store.Load(identityString(f.Ref, f.ID))
}

func (c *idxCache) Save(src container.Source, blob []byte) {
	f, ok := src.(*source.File)
	if !ok {
		return
	}
	c.store.Save(identityString(f.Ref, f.ID), blob)
}

func (c *idxCache) Drop(src container.Source) {
	f, ok := src.(*source.File)
	if !ok {
		return
	}
	c.store.Drop(identityString(f.Ref, f.ID))
}

// queryRulesOutDirectPlay reports whether the query alone asks for bytes the
// source cannot hold whatever it is, so the original file is never the answer.
// The sign reads it too, to refuse before resolving what playback would.
func queryRulesOutDirectPlay(p *streamParams) bool {
	switch {
	case p.span.narrowed():
		// A span is the same statement as t=: the request is for a stream
		// whose timeline is not the file's. Note this cannot be folded into
		// directPlayable's t= check, and the trap is the same asymmetry the
		// dynamics clause below exists for: a span that only trims the end
		// leaves from at 0, so it would pass every other clause and
		// direct-play the whole file, delivering the entire rip for a
		// request that asked for one track of it.
		return true
	case p.shape.Knobs() || p.q != "":
		// An encoder knob, or q naming one, asks for a specific encode, so
		// the original bytes are never the answer. Falling through also lets
		// the knob refusal fire on a format that does not take it, where
		// direct play would serve the source with the knob ignored.
		return true
	case p.shape.Container != "":
		// A container override names a wrapper other than the one the format
		// delivers by default, and direct play delivers the file in the wrapper
		// it already has, so an override is always a request for bytes this rung
		// does not hold. It cannot be folded into directPlayable's format
		// clause: that one matches an output format name against the *input*
		// container's name, and the two namespaces meet only where the source
		// already is what was asked for, which says nothing about the
		// wrapper. Without this
		// clause, format=flac&container=mka on a FLAC source direct-played the
		// native .flac file and ignored the override entirely. Rung 2 is what
		// honors an override without re-encoding.
		return true
	case p.dynamics != gain.PresetOff:
		// Note the asymmetry with the gain check in directPlayable, which is
		// what makes this easy to miss: gain=track on an untagged file
		// resolves to 0 dB and direct-plays correctly, because 0 dB is a
		// genuine no-op. A dynamics preset has no no-op state. Without this
		// clause a dynamics=voice request on a format-matching source would
		// serve the original bytes with no compression at all.
		return true
	}
	return false
}

// directPlayable decides ladder rung 1: the source itself satisfies the
// request (codec allowed, bitrate under the cap, container acceptable)
// and no parameter transforms audio.
//
// The format= comparison deliberately bridges two namespaces: the value
// names an output format for transcodes, but here it is matched against
// the input container so an explicit format= short-circuits to the
// original bytes whenever the source already complies, including for
// containers no encoder writes yet (format=flac on a FLAC source).
func directPlayable(req *streamRequest) bool {
	p, track := req.p, req.track
	switch {
	case req.from > 0:
		return false // t= means a transcode timeline
	case queryRulesOutDirectPlay(p):
		return false
	case p.shape.Format != "auto" && p.shape.Format != req.info.Container:
		return false
	case !playableAsIs(track.Codec, req.info.Container):
		// A coding no general-purpose player reads out of this container.
		// Shipping the original bytes reads as a broken file rather than as
		// a refusal, and the transcode rung serves the same audio in a form
		// that plays.
		return false
	case track.FreeFormat:
		// Frames that state no bit rate: ffmpeg's decoder and browsers refuse
		// them, bare or wrapped, so the bytes would play as a broken file. The
		// open sees them at the head; behind frames of stated rates only a
		// walk does, which this rung does not wait for (prepareSource).
		return false
	case p.shape.Rate != 0 && p.shape.Rate != track.Fmt.Rate:
		return false
	case p.shape.Channels != 0 && p.shape.Channels != track.Fmt.Channels:
		return false
	case p.shape.Bits != 0 && (track.Fmt.Type != audio.Int || p.shape.Bits != track.Fmt.BitDepth):
		return false
	case req.gainDB != 0:
		return false
	}
	if p.maxBitRate > 0 {
		if track.Samples <= 0 {
			return false // unverifiable cap: fall through to the encoder check
		}
		// Whole-file bytes over duration, deliberately including tags and
		// embedded art: direct play ships the entire file, so the wire
		// cost the cap protects (a limited mobile uplink) is exactly
		// this, not the audio-only bitrate.
		dur := float64(track.Samples) / float64(track.Fmt.Rate)
		if float64(req.src.ID.Size)*8/dur > float64(p.maxBitRate)*1000 {
			return false
		}
	}
	return true
}

// playableAsIs reports whether a general-purpose player, handed this file as
// it stands, decodes the audio in it. Two things land here: a codec this tree
// reads and does not write, since a codec nothing writes is one nothing else
// expects to meet, and a codec inside a wrapper whose readers only ever
// carried PCM.
func playableAsIs(id codec.ID, containerName string) bool {
	switch id {
	case codec.ALaw, codec.MuLaw, codec.IMAADPCM, codec.MSADPCM:
		// G.711 and the two ADPCM families, in whichever of the three
		// containers carries them: no general-purpose player decodes any of
		// them anywhere. Keyed on the codec and not on the container, which
		// is what the first version of this got wrong: the driver table names
		// one container "mp4" for both .mp4 and .mov, so a container test
		// that listed wav and aiff never fired for the .mov spelling of
		// exactly these four codecs.
		return false
	case codec.MP3:
		// The other half of the same rule, and it needs the container,
		// because MP3 is the one codec here whose answer differs by wrapper:
		// bare and in an MP4 it is what every player expects, and inside a
		// WAV or an AIFF-C it is a payload their demuxers decode PCM out of.
		// A browser handed one plays silence or nothing at all.
		return containerName != "wav" && containerName != "aiff"
	}
	return true
}

// checkIdentity enforces ADR-0003 source identity: a signed URL must
// carry id and it must match the resolved file; a key-authed request may
// pin identity voluntarily. Identity pinning is orthogonal to auth: it
// guards which bytes are served, not who may ask, so a keyed request
// carrying id still gets 410 when the file changed. That is the contract
// the id parameter exists for; drop id to opt out. An empty id is refused,
// so a client that lost its pin does not get unpinned bytes.
func checkIdentity(p *streamParams, sigAuthed bool, f *source.File) error {
	if p.identity == "" {
		switch {
		case sigAuthed:
			return waxerr.New(waxerr.CodeSignatureInvalid, "signed URLs must carry the id parameter")
		case p.pinned:
			return waxerr.New(waxerr.CodeInvalidRequest,
				"id is present but empty; omit it to serve the source as it is now")
		}
		return nil
	}
	want, err := source.ParseIdentity(p.identity)
	if err != nil {
		return err
	}
	if want != f.ID {
		return waxerr.New(waxerr.CodeSourceChanged,
			"the source changed since this URL was minted; request a fresh one")
	}
	return nil
}

// directETag derives the strong ETag for original bytes from the source
// identity (ADR-0003: identity is what pins bytes). surface names the caller
// to a test watching keys.
func (s *Server) directETag(surface string, f *source.File) string {
	// "direct" twice: the rung, which has no member in rung because no
	// pipeline runs it, and the parameters, of which original bytes have none.
	sum := s.newKey(surface, "direct", identityString(f.Ref, f.ID), "direct", nil)
	return string(sum[:32])
}

func setDurationHeader(w http.ResponseWriter, samples int64, rate int) {
	if d := DurationSeconds(samples, rate); d >= 0 {
		w.Header().Set("X-Content-Duration", fmt.Sprintf("%.3f", d))
	}
}

// isZeroRange reports whether a Range header is exactly the harmless
// whole-resource form "bytes=0-".
func isZeroRange(rng string) bool {
	return strings.TrimSpace(rng) == "bytes=0-"
}
