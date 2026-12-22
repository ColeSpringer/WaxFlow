package mp4

import (
	"fmt"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
)

// track is one parsed trak: its handler, media timescale, sample entry
// codec/config/format, flattened sample table, and edit list.
type track struct {
	id        int    // tkhd track_ID
	idKnown   bool   // a tkhd stated the id
	handler   string // mdia/hdlr handler_type: "soun", "vide", "text", ...
	timescale int64  // mdhd timescale (ticks per second)
	duration  int64  // mdhd duration in timescale ticks
	// The first of each header decides, as the first moov does: sawTkhd,
	// sawMdhd and sawHdlr keep a later duplicate from restating the track.
	sawTkhd, sawMdhd, sawHdlr bool

	codec       codec.ID
	codecConfig []byte
	fmt         audio.Format
	// perAU is the decoded output samples per access unit for AAC-family
	// tracks (1024 for LC and downsampled SBR, 2048 for dual-rate HE), 0
	// elsewhere; it is what distinguishes a doubled timeline from the
	// codec ID alone, which spans both shapes.
	perAU int64
	// implicitHE marks an AAC config that leaves HE-AAC to the access units to
	// signal (implicitHE in heprobe.go), which selectAudio reads before the
	// track's rate, and so its timeline, is settled.
	implicitHE bool
	// preSkip is an Opus track's dOps PreSkip: the decoder output to discard
	// at the start, which an edit list's media_time restates. 0 elsewhere.
	preSkip int64

	// unitBytes and unitDur describe a byte-linear codec's sample: how many
	// bytes it occupies and how many output samples it decodes to, both
	// constant for the whole track. Set by the stsd setter for PCM alone; zero
	// for every codec whose samples differ in size or in length, which is the
	// gate on the uniform sample table (see parseStbl). PCM's unit is one
	// frame, so unitDur is 1 and unitBytes the frame's width across channels.
	unitBytes int64
	unitDur   int64
	// carryState marks a codec whose decoder does not restart at a unit
	// boundary, so a decode begun at one produces different samples from the
	// linear decode there and never converges. Apple's ima4 is the only one:
	// its block header restates the top nine bits of the predictor and
	// nothing else. SeekSample refuses to start anywhere but the beginning
	// for such a track; see stsdcodecs.go and demux.go.
	carryState bool

	// sourceBits is the depth the file stores samples at when the pipeline
	// cannot carry it: audio.Format holds floats as float32, so a 64-bit float
	// track decodes at BitDepth 32 and the source's own depth would otherwise
	// be lost. Zero when Fmt.BitDepth already is the source's. Decided by the
	// stsd setter, which is where the wire config is known.
	sourceBits int

	// note is a decoder-limitation Warning for this track (an HE-AAC band
	// limit, a sample rate taken from the media timescale), recorded at parse
	// and emitted by selectAudio only if this track is the one chosen. Empty
	// for a track with nothing to say.
	note string

	// stsdErr is why parseStsd failed on this track, deferred rather than
	// propagated. Failing the open outright would reject a file that also
	// carries a decodable audio track, which opens today; but the failure is
	// exactly what would have set codec, so without this the track arrives at
	// selectAudio indistinguishable from one with no sample description at
	// all, and the codec layer's reason ("audio object type 1 is not
	// AAC-LC") is lost behind "found: unknown". selectAudio surfaces it only
	// when nothing at all was selectable.
	stsdErr error

	st sampleTable

	// First edit-list entry: a nonzero media time is the encoder-delay
	// priming for gapless (iTunes writes it), segment duration the playable
	// length in movie ticks.
	hasEdit    bool
	editMedia  int64 // media_time in media timescale ticks (-1 = empty edit)
	editSegDur int64 // segment_duration in movie timescale ticks
	edits      int   // the edits that play media; editSegDur sums theirs

	// chapRefs are track_IDs referenced as chapter tracks ('chap' tref).
	chapRefs []int

	// text is a text track's sample tables as written, and chapEdits its
	// first edit list as a chapter track reads one. The chapter reader times
	// titles in the media's own ticks, which the flattened table's rescale
	// and one-tick floor would move, and takes the first chapter's start
	// from a leading empty edit: stts spells deltas from zero and so cannot
	// hold an absolute start.
	text      *textTable
	chapEdits chapterEdits
	sawElst   bool
	// The chapter table is the one of the first stbl of the first minf of
	// the first mdia, whether it reads or not: a later box does not restate
	// it. sawMdia, sawMinf and sawStbl mark that path as walked, and
	// onTextPath says the walk is on it.
	sawMdia, sawMinf, sawStbl bool
	onTextPath                bool

	// freeFormat says an MP3 track's first frame states no bit rate.
	freeFormat bool

	// external says the track's samples are in another file, as the dref of
	// the minf holds it, of the stbl that last set its codec or sample table.
	external bool

	// udta is the track's own user data, its first, until the track to play is
	// chosen and its tags read.
	udta []byte
}

// addNote records a limitation of this track, which selectAudio emits only if
// this is the track it chose. More than one can apply at once (a high-rate
// multichannel PCM entry states neither its rate nor a layout this build
// reads), so they accumulate rather than overwrite.
func (t *track) addNote(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if t.note == "" {
		t.note = msg
		return
	}
	t.note += "; " + msg
}

// parseMoov walks the movie box, returning the parsed tracks. It records
// the movie timescale, the Nero chapter list and the tags on the demuxer.
//
// Of several mvhd, udta or meta boxes the first is the one read, as of
// several moov boxes: a second is what joining two files leaves. Gapless
// state is the exception and is still taken from every udta.
func (d *Demuxer) parseMoov(moov []byte) ([]*track, error) {
	// Pre-scan for mvex so parseStbl knows the movie is fragmented (its sample
	// tables are empty by design) before it parses any trak; mvex trails the
	// traks in the box order, so it cannot be discovered during the main walk.
	_ = walkBoxes(moov, func(typ string, payload []byte) error {
		if typ == "mvex" {
			d.parseMvex(payload)
		}
		return nil
	})
	var tracks []*track
	var udta, meta []byte
	var sawMvhd, sawUdta, sawMeta bool
	err := walkBoxes(moov, func(typ string, payload []byte) error {
		switch typ {
		case "mvhd":
			if !sawMvhd {
				sawMvhd = true
				d.movieTimescale, d.movieDuration = mvhdTime(payload)
			}
		case "trak":
			if len(tracks) >= maxTracks {
				return malformed("more than %d tracks", maxTracks)
			}
			t := &track{editMedia: -1}
			if err := d.parseTrak(t, payload, 1); err != nil {
				return err
			}
			tracks = append(tracks, t)
		case "udta":
			first := !sawUdta
			if first {
				sawUdta, udta = true, payload
			}
			return d.parseUdta(payload, 1, first)
		case "meta":
			if !sawMeta {
				sawMeta, meta = true, payload
			}
		}
		return nil
	})
	if err != nil {
		return tracks, err
	}
	d.readMovieTags(udta, meta)
	return tracks, nil
}

// mvhdTime extracts the movie timescale and duration from an mvhd box.
//
// The duration is the movie's own, on the movie timeline rather than the
// track's. It is read for one case: a fragmented movie whose sample table is
// empty and whose head states a length nowhere else. The all-ones value is the
// spec's "unknown", which a fragmented writer often means literally, so it
// reads as absent rather than as a huge number.
// The two fields are read independently, so a box long enough for the
// timescale and short of the duration still yields the timescale. Requiring
// both would drop the movie timescale an edit list is rescaled against for the
// sake of a duration this reads only as a last-resort fallback.
func mvhdTime(payload []byte) (timescale, duration int64) {
	version, _, rest, ok := fullBox(payload)
	if !ok {
		return 0, 0
	}
	off := 8 // creation(4) modification(4)
	if version == 1 {
		off = 16 // creation(8) modification(8)
	}
	if len(rest) < off+4 {
		return 0, 0
	}
	timescale = int64(be32(rest[off:]))
	if version == 1 {
		if len(rest) >= off+12 {
			duration = unknownAsZero64(be64(rest[off+4:]))
		}
		return timescale, duration
	}
	if len(rest) >= off+8 {
		duration = unknownAsZero32(be32(rest[off+4:]))
	}
	return timescale, duration
}

// unknownAsZero32 and unknownAsZero64 map the all-ones "duration unknown" a
// header writes when it does not know one onto the zero every other absent
// duration uses, so one check covers both spellings.
func unknownAsZero32(v uint32) int64 {
	if v == 0xFFFFFFFF {
		return 0
	}
	return int64(v)
}

func unknownAsZero64(v uint64) int64 {
	if v == 0xFFFFFFFFFFFFFFFF || v > 1<<62 {
		return 0
	}
	return int64(v)
}

func (d *Demuxer) parseTrak(t *track, body []byte, depth int) error {
	if depth > maxDepth {
		return malformed("box nesting deeper than %d", maxDepth)
	}
	return walkBoxes(body, func(typ string, payload []byte) error {
		switch typ {
		case "tkhd":
			if !t.sawTkhd {
				t.sawTkhd = true
				t.id, t.idKnown = tkhdTrackID(payload)
			}
		case "edts":
			return walkBoxes(payload, func(t2 string, p2 []byte) error {
				if t2 == "elst" {
					parseElst(t, p2)
					if !t.sawElst {
						t.sawElst, t.chapEdits = true, parseChapterEdits(p2)
					}
				}
				return nil
			})
		case "tref":
			parseTref(t, payload)
		case "udta":
			if t.udta == nil {
				t.udta = payload
			}
		case "mdia":
			t.onTextPath, t.sawMdia = !t.sawMdia, true
			return d.parseMdia(t, payload, depth+1)
		}
		return nil
	})
}

// tkhdTrackID extracts the track_ID from a tkhd box, ok false for a box too
// short to state one.
func tkhdTrackID(payload []byte) (id int, ok bool) {
	version, _, rest, ok := fullBox(payload)
	if !ok {
		return 0, false
	}
	// version 0: creation(4) modification(4) track_ID(4)
	// version 1: creation(8) modification(8) track_ID(4)
	off := 8
	if version == 1 {
		off = 16
	}
	if len(rest) < off+4 {
		return 0, false
	}
	return int(be32(rest[off:])), true
}

func (d *Demuxer) parseMdia(t *track, body []byte, depth int) error {
	if depth > maxDepth {
		return malformed("box nesting deeper than %d", maxDepth)
	}
	// Pre-scan for the two boxes the sample table is read against, the same
	// way parseMoov pre-scans for mvex. minf holds the table; mdhd states the
	// timescale it is timed in and hdlr says whether it is audio at all, and
	// both are minf's SIBLINGS. Nothing orders siblings, so a movie that
	// writes minf first would otherwise reach parseStbl with no timescale to
	// rescale against and no handler to decide by, and the track would come
	// out with an unrescaled timeline or no sample map at all.
	_ = walkBoxes(body, func(typ string, payload []byte) error {
		switch typ {
		case "mdhd":
			if !t.sawMdhd {
				t.sawMdhd = true
				t.timescale, t.duration = mdhdTime(payload)
			}
		case "hdlr":
			if !t.sawHdlr {
				t.sawHdlr = true
				t.handler = hdlrType(payload)
			}
		}
		return nil
	})
	first := t.onTextPath
	return walkBoxes(body, func(typ string, payload []byte) error {
		if typ == "minf" {
			t.onTextPath, t.sawMinf = first && !t.sawMinf, true
			return d.parseMinf(t, payload, depth+1)
		}
		return nil
	})
}

// mdhdTime extracts the media timescale and duration from an mdhd box.
func mdhdTime(payload []byte) (timescale, duration int64) {
	version, _, rest, ok := fullBox(payload)
	if !ok {
		return 0, 0
	}
	// The same two-field read mvhdTime does, and the same all-ones mapping: the
	// media header's duration is the first tier the fragmented length resolver
	// falls back to, and the spec's "unknown" must not arrive there as
	// 4294967295 samples.
	off := 8 // creation(4) modification(4)
	if version == 1 {
		off = 16 // creation(8) modification(8)
	}
	if len(rest) < off+4 {
		return 0, 0
	}
	timescale = int64(be32(rest[off:]))
	if version == 1 {
		if len(rest) >= off+12 {
			duration = unknownAsZero64(be64(rest[off+4:]))
		}
		return timescale, duration
	}
	if len(rest) >= off+8 {
		duration = unknownAsZero32(be32(rest[off+4:]))
	}
	return timescale, duration
}

// hdlrType extracts the four-character handler type from an hdlr box.
func hdlrType(payload []byte) string {
	_, _, rest, ok := fullBox(payload)
	if !ok || len(rest) < 8 {
		return ""
	}
	// pre_defined(4) handler_type(4)
	return trimBrand(rest[4:8])
}

func (d *Demuxer) parseMinf(t *track, body []byte, depth int) error {
	if depth > maxDepth {
		return malformed("box nesting deeper than %d", maxDepth)
	}
	first := t.onTextPath
	return walkBoxes(body, func(typ string, payload []byte) error {
		if typ == "stbl" {
			t.onTextPath, t.sawStbl = first && !t.sawStbl, true
			return d.parseStbl(t, payload, depth+1, dataElsewhere(body, payload))
		}
		return nil
	})
}

// parseElst reads the edit list. For gapless the meaningful values are the
// first non-empty edit's media_time (the encoder-delay priming iTunes
// writes) and the total played duration (sum of segment durations over
// non-empty edits, in movie ticks). An empty edit (media_time -1) consumes no
// media and so contributes no delay. A chapter track reads its own edits
// through parseChapterEdits.
func parseElst(t *track, payload []byte) {
	version, _, rest, ok := fullBox(payload)
	if !ok || len(rest) < 4 {
		return
	}
	count := int64(be32(rest))
	rest = rest[4:]
	entrySize := int64(12)
	if version == 1 {
		entrySize = 20
	}
	if count > int64(len(rest))/entrySize {
		count = int64(len(rest)) / entrySize
	}
	var totalSeg int64
	var edits int
	mediaTime := int64(-1)
	for i := int64(0); i < count; i++ {
		e := rest[i*entrySize:]
		// An all-ones segment_duration is the spec's "unknown", which a
		// fragmented writer can mean literally: no length, like a zero one.
		var segDur, mt int64
		if version == 1 {
			segDur = unknownAsZero64(be64(e[0:]))
			mt = int64(be64(e[8:]))
		} else {
			segDur = unknownAsZero32(be32(e[0:]))
			mt = int64(int32(be32(e[4:])))
		}
		if mt < 0 {
			continue // an empty edit: blank time, no media consumed
		}
		if mediaTime < 0 {
			mediaTime = mt // first real edit's start offset
		}
		totalSeg += segDur
		edits++
	}
	if mediaTime < 0 {
		return // only empty edits; nothing to trim
	}
	t.hasEdit = true
	t.editMedia = mediaTime
	t.editSegDur = totalSeg
	t.edits = edits
}

// parseTref records chapter track references so a text chapter track can
// be matched to its audio track.
func parseTref(t *track, body []byte) {
	_ = walkBoxes(body, func(typ string, payload []byte) error {
		if typ == "chap" {
			for i := 0; i+4 <= len(payload); i += 4 {
				t.chapRefs = append(t.chapRefs, int(be32(payload[i:])))
			}
		}
		return nil
	})
}
