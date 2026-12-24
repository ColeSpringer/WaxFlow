package format

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// media wires a demuxer and decoder behind the Media interface. It owns
// position authority: every delivered chunk is stamped with its
// source-timeline position, and seeks pre-roll from the demuxer's sync
// point so landing is sample-exact.
//
// Decoded frames flow straight into the active ReadChunk destination;
// only overflow past its capacity (and pre-roll output) is staged in the
// carry buffer, so the common aligned path copies each sample once.
//
// End-of-stream is compared with == against the bare io.EOF sentinel,
// per the Demuxer contract: an errors.Is match would also accept a
// wrapped I/O failure whose chain happens to contain io.EOF, silently
// truncating the stream.
type media struct {
	info    *Info
	demux   container.Demuxer
	seeker  container.Seeker // nil when the demuxer cannot seek
	walker  container.Walker // nil when the demuxer defers no walk
	track   container.Track
	decoder codec.Decoder

	stashFn  func(*audio.Buffer) error // m.stash bound once, decoder emit target
	sink     *audio.Buffer             // active ReadChunk destination; nil during pre-roll
	carry    *audio.Buffer             // overflow frames not yet delivered
	carryOff int                       // frames of carry already consumed
	pos      int64                     // source-timeline position of the next frame out
	discont  bool                      // stamp the next chunk as a discontinuity
	// landed is where the decode last landed, on the raw timeline, and step
	// is the run-up a landing earlier adds when that decode needs state from
	// before it: the seek's own run-up, doubled at each try.
	landed, step int64
	// hole records that the decode passed a hole in the stream since its last
	// landing. State a decode needs from before a hole is lost to it, so no
	// earlier landing carries it and none is tried.
	hole bool
	// held is the packet after a hole, its Lost what silence the hole still
	// owes before it (container.Packet.Lost). It has no data where the hole is a
	// packet the decoder refused (lose), which it is where decodes says that a
	// packet of the stream has decoded. refused counts the packets refused in a row,
	// and strict is the open's: it takes no refusal for a hole.
	held    *container.Packet
	decodes bool
	refused int
	strict  bool
	// head is the raw position of the next frame the decode emits, and fills
	// are the runs of that timeline emitted as a hole's silence which no read
	// has delivered yet, in order. lost is what reads did deliver of them
	// (Info.Lost): a run is counted where a chunk carries it out, so silence
	// a pre-roll discards or the raw-end cap cuts is never in it.
	head   int64
	fills  []fillRun
	lost   int64
	eof    bool
	closed bool

	// Gapless trims (Track.Delay/Padding): the delivered timeline is the
	// trimmed one, so sample 0 is the first real sample and Track.Samples
	// is the length. delay is the raw samples to cut off the front (skip
	// counts down what is still owed); rawEnd caps the raw decoder
	// timeline where the padding starts, -1 when the length is unknown.
	delay  int64
	skip   int64
	rawEnd int64

	// conv converts the samples of a chained stream whose format is not
	// the track's to the track's (container.Packet.Config), nil while the
	// stream read is in the track's format. own collects a packet's samples
	// in the stream's format for it.
	conv  *conformer
	own   *audio.Buffer
	ownFn func(*audio.Buffer) error
}

func newMedia(info *Info, demux container.Demuxer, strict bool) (Media, error) {
	if len(info.Tracks) == 0 {
		return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: no audio tracks")
	}
	track := info.Default()
	dec, err := newDecoder(track)
	if err != nil {
		return nil, err
	}
	m := &media{info: info, demux: demux, track: track, decoder: dec, strict: strict,
		delay: track.Delay, skip: track.Delay, rawEnd: rawEndFor(track)}
	m.stashFn, m.ownFn = m.stash, m.collect
	if s, ok := demux.(container.Seeker); ok {
		m.seeker = s
	}
	if w, ok := demux.(container.Walker); ok {
		m.walker = w
	}
	// Only an open that keeps a persistable index yields a Media that
	// advertises container.Indexer, so a type assertion is an honest
	// capability gate: consumers skip sidecar work for a file that would only
	// ever answer nil. Some formats keep one per FILE rather than per format,
	// which Go's method sets cannot say, so the demuxer answers KeepsIndex
	// for the file it opened: a WAV or an AIFF-C of PCM, and a WMA Pro, Voice
	// or Lossless track, advertise nothing. A consumer that needs to know
	// whether the walk is expensive reads Track.SamplesExact beside this (see
	// the daemon's timelineNeedsJob), since a payload that states its own
	// length from its byte count is exactly the one with no index.
	if ix, ok := demux.(container.Indexer); ok && ix.KeepsIndex() {
		return &indexableMedia{media: m, ix: ix}, nil
	}
	return m, nil
}

// rawEndFor is where the raw decoder timeline is capped for a track, -1 for
// one that is not capped at all.
//
// The cap engages only when the container signaled trims, or when the length
// is authoritative (SamplesExact): a total nothing checked, in a format that
// signals no trims, stays a tolerated oddity rather than a truncation. FLAC
// and WavPack no longer reach that arm, since their opens verify the declared
// total against the payload in both directions; an MP3's Xing count and an
// mp4's sample table still do.
//
// SamplesAdvisory vetoes it outright, and that is not redundant with the
// clause above: a Matroska track whose Opus CodecDelay sets Delay but whose
// length fell back to the millisecond Info Duration satisfies Delay > 0 while
// carrying a rounded total, and capping the decode there would clip the tail
// by whatever the rounding was worth.
func rawEndFor(track container.Track) int64 {
	if !track.SamplesAdvisory && (track.SamplesExact || track.Delay > 0 || track.Padding > 0) && track.Samples >= 0 {
		return track.Delay + track.Samples
	}
	return -1
}

// indexableMedia adds the demuxer's container.Indexer to the Media. The
// assertion keeps a method added to the interface from silently dropping the
// capability here.
var _ container.Indexer = (*indexableMedia)(nil)

type indexableMedia struct {
	*media
	ix container.Indexer
}

func (m *indexableMedia) KeepsIndex() bool              { return m.ix.KeepsIndex() }
func (m *indexableMedia) IndexSnapshot() []byte         { return m.ix.IndexSnapshot() }
func (m *indexableMedia) RestoreIndex(blob []byte) bool { return m.ix.RestoreIndex(blob) }

// Walk implements Walker: the demuxer's deferred walk, or nothing, and then
// the track this Media reports and decodes against is refreshed from it,
// which takes a length a demuxer with no walk settled at a read's end.
//
// A finished walk has measured the payload, and the measurement has to be
// observable where format.Walker says it is: without the refresh the media
// that walked keeps the open-time length and the caller has to reopen to see
// its own walk. Only the length fields move, and the free-format flag a walk
// can raise (Fmt and Delay are fixed at open), and the settled count is what
// delivery was already producing from these bytes, so a Walk taken mid-read
// cannot shift the position or the end: the cap only stops promising samples
// the packets never held, or is lifted where a read's end found the length
// not to hold.
func (m *media) Walk(ctx context.Context) error {
	if m.walker != nil {
		if err := m.walker.Walk(ctx); err != nil {
			return err
		}
	}
	m.adoptLength()
	return nil
}

// adoptLength copies the length the demuxer's walk settled onto this Media's
// track and Info.
func (m *media) adoptLength() {
	for _, t := range m.demux.Tracks() {
		if t.ID != m.track.ID {
			continue
		}
		// The length fields and the free-format flag, which is a structural
		// restatement of what a walk can settle rather than a comment about
		// it: Delay is already half spent (m.skip counts down against it) and
		// Fmt is what the decoder was built for, so adopting either mid-read
		// would move the delivered timeline under the caller.
		m.track.Samples = t.Samples
		m.track.Padding = t.Padding
		m.track.MidPadding, m.track.MidTrims = t.MidPadding, t.MidTrims
		m.track.TrimsUnread = t.TrimsUnread
		// A walk counts the streams chained on behind the first, which an
		// open that saw no more than one could not, says whether their widths
		// differ, and lists the streams joined in a file of any format.
		m.track.Chained, m.track.LinkWidthsDiffer, m.track.LinkWidthsKnown = t.Chained, t.LinkWidthsDiffer, t.LinkWidthsKnown
		m.track.Joined = container.JoinedOf(m.demux)
		m.track.SamplesExact = t.SamplesExact
		m.track.SamplesAdvisory = t.SamplesAdvisory
		// Frames of the free format the walk met behind the head, which no
		// delivery reads (container.Track.FreeFormat).
		m.track.FreeFormat = m.track.FreeFormat || t.FreeFormat
		m.rawEnd = rawEndFor(m.track)
		for i := range m.info.Tracks {
			if m.info.Tracks[i].ID == t.ID {
				m.info.Tracks[i] = m.track
			}
		}
		break
	}
}

// Walked implements Walker: the demuxer's own answer, and true when it defers
// no walk, which is the honest answer for a length confirmed at open. It is a
// question and moves nothing. A walk can finish without Walk (a seek or a
// read that counted to the end, a sidecar restored complete); Walk is still
// what puts the measurement on this Media, and costs nothing then.
func (m *media) Walked() bool {
	return m.walker == nil || m.walker.Walked()
}

// MixedWidth implements MixedWidth from the demuxer's own answer, which a
// chained Ogg file gives once a read or its walk has met a link of another
// width than its first; every other demuxer has none and answers false.
func (m *media) MixedWidth() bool {
	w, ok := m.demux.(MixedWidth)
	return ok && w.MixedWidth()
}

// MeasureSamples implements Measurer from the demuxer's container.Measurer.
func (m *media) MeasureSamples(ctx context.Context) (int64, bool, error) {
	ms, ok := m.demux.(container.Measurer)
	if !ok {
		return 0, false, nil
	}
	n, err := ms.MeasureSamples(ctx, m.track.ID)
	return n, err == nil && n >= 0, err
}

// Info returns the same *Info every time, with its live fields refreshed on
// each call: Warnings and Notes refolded from the demuxer, its counts of
// damage and truncation, and the fill this Media's reads delivered. A lazy
// walk finds damage where the read reaches it, so they are current as of the
// last read or seek (see Media). No change counter guards the refold. Info
// is asked a handful of times per open and never per chunk, and a length
// check would have a blind spot: flacn truncates and refills its list during
// its length walk and can land on the same length with different content.
func (m *media) Info() *Info {
	RefreshWarnings(m.info, m.demux)
	m.info.Lost = m.lost
	return m.info
}

func (m *media) Close() error {
	if m.closed {
		return nil
	}
	m.closed = true
	audio.Put(m.carry)
	m.carry = nil
	m.conv.release()
	audio.Put(m.own)
	m.conv, m.own = nil, nil
	if r, ok := m.decoder.(codec.Releaser); ok {
		r.Release()
	}
	// A demuxer that owns resources beyond the Source (the tests' HLS client
	// backs its concatenated media with a temp file it must delete) is closed
	// here, so closing the Media releases the whole chain. Most demuxers hold
	// nothing and do not implement io.Closer.
	if c, ok := m.demux.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// ReadChunk fills dst to capacity from the decoded stream.
func (m *media) ReadChunk(dst *audio.Buffer) error {
	if m.closed {
		return waxerr.New(waxerr.CodeInternal, "format: ReadChunk on closed media")
	}
	if dst.Fmt != m.track.Fmt {
		return waxerr.New(waxerr.CodeInvalidRequest,
			fmt.Sprintf("format: chunk buffer is %v, track is %v", dst.Fmt, m.track.Fmt))
	}
	if dst.Cap() == 0 {
		return waxerr.New(waxerr.CodeInvalidRequest, "format: zero-capacity chunk buffer")
	}
	// The front trim still owed (Track.Delay before the first read) is
	// decoded and discarded exactly like seek pre-roll.
	if m.skip > 0 && !m.eof {
		dropped, err := m.discard(m.skip)
		m.skip -= dropped // what a failed discard dropped is off the front trim too
		if err != nil {
			return err
		}
	}
	dst.N = 0
	m.copyOut(dst)
	for dst.N < dst.Cap() && !m.eof {
		err := m.fill(dst)
		if errors.Is(err, codec.ErrNeedsHistory) && !m.hole {
			// Past the target the decode met state from before its landing,
			// the way the pre-roll can. The samples delivered stand, and the
			// decode lands again before the next sample owed.
			err = m.reland(m.delay+m.pos+int64(dst.N), err)
			m.copyOut(dst)
		}
		if err != nil && err != io.EOF {
			m.unread(int64(dst.N))
			return err
		}
	}
	// The back trim (Track.Padding): frames past the raw end are the
	// encoder's flush, not audio.
	if m.rawEnd >= 0 {
		if allowed := m.rawEnd - m.delay - m.pos; int64(dst.N) >= allowed {
			dst.N = int(max(allowed, 0))
			m.eof = true
		}
	}
	if dst.N == 0 {
		return io.EOF
	}
	m.tally(m.delay+m.pos, m.delay+m.pos+int64(dst.N))
	dst.Pos = m.pos
	dst.Discont = m.discont
	m.discont = false
	m.pos += int64(dst.N)
	return nil
}

// unread keeps the fill count on the timeline a failed read leaves behind.
// The n frames the read had put in its chunk are gone with it, and the next
// chunk is stamped where this one would have been, so the raw positions after
// them close up: head and every fill still pending move down by n, and a fill
// that lay in the dropped frames goes with them. Without this a hole after
// the failure would be counted n frames late, or not at all at the end.
func (m *media) unread(n int64) {
	lo := m.delay + m.pos
	if m.head-int64(m.carryLen()) != lo+n {
		// A landing that failed part way left the decode somewhere the
		// stamps do not describe, so nothing pending can be placed.
		m.head, m.fills = lo+int64(m.carryLen()), m.fills[:0]
		return
	}
	closeUp := func(p int64) int64 { return min(p, max(p-n, lo)) }
	kept := m.fills[:0]
	for _, f := range m.fills {
		if from, to := closeUp(f.from), closeUp(f.to); to > from {
			kept = append(kept, fillRun{from, to})
		}
	}
	m.head, m.fills = m.head-n, kept
}

// fillRun is a run of the raw timeline, [from, to), emitted as silence.
type fillRun struct{ from, to int64 }

// tally counts the silence in the raw run [from, to), which a read just
// delivered, and forgets every fill the read has passed.
func (m *media) tally(from, to int64) {
	done := 0
	for i := range m.fills {
		f := &m.fills[i]
		if f.from >= to {
			break
		}
		m.lost += max(min(f.to, to)-max(f.from, from), 0)
		if f.to > to {
			f.from = to // the rest of it is still to come
			break
		}
		done++
	}
	m.fills = m.fills[done:]
}

// SeekSample repositions to target. The demuxer lands on a sync point at
// or before it; the remainder is decoded and discarded so the next chunk
// starts exactly at target (or at end of stream for past-the-end
// targets). When the stream's first sync point lies beyond the target
// (container.Seeker allows that landing), the returned position exceeds
// the target and is where the next chunk really starts. ctx bounds the walk
// a landing may run (container.Seeker).
func (m *media) SeekSample(ctx context.Context, target int64) (int64, error) {
	if m.closed {
		return 0, waxerr.New(waxerr.CodeInternal, "format: SeekSample on closed media")
	}
	if m.seeker == nil {
		return 0, waxerr.New(waxerr.CodeUnsupportedFormat, "format: source is not seekable")
	}
	if target < 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, "format: negative seek target")
	}
	// The demuxer speaks the raw decoder timeline; the trims map the
	// delivered (trimmed) target onto it.
	rawTarget := target + m.delay
	if m.rawEnd >= 0 {
		rawTarget = min(rawTarget, m.rawEnd)
	}
	m.step = 0
	pos, err := m.preroll(ctx, rawTarget, rawTarget)
	if err != nil {
		return 0, err
	}
	m.pos = max(pos-m.delay, 0)
	m.discont = true
	return m.pos, nil
}

// preroll lands the demuxer at or before at and decodes forward to rawTarget,
// returning where the next chunk starts. A decode that reports
// codec.ErrNeedsHistory met state from before its landing, which a landing
// earlier still carries: the run-up doubles and the decode starts again,
// until it succeeds, lands at the start, where the refusal is damage, or
// passes a hole, behind which the state is lost. Each try lands strictly
// earlier than the one before, so the search ends.
func (m *media) preroll(ctx context.Context, at, rawTarget int64) (int64, error) {
	for {
		landed, err := m.land(ctx, at)
		if err != nil {
			return 0, err
		}
		if m.step == 0 {
			m.step = max(rawTarget-landed, 1)
		}
		// Decode into the carry and discard up to the target, sample-exact.
		// A short discard means the target was past the end: the landing is
		// the stream's end.
		if rawTarget <= landed {
			return landed, nil
		}
		dropped, err := m.discard(rawTarget - landed)
		if errors.Is(err, codec.ErrNeedsHistory) && landed > 0 && !m.hole {
			m.step *= 2
			at = max(landed-m.step, 0)
			continue
		}
		if err != nil {
			return 0, err
		}
		return landed + dropped, nil
	}
}

// land puts the demuxer at or before at and the decoder at the start of a
// decode there.
func (m *media) land(ctx context.Context, at int64) (int64, error) {
	landed, err := m.seeker.SeekSample(ctx, m.track.ID, at)
	if err != nil {
		return 0, err
	}
	// A landing at 0 is the stream's first packet, where a decode is a
	// linear one, and a decoder that reads the two apart is restarted there.
	if r, ok := m.decoder.(codec.Restarter); ok && landed == 0 {
		r.Restart()
	} else {
		m.decoder.Reset()
	}
	// A decoder whose output depends on where the decode began is told its
	// landing here: codec/wmavoice draws its comfort noise by frame index.
	if p, ok := m.decoder.(codec.Positioner); ok {
		p.SetPosition(landed)
	}
	m.landed, m.hole, m.refused = landed, false, 0
	// The fills pending go with the frames that held them. None of those is
	// in a chunk half delivered: a read lands again only with no hole passed
	// since its last landing (see hole), so there was no fill to hold.
	m.head, m.fills = landed, m.fills[:0]
	m.held = nil
	m.carryOff = 0
	if m.carry != nil {
		m.carry.N = 0
	}
	m.eof = false
	m.skip = 0 // the pre-roll subsumes any front trim still owed
	if m.conv != nil {
		// The conversion starts afresh with the decode.
		m.conv.restart()
	}
	return landed, nil
}

// reland is the pre-roll's search for a read whose decode met state from
// before its landing past the target: it lands earlier than the landing that
// failed by a doubled run-up and decodes forward to raw, the next sample the
// read owes. The samples already delivered stand, and the read goes on from
// raw. A decode that began at the start has nothing earlier to try, and cause
// is its answer.
func (m *media) reland(raw int64, cause error) error {
	if m.landed == 0 {
		return cause
	}
	m.step = max(2*m.step, 2)
	pos, err := m.preroll(context.Background(), max(m.landed-m.step, 0), raw) // a read carries no context
	if err != nil {
		return err
	}
	if pos != raw {
		return waxerr.New(waxerr.CodeMalformedInput, fmt.Sprintf(
			"format: decoding again for state from before the landing ends the stream at %d, short of %d", pos, raw))
	}
	return nil
}

// discard decodes and drops up to n frames, returning how many were
// dropped: fewer than asked means end of stream (eof latches in fill).
// Both the initial front trim and seek pre-roll ride on this.
func (m *media) discard(n int64) (int64, error) {
	var dropped int64
	for dropped < n {
		if m.carryLen() == 0 {
			err := m.fill(nil)
			if err == io.EOF {
				break
			}
			if err != nil {
				return dropped, err
			}
		}
		drop := int(min(int64(m.carryLen()), n-dropped))
		m.carryOff += drop
		dropped += int64(drop)
	}
	return dropped, nil
}

// carryLen is the number of undelivered frames in the carry buffer.
func (m *media) carryLen() int {
	if m.carry == nil {
		return 0
	}
	return m.carry.N - m.carryOff
}

// copyOut moves frames from carry into dst.
func (m *media) copyOut(dst *audio.Buffer) {
	n := min(dst.Cap()-dst.N, m.carryLen())
	if n == 0 {
		return
	}
	audio.CopyFrames(dst, dst.N, m.carry, m.carryOff, n)
	dst.N += n
	m.carryOff += n
}

// fill decodes the next packet (or drains the decoder at end of stream)
// with dst as the primary emit target; overflow goes to the carry. A nil
// dst stages everything in the carry (the pre-roll path). Returns io.EOF
// once the stream is exhausted.
func (m *media) fill(dst *audio.Buffer) error {
	if m.eof {
		return io.EOF
	}
	m.sink = dst
	defer func() { m.sink = nil }()
	if h := m.held; h != nil {
		if h.Lost > 0 {
			return m.silence(dst)
		}
		m.held = nil
		if h.Data != nil {
			return m.decode(dst, *h)
		}
	}
	var pkt container.Packet
	for {
		err := m.demux.ReadPacket(&pkt)
		if err == io.EOF {
			m.eof = true
			// Drain output belongs to no packet, so no per-packet trim
			// applies to it; the raw-end cap is what bounds a flush.
			if m.conv != nil {
				return m.drainConverted()
			}
			return m.decoder.Drain(m.stashFn)
		}
		if err != nil {
			return err
		}
		if pkt.Track == m.track.ID {
			break
		}
	}
	if pkt.Discont {
		// The container dropped something between this packet and the one
		// before it. Nothing a decoder carries across packets survives a
		// hole, so it restarts here as it does after a seek, and one whose
		// output depends on where it began is told the landing.
		m.hole = true
		m.decoder.Reset()
		if p, ok := m.decoder.(codec.Positioner); ok {
			p.SetPosition(pkt.PTS)
		}
	}
	if pkt.Lost > 0 {
		// The samples the hole took come first, as silence, so what follows
		// sits where the stream puts it. The packet waits, copied, since a
		// demuxer reuses its data.
		held := pkt
		held.Data = append([]byte{}, pkt.Data...) // never nil, which is no packet (lose)
		held.Config = slices.Clone(pkt.Config)
		m.held = &held
		return m.silence(dst)
	}
	return m.decode(dst, pkt)
}

// decode decodes pkt, dropping the frames it says are not audio. A packet
// that moves the read to another of a chain's streams (container.Packet.Config)
// is decoded by a decoder built afresh from that stream's configuration.
func (m *media) decode(dst *audio.Buffer, pkt container.Packet) error {
	if pkt.Config != nil {
		if err := m.chained(pkt.Config); err != nil {
			return err
		}
	}
	if m.conv != nil {
		return m.decodeConverted(pkt)
	}
	if d, ok := m.decoder.(codec.Mender); ok && pkt.Torn {
		d.Torn()
	}
	var err error
	if pkt.Padding <= 0 && pkt.Skip <= 0 {
		err = m.decoder.Decode(pkt.Data, m.stashFn)
	} else {
		err = m.decodeTrimmed(dst, pkt)
	}
	if err != nil {
		return m.lose(dst, pkt, err)
	}
	m.decodes, m.refused = true, 0
	return nil
}

// maxRefused bounds the packets in a row lose makes holes of. A stream spliced where a
// connection dropped has one or two that do not decode; one that no decoder of its codec
// reads, encrypted say, has them throughout, but for a few that decode by chance.
const maxRefused = 3

// lose makes a hole of pkt, which the decoder refused with err, where the decoder says
// that its stream plays on (codec.Mender). err stands in a strict read, behind maxRefused
// others, and where nothing of the stream has decoded: behind a landing, what lies ahead
// of it is asked first (codec.ErrNeedsHistory).
func (m *media) lose(dst *audio.Buffer, pkt container.Packet, err error) error {
	d, ok := m.decoder.(codec.Mender)
	code := waxerr.CodeOf(err)
	switch {
	case !ok || m.strict || code != waxerr.CodeMalformedInput && code != waxerr.CodeUnsupportedFormat:
		return err
	case !m.decodes && m.landed > 0 && !m.hole:
		return errors.Join(err, codec.ErrNeedsHistory)
	case !m.decodes || m.refused == maxRefused:
		return err
	}
	m.refused++
	m.hole = true
	m.decoder.Reset()
	m.held = &container.Packet{Track: pkt.Track, Lost: max(d.PacketSamples()-max(pkt.Skip, 0)-max(pkt.Padding, 0), 0)}
	return m.silence(dst)
}

// chained builds the decoder of the chained stream cfg configures. A stream
// in another format than the track's, a later link of a chained Ogg file at
// another rate or channel count, decodes in its own, and its samples pass
// through a conversion to the track's that starts afresh with the stream.
// The stream that ended hands on what its own conversion still holds.
func (m *media) chained(cfg []byte) error {
	if m.conv != nil {
		if err := m.conv.drain(m.stashFn); err != nil {
			return err
		}
	}
	t := m.track
	t.CodecConfig = cfg
	var conv *conformer
	if f, ok := streamFormat(t); ok && f != m.track.Fmt {
		var err error
		if conv, err = newConformer(f, m.track.Fmt); err != nil {
			return err
		}
		t.Fmt = f
	}
	dec, err := newDecoder(t)
	if err != nil {
		conv.release()
		return err
	}
	if r, ok := m.decoder.(codec.Releaser); ok {
		r.Release()
	}
	m.conv.release()
	m.decoder, m.conv = dec, conv
	if conv != nil && (m.own == nil || m.own.Fmt != t.Fmt) {
		audio.Put(m.own)
		m.own = audio.Get(t.Fmt, audio.StandardChunk)
	}
	return nil
}

// decodeConverted decodes pkt of a chained stream in another format than
// the track's. Its trims (container.Packet.Skip, container.Packet.Padding)
// are the stream's own samples, so they come off before the conversion,
// which then delivers the rest in the track's format.
func (m *media) decodeConverted(pkt container.Packet) error {
	m.own.N = 0
	if err := m.decoder.Decode(pkt.Data, m.ownFn); err != nil {
		return err
	}
	n := int64(m.own.N)
	n -= min(max(pkt.Padding, 0), n)
	return m.conv.push(m.own, int(min(max(pkt.Skip, 0), n)), int(n), m.stashFn)
}

// drainConverted ends a stream in another format than the track's at the
// end of the read: the decoder's flush passes through the conversion, which
// then makes its last samples.
func (m *media) drainConverted() error {
	m.own.N = 0
	if err := m.decoder.Drain(m.ownFn); err != nil {
		return err
	}
	if err := m.conv.push(m.own, 0, m.own.N, m.stashFn); err != nil {
		return err
	}
	return m.conv.drain(m.stashFn)
}

// collect appends a decoder's samples to own, which grows to hold a
// packet's.
func (m *media) collect(b *audio.Buffer) error {
	if b.Fmt != m.own.Fmt {
		return waxerr.New(waxerr.CodeInternal,
			fmt.Sprintf("format: decoder emitted %v for a %v stream", b.Fmt, m.own.Fmt))
	}
	if need := m.own.N + b.N; need > m.own.Cap() {
		grown := audio.Get(m.own.Fmt, max(need, 2*m.own.Cap()))
		audio.CopyFrames(grown, 0, m.own, 0, m.own.N)
		grown.N = m.own.N
		audio.Put(m.own)
		m.own = grown
	}
	audio.CopyFrames(m.own, m.own.N, b, 0, b.N)
	m.own.N += b.N
	return nil
}

// silence delivers part of the silence a hole owes (container.Packet.Lost):
// what fits in dst, or a chunk when there is none, so a hole of any size
// costs a chunk of memory.
func (m *media) silence(dst *audio.Buffer) error {
	k := int64(audio.StandardChunk)
	if dst != nil {
		k = int64(dst.Cap() - dst.N)
	}
	if k = min(k, m.held.Lost); k <= 0 {
		return nil
	}
	z := audio.Get(m.track.Fmt, int(k))
	defer audio.Put(z)
	clear(z.I)
	clear(z.F)
	z.N = int(k)
	m.held.Lost -= k
	if n := len(m.fills); n > 0 && m.fills[n-1].to == m.head {
		m.fills[n-1].to += k // one hole, a chunk at a time
	} else {
		m.fills = append(m.fills, fillRun{m.head, m.head + k})
	}
	return m.stash(z)
}

// decodeTrimmed decodes a packet the container says ends or starts in frames
// that are not audio (container.Packet.Padding, container.Packet.Skip) and
// drops them.
//
// It measures what this Decode put in each of the two places output can land
// and unwinds from the back of them, so the trim can never reach into frames
// an earlier packet emitted. The carry holds the later ones, since stash fills
// the sink first and overflows into it, so it unwinds first. A front trim
// comes off the other end, the sink's share first, and whatever of the packet
// is left in the carry then moves up into the room the trim made, so the next
// packet's frames cannot land in the sink ahead of it.
//
// The frames it drops are assumed to be this packet's own. codec.Decoder does
// not promise that (its Decode is explicitly not 1:1 with packets: a bit
// reservoir or a decoder's own delay can carry output across a call), and no
// codec Matroska carries breaks it today. What keeps the assumption honest is
// where the trims actually sit: a DiscardPadding on the final block trims the
// end of the stream whichever call emitted it, and one in the middle is pinned
// sample by sample (container/mka's TestMidStreamDiscardPaddingRead gives every
// sample its own raw index) against ffmpeg's own gapless output for the real
// codecs (TestGaplessOpus, TestDemuxDecodeDifferential). A codec that did lag
// would under-trim here, which the raw-end cap then corrects once the track is
// settled.
func (m *media) decodeTrimmed(dst *audio.Buffer, pkt container.Packet) error {
	sinkBefore, carryBefore := 0, m.carryLen()
	if dst != nil {
		sinkBefore = dst.N
	}
	if err := m.decoder.Decode(pkt.Data, m.stashFn); err != nil {
		return err
	}
	// What this packet put in each place; its frames are the last of both.
	inCarry, inSink := m.carryLen()-carryBefore, 0
	if dst != nil {
		inSink = dst.N - sinkBefore
	}
	n := max(pkt.Padding, 0)
	if drop := int(min(int64(inCarry), n)); drop > 0 {
		m.carry.N -= drop
		inCarry -= drop
		n -= int64(drop)
		m.head -= int64(drop)
	}
	if drop := int(min(int64(inSink), n)); drop > 0 {
		dst.N -= drop
		inSink -= drop
		m.head -= int64(drop)
	}
	n = max(pkt.Skip, 0)
	if drop := int(min(int64(inSink), n)); drop > 0 {
		audio.CopyFrames(dst, sinkBefore, dst, sinkBefore+drop, inSink-drop)
		dst.N -= drop
		n -= int64(drop)
		m.head -= int64(drop)
	}
	if drop := int(min(int64(inCarry), n)); drop > 0 {
		at := m.carry.N - inCarry
		audio.CopyFrames(m.carry, at, m.carry, at+drop, inCarry-drop)
		m.carry.N -= drop
		m.head -= int64(drop)
	}
	if dst != nil {
		m.copyOut(dst)
	}
	return nil
}

// stash receives borrowed decoder buffers (valid only during the call):
// as much as fits goes straight into the active sink, the rest is copied
// into the carry.
func (m *media) stash(b *audio.Buffer) error {
	if b.N == 0 {
		return nil
	}
	if b.Fmt != m.track.Fmt {
		return waxerr.New(waxerr.CodeInternal,
			fmt.Sprintf("format: decoder emitted %v for a %v track", b.Fmt, m.track.Fmt))
	}
	m.head += int64(b.N)
	off := 0
	if m.sink != nil {
		take := min(m.sink.Cap()-m.sink.N, b.N)
		if take > 0 {
			audio.CopyFrames(m.sink, m.sink.N, b, 0, take)
			m.sink.N += take
			off = take
		}
	}
	rest := b.N - off
	if rest == 0 {
		return nil
	}
	m.compact()
	if m.carry == nil || m.carry.Cap()-m.carry.N < rest {
		// Geometric, not exact-fit: a decoder that hands a long unit out in
		// ordinary chunks (APE emits a frame 4096 frames at a time, and a
		// frame runs to a quarter of a minute) would otherwise regrow and
		// recopy the whole carry once per chunk.
		want := max(m.carryLen()+rest, audio.StandardChunk)
		if m.carry != nil {
			want = max(want, 2*m.carry.Cap())
		}
		grown := audio.Get(m.track.Fmt, want)
		if old := m.carry; old != nil {
			grown.N = m.carryLen()
			audio.CopyFrames(grown, 0, old, m.carryOff, grown.N)
			audio.Put(old)
		}
		m.carry = grown
		m.carryOff = 0
	}
	audio.CopyFrames(m.carry, m.carry.N, b, off, rest)
	m.carry.N += rest
	return nil
}

// compact drops consumed frames so stash can append.
func (m *media) compact() {
	if m.carry == nil || m.carryOff == 0 {
		return
	}
	n := m.carryLen()
	audio.CopyFrames(m.carry, 0, m.carry, m.carryOff, n)
	m.carry.N = n
	m.carryOff = 0
}
