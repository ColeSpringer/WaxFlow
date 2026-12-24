// Package format identifies containers and opens them as decodable media:
// a bounded magic-byte sniff over an ordered driver table (extension hints
// only break ties), then demuxer plus decoder wired into a Media that
// reads planar PCM chunks and seeks sample-exact.
//
// The driver table is capability-gated: codecs and containers register
// here only once they actually work, so probe and /caps never claim
// what does not work.
package format

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/waxerr"
)

// Options configures probing and opening.
type Options struct {
	// Strict turns tolerated input damage into errors (conformance tests,
	// `waxflow probe --strict`).
	//
	// It also decides how much of a file is read. A tolerant Probe reads
	// headers, and so does every Open: the payload walks a demuxer defers stay
	// deferred (container.Walker: the MP3 frame index, bare or in a WAV or
	// AIFF-C; the ADTS frame index; a Matroska cluster walk; a WMA v1/v2
	// frame count; the links of a chained Ogg file). A strict Probe finishes
	// all of them, so its verdict covers the whole file at the cost of
	// reading it.
	//
	// No open reads a payload. A Matroska track's tail trim rides on the block
	// that carries it (container.Packet.Padding), so a read is gapless without
	// the total and only the number waits for Walk. Open and OpenDemuxer never
	// call Walk, so damage past the head of a deferred payload is found by the
	// read that reaches it.
	Strict bool
}

// Info is a probe result.
type Info struct {
	// Container is the identified container name ("wav", "aiff").
	Container string
	// Tracks are the container's audio tracks.
	Tracks []container.Track
	// Chapters are the source's chapter markers, nil when the container
	// carries none or cannot hold them.
	//
	// They are read here rather than only through a metadata mapper
	// because the parser is in the container package already: the mapper
	// route reaches a transcode only via the CLI's injected mapper, so a
	// server embedded by anyone else silently dropped them. A capability
	// gate the demuxer already satisfies costs nothing to ask.
	Chapters []container.Chapter
	// Tags are the source's embedded tags under canonical uppercase keys
	// (TITLE, ARTIST, REPLAYGAIN_TRACK_GAIN, ...), nil when the container
	// carries none or cannot hold them.
	//
	// Read here for the same reason as Chapters, and it is the same gap:
	// the mapper route reaches a transcode only through an injected
	// mapper, so a server embedded by anyone else silently dropped every
	// tag a file plainly carried. Cover art is not here; see
	// container.Tagger.
	Tags map[string][]string
	// Warnings describe input damage the tolerant parser worked around.
	// Damage only: what this build did with a well-formed file is in Notes.
	Warnings []string
	// Damage counts the damage met so far (container.DamageOf), past the
	// Warnings list's cap and de-duplication, so a reader can tell whether a
	// read met more since it last looked.
	Damage int
	// Lost counts the samples reads have delivered as silence where damage
	// took the audio (container.Packet.Lost): a hole keeps the stream's
	// length, so the length cannot say how much of it is the file's own.
	// It counts deliveries, not positions. Silence a seek decodes and
	// discards on the way to its target is not in it, and a hole read twice
	// is. The difference across a run of reads is the fill in what they
	// delivered; a probe, which reads nothing, reports 0. No Media's count
	// moves in a seek. A Media that joins several sources sums theirs, which
	// is exact for a read from its start to its end.
	Lost int64
	// Truncated counts the samples the default track's header declares past
	// the end of what the file holds (container.Truncated): what a file cut
	// short lost off its end. It is on the played timeline, as a length is,
	// so the length that is there and this make the length the file
	// claimed, and frames that were only an encoder's end padding count
	// nothing. Nothing stands in for these in a read, which ends where the
	// audio does. A format that settles its length at open knows it from a
	// probe, and Tracks states the settled length beside it; one whose walk
	// is deferred (Walker) knows it once the walk, or a read to the end,
	// has held the declared count against the payload.
	Truncated int64
	// Unplayed counts the bytes the file goes on for behind the end of the
	// default track, in a stream of another codec or format that does not play
	// on from it (container.Unplayed), once a read or a walk has met it.
	Unplayed int64
	// Joined lists the streams joined into the default track (container.Joined),
	// as far as reads or a walk have come: a chained Ogg rip's songs, chapters
	// joined into one MP3. Nil for a file of one stream. A Media that plays part
	// of a file, or parts of several, lists the streams its audio is of, where it
	// plays them.
	Joined []container.JoinedStream
	// Notes describe what this build did with a file that is not damaged: a
	// stream it ignored, a list it capped, a timeline it rescaled, a band it
	// does not synthesize. Strict mode never refuses over one of these, which
	// is the whole reason they are not Warnings; a caller showing "input
	// damage" wants Warnings alone.
	Notes []string
}

// AdoptLive sets i's live fields to src's: the lists and counts a read keeps
// current (see Media). A Media that wraps another reports the inner one's
// verdict through this, so a field that joins the set reaches every wrapper.
func (i *Info) AdoptLive(src *Info) {
	i.Warnings, i.Notes, i.Damage = src.Warnings, src.Notes, src.Damage
	i.Lost, i.Truncated, i.Unplayed, i.Joined = src.Lost, src.Truncated, src.Unplayed, src.Joined
}

// JoinedTags counts the streams of Joined whose tags nothing reads: neither Tags
// nor a tag library's reading of the file holds them.
func (i *Info) JoinedTags() int { return container.UnreadJoined(i.Joined) }

// Default returns the container's designated default track, or the first
// track. Probe and Open never return an Info without tracks; Default
// panics on a hand-built empty one, like any out-of-range index.
func (i *Info) Default() container.Track {
	for _, t := range i.Tracks {
		if t.Default {
			return t
		}
	}
	return i.Tracks[0]
}

// Media is an opened source: probe info plus sample-exact PCM access.
//
// ReadChunk fills dst (whose format must equal the default track's) to
// capacity, stamps dst.Pos with the first frame's position in the source
// timeline and dst.Discont on the first chunk after a seek,
// and returns io.EOF at end of stream. Seeks land sample-exact: the
// demuxer positions on a sync point at or before the target and Media
// pre-rolls the remainder internally, decoding and discarding.
//
// A read delivers the gapless stream on every format, whether or not the
// length is known: a container that states its trims per packet is trimmed as
// the packets arrive, and one that states a total is capped at it.
//
// Info's Warnings, Notes, Damage, Lost, Truncated, Unplayed and Joined are
// live, and nothing else in it is: they are current as of the last ReadChunk
// or SeekSample, on the goroutine that reads, because a demuxer whose walk is
// lazy finds damage where the read reaches it and a hole is only delivered by
// the read that crosses it. A caller that wants the whole verdict reads or
// seeks to the end first and asks again; Tracks, Chapters and Tags are what
// opening found, until Walk settles the default track's length to what the
// payload actually holds, or takes back a claim a read's end did not bear out,
// which can lift the cap. Probe's Info is a detached snapshot, complete under
// Strict.
type Media interface {
	Info() *Info
	ReadChunk(dst *audio.Buffer) error
	SeekSample(ctx context.Context, target int64) (landed int64, err error)
	Close() error
}

// Walker is the per-file view of container.Walker on a Media: whether the
// walk its demuxer defers has run, and running it. Every Media opened from a
// single source implements it, answering nil and true when the demuxer defers
// nothing, so a consumer that needs to know whether measuring the file costs
// a full scan asks the file rather than a method set. A type assertion would
// answer per format where the question is per file and per moment: the same
// WAV demuxer walks for an MP3 payload and not for PCM, the same MP4 demuxer
// walks for a fragmented movie and not for a progressive one, and an MP3
// whose sidecar index restored complete walks for nothing. A
// concatenated timeline and a slice do not implement it: a consumer opens
// the member files one at a time.
// A finished walk has measured the payload, and once Walk has run the Media's
// own Info carries that measurement: the walk is observable on the Media that
// ran it, without a reopen. A walk finished some other way (a seek or a read
// to the end, a restored sidecar) reads true from Walked, which changes
// nothing, and Walk then takes the measurement at no cost. Where a read's end
// withdrew an exact length, Walk takes that too, lifting the cap. Walk's
// context is container.Walker's: a context that ends pauses the walk, with
// CodeCanceled, where the next Walk resumes it.
type Walker interface {
	Walk(ctx context.Context) error
	Walked() bool
}

// LengthConfirmer is how a Media that is not a file confirms the length it
// reports: run whatever the source underneath it defers, re-derive this
// Media's own length from the result, and refuse when the confirmed source no
// longer covers what this Media promised. The context bounds that walk as it
// bounds Walk's.
//
// It exists because Walker answers a different question. Walker is the per-file
// view (see above), and a consumer reads it as "one file I can measure"; a
// wrapper that forwarded it would tell a job gate that a span is a file. So the
// two halves are split: Walker says what a file costs to measure, and this says
// that a Media can make its own declared length good. A run that is about to
// write a count into headers it cannot go back and patch asks for the second.
//
// A bounded span implements it and usually has nothing to do: its length is
// its own arithmetic (see waxflow.SpanTrack), so only an open-ended span of a
// source whose own total is a declaration takes the work. A concatenated
// timeline does not implement it at all, and that is a contract rather than an
// omission: waxflow.ConcatSource.Track makes the caller's declared length the
// timeline's own, and the run holds each member to it, so confirming members
// behind the caller's back would contradict what the timeline promises.
// Measure the members first.
type LengthConfirmer interface {
	ConfirmLength(ctx context.Context) error
}

// A wrapper around a Media never forwards this, which is the opposite of the
// rule for Walker (see WalkMedia). Walked answers true for a Media that defers
// nothing, so a wrapper over one reports "already walked" and nothing acts.
// This interface has no such answer: merely implementing it says there is
// confirming to do, and a run about to write a header reads that as "do not
// commit the count". So a wrapper refuses a Media that implements it, where
// wrapping would hide it (WithCloser, waxflow.MeasuredMedia).

// WalkMedia runs med's deferred walk under ctx, and nothing when it defers
// none. MediaWalked reports whether that walk has run, true when there is
// none to run. Together they are Walker asked of a Media that may or may not
// be one.
//
// They exist for the wrappers. Embedding the Media interface promotes no
// method outside it, so a wrapper that does not forward these two answers
// "nothing deferred" for a media that defers a whole-file walk, and every
// consumer downstream of it quietly gets the wrong answer: a job gate calls
// an expensive member cheap, a run commits a length nothing confirmed.
// Forwarder is how a wrapper forwards them.
func WalkMedia(ctx context.Context, med Media) error {
	if w, ok := med.(Walker); ok {
		return w.Walk(ctx)
	}
	return nil
}

func MediaWalked(med Media) bool {
	w, ok := med.(Walker)
	return !ok || w.Walked()
}

// Measurer is implemented by a Media that can ask its demuxer to measure the
// default track without decoding (container.Measurer). ok is false where there
// is no such answer. A wrapper forwards it as it forwards Walker.
type Measurer interface {
	MeasureSamples(ctx context.Context) (n int64, ok bool, err error)
}

// MeasureMedia is Measurer asked of a Media that may not be one, which
// answers false: it is what a wrapper forwards with.
func MeasureMedia(ctx context.Context, med Media) (int64, bool, error) {
	if m, ok := med.(Measurer); ok {
		return m.MeasureSamples(ctx)
	}
	return 0, false, nil
}

// MixedWidth is answered by a Media whose channels were conformed to its own
// width from different ones: a concatenated timeline whose members are not all
// as wide as the envelope, and a chained Ogg file whose later links are not
// all as wide as its first, once a read, its walk or a restored link table
// has met one. It is one bit rather than a member list because the question a
// consumer asks is a yes or no, and it is a property of the samples this
// Media delivers rather than of how it was assembled.
//
// The consumer is a channel conversion. dsp/mix normalizes each output row over
// every source column, so a fold applied to such a Media is not any member's
// own fold: a member placed into a wider envelope has silent columns that still
// count in the divisor, and the result is 1 to 6 dB under what that member
// folded alone would give. waxflow refuses the conversion rather than deliver
// it (see waxflow.ConcatOptions.Channels), and this is how it asks.
//
// Unlike Composite this is forwarded by a slice as well as by a wrapper:
// "what are the members of a span of a timeline" has no right answer, and this
// one does, since a slice of a mixed-width timeline is still mixed-width
// samples. Every wrapper that forwards Walked forwards this too.
type MixedWidth interface {
	MixedWidth() bool
}

// MediaMixedWidth asks MixedWidth of a Media that may not implement it. False
// is the answer for anything opened from one file, which has one width, but a
// chained Ogg file whose read, walk or restored link table has met a link of
// another width.
func MediaMixedWidth(med Media) bool {
	m, ok := med.(MixedWidth)
	return ok && m.MixedWidth()
}

// Headroomer is implemented by a Media that has real audio before its own
// sample 0, as a window onto a longer stream does. A Media opened from a file
// has nothing before its first sample and answers zero, or does not
// implement it; a wrapper forwards it (see Forwarder).
//
// It exists because priming a chain and starting a stream are different
// questions, and only a span can answer the first one for its own sample 0.
// A stateful node primes from nothing at a stream's start, which is correct
// for a file (there is nothing earlier) and wrong for a span (there is). A
// consumer that wants a span's sample 0 to hold the same audio a continuous
// run of the whole source delivers there reads Headroom, seeks to a
// negative position, and discards the output it fed through.
//
// Positions below 0 are the whole point of the interface and are legal only
// on a Media whose Headroom is above zero. They stay within
// [-Headroom(), 0): the samples are real, they are simply upstream of the
// window this Media presents.
type Headroomer interface {
	// Headroom is how many samples of real audio lie before sample 0, so a
	// caller knows how far back it may seek. Zero means none.
	Headroom() int64
}

// MediaHeadroom asks Headroomer of a Media that may not implement it, which
// has none.
func MediaHeadroom(med Media) int64 {
	if h, ok := med.(Headroomer); ok {
		return h.Headroom()
	}
	return 0
}

// Composite is implemented by a Media assembled from several sources rather
// than opened from one: a concatenated timeline. Like container.Indexer and
// container.Warner, it is an honest capability gate rather than a universal
// method, since a Media opened from a single file has no members to report
// and does not implement it.
//
// Info describes what the assembled stream delivers, which is a synthetic
// envelope: it names no member's codec, format, or length. A consumer keying
// its own cache on what the stream is made of needs those facts, so this
// hands back the members' own tracks.
type Composite interface {
	Members() []container.Track
}

// sniffLen is the hard upper bound on the probe read. The actual read is
// sized to what the registered drivers declare they need (12 bytes: fLaC
// and OggS need 4, RIFF and FORM need 12); deep-window formats joining
// later (ftyp scans, EBML, sync-word searches) raise it toward this cap.
const sniffLen = 64 * 1024

// maxSniffNeed is the largest head the current driver table uses.
var maxSniffNeed = func() int64 {
	need := 0
	for i := range drivers {
		need = max(need, drivers[i].need)
	}
	return int64(min(need, sniffLen))
}()

// Probe identifies src and returns its parsed headers. The hint is an
// optional file extension (with or without the dot) used only to pick a
// driver when no magic matches. ctx bounds the walk a strict probe runs for
// its verdict, which a context that ends stops with CodeCanceled; a tolerant
// probe reads headers and walks nothing, so it has nothing to stop.
func Probe(ctx context.Context, src container.Source, hint string, opts *Options) (*Info, error) {
	strict := opts != nil && opts.Strict
	demux, d, err := openSource(src, hint, strict)
	if err != nil {
		return nil, err
	}
	// A strict verdict covers the whole file: the walk a demuxer defers is
	// finished before the snapshot is taken, so what it found is in it. That
	// includes the one a probe asked the driver to defer.
	if strict {
		if w, ok := demux.(container.Walker); ok {
			if err := w.Walk(ctx); err != nil {
				return nil, err
			}
		}
	}
	info := buildInfo(d.name, demux)
	if len(info.Tracks) == 0 {
		return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: no audio tracks")
	}
	return info, nil
}

// Open identifies src and wires demuxer and decoder into Media.
func Open(src container.Source, hint string, opts *Options) (Media, error) {
	demux, d, err := openSource(src, hint, opts != nil && opts.Strict)
	if err != nil {
		return nil, err
	}
	// newMedia rejects a trackless demux, so Open shares Probe's
	// guarantee: a returned Info always has at least one track.
	return newMedia(buildInfo(d.name, demux), demux, opts != nil && opts.Strict)
}

// OpenDemuxer identifies src and opens its demuxer without wiring a decoder,
// for callers that move encoded packets rather than samples (the remux rung).
// Info is built exactly as Open's is, so the two cannot disagree about a
// container's tracks.
//
// The caller drives the demuxer directly and so inherits its contract: packets
// are borrowed, and ReadPacket returns the bare io.EOF sentinel at the end. A
// Demuxer has no Close; what needs closing is src, which the caller owns, as it
// does for Probe.
func OpenDemuxer(src container.Source, hint string, opts *Options) (container.Demuxer, *Info, error) {
	demux, d, err := openSource(src, hint, opts != nil && opts.Strict)
	if err != nil {
		return nil, nil, err
	}
	// The trackless check is Probe's, restated rather than borrowed: Open gets
	// it from newMedia, and this path reaches neither. All three entry points
	// promise an Info with at least one track.
	info := buildInfo(d.name, demux)
	if len(info.Tracks) == 0 {
		return nil, nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: no audio tracks")
	}
	return demux, info, nil
}

// FromDemuxer wraps an already-opened demuxer into a Media, for sources that
// are assembled rather than sniffed from one byte stream. The tests' HLS client
// builds a fragmented-MP4 demuxer over concatenated media segments behind an
// out-of-band init segment, which has no single sniffable Source for Open to
// resolve; name labels the synthetic container in Info. The decoder wiring,
// gapless trims, and seek support are identical to Open's.
func FromDemuxer(name string, demux container.Demuxer) (Media, error) {
	info := buildInfo(name, demux)
	if len(info.Tracks) == 0 {
		return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: no audio tracks")
	}
	return newMedia(info, demux, false)
}

func buildInfo(name string, demux container.Demuxer) *Info {
	info := &Info{Container: name, Tracks: demux.Tracks()}
	if c, ok := demux.(container.Chapterer); ok {
		info.Chapters = c.Chapters()
	}
	if t, ok := demux.(container.Tagger); ok {
		info.Tags = t.Tags()
	}
	RefreshWarnings(info, demux)
	return info
}

// RefreshWarnings sets what info reports of demux's findings to what demux
// holds now: Warnings and Notes refolded, Damage, Unplayed, Joined, and the
// default track's Truncated. It is for a caller that drives a demuxer it
// opened through OpenDemuxer: these are live on a Media (see Media), and this
// is the same refresh for the packet path, where damage past the head is found
// by the read that reaches it. A demuxer that records no warnings leaves the
// two lists as they were, and an info with no tracks keeps its Truncated.
func RefreshWarnings(info *Info, demux container.Demuxer) {
	if w, ok := demux.(container.Warner); ok {
		foldWarnings(info, w.Warnings())
	}
	info.Damage = container.DamageOf(demux)
	info.Unplayed, info.Joined = container.UnplayedOf(demux), container.JoinedOf(demux)
	if len(info.Tracks) > 0 {
		info.Truncated = container.TruncatedOf(demux, info.Default().ID)
	}
}

// foldWarnings sets info's Warnings and Notes from a demuxer's list, into
// fresh slices: an earlier holder of the old ones keeps them as they were.
// Media.Info calls it on every call, which is what makes the lists live.
func foldWarnings(info *Info, ws []container.Warning) {
	info.Warnings, info.Notes = nil, nil
	for _, warn := range ws {
		msg := warn.Msg
		if warn.Offset >= 0 {
			msg = fmt.Sprintf("%s (offset %d)", warn.Msg, warn.Offset)
		}
		if warn.Kind == container.Note {
			info.Notes = append(info.Notes, msg)
		} else {
			info.Warnings = append(info.Warnings, msg)
		}
	}
}

// Detection bounds, the tag library's own: the chained ID3v2 tags skipped at
// the head, how far behind them a stream is looked for, and the bytes read
// past that to confirm one found at the far end (an Ogg page is the largest
// unit confirmed whole).
const (
	maxLeadingTags = 8
	startScan      = 64 << 10
	startConfirm   = 66 << 10
	// chainFrames is how many kin frames in a row make a run of them the
	// stream (see resolve).
	chainFrames = 8
)

// opening is one way to open a source: the driver, the section of the file
// its demuxer reads and where that begins, and what was left in front of it.
// sniffed marks the row the sniff matched, and long a run of frames too long
// to be another stream's payload.
type opening struct {
	src     container.Source
	d       *driver
	base    int64
	lead    []container.Warning
	sniffed bool
	long    bool
	// more lists the openings to try where this one does not open, found
	// only then.
	more func() ([]opening, error)
}

// refusal is the Strict refusal of the damage left in front of o's stream,
// nil with none.
func (o opening) refusal() error {
	for _, w := range o.lead {
		if w.Kind == container.Damage {
			return waxerr.Malformed("format: ", "%s (at offset %d)", w.Msg, w.Offset)
		}
	}
	return nil
}

// openSource identifies src and opens its demuxer, and returns the driver
// with a refusal that is one stream's.
//
// The openings resolve lists are tried in order, and the first a tolerant
// open accepts is the file's format; where none is, the error is the sniffed
// row's, the stream the bytes were taken for, or with none the first. Strict
// never chooses: the format is the one a tolerant open picks, and the strict
// verdict is that one driver's, the bytes left in front of its stream
// included. A source that fails to read ends the attempt.
//
// A strict open of a file strict accepts costs one open, and so does one of
// a file with a single opening, where there is nothing to choose: the
// tolerant open is only paid where the strict one refused and another
// opening waits, to learn whether the refusal is the file's or the opening
// is no stream at all.
func openSource(src container.Source, hint string, strict bool) (container.Demuxer, *driver, error) {
	tries, front, err := resolve(src, hint)
	if err != nil {
		return nil, nil, err
	}
	var first, sniffed error
	for i := 0; i < len(tries); i++ {
		o := tries[i]
		opts := openOptions{strict: strict, base: o.base, lead: o.lead, front: front}
		// refused is what Strict says of this opening, should it be the one.
		var refused error
		if gap := o.refusal(); strict && gap == nil {
			demux, err := o.d.open(o.src, opts)
			switch {
			case err == nil:
				return demux, o.d, nil
			case len(tries) == 1 && o.more == nil || waxerr.CodeOf(err) == waxerr.CodeSourceUnreadable:
				return nil, o.d, err // nothing to choose between
			}
			refused = err
		} else if strict {
			refused = gap
		}
		opts.strict = false
		demux, err := o.d.open(o.src, opts)
		switch {
		case err == nil && refused != nil:
			return nil, o.d, refused
		case err == nil:
			return demux, o.d, nil
		case waxerr.CodeOf(err) == waxerr.CodeSourceUnreadable:
			return nil, nil, err
		}
		// An opening that is no stream keeps what Strict said of it. The gap
		// in front of one is no finding, so there the open's own error stands.
		if refused != nil && o.refusal() == nil {
			err = refused
		}
		if first == nil {
			first = err
		}
		if o.sniffed {
			sniffed = err
		}
		if o.more != nil {
			more, err := o.more()
			if err != nil {
				return nil, nil, err
			}
			tries = append(tries, more...)
		}
	}
	if sniffed != nil {
		return nil, nil, sniffed
	}
	return nil, nil, first
}

// resolve lists the ways to open src, the likeliest first (see openSource),
// and tells what a leading tag says of the recording.
//
// Leading ID3v2 tags are resolved first, up to maxLeadingTags of them chained
// (resolveChain): a tag ends where its header declares when its frames and
// padding bear that out, and short of it where a stream starts inside a size
// they do not. The sniff table is asked about what follows. A row that
// matches there is the one opening. Otherwise the stream may start behind
// bytes that are no tag, and the openings are, in order: a run of chainFrames
// kin MPEG or ADTS frames, which no other stream's payload holds; each start a
// driver's own structure confirms within startScan bytes (FindStart),
// earliest first; and the mp3 row where its sniff matched a frame pair behind
// junk, or else the row the extension hint names.
//
// Behind tags every driver with a FindStart is asked. With no tag in front
// only one whose start is checksummed is, since a start confirmed by shape
// alone, in bytes nothing vouches for, is a guess. A checksummed stream the
// sniff matched that then does not open is looked for again behind its first
// bytes, as a stream behind a broken copy of its own first page.
// An archive is refused by name: the stream found in one is a member's
// (packing).
//
// Two limits are known. A magic right where the tags end takes its row,
// whatever follows it. And a frame stream shorter than chainFrames behind the
// cut-off head of another stream opens as that head, since a short run is
// what another stream's payload can hold.
//
// The source is a section of the file: the demuxer's byte 0 is the opening's
// base, where the skipped tags end or, for a driver that does not look past
// stray bytes itself, where the stream was found. Everything a demuxer does
// is in the section's own offsets: its seeks, and its peel of trailing tags,
// whose end is the section's size and so the file's. Only the offsets it
// reports are translated back (container.DemuxerOptions.Base).
//
// Stray bytes the section leaves out are damage: handed to the demuxer to
// report ahead of its own findings (container.DemuxerOptions.Lead), at their
// file offset. A driver that reads past them itself reports them its own
// way, and tags alone are no finding. A tag whose declared size was not
// believed is damage too, and where one was, the openings the declared sizes
// alone give follow the others, found only where those do not open.
func resolve(src container.Source, hint string) ([]opening, map[string][]string, error) {
	// One read covers both the ID3v2 check and the sniff where no tag leads.
	head, err := readHead(src, max(maxSniffNeed, 10))
	if err != nil {
		return nil, nil, err
	}
	var c chain
	if id3.Size(head) > 0 {
		var cache *headCache
		if c, cache, err = resolveChain(src, head); err != nil {
			return nil, nil, err
		}
		head = cache.held(c.end, max(maxSniffNeed, 10))
	}
	tries, err := openingsAt(src, c.end, c.lead, hint, head)
	if err != nil {
		return nil, nil, err
	}
	if len(c.lead) > 0 {
		// The openings the declared sizes give carry no warning of the sizes:
		// they are the file as read before the sizes were doubted, which
		// reported none.
		declared := func() ([]opening, error) {
			base, err := pastChainEnd(src)
			if err != nil || base == c.end {
				return nil, err
			}
			more, err := openingsAt(src, base, nil, hint, nil)
			more = slices.DeleteFunc(more, func(o opening) bool {
				return slices.ContainsFunc(tries, func(p opening) bool { return p.d == o.d && p.base == o.base })
			})
			for i := range more {
				more[i].sniffed = false
			}
			return more, err
		}
		if len(tries) == 0 {
			if tries, err = declared(); err != nil {
				return nil, nil, err
			}
		} else {
			last := &tries[len(tries)-1]
			then := last.more
			last.more = func() ([]opening, error) {
				var more []opening
				if then != nil {
					var err error
					if more, err = then(); err != nil {
						return nil, err
					}
				}
				rest, err := declared()
				return append(more, rest...), err
			}
		}
	}
	if len(tries) == 0 {
		return nil, nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: unrecognized input (no magic bytes matched)")
	}
	return tries, c.front, nil
}

// openingsAt lists the ways to open the stream src holds from base, lead
// being what was found in front of it, as resolve orders them, none where
// nothing matched. head is the sniff's read at base, nil where it is not
// read yet.
func openingsAt(src container.Source, base int64, lead []container.Warning, hint string, head []byte) ([]opening, error) {
	if base > 0 {
		src = sectionSource{src, base}
	}
	if head == nil {
		var err error
		if head, err = readHead(src, max(maxSniffNeed, 10)); err != nil {
			if base > 0 && waxerr.CodeOf(err) == waxerr.CodeUnsupportedFormat {
				return nil, nil // no bytes left behind the tags
			}
			return nil, err
		}
	}
	var tries []opening
	var found *driver
	for i := range drivers {
		if drivers[i].match(head) {
			found = &drivers[i]
			break
		}
	}
	if base == 0 && (found == nil || found.loose) {
		if name := packing(head); name != "" {
			return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: the input is "+name+", not an audio file")
		}
	}
	// limit is how far in a confirmed start may lie: anywhere in the scan
	// when nothing matched, and nowhere when the match starts the section.
	// The mp3 row also matches a frame pair behind junk, which is weaker than
	// a start another driver confirms in front of that pair.
	limit := startScan
	if found != nil {
		limit = 0
		if found.loose {
			if at, ok := found.start(head); ok {
				limit = at
			}
		}
	}
	if limit > 0 {
		starts, window, err := findStarts(src, base > 0, limit)
		if err != nil {
			return nil, err
		}
		// long reports a run of d's frames from at that is the stream.
		long := func(d *driver, at int) bool {
			if d.chain == nil || at > len(window) {
				return false
			}
			frames, _ := d.chain(window[at:], chainFrames)
			return frames >= chainFrames
		}
		for _, st := range starts {
			o := opening{src: src, d: st.d, base: base, lead: lead, long: long(st.d, int(st.at))}
			if !st.d.leads && st.at > 0 {
				o = opening{src: sectionSource{src, st.at}, d: st.d, base: base + st.at, lead: gapAt(lead, base, st.at)}
			}
			tries = append(tries, o)
		}
		if found != nil {
			tries = append(tries, opening{src: src, d: found, base: base, lead: lead, sniffed: true, long: long(found, limit)})
		}
	} else {
		o := opening{src: src, d: found, base: base, lead: lead, sniffed: true}
		if found.behind != nil {
			// A checksummed stream that does not open where it matched may
			// lie behind a broken copy of its own first page.
			o.more = func() ([]opening, error) {
				window, err := readHead(src, startScan+startConfirm)
				if err != nil {
					return nil, err
				}
				at, ok := found.behind(window)
				if !ok || at >= startScan {
					return nil, nil
				}
				return []opening{{src: sectionSource{src, int64(at)}, d: found, base: base + int64(at), lead: gapAt(lead, base, int64(at))}}, nil
			}
		}
		tries = append(tries, o)
	}
	if found == nil {
		if ext := strings.ToLower(strings.TrimPrefix(hint, ".")); ext != "" {
			for i := range drivers {
				if !slices.Contains(drivers[i].exts, ext) {
					continue
				}
				// A driver that reads past stray bytes itself is already there.
				if !slices.ContainsFunc(tries, func(o opening) bool { return o.d == &drivers[i] && o.d.leads }) {
					tries = append(tries, opening{src: src, d: &drivers[i], base: base, lead: lead})
				}
				break
			}
		}
	}
	slices.SortStableFunc(tries, func(a, b opening) int {
		switch {
		case a.long == b.long:
			return 0
		case a.long:
			return -1
		}
		return 1
	})
	return tries, nil
}

// gapAt is lead and the n stray bytes at base in front of a stream.
func gapAt(lead []container.Warning, base, n int64) []container.Warning {
	gap := container.Warning{Offset: base, Kind: container.Damage,
		Msg: fmt.Sprintf("%d bytes in front of the stream belong to no tag", n)}
	return append(slices.Clip(lead), gap)
}

// start is a stream start a driver confirmed, at bytes into the source.
type start struct {
	d  *driver
	at int64
}

// findStarts asks the drivers for the stream starts their own structure
// confirms in the first startScan bytes of src, below limit, and returns them
// earliest first, a tie going to the earlier row, with the window it read.
// Every driver with a
// FindStart is asked when tagged says tags led the source, else only the
// checksummed ones. The earliest is the stream; the ones behind it are there
// for the file whose earliest turns out not to open.
func findStarts(src container.Source, tagged bool, limit int) ([]start, []byte, error) {
	window, err := readHead(src, startScan+startConfirm)
	if err != nil {
		return nil, nil, err
	}
	var starts []start
	for i := range drivers {
		d := &drivers[i]
		if d.start == nil || !tagged && !d.checksummed {
			continue
		}
		if off, ok := d.start(window); ok && off < min(limit, startScan) {
			starts = append(starts, start{d, int64(off)})
		}
	}
	slices.SortStableFunc(starts, func(a, b start) int { return cmp.Compare(a.at, b.at) })
	return starts, window, nil
}

// readHead reads up to n leading bytes. Sources smaller than n yield a
// short head (that is what unrecognized-format errors are for), but a
// genuine read failure propagates as source-unreadable rather than being
// misclassified as an unsupported file.
func readHead(src container.Source, n int64) ([]byte, error) {
	size := src.Size()
	if size <= 0 {
		// Nothing to sniff, and "no magic bytes matched" reads as a
		// format this build does not support rather than as a file with
		// no bytes in it. A FIFO and a directory used to arrive here too,
		// both stating a size they do not have; container.CheckRegular
		// turns those away first, so an empty source really is empty.
		return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "format: empty input")
	}
	if size < n {
		n = size
	}
	head := make([]byte, n)
	got, err := src.ReadAt(head, 0)
	if got == len(head) || err == io.EOF {
		return head[:got], nil
	}
	return nil, waxerr.Wrap(waxerr.CodeSourceUnreadable, "format: reading file head", err)
}

// sectionSource offsets a Source, hiding what leads the stream from drivers
// (see resolve). A sectionSource of one is the sum of the two.
type sectionSource struct {
	src container.Source
	off int64
}

func (s sectionSource) ReadAt(p []byte, off int64) (int, error) {
	return s.src.ReadAt(p, off+s.off)
}

func (s sectionSource) Size() int64 { return s.src.Size() - s.off }
