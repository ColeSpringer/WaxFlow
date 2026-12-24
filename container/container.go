// Package container defines the demuxer, muxer, and seeker interfaces and
// the track-routed packet model that wrap codec-level packets.
// Import DAG: audio <- codec <- container <- format; codec never imports
// this package.
//
// Every demuxer obeys the hostile-input invariants: bounded nesting depth,
// size validation before any allocation, caps on metadata allocations, and
// a strict progress guarantee (every parse-loop iteration consumes input).
// Demuxers default tolerant of real-world mess, emitting structured
// Warnings; strict mode turns those into errors for conformance tests.
package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/waxerr"
)

// Source is random-access input. Demuxers require io.ReaderAt because
// real files put indexes at either end (the moov-at-end reality); uploads
// and pipes spool to disk first.
type Source interface {
	io.ReaderAt
	Size() int64
}

// Contextual is implemented by a Source whose reads can be bound to a context,
// as a network-backed source can. io.ReaderAt has no ctx by construction, so a
// struct field is the only place one can live; this gate makes that handoff
// explicit instead of implicit. A file-backed source does not implement it, so
// the assertion is an honest capability gate rather than a universal wrapper.
//
// The ctx bound here must be the engine's, never a request's. Live pipelines
// resolve under the server's base context by design, so that read-behind can
// finish an encode after the client has left; binding a request ctx to a
// Source would make those reads die on disconnect.
//
// Bind at the outermost Source, before handing it to Open or Probe. A Source
// may be wrapped internally (skipping a leading ID3v2 tag hides the tag from
// drivers behind an offsetting wrapper), and such a wrapper carries the binding
// for free by delegating its reads inward: it need not implement Contextual
// itself, and does not. The invariant is the ordering, not the delegation. A
// wrapper that is itself handed to BindContext, rather than wrapping something
// already bound, silently drops the ctx.
type Contextual interface {
	// WithContext returns a Source whose reads honor ctx. The receiver is
	// unchanged, so a caller may hold both.
	WithContext(ctx context.Context) Source
}

// BindContext binds ctx to src when src is Contextual, and returns src
// unchanged otherwise. It is the assertion side of the Contextual gate, in one
// place so callers do not each rewrite it.
//
// Pass the owning pipeline's context, not a request's: see Contextual.
func BindContext(ctx context.Context, src Source) Source {
	if c, ok := src.(Contextual); ok {
		return c.WithContext(ctx)
	}
	return src
}

// FileSource wraps an open file as a Source. The file must stay open for
// the Source's lifetime; the caller keeps ownership and closes it.
func FileSource(f *os.File) (Source, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeSourceUnreadable, "stat source", err)
	}
	if err := CheckRegular(f.Name(), fi.Mode()); err != nil {
		return nil, err
	}
	return readerAtSource{f, fi.Size()}, nil
}

// CheckRegular refuses anything but a regular file, naming what it found.
//
// A Source is random access and states a size, and nothing else does both:
// a directory stats to the size of its entry block, a FIFO to 0 however
// much is queued behind it, a character device to 0 as well. Handed one,
// a sniffer reads a head that is not the file's and a demuxer seeks in a
// stream that cannot seek, so this is a classification refusal rather than
// a malformed-input one a few bytes later. A path like /dev/stdin still
// passes when it is redirected from a regular file, because the stat sees
// that file.
func CheckRegular(ref string, mode fs.FileMode) error {
	if mode.IsRegular() {
		return nil
	}
	return waxerr.New(waxerr.CodeUnsupportedSource,
		fmt.Sprintf("source: %q is a %s, not a regular file", ref, modeWord(mode)))
}

// modeWord names a non-regular file for CheckRegular's message.
func modeWord(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return "directory"
	case m&fs.ModeNamedPipe != 0:
		return "named pipe"
	case m&fs.ModeDevice != 0:
		return "device"
	case m&fs.ModeSocket != 0:
		return "socket"
	default:
		return "special file"
	}
}

// BytesSource wraps an in-memory blob as a Source, mainly for tests and
// probes of spooled uploads. bytes.Reader already satisfies the interface
// (ReadAt plus Size).
func BytesSource(b []byte) Source {
	return bytes.NewReader(b)
}

type readerAtSource struct {
	io.ReaderAt
	size int64
}

func (s readerAtSource) Size() int64 { return s.size }

// ReadFull reads exactly len(p) bytes from src at off. It exists because
// the io.ReaderAt contract permits a read ending exactly at the end of
// the source to return io.EOF alongside a full buffer; demuxers that
// checked only the error would misread that as failure (or worse, as a
// clean end of stream once the io.EOF is unwrapped upstream). Full reads
// return nil, short ones io.ErrUnexpectedEOF, and real failures pass
// through.
func ReadFull(src io.ReaderAt, p []byte, off int64) error {
	n, err := src.ReadAt(p, off)
	switch {
	case n == len(p):
		return nil
	case err == nil || err == io.EOF:
		return io.ErrUnexpectedEOF
	default:
		return err
	}
}

// ShortRead classifies a [ReadFull] failure on a demuxer's own structure. The
// two cases wear the same error type and mean opposite things: a source that
// ended early is a file too short for what it declares, which is damage a
// caller cannot convert away, while anything else is the bytes not being
// fetchable at all, which says nothing about the file. Wrapping both as one
// code told an operator to re-rip a healthy file whose disk had a bad day, and
// told a monitoring dashboard that a truncated upload was an I/O incident.
func ShortRead(msg string, err error) error {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return waxerr.Wrap(waxerr.CodeMalformedInput, msg, err)
	}
	return waxerr.Wrap(waxerr.CodeSourceUnreadable, msg, err)
}

// Track describes one elementary stream in a container.
type Track struct {
	// ID is the track identifier that packets reference: a demuxer must
	// tag every Packet.Track with the ID of the Track it belongs to.
	ID          int
	Codec       codec.ID
	CodecConfig []byte
	Fmt         audio.Format
	// DemuxerVersion names the revision of the demuxer's reading of the
	// file, spelled <name>-demux-<n>. It is a cache-key term: a
	// demuxer bumps it when a change makes it deliver other samples for a
	// file that has not changed (another track, another trim, another
	// landing). Empty for a demuxer that has not revised since the term
	// existed, so its sources keep their keys.
	DemuxerVersion string
	// Samples is the track length in samples after gapless trimming, or
	// -1 when unknown.
	Samples int64
	// Delay and Padding are the container-signaled gapless trims
	// (LAME tag, iTunSMPB, Opus pre-skip, edit lists), in samples. For a
	// container that states its trims per packet (Packet.Padding), Padding is
	// the trims that run unbroken to the end: the last packet's and, while
	// every packet after it is trimmed whole, the one before's. A trim
	// longer than the last packet is stated that way.
	Delay   int64
	Padding int64
	// MidPadding is the samples trimmed inside the run by per-packet trims
	// that audio follows (Packet.Padding, Packet.Skip). Three containers
	// state them: Matroska, whose walk finds them, so it is zero there until
	// a walk has run; a bare MP3 of files joined end to end, which states at
	// open the trims at the joins its headers name and takes in those a walk
	// finds; and a chained Ogg file (Chained), whose walk counts the trims at
	// its seams, each link's end trim and the next one's front trim, with
	// TrimsUnread set until it has. It is zero on every other container.
	//
	// It is what a packet copy has to know and a trailer cannot say. The
	// delivered audio is already right either way (a reader drops each
	// packet's own trim in place), and the trims are already out of Samples,
	// so nothing about the decoded stream needs this. What needs it is a rung
	// that moves packets instead of samples: an output container carries one
	// end trim, so a copy into anything but Matroska would play the trimmed
	// frames back as audio. The copy rung declines on it for every other
	// destination, and a cut carries the same answer for the trims its kept
	// packets hold (see MidTrims); the transcode rung, which trims in PCM,
	// serves what they decline. No destination carries a front trim
	// (Packet.Skip).
	MidPadding int64
	// MidTrims lists the trims MidPadding sums, one per packet trim in stream
	// order, each placed on the raw decode timeline (see PacketTrim). A cut
	// needs the positions and a copy does not: past an inner trim every packet
	// starts at a grid position minus the trims so far, so a window edge
	// computed on the track's own timeline lands inside a packet unless the
	// trims before it are added back, which is what the list is for.
	//
	// A walk records a bounded number of them and keeps summing MidPadding
	// past that, so a list whose samples add up to less than MidPadding is
	// incomplete; MidTrimsComplete says which. Nil until a walk has run.
	MidTrims []PacketTrim
	// TrimsUnread marks Padding, MidPadding and MidTrims as not read yet, so
	// a zero there means unknown where on any other track it means none.
	// Matroska states its trims on its packets (Packet.Padding), a
	// fragmented MP4 whose edit list rounds its length has only a bound for
	// its end until the fragments are counted, and a chained Ogg file's
	// seams trim the packets that hold them. Walk reads them and clears it.
	// A bare MP3 leaves it false though its head states no total: what a walk
	// may add there is the trims of files joined on, which a copy refuses
	// where it meets them (see waxflow's PlanRemux).
	TrimsUnread bool
	// SamplesExact marks Samples as an authoritative length rather than a
	// declared or advisory one: something read the payload and this is what it
	// found. Where the decoder over-produces past it (Ogg-Vorbis and Ogg-Opus,
	// whose last page granule is the playable end) it is also a truncation
	// instruction, and format.Media caps the decode there.
	//
	// It is set by a measurement, never by a header alone. A demuxer that
	// verifies its declared total against the payload at open sets it (flacn
	// and wv scan their tail for the closing frame, Ogg-FLAC reads the last
	// whole frame in its tail), and one that defers that work sets it when
	// Walk finishes. A whole read from the first packet that ends off it
	// withdraws it (SettleRead).
	// A total nothing checked leaves it false, so a mismatch stays a tolerated
	// oddity rather than a truncation.
	SamplesExact bool
	// SamplesAdvisory marks Samples as a total the decode is not expected to
	// match: fit for a duration to display, unfit for arithmetic that has to
	// add up. It and SamplesExact are mutually exclusive, since one says to
	// trim the decode to this number and the other says not to trust it; a
	// measurement that sets the first clears the second. It is a claim about
	// precision, which is what SamplesExact is not (that one is a truncation
	// instruction). An MP3's Xing count leaves both false: it is declared, not
	// estimated, and one that disagrees with the frames is damage rather than
	// imprecision. A WAV whose payload is byte-linear, and a FLAC or WavPack
	// whose open verified its declared total against the payload, are exact
	// outright.
	//
	// Six shapes reach it, for four different reasons. Two containers state a
	// duration in a time unit and have no sample count at all: ASF, in
	// 100-nanosecond ticks its own muxer accumulates from
	// millisecond-truncated packet times, and Matroska when it falls back to
	// the Info Duration. Measured on the ASF corpus, the declared total lands
	// on either side of the audio the packets hold, by up to a millisecond and
	// a frame; it is neither the source length nor the coded capacity, and no
	// reading of the file improves on it.
	//
	// The third is a count that is exact about the wrong thing: a WAV carrying
	// MP3 frames states its length in a fact chunk, which counts everything
	// those frames decode to, encoder delay and tail padding included, while
	// nothing in the file says where inside them the audio begins or ends. The
	// number is not rounded and it is not the track's length either, which is
	// the same practical answer: display it, do not sum it.
	//
	// The fourth is the second shape as any caller meets it: a Matroska Opus
	// or Vorbis track at open, whose exact total is a cluster walk away. No
	// open pays that walk, since the tail trim rides on the block that carries
	// it (see Packet.Padding), so the read is gapless either way and only the
	// number waits for Walk. A file with no Info Duration to fall back on
	// reports -1 with neither flag rather than an estimate it does not have.
	//
	// The fifth is a fragmented MP4's header duration, which is the same
	// reason in a third spelling: mvhd, mehd and mdhd state a duration about
	// the presentation rather than about the fragments, and every ffmpeg
	// fragmented shape writes zero there, so a writer that fills one (Smooth
	// Streaming, YouTube's itag 140) is making a claim nothing in the file
	// checks. A segment index is not advisory, because it counts subsegments
	// of this file; it is declared, like a sample table. Walk settles either.
	//
	// The sixth is damage: an Ogg stream whose last page completing a packet
	// states no granule. The last granule stated is short of the packets
	// after it, and nothing says where they end.
	//
	// Three things read it. A timeline refuses such a member, since a prefix
	// sum cannot survive the drift; measure it first (see ConcatSource.Track).
	// format.Media will not cap a decode at a rounded total, which it would
	// otherwise do for a track that also signals a gapless trim. And a
	// transcode projects no length into its muxer's headers from one, since a
	// projection the encoder then misses is a write failure.
	SamplesAdvisory bool
	// SamplesCounted marks an exact Samples counted by decoding the whole
	// stream, waxflow.MeasureLength's last route. A decode of the same source
	// that then delivers less is the build disagreeing with itself, not the
	// file holding less, and a span says so.
	SamplesCounted bool
	// SourceBitDepth is the depth the source stores samples at when that
	// differs from Fmt.BitDepth, 0 when the two agree. Two cases reach it.
	// audio.Format carries floats as float32, so a 64-bit float source
	// decodes at BitDepth 32 and probing it reports a number the file does
	// not hold. And a WavPack stream that stripped constant zero LSBs codes
	// a narrower depth than the word width its samples come back in, so a
	// 20-bit source decodes in 24-bit words. The pipeline reads Fmt.BitDepth
	// as before; only reporting surfaces prefer this.
	SourceBitDepth int
	// Default marks the container's designated default track.
	Default bool
	// FreeFormat marks MP3 frames of the free format, whose headers state no
	// bit rate: a frame is as long as every frame of its stream, which only
	// where its headers stand shows. The MP3 muxer can state no metadata
	// frame for such frames, so the copy rung declines the track for the
	// transcode rung, which encodes at a stated rate, and direct play
	// declines it too. The open sets it from the first frame; a stream
	// joined on behind frames of stated rates can hold such frames too, and
	// only a walk sets it for them, so a copy nothing walked refuses at the
	// first one.
	FreeFormat bool
	// Chained counts the links of a chained Ogg file behind its first, each
	// opening with its own codec configuration (Packet.Config); an open that
	// sees one states 1 until Walk counts them. The copy and cut rungs
	// decline a track with any.
	Chained int
	// LinkWidthsDiffer says a walk, a read to the end or a restored link table
	// of a chained file (Chained) met a link whose channel count is not its
	// first link's.
	// Such a link plays converted to the first link's width, so converting
	// the track's width, or a timeline normalizing it, is not each link's own
	// conversion, which a plan and a run refuse alike. It is false until a
	// walk says so, so a run still asks a chain that reaches it unwalked.
	LinkWidthsDiffer bool
	// LinkWidthsKnown says the pass that set LinkWidthsDiffer met every link,
	// so its false means one width. A span keeps both from its source.
	LinkWidthsKnown bool
	// Joined lists the streams joined into the track, as the walk of a
	// format.Media settles it (waxflow.MeasureLength returns it) and a track
	// made of that one keeps it. Nil until then, and for a file of one
	// stream. A demuxer that reads a file lists them through the Joined
	// interface alone, walked or not.
	Joined []JoinedStream
}

// JoinedStream is one of the streams a demuxer plays joined end to end as one
// track: a chained Ogg file's link, or a bare MP3 or ADTS file behind another.
// Its bytes are a file of their own, so a tag library reads its tags from them.
// What the newest one's end tells (Samples, End, and Unread where its tags lie
// there) is settled once a read or a walk has met that end.
type JoinedStream struct {
	// Start is its first sample on the track's timeline, and Samples how many
	// it plays, -1 until its end is met.
	Start, Samples int64
	// Offset and End are its bytes in the file, tags and all, End -1 until it
	// is met. Ranges need not tile the file: an Ogg link that plays nothing is
	// in none, and a tail that does not play lies behind the last.
	Offset, End int64
	// Unread says it holds tags no reader of the whole file takes. One takes
	// the tags the file opens with, or the APEv2 or ID3v1 tag it ends with
	// where it opens with none. Tags that say nothing of a recording, an
	// encoder's stamp or a level, are not Unread, and neither is one at the
	// end of the file that repeats the one it opens with, as a tagger writes
	// both.
	Unread bool
	// Member is the timeline member whose file it lies in, the first of those that
	// play one file (waxflow.ConcatSource.Source), 0 off a timeline.
	Member int
}

// PacketTrim is one trim inside a run: a Packet.Padding on a packet audio
// follows, or a Packet.Skip, placed on the raw decode timeline, which is the
// sum of every packet's Dur and the timeline a packet grid is laid on. The
// trimmed samples occupy [Pos, Pos+Samples), the tail of the packet ending at
// Pos+Samples for a Padding and the head of the one starting at Pos for a
// Skip, so a trim never crosses a packet boundary and Samples never exceeds
// the packet. A packet trimmed whole is a Padding.
type PacketTrim struct {
	Pos     int64
	Samples int64
}

// MidTrimsComplete reports whether MidTrims accounts for the whole of
// MidPadding: every inner trim the walk summed is listed with its position.
// A walk that hit its recording bound leaves the list short, and a track
// nothing walked has no list at all; both say the same thing to a cut, which
// cannot place windows around trims it cannot see.
func (t Track) MidTrimsComplete() bool {
	var n int64
	for _, tr := range t.MidTrims {
		n += tr.Samples
	}
	return n == t.MidPadding
}

// UnusableFormat wraps an [audio.Format] Valid failure on a format a demuxer
// read out of a file, and picks the code Valid cannot.
//
// Valid answers one question with one code, and a file asks two. A format past
// this build's caps (more channels than the pipeline mixes, an integer depth
// wider than it carries) is a stream we decline: unsupported-format, and a
// caller can act on it. A rate of zero, no channels at all, or a layout that
// contradicts the channel count is the file stating something no format
// allows: malformed-input, and nobody can act on it. Valid's own
// invalid-request belongs to a caller-supplied format and never to a file's.
func UnusableFormat(prefix string, f audio.Format, err error) error {
	// Walked in the order [audio.Format.Valid] checks, so the code always
	// describes the failure the message names. Deciding from the shape alone
	// would classify {Rate: 0, Channels: 9} as unsupported while the message
	// said "rate 0 must be positive".
	code := waxerr.CodeMalformedInput
	switch {
	case f.Rate <= 0, f.Channels < 1:
	case f.Channels > audio.MaxChannels:
		code = waxerr.CodeUnsupportedFormat
	case f.Layout != 0 && f.Layout.Count() != f.Channels:
	case f.Type == audio.Int && f.BitDepth > 32:
		code = waxerr.CodeUnsupportedFormat
	}
	return waxerr.Wrap(code, prefix+": unusable format", err)
}

// Packet is a codec packet routed to a track.
type Packet struct {
	Track int
	// Padding is the number of samples at the end of this packet's decoded
	// output that are not audio, stated by the container per packet
	// (Matroska's DiscardPadding). A reader drops them from that packet's
	// output, so delivery is gapless with no total in hand.
	//
	// The timeline excludes them: the next packet starts at
	//
	//	PTS + Dur - min(Padding, Dur)
	//
	// so a position a demuxer reports, a cluster anchor a walk stamps, and a
	// landing a seek returns are all on the timeline the reader delivers, and
	// a seek across an inner trim lands where it says. Dur stays the frame's
	// own decoded length, which is what a decoder produces before the trim.
	// A walk's raw total counts the trims that run unbroken to the end and no
	// other, since those are the track's end trim (Track.Padding) and
	// SettleLength takes it off again.
	//
	// A muxer writes it only if its container states trims per packet
	// (Matroska's does); the rest never see one, because the copy rungs
	// decline before a packet carrying an inner trim moves (see
	// Track.MidPadding).
	Padding int64
	// Skip is the number of samples at the start of this packet's decoded
	// output that are not audio: the front trim of an MP3 stream joined onto
	// another, which opens behind the joint with its own encoder delay. A
	// reader drops them as it drops Padding, and the timeline excludes both:
	// the next packet starts at
	//
	//	PTS + Dur - min(Skip + Padding, Dur)
	//
	// Skip + Padding never exceeds Dur, and a packet trimmed whole states it
	// as Padding. No muxer writes one, so a copy refuses a packet carrying
	// one, and a stream's own front trim stays Track.Delay.
	Skip int64
	// Lost is the number of samples a hole just before this packet took, as
	// the container's own positions measure it (FLAC frames carry theirs). A
	// reader delivers that many samples of silence before this packet's
	// output, so everything after a hole sits where the stream places it and
	// a declared exact length is still what a read delivers. Zero except on
	// the first packet after a hole, which also has Discont set. A reader
	// that delivers the silence counts it (format.Info.Lost), since the
	// length then no longer says how much of the stream is the file's own.
	// A copy hands it to a muxer only where the packets state their own
	// positions (WavPack), whose length then counts it; elsewhere it writes
	// silent frames into the hole first.
	Lost int64
	// Torn is whether the container finds no other packet where this one ends, as
	// where a recording lacks bytes: it may hold the head of one packet and the
	// tail of another. A reader tells a decoder that asks (codec.Mender).
	Torn bool
	// Config is the codec configuration of the chained stream (Track.Chained)
	// this packet is the first delivered from, from which a reader builds its
	// decoder afresh; nil otherwise. Borrowed, like Data. A chained stream of
	// another rate than the track's plays converted to it: its packets' PTS
	// and Lost are on the track's timeline, and their Dur, Skip and Padding
	// are its own samples, so the arithmetic above does not hold for its
	// packets, and a reader places them by PTS.
	Config []byte
	codec.Packet
}

// DemuxerOptions configures a demuxer.
type DemuxerOptions struct {
	// Strict turns tolerated damage (the Warnings list) into errors.
	Strict bool
	// Base is where the source's byte 0 sits in the file it was cut from
	// (the bytes behind a leading ID3v2 tag). A demuxer adds it to every
	// offset it reports.
	Base int64
	// Lead is what whoever cut the source out of the file found in front of
	// it and left out, such as bytes between a leading tag and the stream, at
	// file offsets. A demuxer reports it ahead of its own findings, so every
	// reader of its warnings and its damage count sees one list.
	Lead []Warning
	// Front is what a leading ID3v2 tag left out in front of the source says of
	// the recording: its title, album and track number, as far as it states
	// them, under canonical uppercase keys. It is empty for a tag that says
	// something else of it, and nil with no tag, or one that holds an encoder's
	// stamp or a level and no more. A reader of the file takes that tag, so of
	// streams joined end to end only the others' go unread (JoinedStream).
	Front map[string][]string
}

// Demuxer yields a container's tracks and packets. ReadPacket returns
// the bare io.EOF sentinel after the last packet; consumers compare with
// ==, so wrapped errors that happen to contain io.EOF in their chain
// (an I/O failure mid-stream, say) are never mistaken for a clean end.
// Implementations may reuse pkt.Data across calls; consumers copy what
// they keep.
type Demuxer interface {
	Tracks() []Track
	ReadPacket(pkt *Packet) error
}

// Seeker is implemented by demuxers that can reposition. SeekSample lands
// on the nearest sync point at or before the target sample and returns the
// landed position; sample-exact landing is format.Media's job, via
// decode-and-discard pre-roll from there. When the stream has no sync
// point at or before the target (its first frame starts later, say after
// tolerated damage at the head), the landing is the earliest sync point
// and may exceed the target; consumers treat the returned position as
// authoritative either way. A seek that runs a walk to place its landing
// (Walker) reads ctx as the walk does, and a context that has ended stops it
// with CodeCanceled, the walk paused where the next seek or Walk resumes it. A
// source that fails a read the landing hangs on fails the seek, with
// CodeSourceUnreadable: a landing short of the target for it would have the
// caller decode all that lies between.
type Seeker interface {
	SeekSample(ctx context.Context, track int, sample int64) (landed int64, err error)
}

// Indexer is implemented by demuxers whose seeking builds an expensive
// source index (exact frame tables, seek tables) worth persisting across
// sessions: the cacheDir/idx sidecar. Both methods are cheap when there
// is nothing to do.
type Indexer interface {
	// KeepsIndex reports whether this open has an index to persist at all,
	// fixed at the open. Some formats keep one per file: a WAV or an AIFF-C
	// carrying MP3 frames does and the same container carrying PCM does
	// not, and an ASF keeps a frame count for WMA v1/v2 and none for Pro,
	// Voice or Lossless.
	KeepsIndex() bool
	// IndexSnapshot serializes the index built so far, or nil when it is
	// not worth keeping (too small, or unchanged since RestoreIndex).
	IndexSnapshot() []byte
	// RestoreIndex adopts a previously snapshotted index and reports
	// whether the blob was accepted. Implementations validate the blob
	// against the open source and reject anything inconsistent, so a
	// stale or foreign blob degrades to a fresh walk, never to bad
	// positions.
	RestoreIndex(blob []byte) bool
}

// WarningKind separates the two things a demuxer has to say about a file it
// accepted. Strict mode escalates one and not the other, and a probe reports
// them under different names, so the kind is carried rather than inferred from
// wording.
type WarningKind int

const (
	// Damage is the file deviating from its own format in a way this demuxer
	// worked around: a truncated table, a duplicate chunk, a sample running
	// past the end. Strict mode escalates it to an error, because strict
	// exists to reject real-world mess for conformance runs.
	//
	// It is the zero value on purpose: a Warning built out of tree without
	// naming a kind lands on the side that gets escalated rather than the one
	// that is silently tolerated.
	Damage WarningKind = iota
	// Note is the file being well formed and this build doing something with
	// it a caller should know: ignoring a stream it cannot use, capping a list
	// at its own limit, rescaling a timeline, or synthesizing less than the
	// codec describes. Strict never escalates a Note, since refusing a
	// conformant file because a decoder is scoped below it would say the file
	// is broken when it is not.
	Note
)

// Warning is a structured remark about input this demuxer accepted but a
// caller should know about, surfaced through probe results. Kind says which of
// the two it is; see [WarningKind].
type Warning struct {
	// Offset is the oddity's byte position in the file, -1 when not
	// localized.
	Offset int64
	Msg    string
	Kind   WarningKind
}

// Warner is implemented by demuxers that record Warnings: tolerated damage, or
// a decoder limitation against a well-formed file.
type Warner interface {
	Warnings() []Warning
}

// Damaged is implemented by a demuxer that counts the damage it meets, every
// warn its Warnings list's cap and de-duplication keep out included, so a
// caller can tell whether a read met any since it last looked.
type Damaged interface {
	DamageCount() int
}

// Truncated is implemented by a demuxer that can say how many samples a
// track's header declares past the end of what its payload holds: the audio a
// file cut short lost off its end. A demuxer counts it where it reports that
// shortfall as Damage and adopts the shorter length, on the timeline that
// length is on: the settled Track.Samples is what is there and this is how
// much more the file claimed, so frames that were only end padding count
// nothing. Unlike a hole (Packet.Lost) nothing stands in for it in a read,
// which simply ends.
//
// It is 0 for a whole file, for a track that states no length to fall short
// of (the length a header declares, or one the open measured), and for a
// claim the demuxer cannot count in samples (ASF's packets, a Matroska
// Duration). A demuxer whose walk is deferred (Walker) knows it once
// that walk, or a read to the end of the payload, has held the declared count
// against what is there. One that checks its length at open (WavPack, and
// FLAC native or in Ogg) adds what an exact length states past the end of a
// read from the first packet: samples that read does not deliver, some of
// which a seek may still reach.
type Truncated interface {
	TruncatedSamples(track int) int64
}

// TruncatedOf is how many samples d's track is truncated by, 0 for a demuxer
// that keeps no count.
func TruncatedOf(d Demuxer, track int) int64 {
	if t, ok := d.(Truncated); ok {
		return t.TruncatedSamples(track)
	}
	return 0
}

// Unplayed is implemented by a demuxer whose track can end in front of audio
// the file goes on with: a chained Ogg file, at a link of another codec or of a
// format that does not convert to the track's. It counts the bytes from there
// to the end of the file, once a read or a walk has come so far. The file is
// not damaged, so Strict takes it.
type Unplayed interface {
	UnplayedBytes() int64
}

// UnplayedOf is the bytes behind d's track that it does not play, 0 for a
// demuxer that keeps no count.
func UnplayedOf(d Demuxer) int64 {
	if u, ok := d.(Unplayed); ok {
		return u.UnplayedBytes()
	}
	return 0
}

// Joined is implemented by a demuxer that plays streams joined end to end as
// one track. It lists them in the order they play, as far as a read or a walk
// has come, nil while it has met no more than one. A list handed out never
// changes, and its reader does not change it.
type Joined interface {
	JoinedStreams() []JoinedStream
}

// JoinedOf is the streams d plays joined, nil for a demuxer that lists none.
func JoinedOf(d Demuxer) []JoinedStream {
	if j, ok := d.(Joined); ok {
		return j.JoinedStreams()
	}
	return nil
}

// UnreadJoined counts the streams among streams whose tags go unread. One that
// several entries are spans of, as in a timeline's list, counts once.
func UnreadJoined(streams []JoinedStream) int {
	type stream struct {
		member int
		offset int64
	}
	unread := map[stream]bool{}
	for _, s := range streams {
		if s.Unread {
			unread[stream{s.Member, s.Offset}] = true
		}
	}
	return len(unread)
}

// JoinedWithin is streams as the window [from, to) of their timeline plays
// them, to below 0 for its end: those it holds any of, placed on the window's
// timeline and cut to it. Each is held to its own extent, so streams may have
// gaps and overlaps. streams is left as it is.
func JoinedWithin(streams []JoinedStream, from, to int64) []JoinedStream {
	var out []JoinedStream
	for _, s := range streams {
		at, n := max(s.Start, from), s.Samples // it plays n samples from at on
		if n >= 0 {
			if n -= at - s.Start; n <= 0 {
				continue
			}
		}
		if to >= 0 {
			if at >= to {
				continue
			}
			if n < 0 || n > to-at {
				n = to - at
			}
		}
		s.Start, s.Samples = at-from, n
		out = append(out, s)
	}
	return out
}

// DamageOf is the damage d has met: its own count where it keeps one, else the
// Damage entries among its warnings.
func DamageOf(d Demuxer) int {
	if c, ok := d.(Damaged); ok {
		return c.DamageCount()
	}
	n := 0
	if w, ok := d.(Warner); ok {
		for _, x := range w.Warnings() {
			if x.Kind == Damage {
				n++
			}
		}
	}
	return n
}

// Walker is implemented by demuxers whose open defers a walk of the payload:
// a frame index built lazily (MP3, bare or inside a WAV or an AIFF-C; ADTS),
// a cluster walk behind an advisory length (Matroska), a fragmented MP4's
// run of moof headers behind whatever its head declared, a WMA v1/v2
// track's frame count behind ASF's rounded duration, or the links of a
// chained Ogg file (Track.Chained), behind no length.
// Walk finishes that walk through the owner's normal warn path, so under
// Strict damage past the head becomes the malformed error and under
// tolerance it lands in Warnings.
// Walked reports whether the walk has run to the end of the payload: a run
// read to its end where the read is the walk (an MP3 frame index, a WMA v1/v2
// frame count), a restored complete index, a walk taken at open. A walk that
// ended early, refused under Strict or stopped by a read failure, is not
// finished, and Walk called again stops at the same place. A finished
// walk has measured the payload, and the track reports that length. A
// strict probe calls Walk and the daemon's job gate reads Walked; they are
// two views of one state on the same types, which is why one interface
// carries both. A demuxer that confirms everything at open does not
// implement it, and Open never calls Walk, and no open reads a payload: a
// Matroska track's tail trim rides on the block that carries it
// (Packet.Padding), so its exact total can wait for Walk. A read finds damage
// where it lies. Walk leaves the packet position where it was.
//
// Walk reads ctx before every step (a frame, a moof, an element, a packet);
// a context that has ended pauses the walk there with CodeCanceled: nothing
// is settled or latched, Walked reads false, and the next Walk resumes where
// it stopped. A finished walk returns nil whatever ctx says. A seek that runs
// the same walk reads its own context the same way (Seeker).
//
// A Walk after a complete restore costs nothing and still settles: the
// sidecar's index already reaches the end, so the walk has nothing to do and
// only the measurement it implies is applied.
type Walker interface {
	Walk(ctx context.Context) error
	Walked() bool
}

// WalkCanceled is the error a walk returns when ctx has ended, nil while it
// has not; prefix is the owner's public container name with its separator.
func WalkCanceled(ctx context.Context, prefix string) error {
	if err := ctx.Err(); err != nil {
		return waxerr.Annotate(prefix+"walk canceled", err)
	}
	return nil
}

// Measurer measures a track whose open did not call its length exact,
// decoding nothing and leaving the track as it was. One reads headers alone;
// another reads the packets as a read does, at a read's cost. A negative
// answer says it has none; ctx stops it between steps.
type Measurer interface {
	MeasureSamples(ctx context.Context, track int) (int64, error)
}

// MaxWarnings caps what a Warnings list keeps of each kind.
const MaxWarnings = 64

// Warnings is the list a demuxer records its findings in. Damage is listed up
// to MaxWarnings entries and deduplicated, and counted past both, so a file
// damaged on every block cannot grow the list without bound and a block met
// twice is listed once; notes are listed on their own cap and take no damage
// slot. The zero value is ready to use.
type Warnings struct {
	list   []Warning
	damage int // every Damage recorded, listed or not
	kept   int // Damage entries in list
	notes  int // Note entries in list
}

// Damage records tolerated damage at off.
func (w *Warnings) Damage(off int64, msg string) {
	w.damage++
	x := Warning{Offset: off, Msg: msg, Kind: Damage}
	if w.kept < MaxWarnings && !slices.Contains(w.list, x) {
		w.list = append(w.list, x)
		w.kept++
	}
}

// Note records a finding Strict must not escalate, at off.
func (w *Warnings) Note(off int64, msg string) {
	if w.notes < MaxWarnings {
		w.list = append(w.list, Warning{Offset: off, Msg: msg, Kind: Note})
		w.notes++
	}
}

// List is what was listed, in order. The slice is the list's own.
func (w *Warnings) List() []Warning { return w.list }

// DamageCount is every damage recorded, the cap and the dedup aside.
func (w *Warnings) DamageCount() int { return w.damage }

// WarningsMark is a point in a Warnings list a speculative scan can be rolled
// back to.
type WarningsMark struct{ list, kept, notes, damage int }

// Mark is where the list stands now.
func (w *Warnings) Mark() WarningsMark {
	return WarningsMark{list: len(w.list), kept: w.kept, notes: w.notes, damage: w.damage}
}

// Since is what was listed after m.
func (w *Warnings) Since(m WarningsMark) []Warning { return w.list[m.list:] }

// Rollback drops what was recorded after m, the count included.
func (w *Warnings) Rollback(m WarningsMark) {
	w.list, w.kept, w.notes, w.damage = w.list[:m.list], m.kept, m.notes, m.damage
}

// Muxer writes one audio track to a container. Muxers are single-track by
// design; track selection happens upstream in the engine, and End takes
// that track's Trailer for gapless finalization.
//
// A muxer whose NeedsSeek reports true requires a writer it can seek for
// header back-patching; the engine gives jobs a file and refuses live
// streams. Muxers with NeedsSeek false write a compliant stream to a plain
// io.Writer and use seekability, when present, only to improve the result
// (exact sizes instead of streaming placeholders). Seekability is probed,
// not read off the method set (see internal/muxseek).
//
// WritePacket must not retain pkt.Data past the call: it writes the payload
// through, or copies what it holds. This is the reciprocal of the Demuxer
// contract above, and remux is what makes it load-bearing rather than
// incidental. An encoder's packets are borrowed for the emit callback alone
// (see codec.Encoder), and a demuxer's are reused across ReadPacket calls, so
// a muxer feeding straight from either sees its payload overwritten under it.
// The corruption would be cross-packet and silent, which no test over a single
// packet can catch, so the rule is stated rather than left to hold by
// construction.
type Muxer interface {
	Begin(tracks []Track) error
	WritePacket(pkt Packet) error
	End(trailer codec.Trailer) error
	NeedsSeek() bool
}
