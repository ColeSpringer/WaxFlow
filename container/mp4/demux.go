package mp4

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/codecname"
	"github.com/colespringer/waxflow/container/internal/diag"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/internal/satmath"
	"github.com/colespringer/waxflow/waxerr"
)

var (
	_ container.Demuxer   = (*Demuxer)(nil)
	_ container.Seeker    = (*Demuxer)(nil)
	_ container.Warner    = (*Demuxer)(nil)
	_ container.Chapterer = (*Demuxer)(nil)
	_ container.Tagger    = (*Demuxer)(nil)
	_ container.Damaged   = (*Demuxer)(nil)
)

// DemuxerVersion is this demuxer's term in the cache key, carried
// by every MP4 track. Bump it for a change that makes the demuxer deliver
// other samples, tags or chapters for a file that has not changed.
const DemuxerVersion = "mp4-demux-7"

// Chapter is one parsed chapter marker, timed in the movie timeline. It
// aliases the container-level type so demuxer chapters feed muxer options
// (and the metadata mapper) without conversion.
type Chapter = container.Chapter

// Demuxer reads one audio track from an ISO base media file. It selects
// the sound track, exposes it as a single track (ID 0), and reads sample
// packets from mdat on demand.
type Demuxer struct {
	src  container.Source
	size int64

	track    container.Track
	sel      *track // the selected audio track's parsed detail
	brands   []string
	chapters []Chapter
	stores   tagStores // the movie's tags and its sound track's, canonical keys
	log      diag.Log

	movieTimescale int64  // mvhd timescale (ticks per second)
	movieDuration  int64  // mvhd duration in movie ticks, 0 when unstated
	chpl           []byte // the Nero chpl payload read, nil when none holds chapters

	// iTunes iTunSMPB gapless fields, in samples; valid only when smpbOK.
	smpbDelay int64
	smpbPad   int64
	smpbTotal int64
	smpbOK    bool

	// seekPreroll is how many samples before the target SeekSample lands
	// so the decoder's inter-frame state (AAC's IMDCT overlap) converges;
	// format.Media discards the difference for a sample-exact seek.
	seekPreroll int64
	// mp3Overhead is what one Layer III frame spends ahead of its main data,
	// for the bit-reservoir half of the backoff. Set only for an MP3 track.
	mp3Overhead int64

	cur int64 // next sample index ReadPacket delivers
	// curChunk is the chunk d.cur currently falls in, for a uniform table.
	// A hint, not state to trust: every read checks it against the index and
	// searches again when it no longer holds.
	curChunk int

	// Fragmented (CMAF) reading state, populated when the movie carries an
	// mvex box; the samples then live in moof+mdat fragments rather than the
	// (empty) moov sample table. See fragdemux.go.
	fragmented bool
	// bareSegments marks the NewFragmentedDemuxer path: an out-of-band init
	// plus a media source of segments, where the caller owns the
	// presentation's length and the head's durations describe a whole
	// presentation this source holds one piece of.
	bareSegments bool
	// fragmentDuration is mehd's, in movie ticks: the fragmented movie's own
	// statement of how long its fragments run to. 0 when unstated.
	fragmentDuration int64
	// trexes are the mvex per-track sample defaults, in box order. A traf
	// takes its own track's (trexFor).
	trexes     []trexDefaults
	fragStart  int64        // offset of the first top-level box after moov
	fragOff    int64        // next top-level box the fragment iterator reads
	fragQueue  []fragSample // the current fragment's samples
	fragIdx    int
	moofHeads  moofHeads // the first moofs' heads, for firstFragmentHead
	fragDecode int64     // running decode time (samples) for the next sample's PTS
	// fragTruncated is how far the head's declared length runs past what the
	// fragments hold (container.Truncated), and fragCompared marks the one
	// comparison that finds it as made: by Walk, or by a read reaching the end
	// of the fragments. fragRun is the raw run the reader's own fragments
	// have reached, which is that read's measure when no scan has made one.
	fragTruncated int64
	fragCompared  bool
	fragRun       int64
	// fragSlack is how far under the edit list's length the fragments may
	// end and still hold all it states: the rounding of a coarse duration.
	fragSlack int64
	// fragLead is what an Opus track's first fragment sample decodes past the
	// duration it is timed at, counted in ahead of every instant after
	// fragLeadAt, where that sample begins in ticks (opusLead).
	fragLead, fragLeadAt int64
	// fragTicks is where the fragment in flight begins on the media's own tick
	// timeline, which is the unit a tfdt states. It exists for the fragments
	// that carry none: their position is the sum of every prior sample's raw
	// duration, and rescaling that sum once is not the number summing the
	// per-sample rescales gives, since each of those floors. A traf without a
	// tfdt has to land where one carrying it would, so the sum is kept in
	// ticks and converted at each fragment boundary. Identical to fragDecode
	// whenever the media timescale is the sample rate, which is the norm.
	fragTicks int64
	// fragIndex is the fragment map the scan builds, a seek's or a Walk's:
	// where each fragment starts in the file and on the output timeline, as
	// far as the scan got; see fragwalk.go.
	fragIndex []fragEntry
	// fragIndexed is set once the fragment map has been built; fragWalked once
	// the length has actually been settled from it. Two flags, because a seek
	// needs the first and Walked answers for the second (see Walked).
	fragIndexed bool
	fragWalked  bool
	// fragScan is where the fragment scan stands between runs (see
	// indexFragments).
	fragScan fragCursor

	// w is the shared read-ahead window over mdat sample data.
	w srcwin.Window
}

// NewDemuxer parses the movie header and positions on the first sample.
// The returned Demuxer implements container.Seeker and container.Warner.
func NewDemuxer(src container.Source, opts *container.DemuxerOptions) (*Demuxer, error) {
	d := &Demuxer{src: src, size: src.Size(),
		w: srcwin.New(src, src.Size(), "mp4: reading sample data"), log: diag.New("mp4: ", opts)}
	if err := d.parse(); err != nil {
		return nil, err
	}
	return d, nil
}

// warn records tolerated damage, or fails in strict mode.
func (d *Demuxer) warn(off int64, format string, args ...any) error {
	return d.log.Warn(off, format, args...)
}

// note records a Warning that Strict must not escalate: a limitation of this
// decoder against a file that is well formed, rather than damage in the file.
//
// warn is for mess, and Strict turns mess into an error for conformance runs.
// An HE-AAC config is not mess; it is a conformant file whose high band this
// decoder does not synthesize. Routing that through warn would make
// `probe --strict` reject valid HE-AAC files as malformed, which is why this
// path exists and why it cannot fail.
func (d *Demuxer) note(off int64, format string, args ...any) {
	d.log.Note(off, format, args...)
}

// parse scans the top-level boxes up to and including moov, reads moov into
// memory, builds the track tree, and selects the audio track.
//
// It stops at the moov because nothing after one is read here, for any movie.
// The walk derives exactly four things (sawFtyp, the brands, the moov payload,
// and fragStart), and a damaged chain past the moov already broke out of the
// loop silently. Running on to EOF cost two header reads per fragment on a
// fragmented movie, end to end, on the raw source with no srcwin coalescing:
// a six-second file with 39 fragments paid 39 ranged round trips for boxes
// nobody looked at. Whatever a fragmented open does need from past the moov
// (a sidx, the fragment iterator) is read by the paths that want it, from
// fragStart, and bounded by the first moof rather than by the file.
//
// Two odd inputs answer differently now, and both answers are at least as
// defensible as the old one. An ftyp written after the moov earns the "no ftyp
// box" note, since that is what the head holds. And of two moov boxes the
// first wins where the last used to: reading a movie's description from the
// box that follows its samples was never the intent.
func (d *Demuxer) parse() error {
	var moov []byte
	sawFtyp := false
	off := int64(0)
	var cut error // why the moov's whole boxes are all there is of it
	cutAt := int64(0)
	for off < d.size {
		b, err := d.readBox(off, d.size)
		if err != nil {
			// A damaged top-level chain is unrecoverable: unlike a page
			// stream there is no resync, so stop where we are. If moov was
			// already found, use it; otherwise report the damage, unless it
			// is a moov the source ends inside, whose whole boxes may still
			// hold the movie (readCutMoov).
			if moov != nil {
				break
			}
			whole, rerr := d.readCutMoov(off)
			if rerr != nil {
				return rerr
			}
			if whole == nil {
				return err
			}
			moov, cut, cutAt = whole, err, off
			d.fragStart = d.size
			break
		}
		switch b.typ {
		case "ftyp":
			sawFtyp = true
			d.readBrands(b)
		case "moov":
			if b.payloadLen() > maxMoovBytes {
				return malformed("moov box of %d bytes exceeds the %d cap", b.payloadLen(), int64(maxMoovBytes))
			}
			moov = make([]byte, b.payloadLen())
			if err := container.ReadFull(d.src, moov, b.payloadOff()); err != nil {
				return err
			}
			// Fragments (moof+mdat) of a fragmented movie follow moov; record
			// where the fragment iterator starts scanning.
			d.fragStart = b.off + b.size
		}
		if moov != nil || b.toEnd {
			break
		}
		off = b.off + b.size
	}
	if !sawFtyp {
		// Reached only through an extension hint, since Match requires an ftyp
		// to sniff at all. So the caller has said this is an MP4-family file
		// and the first box is not ftyp: a QuickTime .mov, which the format
		// does not require one of, or a damaged .m4a. Nothing here can tell
		// them apart, and calling it damage refuses every conformant .mov, so
		// this reports what the demuxer saw and leaves the judgement out.
		d.note(0, "no ftyp box")
	}
	if moov == nil {
		return malformed("no moov box")
	}
	tracks, err := d.parseMoov(moov)
	if err == nil {
		err = d.selectAudio(tracks)
	}
	if cut != nil {
		// What the cut left is not a movie this opens: the cut is the answer,
		// unless the source failed, which is its own. A moov cut in its sound
		// track's tables is refused as it always was.
		switch waxerr.CodeOf(err) {
		case waxerr.CodeMalformedInput, waxerr.CodeUnsupportedFormat:
			return cut
		}
		// Nor is one whose samples all lie past the cut: a faststart file's
		// mdat follows its moov, so a download cut in the moov's cover holds
		// none of the audio.
		if err == nil && d.sel.st.total == 0 {
			return cut
		}
		// One that opens is damage, as a file cut short in its samples is.
		if err == nil {
			err = d.warn(cutAt, "moov at %d runs past the end of the file; reading the boxes it holds whole", d.log.At(cutAt))
		}
	}
	return err
}

// readBrands records the ftyp major and compatible brands, for diagnostics.
func (d *Demuxer) readBrands(b box) {
	buf := make([]byte, min(b.payloadLen(), 256))
	if container.ReadFull(d.src, buf, b.payloadOff()) != nil {
		return
	}
	for i := 0; i+4 <= len(buf); i += 4 {
		if i == 4 {
			continue // minor_version, not a brand
		}
		if brand := trimBrand(buf[i : i+4]); brand != "" {
			d.brands = append(d.brands, brand)
		}
	}
}

// selectAudio picks the FIRST sound track carrying a codec we decode, builds
// its container.Track, and resolves gapless trims and chapters.
//
// First rather than best: there is no codec preference, so which track a
// multi-audio movie delivers is the file's ordering, and every codec added to
// decodableAudio can therefore change the answer for a movie that carries it
// ahead of one already decoded. That is the policy rather than an oversight —
// a preference order would be this package inventing one — and a caller that
// needs a particular track selects it itself.
func (d *Demuxer) selectAudio(tracks []*track) error {
	var sel *track
	var foundCodecs []string
	var stsdErr error
	named := 0 // entries in foundCodecs that are a codec name, not "unknown"
	for _, t := range tracks {
		if t.handler != "soun" {
			continue
		}
		if t.codec == "" {
			// A sound track with no codec failed to parse its sample
			// description or carried none we could read; parseStbl deferred
			// the reason here rather than rejecting a file whose other audio
			// track is fine.
			if stsdErr == nil {
				stsdErr = t.stsdErr
			}
			foundCodecs = append(foundCodecs, unnamedCodec)
			continue
		}
		if t.external {
			// Its sample table counts offsets into a file this is not, so it
			// is passed over like a codec with no decoder, and a later track
			// can still be chosen.
			foundCodecs = append(foundCodecs, string(t.codec)+" in another file")
			if string(t.codec) != unnamedCodec {
				named++
			}
			continue
		}
		if d.fragmented && t.unitDur == 1 && t.unitBytes > 0 {
			// A per-FRAME sample in a fragmented movie. The fragment path is
			// per-sample by construction, so a trun describing this track
			// would carry one entry per frame, tens of thousands a second, and
			// nothing writes one. The gate is the unit's DURATION and not
			// merely byte-linearity, which is what it used to be: an ADPCM
			// sample is a block of dozens of frames, so its trun is an
			// ordinary size, and ffmpeg writes such a movie for
			// `-c:a adpcm_ima_qt -movflags empty_moov`. Skipped here rather
			// than refused after the pick: this track being unreadable must
			// not take a movie's other, decodable audio track down with it,
			// which is the rule the paragraph above states.
			foundCodecs = append(foundCodecs, string(t.codec)+" in a fragmented movie")
			named++
			continue
		}
		if t.codec == codec.MP3 && sel == nil {
			// An mp4a object type says MPEG audio and names no layer, and an
			// entry that does name Layer III can be wrong about its frames.
			// The first frame decides: Layer I and II are named and passed
			// over like any codec this build has no decoder for, so a later
			// track can still be chosen. Only the candidate in hand is
			// looked at, so a movie whose first sound track decodes costs
			// one look, and none once a track is chosen.
			head := d.firstFrameHead(t)
			if name := codecname.MPEGLayer(head); name == "MP1" || name == "MP2" {
				t.codec = codec.ID(name)
			} else {
				t.freeFormat = mp3.FreeFormatHead(head)
			}
		}
		if !decodableAudio(t.codec) {
			foundCodecs = append(foundCodecs, string(t.codec))
			// An esds object type nothing names reaches here with the same
			// placeholder the branch above appends, and it is no more
			// actionable for having come from a box that parsed.
			if string(t.codec) != unnamedCodec {
				named++
			}
			continue
		}
		if sel == nil {
			sel = t
		}
	}
	if sel == nil {
		// The deferred reason is the specific one: it says why this file is
		// refused ("aac: audio object type 1 is not AAC-LC"), where "found:
		// unknown" only says that something in a box we already read did not
		// come out. It replaces the list when the list holds nothing else,
		// and rides alongside it when the file also carries a codec we can
		// name, since "there is also an mp3 track in here" is the actionable
		// half of that case.
		switch {
		case stsdErr != nil && named == 0:
			return stsdErr
		case stsdErr != nil:
			// The deferred reason keeps its own code: a stsd this build
			// declines (an object type it has no decoder for) is
			// unsupported, a truncated one is damage, and the wrap must not
			// flatten the two into one answer.
			return waxerr.Wrap(waxerr.CodeOf(stsdErr),
				fmt.Sprintf("mp4: no decodable audio track (found: %s)", strings.Join(foundCodecs, ", ")), stsdErr)
		case len(foundCodecs) > 0:
			return unsupported("no decodable audio track (found: %s)", strings.Join(foundCodecs, ", "))
		}
		return unsupported("no audio track")
	}
	d.sel = sel
	d.readTrackTags(sel.udta)
	sel.udta = nil // the moov it is a slice of goes with the open
	if sel.implicitHE {
		d.probeImplicitHE(sel)
	}
	lead, leadAt, err := d.opusLead(sel)
	if err != nil {
		return err
	}
	d.moofHeads = moofHeads{} // the open's looks at the fragments are over
	if sel.note != "" {
		d.note(0, "%s", sel.note)
	}

	if sel.codec == codec.MP3 {
		// Before Valid, so the format that gets validated is the one that
		// will be decoded with.
		if err := d.mp3AdoptFrameFormat(sel); err != nil {
			return err
		}
	}
	if err := sel.fmt.Valid(); err != nil {
		return container.UnusableFormat("mp4", sel.fmt, err)
	}
	if sel.codec == codec.AACLC {
		d.seekPreroll = 1024 // one frame of IMDCT overlap history
	}
	if sel.codec == codec.HEAAC {
		// IMDCT overlap plus the SBR QMF/adjuster history rebuild in two
		// AUs, but the PS layer needs its header and parameter refresh
		// too: fdk repeats them about every half second, so a cold seek
		// pre-rolls that far. The samples-domain constant covers every AU
		// shape the ID spans (2048 dual-rate, 1024 downsampled). (The SBR
		// noise and sinusoid PHASE free-runs from the stream head in every
		// decoder and is not recoverable by any preroll; the v2 seek gate
		// documents that.)
		d.seekPreroll = aac.HESeekPreroll
	}
	if sel.codec == codec.Opus {
		// The 80 ms RFC 7845 asks for, as the ogg and mka demuxers land: a
		// decoder started cold at the target's own packet takes thousands of
		// samples to come near the linear decode.
		d.seekPreroll = opus.SeekPreroll
	}
	if sel.codec == codec.MP3 {
		// Layer III frames are not independently decodable, whatever the
		// sample table says by carrying no stss: the filterbank keeps IMDCT
		// overlap and synthesis-window history, and the bit reservoir lets a
		// frame's main data begin up to 511 BYTES before its own header. The
		// first is a fixed number of samples and lives here; the second is
		// not (six frames at 32 kbit/s, one at 320), so SeekSample extends
		// the landing off the sample table's own byte sizes, which is what
		// container/mpa does with its index.
		d.seekPreroll = mp3SeekPreroll
		d.mp3Overhead = mp3FrameOverhead(sel.fmt)
	}

	if d.fragmented {
		d.fragLead, d.fragLeadAt = lead, leadAt
	} else {
		sel.st.stretchFirst(lead)
	}
	// After the format is settled, which an MP3 frame's length follows. A
	// fragmented movie's last sample is in its last fragment, so its trim
	// waits for Walk (TrimsUnread below).
	if sel.st.lastTrim, err = d.tableTrim(sel); err != nil {
		return err
	}
	var delay, padding, samples int64
	var exact, advisory bool
	if d.fragmented {
		// The fragmented sample tables are empty; gapless comes from the init
		// edit list, and the length from that edit, a segment index, or
		// nothing. See fragmentedLength for the tiers.
		if delay, samples, exact, advisory, err = d.fragmentedLength(sel); err != nil {
			return err
		}
		d.fragOff = d.fragStart
		// A hybrid movie's fragments continue the table's timeline, so the
		// decode time they start at is where the table ended. A tfdt overrides
		// it; the ordinary fragmented movie has an empty table and starts at 0.
		d.fragDecode, d.fragTicks = sel.st.totalDur, sel.st.tickDur
		// No trims are fitted to a hybrid movie's table, so what it times
		// past the file's data is counted as it stands.
		sel.st.truncated = sel.st.shortDur
	} else {
		delay, padding, samples, advisory = d.gapless(sel)
		if sel.unitDur > 1 && !advisory {
			// A block codec's decoder emits whole blocks, and the timeline
			// ends inside the last one, so the sample table's total is a hard
			// length rather than an observation: without it the decode runs
			// up to a block past the length everything else reports. Not set
			// where the timeline was rescaled, since the total is a rounded
			// number there and trimming to it would cut real audio.
			exact = true
		}
	}
	d.track = container.Track{
		DemuxerVersion:  DemuxerVersion,
		Codec:           sel.codec,
		CodecConfig:     sel.codecConfig,
		Fmt:             sel.fmt,
		Samples:         samples,
		Delay:           delay,
		Padding:         padding,
		SamplesExact:    exact,
		SamplesAdvisory: advisory,
		TrimsUnread:     d.fragSlack > 0 || d.fragmented && framed(sel),
		SourceBitDepth:  sel.sourceBits,
		Default:         true,
		FreeFormat:      sel.freeFormat,
	}
	d.resolveChapters(tracks)
	return nil
}

// decodableAudio reports whether the demuxer decodes a codec: ALAC and AAC-LC
// (progressive) plus Opus and FLAC (their sample entries are read for the
// fragmented path, and their decoders are registered), MP3, which an mp4a
// entry carries under object type 0x69/0x6B and QuickTime writes as its own
// '.mp3' fourcc, and uncompressed PCM in either family's spelling.
func decodableAudio(id codec.ID) bool {
	switch id {
	case codec.ALAC, codec.AACLC, codec.HEAAC, codec.Opus, codec.FLAC, codec.MP3, codec.PCM,
		codec.ALaw, codec.MuLaw, codec.IMAADPCM, codec.MSADPCM:
		return true
	}
	return false
}

// Tracks returns the single selected audio track.
func (d *Demuxer) Tracks() []container.Track { return []container.Track{d.track} }

// Warnings returns damage tolerated during parsing.
func (d *Demuxer) Warnings() []container.Warning { return d.log.List() }

// DamageCount implements container.Damaged.
func (d *Demuxer) DamageCount() int { return d.log.DamageCount() }

// TruncatedSamples implements container.Truncated: what the sample table
// times past the end of the file's data, or what a fragmented movie's head
// declares past everything it holds, the second known once a walk, or a read
// to the end of the fragments, has held the two against each other.
//
// The larger of the two, not their sum. Only a hybrid movie has both, and
// its head is measured against a run that already ends where the table's
// data did, so the second count contains the first.
func (d *Demuxer) TruncatedSamples(int) int64 { return max(d.sel.st.truncated, d.fragTruncated) }

// Chapters returns parsed chapter markers in start order, nil when the file
// carries none. The slice is the demuxer's own and must not be mutated.
func (d *Demuxer) Chapters() []Chapter { return d.chapters }

// Tags returns the movie's tags, nil when the file carries none. The map is
// the demuxer's own and must not be mutated; format.Info hands it on to
// read-only consumers.
func (d *Demuxer) Tags() map[string][]string {
	if len(d.stores.tags) == 0 {
		return nil
	}
	return d.stores.tags
}

// Brands returns the ftyp brands, for diagnostics.
func (d *Demuxer) Brands() []string { return d.brands }

// ReadPacket yields the next sample as a codec packet. Packet data aliases
// the read window and is reused across calls.
func (d *Demuxer) ReadPacket(pkt *container.Packet) error {
	st := &d.sel.st
	// A hybrid movie carries both: the samples written before the first
	// fragment live in the moov's table and the rest in moofs, so the table is
	// served first and the fragments take over where it ends. On the ordinary
	// fragmented movie the table is empty and this is the first branch taken;
	// on a progressive one there are no fragments to reach.
	if d.fragmented && d.cur >= st.total {
		return d.readFragmentedPacket(pkt)
	}
	if d.cur >= st.total {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return io.EOF
	}
	if st.uniform {
		return d.readUniformPacket(pkt, st)
	}
	off := st.offsets[d.cur]
	size := int(st.sizes[d.cur])
	d.w.Trim(off)
	data := d.w.BytesAt(off, size)
	if len(data) != size {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return waxerr.New(waxerr.CodeSourceUnreadable,
			fmt.Sprintf("mp4: sample %d truncated (want %d bytes at %d)", d.cur, size, d.log.At(off)))
	}
	pts, dur := st.timeOf(d.cur)
	var pad int64
	// A hybrid movie's table ends where its fragments begin, so its last
	// sample is the track's only when no fragment holds another.
	if d.cur == st.total-1 && st.lastTrim > 0 && (!d.fragmented || d.lastSample()) {
		dur, pad = dur+st.lastTrim, st.lastTrim
	}
	*pkt = container.Packet{
		Track:   0,
		Padding: pad,
		Packet: codec.Packet{
			Data: data,
			PTS:  pts,
			Dur:  dur,
			Sync: st.isSync(d.cur),
		},
	}
	d.cur++
	return nil
}

// decodedLen is how many samples one sample of t decodes to where the codec
// fixes it, or the packet states it in head, its first bytes; 0 for a codec
// whose frames state their own length to the decoder (FLAC, ALAC) or are one
// frame each (PCM).
func decodedLen(t *track, head []byte) int64 {
	switch t.codec {
	case codec.AACLC, codec.HEAAC:
		return t.perAU
	case codec.MP3:
		// Layer III is 1152 samples a frame in MPEG-1, which alone runs at
		// 32 kHz and above, and 576 in MPEG-2 and 2.5.
		if t.fmt.Rate >= 32000 {
			return 1152
		}
		return 576
	case codec.Opus:
		n, err := opus.PacketSamples(head)
		if err != nil {
			return 0
		}
		return int64(n)
	}
	if t.unitDur > 1 {
		return t.unitDur // an ADPCM block
	}
	return 0
}

// framed reports whether a sample of t can decode past the duration the
// container gives it (decodedLen).
func framed(t *track) bool { return t.codec == codec.Opus || decodedLen(t, nil) > 0 }

// endTrim is what the track's final sample, of dur samples on the container's
// timeline, decodes past that: the end trim of a writer that states it as a
// short last duration. ffmpeg does whenever no edit list covers the tail (every
// fragmented movie it writes, and a progressive one with -use_editlist 0), and
// beside the edit list it does write. The decoder emits the whole frame, so
// the read delivers the sample as one and trims it (container.Packet.Padding).
// A sample stated at or past its frame trims nothing.
//
// A media clock coarser than the sample rate states a duration only to within
// a tick, so the trim leaves a tick of the frame standing rather than cut
// audio, as an edit list's coarse length is read as the longest it can mean.
func endTrim(t *track, dur int64, head []byte) int64 {
	if rate := int64(t.fmt.Rate); t.timescale > 0 && t.timescale < rate {
		dur = satmath.Add(dur, (rate+t.timescale-1)/t.timescale)
	}
	if n := decodedLen(t, head); dur < n {
		return n - dur
	}
	return 0
}

// sampleHead is what decodedLen needs of a sample at off: its first bytes for
// Opus, whose packets state their own length, and nothing for any other codec.
func (d *Demuxer) sampleHead(t *track, off int64, size uint32) ([]byte, error) {
	if t.codec != codec.Opus || size == 0 {
		return nil, nil
	}
	head := make([]byte, min(size, 2)) // a TOC byte and a frame count
	if err := container.ReadFull(d.src, head, off); err != nil {
		return nil, err
	}
	return head, nil
}

// tableTrim is the end trim of t's table's last sample (sampleTable.lastTrim).
// A table cut short ends on a sample that is not the stream's last, and a
// uniform one gives every sample its whole unit.
//
// A rescaled table floors each duration, and a finer clock's rounding then
// reads as a trim: a full AAC frame of 2229 ticks at 96 kHz is 1023 samples.
// So the last sample is timed between its two ends rescaled to the nearest
// sample, as a fragment's are (placeFragment).
func (d *Demuxer) tableTrim(t *track) (int64, error) {
	st := &t.st
	if st.total == 0 || st.uniform || st.short > 0 {
		return 0, nil
	}
	last := st.total - 1
	head, err := d.sampleHead(t, st.offsets[last], st.sizes[last])
	if errors.Is(err, io.ErrUnexpectedEOF) {
		// A source shorter than its size: the table was bounded by that size,
		// so this is the source and not the file, and the frame plays whole.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	_, dur := st.timeOf(last)
	if st.rescaled {
		// At least the one sample the table's timeline gives every sample:
		// two ends a tick apart can round to the same one.
		rate, ts := int64(t.fmt.Rate), t.timescale
		dur = max(satmath.MulDivRound(st.tickDur, rate, ts)-satmath.MulDivRound(st.tickDur-st.lastTicks, rate, ts), 1)
	}
	return endTrim(t, dur, head), nil
}

// readUniformPacket delivers the next run of samples from a chunk-indexed
// table.
//
// Many samples per packet, where the flat path delivers one: a byte-linear
// sample is a single frame, so one per packet would be one per 20 microseconds
// at 48 kHz, and the samples inside a chunk are contiguous by definition.
// audio.StandardChunk is the pipeline's own working size, so this hands the
// decoder the shape it wants, and a chunk boundary is the only thing that
// shortens a packet.
func (d *Demuxer) readUniformPacket(pkt *container.Packet, st *sampleTable) error {
	// The cached chunk is a hint: checked against the index every time, and
	// re-derived when it no longer holds (the first read, and after a seek).
	k := d.curChunk
	if k+1 >= len(st.chunkFirst) || d.cur < st.chunkFirst[k] || d.cur >= st.chunkFirst[k+1] {
		k = st.chunkOf(d.cur)
		d.curChunk = k
	}
	n := min(st.chunkFirst[k+1]-d.cur, max(int64(audio.StandardChunk)/st.unitDur, 1))
	if n < 1 {
		// Unreachable through a table this package built: chunkOf returns the
		// chunk whose span contains d.cur, and ReadPacket has already checked
		// d.cur against the total. Stated anyway because the failure it guards
		// is not a bad packet but a walk that never advances, and the
		// invariant behind it spans three functions.
		return malformed("chunk index does not advance at sample %d of %d", d.cur, st.total)
	}
	off := st.chunkOff[k] + (d.cur-st.chunkFirst[k])*st.unitBytes
	size := int(n * st.unitBytes)
	d.w.Trim(off)
	data := d.w.BytesAt(off, size)
	if len(data) != size {
		if d.w.Err() != nil {
			return d.w.Err()
		}
		return waxerr.New(waxerr.CodeSourceUnreadable,
			fmt.Sprintf("mp4: samples %d..%d truncated (want %d bytes at %d)", d.cur, d.cur+n, size, d.log.At(off)))
	}
	*pkt = container.Packet{
		Track: 0,
		Packet: codec.Packet{
			Data: data,
			PTS:  d.cur * st.unitDur,
			Dur:  n * st.unitDur,
			Sync: true,
		},
	}
	d.cur += n
	return nil
}

// SeekSample lands on a sync sample at or before the target in the raw
// decoder timeline, backed off by seekPreroll samples so the decoder's
// inter-frame state converges. format.Media pre-rolls the remainder for a
// sample-exact landing.
func (d *Demuxer) SeekSample(ctx context.Context, track int, sample int64) (int64, error) {
	if track != 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf("mp4: no track %d", track))
	}
	if sample < 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, "mp4: negative seek target")
	}
	// Both paths back the target off by the preroll in the sample domain,
	// so the fragmented walk pre-rolls the same distance the progressive
	// one does.
	if d.seekPreroll > 0 {
		sample = max(sample-d.seekPreroll, 0)
	}
	st := &d.sel.st
	if d.fragmented && d.sel.carryState {
		// Ahead of the ordinary fragmented branch because the reason is the
		// codec's and not the sample table's: the landing below applies here
		// too, and the fragmented walk reaches it through its own restart.
		// A hybrid movie restarts at its table instead, which is where such a
		// track's first sample is.
		if st.total > 0 {
			d.cur, d.curChunk = 0, 0
			d.resetFragments()
			return 0, nil
		}
		landed, _, err := d.seekFragmented(ctx, 0)
		return landed, err
	}
	if d.fragmented && sample >= st.totalDur {
		// ok is false only when every fragment begins after the target and the
		// moov's own table holds samples before it, which is a gap between the
		// two halves. The landing then falls through to the table below.
		if landed, ok, err := d.seekFragmented(ctx, sample); err != nil || ok {
			return landed, err
		}
	}
	if st.total == 0 {
		return 0, nil
	}
	// A hybrid movie's target below the table's end lands in the table, and the
	// fragment iterator is rewound with it: the read that follows walks the
	// table to its end and then takes the fragments from the top, which is the
	// order the samples are in.
	if d.fragmented {
		defer d.resetFragments()
	}
	if d.sel.carryState {
		// Apple's ima4: the decoder's predictor crosses block boundaries and a
		// block header restates only its top nine bits, so a decode begun at
		// any block but the first sits up to 127 LSB from the linear decode
		// and stays there. Landing at the start is the only exact answer;
		// format.Media then decodes and discards up to the target, which
		// costs about a second per hour of stereo 44.1 kHz audio. Making that
		// cheaper means checkpointing decoder state, never starting fresh at
		// a block.
		d.cur, d.curChunk = 0, 0
		return 0, nil
	}
	// A uniform table needs no branch of its own here, and had one: its single
	// run makes sampleAt the identity on the sample index, its nil sync set
	// makes syncAtOrBefore one too, and readUniformPacket re-derives the chunk
	// when the cached one no longer holds. So the landing is the target
	// itself, exactly, with no pre-roll to undo: a byte-linear frame carries
	// no inter-frame state for one to converge.
	idx := st.sampleAt(sample)
	idx = st.syncAtOrBefore(idx)
	if d.sel.codec == codec.MP3 {
		// The bytes half of the backoff, which seekPreroll cannot express.
		// The fragmented path has no sample table to measure it on and gets
		// the samples half alone; nothing writes MP3 into a fragmented movie,
		// and a landing there is still sample-exact through the pre-roll
		// format.Media runs, just with a few frames of settling audible in
		// the discarded region rather than before it.
		idx = st.mp3Backoff(idx, d.mp3Overhead)
	}
	d.cur = idx
	pts, _ := st.timeOf(idx)
	return pts, nil
}

// mp3AdoptFrameFormat lets the first frame's own header decide the track's
// format, and warns when it disagrees with the sample entry.
//
// For MPEG audio the frame header is what the ASC is for AAC: the
// authoritative statement of rate and channel count, where the sample entry
// is a field that can be wrong. And unlike every other codec here, nothing
// else can check it — an mp4a MP3 track's esds carries no
// DecoderSpecificInfo and a '.mp3' entry carries nothing at all — so without
// this the entry is adopted unread, and a file that misstates either opens,
// probes plausibly, and then fails at the first packet, because codec/mp3
// refuses a frame that disagrees with the track it was built for. That is the
// right refusal in the wrong place: the file plays in every other decoder.
//
// A read that does not deliver is left alone rather than reported. This is a
// cross-check on a track that already parsed from boxes, so a source that
// cannot serve the first frame has a problem ReadPacket states better, and
// the entry standing is exactly the behaviour that shipped before.
func (d *Demuxer) mp3AdoptFrameFormat(t *track) error {
	if d.fragmented {
		return nil
	}
	b := d.firstFrameHead(t)
	if b == nil {
		return nil
	}
	off := t.st.offsets[0]
	h, err := mp3.ParseHeader(b)
	if err != nil {
		return nil
	}
	got := h.PCMFormat()
	if got == t.fmt {
		return nil
	}
	// warn rather than note: an entry that disagrees with the frames it
	// describes is a file deviating from its format, which is what riff's
	// block-align and channel-mask disagreements are treated as too, so
	// `--strict` refuses it and an ordinary read carries on with the truth.
	if werr := d.warn(off, "sample entry says %v, the first frame says %v; the frame wins", t.fmt, got); werr != nil {
		return werr
	}
	t.fmt = got
	return nil
}

// firstFrameHead returns the header bytes of a track's first sample, nil
// when nothing places one in the file or the read does not deliver. The
// sample table's first sample is the one where it holds any; a fragmented
// movie with an empty table is asked for the track's first fragment sample.
func (d *Demuxer) firstFrameHead(t *track) []byte {
	if t.st.total == 0 {
		if d.fragmented {
			return d.firstFragmentHead(t)
		}
		return nil
	}
	if t.st.uniform || int(t.st.sizes[0]) < mp3.HeaderLen {
		return nil
	}
	off := t.st.offsets[0]
	d.w.Trim(off)
	b := d.w.Peek(off, mp3.HeaderLen)
	if len(b) != mp3.HeaderLen {
		return nil
	}
	return b
}

const (
	// maxHeadPeekBoxes bounds the boxes stepped over behind the moov in
	// search of a track's first fragment, and maxHeadPeekBytes how much of
	// each moof among them is read: a first sample is placed by the head of
	// its traf. So what an open reads is at most that many moof heads,
	// whatever the number of fragments, their size, or the tracks asking.
	maxHeadPeekBoxes = 8
	maxHeadPeekBytes = 64 << 10
)

// moofHeads is the heads of the first moofs where the fragments begin, read
// as far as a track has asked and shared by every track that asks.
type moofHeads struct {
	started bool
	next    int64 // where the walk resumes
	boxes   int   // boxes stepped over so far
	heads   []moofHead
}

// moofHead is one moof's head: where the box starts, the trafs it holds
// that name a track, in order, and the first of them for each track id.
type moofHead struct {
	off   int64
	trafs []headTraf
	byID  map[int]int // an index into trafs
}

// headTraf is one traf of a moof's head, which may be cut off, and the
// chain that places it: where the data of the trafs ahead of it ends.
type headTraf struct {
	body  []byte
	chain trafChain
}

// moofHead returns the i-th moof head in the window where the fragments
// begin, reading on to it if no track has asked that far yet. ok is false
// when the window holds no such moof.
func (d *Demuxer) moofHead(i int) (moofHead, bool) {
	m := &d.moofHeads
	if !m.started {
		// Behind the moov, or at 0 in a bare segment.
		m.started, m.next = true, d.fragStart
	}
	for len(m.heads) <= i {
		if m.boxes >= maxHeadPeekBoxes || m.next < 0 || m.next >= d.size {
			return moofHead{}, false
		}
		m.boxes++
		b, err := d.readBox(m.next, d.size)
		if err != nil || b.toEnd && b.typ != "moof" {
			m.boxes = maxHeadPeekBoxes
			return moofHead{}, false
		}
		m.next = b.off + b.size
		if b.typ != "moof" {
			continue
		}
		buf := make([]byte, min(b.payloadLen(), maxHeadPeekBytes))
		if container.ReadFull(d.src, buf, b.payloadOff()) != nil {
			m.boxes = maxHeadPeekBoxes
			return moofHead{}, false
		}
		m.heads = append(m.heads, readMoofHead(buf, d.trexes, b.off))
	}
	return m.heads[i], true
}

// firstFragmentHead returns the header bytes of the first sample a fragment
// holds for t, nil when no moof head in the window places one. The first
// traf of the track that a moof head holds decides, in whichever of those
// moofs it sits: a movie that gives each track its own moofs opens with
// another track's. The read is past the window the packets are read
// through, so a miss costs the read path nothing.
func (d *Demuxer) firstFragmentHead(t *track) []byte {
	run, ok := d.firstFragmentRun(t, 1)
	if !ok {
		return nil
	}
	off, size := run.samples[0].off, run.samples[0].size
	if size < mp3.HeaderLen || off < 0 || off > d.size-mp3.HeaderLen {
		return nil
	}
	head := make([]byte, mp3.HeaderLen)
	if container.ReadFull(d.src, head, off) != nil {
		return nil
	}
	return head
}

// readMoofHead indexes the trafs the head of a moof's payload holds, buf,
// for a moof at off. buf may be cut off anywhere. A traf whose tfhd does not
// lie whole ahead of its trun names no track and is passed over.
func readMoofHead(buf []byte, trexes []trexDefaults, off int64) moofHead {
	h := moofHead{off: off, byID: map[int]int{}}
	c := trafChain{moof: off, end: off, known: true}
	walkPrefix(buf, func(typ string, traf []byte) bool {
		if typ != "traf" {
			return true
		}
		id, named := 0, false
		walkPrefix(traf, func(typ string, p []byte) bool {
			if typ != "tfhd" {
				return typ != "trun"
			}
			if _, _, rest, full := fullBox(p); full && len(rest) >= 4 {
				id, named = int(be32(rest)), true
			}
			return false
		})
		if !named {
			c.known = false // nothing sizes its samples
			return true
		}
		if _, held := h.byID[id]; !held {
			h.byID[id] = len(h.trafs)
		}
		h.trafs = append(h.trafs, headTraf{body: traf, chain: c})
		// Whole unless it is the last of a cut buffer, where nothing is
		// left to base on it.
		_ = c.add(nil, traf, trexFor(trexes, id))
		return true
	})
	return h
}

// traf returns the first traf the head holds for a track id, or the first
// of all for a track with no id of its own.
func (h moofHead) traf(id int) (headTraf, bool) {
	i := 0
	if id > 0 {
		var held bool
		if i, held = h.byID[id]; !held {
			return headTraf{}, false
		}
	}
	if i >= len(h.trafs) {
		return headTraf{}, false
	}
	return h.trafs[i], true
}

// holds reports whether the head holds a traf for a track id.
func (h moofHead) holds(id int) bool {
	_, ok := h.traf(id)
	return ok
}

// firstSample places the first sample the head holds for a track id: where
// it starts in the file and its size. ok is false when the head holds no
// traf for the track, when the traf's tfhd or the first entry of its first
// trun does not lie whole inside the head, and when the traf is based on
// data the head cannot place.
func (h moofHead) firstSample(id int, trexes []trexDefaults) (off int64, size uint32, ok bool) {
	run, ok := h.firstRun(id, trexes, 1)
	if !ok {
		return 0, 0, false
	}
	return run.samples[0].off, run.samples[0].size, true
}

// headRun is the head of a track's first run as a moof head holds it: up to
// the samples asked for, each placed, and the traf's base decode time where
// a tfdt ahead of the run states one.
type headRun struct {
	samples   []fragSampleInfo
	start     int64
	haveStart bool
}

// firstRun places up to n of the first samples of the first run the head
// holds for a track id, as many as the head holds whole. ok is false where
// firstSample's is.
func (h moofHead) firstRun(id int, trexes []trexDefaults, n int) (run headRun, ok bool) {
	tr, held := h.traf(id)
	if !held {
		return headRun{}, false
	}
	trex := trexFor(trexes, id)
	th := trafHead{dur: trex.defaultDur, size: trex.defaultSize, flags: trex.defaultFlags}
	sawTfhd := false
	walkPrefix(tr.body, func(typ string, p []byte) bool {
		switch typ {
		case "tfhd":
			if sawTfhd || !th.parse(p) {
				return false
			}
			sawTfhd = true
		case "tfdt":
			var fi fragInfo
			parseTfdt(&fi, p)
			run.start, run.haveStart = fi.baseDecodeTime, fi.haveBaseTime
		case "trun":
			t, whole := parseTrunHead(p)
			if !sawTfhd || !whole || t.count == 0 {
				return false
			}
			base, known := th.dataBase(tr.chain)
			if !known {
				return false
			}
			at := base
			if t.flags&trunDataOffset != 0 {
				at = satmath.Add(base, int64(t.dataOff))
			}
			el := t.entryLen()
			for i := 0; i < n && uint32(i) < t.count && (i+1)*el <= len(t.entries); i++ {
				e := t.entries[i*el:]
				dur, size := th.dur, th.size
				if t.flags&trunDuration != 0 {
					dur, e = be32(e), e[4:]
				}
				if t.flags&trunSize != 0 {
					size = be32(e)
				}
				run.samples = append(run.samples, fragSampleInfo{off: at, dur: dur, size: size})
				at = satmath.Add(at, int64(size))
			}
			ok = len(run.samples) > 0
			return false
		}
		return true
	})
	return run, ok
}

// walkPrefix calls fn for each child box of a buffer that may be cut off,
// until fn returns false. A box that runs past the end of the buffer is
// passed with the bytes that are there.
func walkPrefix(body []byte, fn func(typ string, payload []byte) bool) {
	for len(body) >= 8 {
		size := int64(be32(body))
		hdr := int64(8)
		if size == 1 {
			if len(body) < 16 {
				return
			}
			size, hdr = int64(be64(body[8:])), 16
		}
		if size < hdr {
			return
		}
		end := min(size, int64(len(body)))
		if !fn(string(body[4:8]), body[hdr:end]) || end < size {
			return
		}
		body = body[size:]
	}
}

// trimBrand renders a 4-byte brand, trimming trailing spaces and NULs, or
// "" when it holds no printable content.
func trimBrand(b []byte) string {
	end := len(b)
	for end > 0 && (b[end-1] == ' ' || b[end-1] == 0) {
		end--
	}
	for _, c := range b[:end] {
		if c < 0x20 || c > 0x7E {
			return ""
		}
	}
	return string(b[:end])
}
