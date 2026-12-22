package mka

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"slices"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/codec/vorbis"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/flacmask"
	"github.com/colespringer/waxflow/internal/muxseek"
	"github.com/colespringer/waxflow/waxerr"
)

var _ container.Muxer = (*Muxer)(nil)

// MuxerVersion is this muxer's term in the cache key, one for the
// Matroska and WebM forms. Bump it for a change to what gets written around
// unchanged encoded packets, which no encoder or DSP version can notice.
const MuxerVersion = "mka-mux-4"

// Write-side element IDs, the header and track-entry elements the demuxer does
// not itself parse (or parses only on read) but a valid file needs. The
// read-side IDs live in mka.go.
const (
	idEBMLVersion        = 0x4286
	idEBMLReadVersion    = 0x42F7
	idEBMLMaxIDLength    = 0x42F2
	idEBMLMaxSizeLength  = 0x42F3
	idDocTypeVersion     = 0x4287
	idDocTypeReadVersion = 0x4285

	idMuxingApp  = 0x4D80
	idWritingApp = 0x5741

	idTrackUID   = 0x73C5
	idFlagLacing = 0x9C
)

// Deterministic identity, fixed so reproducible output is byte-identical the
// way the Ogg muxer pins oggOpusSerial. Matroska's Info also carries DateUTC
// and the app strings, which would otherwise leak wall-clock and build
// identity; DateUTC is omitted and the app strings are constant.
const (
	muxTrackUID = 1
	muxAppName  = "WaxFlow"
)

// Cluster bounds. Blocks carry a signed 16-bit cluster-relative timestamp in
// milliseconds, so a cluster cannot span more than 32767 ms; a much smaller
// span keeps clusters short and self-contained for simple players, and the
// byte target keeps a single cluster's buffer bounded.
const (
	maxClusterMs       = 4000
	clusterTargetBytes = 1 << 20
)

// MuxerOptions configures the Matroska/WebM muxer.
type MuxerOptions struct {
	// WebM selects the webm DocType and its strict codec subset (Opus and
	// Vorbis only); false writes matroska. The build closure sets it from the
	// requested container name, and Begin rejects a webm request for a codec
	// webm does not carry.
	WebM bool
	// Tags are accepted so the wiring matches the other muxers, but the muxer
	// does NOT emit Matroska Tags elements: metadata for .mka output is written
	// by the CLI's post-pass (cli/label, via waxlabel), which runs because the
	// engine's Matroska forms report embedsTags false (waxflow.OutputEmbedsTags).
	// If this muxer is ever taught to write Tags at Begin, set embedsTags on
	// those forms (waxflow.matroskaForm) so the tags are not written twice,
	// and have TagsFit answer for the block it writes.
	Tags []container.Tag
}

// TagsFit reports whether tags fit what the muxer writes of them. They always
// do: it writes none, so the post-pass tags a Matroska file.
func TagsFit([]container.Tag) error { return nil }

// Muxer writes one audio track as Matroska (.mka/.mkv) or WebM. NeedsSeek
// reports false: a plain io.Writer gets a compliant stream with an unknown-size
// Segment, a Duration from the projected length, and a SeekHead naming Info and
// Tracks. A destination that can seek also gets the Duration repatched to the
// trailer, a
// Cues index with a SeekHead entry pointing at it, and a definite Segment size.
// Output is deterministic (fixed TrackUID and app strings, no DateUTC).
//
// Cues are seekable-only because only the SeekHead pointer locates them, and on
// a plain writer that pointer cannot be filled.
//
// One codec packet is one SimpleBlock (no lacing). The final packets are held
// until End so their blocks can carry DiscardPadding (the trailing gapless
// trim), which a SimpleBlock cannot hold and a BlockGroup+Block can; CodecDelay
// on the track carries the front trim. These are the exact inverse of the
// demuxer's gapless read path.
//
// A DiscardPadding trims the block it rides on and no more, so an end trim
// longer than the last block is spread over the final blocks, each within its
// own. Matroska holds back the packets the trim can reach: the ones a Padding
// stated at Begin spans, and the ones ending past a length stated there. WebM
// states the whole trim on its last block, since Firefox rejects a file with
// more than one DiscardPadding, and holds back only a run of packets that
// state the end trim between them, to move theirs there.
type Muxer struct {
	w     io.Writer
	patch muxseek.Patcher
	opts  MuxerOptions
	begun bool
	ended bool

	codecID codec.ID
	rate    int
	delay   int64 // track.Delay in samples, written as CodecDelay

	off int64 // bytes written so far

	// Back-patch anchors, offsets into the stream, -1 when absent.
	segDataOff int64
	segSizeOff int64
	durOff     int64
	cueSeekOff int64

	// Seek index, recorded only for a seekable writer.
	cues      []cuePoint
	clusters  int64 // clusters written, against which cueStride is measured
	cueStride int64 // record one cue every cueStride clusters

	// rawSamples is the raw run the blocks written so far add up to, the
	// fallback for a -1 trailer: each block advances it by what the reader
	// delivers, and the final block's own trim goes back in (see
	// container.Packet.Padding).
	rawSamples int64

	// Cluster accumulator: the buffered child elements (Timestamp + blocks)
	// and the cluster's base time in milliseconds.
	cluster     []byte
	clusterMs   int64
	haveCluster bool

	// held[head:] is the packets End may still trim, oldest first, at most
	// maxHeld. heldDur sums their durations, wholeTail counts the newest
	// ones trimmed whole, and spare is a payload buffer to reuse.
	held      []heldPacket
	head      int
	heldDur   int64
	wholeTail int
	spare     []byte
	// endTrim is the Padding Begin was told, and audioEnd where the audio
	// ends on the delivered timeline (delay plus length), -1 when no length
	// was stated. pos is where the next packet starts on that timeline.
	endTrim  int64
	audioEnd int64
	pos      int64
	// stated is the trim the blocks written just before the held ones state
	// between them when it runs unbroken into the held ones: the last partly
	// trimmed block's and every wholly trimmed one after it. An end trim
	// that reaches back past the held blocks is already written there.
	stated int64

	// number numbers FLAC frames from 0, as RFC 9639 counts a stream's.
	number *flac.Numberer
	// md5Off is where a FLAC CodecPrivate's MD5 sits, -1 for none, and
	// clearMD5 says End is to zero it (ClearMD5).
	md5Off   int64
	clearMD5 bool
}

// heldPacket is a packet whose block is not written yet. end is where its
// frames would end on the delivered timeline were none of them trimmed.
type heldPacket struct {
	pkt container.Packet
	end int64
}

// maxHeld bounds the packets held for an end trim. An Ogg page carries at
// most 255, which bounds the trim a final granule can state.
const maxHeld = 256

// cuePoint is one cluster's timestamp and its position relative to the
// segment's data start, which is what CueClusterPosition means.
type cuePoint struct {
	timeMs int64
	pos    int64
}

// NewMuxer returns a Matroska/WebM muxer writing to w.
func NewMuxer(w io.Writer, opts *MuxerOptions) *Muxer {
	m := &Muxer{
		w:          w,
		segDataOff: -1,
		segSizeOff: -1,
		durOff:     -1,
		cueSeekOff: -1,
		cueStride:  1,
		md5Off:     -1,
	}
	if opts != nil {
		m.opts = *opts
	}
	return m
}

// NeedsSeek is false: Matroska streams with an unknown-size Segment and
// definite-size Clusters.
func (m *Muxer) NeedsSeek() bool { return false }

// Begin validates the track and writes the EBML header, Segment header,
// SeekHead, Info, and Tracks, reserving the slots End patches. The Segment is
// opened with an unknown size (streaming); Clusters follow from WritePacket.
func (m *Muxer) Begin(tracks []container.Track) error {
	if m.begun {
		return waxerr.New(waxerr.CodeInternal, "mka: Begin called twice")
	}
	m.patch = muxseek.New(m.w, "mka")
	if len(tracks) != 1 {
		return waxerr.New(waxerr.CodeInvalidRequest, "mka: muxers are single-track")
	}
	t := tracks[0]
	codecID, priv, si, err := entryFor(t, m.opts.WebM)
	if err != nil {
		return err
	}
	if t.Codec == codec.FLAC {
		m.number = flac.NewNumberer(si, 0, 0)
	}
	m.codecID = t.Codec
	m.rate = t.Fmt.Rate
	m.delay = t.Delay
	if t.Codec == codec.Opus {
		// Opus signals its priming as the OpusHead pre-skip, not the track
		// Delay (the encoder reports it there and in the trailer, not through
		// a Delay method), so read it from the config for CodecDelay. This is
		// the front trim the demuxer's finalizeTrack reads back.
		m.delay = int64(binary.LittleEndian.Uint16(t.CodecConfig[10:12]))
	}
	m.endTrim = max(t.Padding, 0)
	m.audioEnd = -1
	if t.Samples >= 0 {
		m.audioEnd = m.delay + t.Samples
	}
	m.begun = true

	header := m.ebmlHeader()
	header = m.appendSegmentHeader(header, t, codecID, priv)
	if t.Codec == codec.FLAC {
		// "fLaC", the block header, then STREAMINFO, whose MD5 is 18 in.
		m.md5Off = m.off + int64(bytes.Index(header, priv)) + 8 + 18
	}
	return m.write(header)
}

// TrackFits reports whether the muxer can write track t, as WebM when webm is
// set: nil, or Begin's own refusal.
func TrackFits(t container.Track, webm bool) error {
	_, _, _, err := entryFor(t, webm)
	return err
}

// longestPacket is the most samples one packet of t can hold, 0 for a codec
// with no bound to state: 120 ms of Opus, half a long Vorbis block.
func longestPacket(t container.Track) int64 {
	switch t.Codec {
	case codec.Opus:
		return int64(t.Fmt.Rate) * 120 / 1000
	case codec.Vorbis:
		if cfg, err := vorbis.ParseConfig(t.CodecConfig); err == nil {
			return int64(cfg.LongBlock()) / 2
		}
	}
	return 0
}

// entryFor resolves t's CodecID and CodecPrivate, and a FLAC track's
// STREAMINFO, refusing a track the muxer cannot write.
func entryFor(t container.Track, webm bool) (codecID string, priv []byte, si flac.StreamInfo, err error) {
	if err := t.Fmt.Valid(); err != nil {
		return "", nil, si, err
	}
	if codecID, err = matroskaCodecID(t.Codec, t.Fmt); err != nil {
		return "", nil, si, err
	}
	if webm && t.Codec != codec.Opus && t.Codec != codec.Vorbis {
		return "", nil, si, waxerr.New(waxerr.CodeUnsupportedFormat,
			"mka: webm carries only Opus and Vorbis audio; use .mka for "+string(t.Codec))
	}
	if priv, err = codecPrivate(t); err != nil {
		return "", nil, si, err
	}
	// WebM states an end trim on its last block alone, so one no packet of
	// the codec can hold would play on any reader that trims by the block.
	if longest := longestPacket(t); webm && longest > 0 && t.Padding > longest {
		return "", nil, si, waxerr.New(waxerr.CodeUnsupportedFormat, fmt.Sprintf(
			"mka: webm states an end trim on its last block, and this track's %d samples are more than a packet holds; use .mka",
			t.Padding))
	}
	if t.Codec == codec.FLAC {
		if si, err = flac.ParseStreamInfo(t.CodecConfig); err != nil {
			return "", nil, si, err
		}
	}
	return codecID, priv, si, nil
}

// ClearMD5 has End state no MD5 in a FLAC track's CodecPrivate ("not
// computed"), for a run whose audio no longer matches the signature it was
// handed. It reaches the file where End can patch the header.
func (m *Muxer) ClearMD5() { m.clearMD5 = true }

// WritePacket appends one packet as a block, with its own trim when it states
// one. The newest packets are held back (holds) so End can lay the trailer's
// DiscardPadding over them; an untrimmed block is a plain SimpleBlock, a
// trimmed one a BlockGroup.
//
// Matroska is the one output container that states trims per packet, so it is
// the one muxer that reads container.Packet.Padding: an mka-to-mka copy of a
// source with an inner trim forwards it, and every other destination declines
// such a source before a packet moves (see Track.MidPadding).
func (m *Muxer) WritePacket(pkt container.Packet) error {
	if !m.begun || m.ended {
		return waxerr.New(waxerr.CodeInternal, "mka: WritePacket outside Begin/End")
	}
	if pkt.Track != 0 {
		return waxerr.New(waxerr.CodeInvalidRequest, "mka: single-track muxer")
	}
	data := pkt.Data
	if m.number != nil {
		var err error
		if data, _, err = m.number.Number(pkt.Data); err != nil {
			return err
		}
	}
	// Copy the payload: the demuxer/engine may reuse pkt.Data after the call,
	// and this packet is held until a later WritePacket or End.
	dur := max(pkt.Dur, 0)
	trimmed := min(max(pkt.Padding, 0), dur)
	m.held = append(m.held, heldPacket{
		end: m.pos + dur,
		pkt: container.Packet{
			Padding: pkt.Padding,
			Packet: codec.Packet{
				Data: append(m.spare[:0], data...),
				PTS:  pkt.PTS,
				Dur:  pkt.Dur,
			},
		},
	})
	m.spare = nil
	m.heldDur += dur
	m.pos += dur - trimmed
	if trimmed < dur {
		m.wholeTail = 0
	} else {
		m.wholeTail++
	}
	for len(m.held)-m.head > 1 && !m.holds() {
		if err := m.emitOldest(); err != nil {
			return err
		}
	}
	return nil
}

// holds reports whether the oldest held packet must wait for End. Matroska
// holds one the end trim Begin was told reaches, or that ends past the audio.
// WebM holds one that states a trim while every packet after it is trimmed
// whole: they may be the end trim, which goes on the last block.
func (m *Muxer) holds() bool {
	q := m.held[m.head:]
	if len(q) > maxHeld {
		return false
	}
	h, dur := q[0], max(q[0].pkt.Dur, 0)
	if m.opts.WebM {
		return min(h.pkt.Padding, dur) > 0 && m.wholeTail >= len(q)-1
	}
	return m.heldDur-dur < m.endTrim || m.audioEnd >= 0 && h.end > m.audioEnd
}

// emitOldest writes the oldest held packet with its own trim: something
// follows it, so the trailer's is not its to carry.
func (m *Muxer) emitOldest() error {
	h := m.held[m.head].pkt
	dur, pad := max(h.Dur, 0), max(h.Padding, 0)
	if err := m.emitBlock(h.Packet, samplesToNs(pad, m.rate)); err != nil {
		return err
	}
	// The block advances the run by what it delivers. Its trim opens a run
	// of trimmed blocks unless it is trimmed whole, which extends one.
	trimmed := min(pad, dur)
	m.rawSamples += dur - trimmed
	if trimmed < dur {
		m.stated = 0
	}
	m.stated += trimmed
	m.heldDur -= dur
	m.spare = h.Data
	m.held[m.head] = heldPacket{}
	m.head++
	// The queue slides along its slice; move it back once half is spent.
	if m.head >= 32 && 2*m.head >= len(m.held) {
		n := copy(m.held, m.held[m.head:])
		clear(m.held[n:])
		m.held, m.head = m.held[:n], 0
	}
	return nil
}

// End emits the held packets, the trailer's end padding laid over them as
// DiscardPadding, flushes the last cluster, and finishes the stream.
func (m *Muxer) End(trailer codec.Trailer) error {
	if !m.begun || m.ended {
		return waxerr.New(waxerr.CodeInternal, "mka: End outside Begin")
	}
	m.ended = true
	// The trailer's trim, not the packets': the trailer is the engine's
	// statement about the end of this run. It goes on the last block and,
	// past what that holds, on the blocks before it, each within its own.
	// A block it does not reach keeps the trim its packet stated.
	q := m.held[m.head:]
	left := max(trailer.Padding, 0)
	reached := len(q)
	own := make([]int64, len(q))
	for i := len(q) - 1; i >= 0; i-- {
		h := &q[i]
		dur := max(h.pkt.Dur, 0)
		take := min(left, dur)
		own[i] = min(max(h.pkt.Padding, 0), dur)
		h.pkt.Padding, left, reached = take, left-take, i
		if left == 0 {
			break
		}
	}
	if left > 0 && len(q) > 0 {
		// Past the held blocks, the ones written just before them may state
		// the rest already. What nothing holds stays on the last block.
		taken := min(left, m.stated)
		m.rawSamples += taken
		if left -= taken; left > 0 {
			q[len(q)-1].pkt.Padding += left
		}
	}
	if m.opts.WebM {
		// One DiscardPadding: the last block states what the trim laid on
		// the blocks before it, and they state none.
		for i := reached; i < len(q)-1; i++ {
			q[len(q)-1].pkt.Padding += q[i].pkt.Padding
			q[i].pkt.Padding = 0
		}
	}
	// moved is how far the trims laid so far put the next block ahead of
	// where its packet was stamped: positions exclude the trims before them
	// (container.Packet.Padding), and the packet knew only its own.
	var moved int64
	for i, h := range q {
		pad := max(h.pkt.Padding, 0)
		h.pkt.PTS -= moved
		if err := m.emitBlock(h.pkt.Packet, samplesToNs(pad, m.rate)); err != nil {
			return err
		}
		// The end trim's frames stay inside the raw run, which is where
		// SettleLength expects them; an inner trim's do not.
		if dur := max(h.pkt.Dur, 0); i >= reached {
			m.rawSamples += dur
			moved += min(pad, dur) - own[i]
		} else {
			m.rawSamples += dur - min(pad, dur)
		}
	}
	m.held, m.head = nil, 0
	if err := m.flushCluster(); err != nil {
		return err
	}
	return m.finish(trailer)
}

// finish appends the Cues index and back-patches the slots Begin reserved. A
// plain io.Writer already has a complete stream and returns untouched.
func (m *Muxer) finish(trailer codec.Trailer) error {
	if !m.patch.Seekable() {
		return nil
	}
	cuesPos := int64(-1)
	if len(m.cues) > 0 {
		// Gated on seekability because the SeekHead pointer that finds it is.
		// An empty Cues element is not valid, so no cues means no element.
		cuesPos = m.off - m.segDataOff
		if err := m.write(m.cuesElement()); err != nil {
			return err
		}
	}
	if m.durOff >= 0 {
		// The trailer wins over the projection Begin wrote. A projection that
		// missed is not an error, unlike the FLAC and WAV muxers: a Matroska
		// Duration is advisory, so failing the file over a drift would be the
		// wrong trade.
		if n := finalSamples(trailer, m.rawSamples); n > 0 {
			if err := m.patch.At(m.durOff, appendFloat(nil, idDuration, durationTicks(n, m.rate))); err != nil {
				return err
			}
		}
	}
	if m.clearMD5 && m.md5Off >= 0 {
		if err := m.patch.At(m.md5Off, make([]byte, 16)); err != nil {
			return err
		}
	}
	if m.cueSeekOff >= 0 {
		if cuesPos >= 0 {
			var v [8]byte
			binary.BigEndian.PutUint64(v[:], uint64(cuesPos))
			if err := m.patch.At(m.cueSeekOff+seekPosValueOff, v[:]); err != nil {
				return err
			}
		} else if err := m.patch.At(m.cueSeekOff, appendVoid(nil, seekEntryLen)); err != nil {
			return err
		}
	}
	if size := m.off - m.segDataOff; m.segSizeOff >= 0 && size < (1<<56)-1 {
		// Width-stable: both forms are 8-byte vints, so nothing after moves.
		var v [8]byte
		binary.BigEndian.PutUint64(v[:], uint64(size))
		v[0] = 0x01
		if err := m.patch.At(m.segSizeOff, v[:]); err != nil {
			return err
		}
	}
	// Leave the writer at EOF; the jobs runner reopens the output for
	// post-passes.
	return m.patch.Resume(m.off)
}

// finalSamples is the presentation length for Duration: the trailer when it
// declares one, else the summed packet durations less the trims.
// Trailer.Samples uses the -1-means-unknown sentinel, so zero means empty.
func finalSamples(trailer codec.Trailer, raw int64) int64 {
	if trailer.Samples >= 0 {
		return trailer.Samples
	}
	return raw - trailer.Delay - trailer.Padding
}

// cuesElement renders the recorded cluster positions as a Cues element.
func (m *Muxer) cuesElement() []byte {
	var body []byte
	for _, c := range m.cues {
		var pos []byte
		pos = appendUint(pos, idCueTrack, muxTrackNumber)
		pos = appendUint(pos, idCueClusterPosition, uint64(c.pos))
		var point []byte
		point = appendUint(point, idCueTime, uint64(c.timeMs))
		point = appendElement(point, idCueTrackPositions, pos)
		body = appendElement(body, idCuePoint, point)
	}
	return appendElement(nil, idCues, body)
}

// emitBlock places one packet into the current cluster, starting a fresh
// cluster when the packet's timestamp would leave the current one (byte target
// or the int16 millisecond span). discardNS > 0 wraps the block in a
// BlockGroup so it can carry DiscardPadding; otherwise it is a SimpleBlock.
//
// A BlockGroup states its BlockDuration beside the padding. Without it a
// reader takes the track's default duration, and Chromium's MSE frame
// processor then treats a wholly discarded block as a zero-duration frame
// and drops it as a duplicate of the block sharing its timestamp -- which
// is exactly the shape a spliced cut writes, where the pre-roll blocks
// before a splice are discarded whole and carry the splice's timestamp.
//
// It rounds UP. BlockDuration is in whole TimestampScale ticks (1 ms) while
// DiscardPadding is exact nanoseconds, so rounding to nearest would state a
// 1024-sample AAC packet at 44.1 kHz as 23 ms beside a whole-packet discard
// of 23.22 ms: a block declaring less duration than it discards, which is
// not a shape a reader should have to make sense of.
func (m *Muxer) emitBlock(pkt codec.Packet, discardNS int64) error {
	ptsMs := msAt(pkt.PTS, m.rate)
	if !m.haveCluster || ptsMs-m.clusterMs > maxClusterMs || len(m.cluster) >= clusterTargetBytes {
		if err := m.flushCluster(); err != nil {
			return err
		}
		m.clusterMs = ptsMs
		m.cluster = appendUint(m.cluster[:0], idTimestamp, uint64(ptsMs))
		m.haveCluster = true
	}
	rel := int16(ptsMs - m.clusterMs)
	if discardNS > 0 {
		block := blockBody(rel, pkt.Data, 0x00) // Block: keyframe implied by BlockGroup
		var group []byte
		group = appendElement(group, idBlock, block)
		if dur := msAt(pkt.Dur, m.rate); dur > 0 {
			group = appendUint(group, idBlockDuration, uint64(dur))
		}
		group = appendElement(group, idDiscardPadding, beIntBytes(discardNS))
		m.cluster = appendElement(m.cluster, idBlockGroup, group)
		return nil
	}
	block := blockBody(rel, pkt.Data, 0x80) // SimpleBlock: keyframe flag set (audio)
	m.cluster = appendElement(m.cluster, idSimpleBlock, block)
	return nil
}

// flushCluster writes the buffered cluster as a definite-size element and
// resets the accumulator. A cluster with no blocks is not written.
func (m *Muxer) flushCluster() error {
	if !m.haveCluster {
		return nil
	}
	m.haveCluster = false
	m.recordCue()
	out := appendElement(nil, idCluster, m.cluster)
	m.cluster = m.cluster[:0]
	return m.write(out)
}

// recordCue notes where the cluster about to be written begins. At the cap it
// drops every other entry and doubles the stride, so a long file gets a coarser
// index rather than an unbounded slice.
func (m *Muxer) recordCue() {
	if !m.patch.Seekable() {
		return
	}
	if m.clusters%m.cueStride == 0 {
		if len(m.cues) == maxCuePoints {
			for i := range maxCuePoints / 2 {
				m.cues[i] = m.cues[2*i]
			}
			m.cues = m.cues[:maxCuePoints/2]
			m.cueStride *= 2
		}
		m.cues = append(m.cues, cuePoint{timeMs: m.clusterMs, pos: m.off - m.segDataOff})
	}
	m.clusters++
}

// blockBody assembles a (Simple)Block payload: the track number as a vint, the
// 2-byte signed cluster-relative timestamp, the flags byte, then the frame.
func blockBody(rel int16, frame []byte, flags byte) []byte {
	b := appendVint(nil, muxTrackNumber)
	b = append(b, byte(uint16(rel)>>8), byte(uint16(rel)), flags)
	return append(b, frame...)
}

// muxTrackNumber is the single audio track's number, referenced by every block.
const muxTrackNumber = 1

// msAt converts a sample position to a whole-millisecond timestamp (the
// TimestampScale is 1 ms). Block timestamps are informational for the reader
// (it derives sample positions by frame-counting), so rounding here does not
// affect gapless accuracy.
// ceilMsAt is msAt rounded up, for a duration that must never come out
// under the exact value it stands for.
func ceilMsAt(sample int64, rate int) int64 {
	if sample <= 0 || rate <= 0 {
		return 0
	}
	return (sample*1000 + int64(rate) - 1) / int64(rate)
}

func msAt(sample int64, rate int) int64 {
	if sample <= 0 || rate <= 0 {
		return 0
	}
	r := int64(rate)
	sec := sample / r
	rem := sample % r
	return sec*1000 + (rem*1000+r/2)/r
}

// ebmlHeader builds the EBML header declaring the DocType (matroska or webm)
// and the version levels the DiscardPadding/CodecDelay features need.
func (m *Muxer) ebmlHeader() []byte {
	docType, docVersion := "matroska", uint64(4)
	if m.opts.WebM {
		docType, docVersion = "webm", 2
	}
	var body []byte
	body = appendUint(body, idEBMLVersion, 1)
	body = appendUint(body, idEBMLReadVersion, 1)
	body = appendUint(body, idEBMLMaxIDLength, 4)
	body = appendUint(body, idEBMLMaxSizeLength, 8)
	body = appendString(body, idDocType, docType)
	body = appendUint(body, idDocTypeVersion, docVersion)
	body = appendUint(body, idDocTypeReadVersion, 2)
	return appendElement(nil, idEBML, body)
}

// appendSegmentHeader appends the Segment element opened with an unknown size,
// followed by its SeekHead, Info, and Tracks children. Recorded offsets are
// into the stream: m.off is what has gone out, dst what has been built since.
func (m *Muxer) appendSegmentHeader(dst []byte, t container.Track, codecID string, priv []byte) []byte {
	dst = appendID(dst, idSegment)
	m.segSizeOff = m.off + int64(len(dst))
	dst = append(dst, unknownSizeVint...)
	m.segDataOff = m.off + int64(len(dst))

	// Info and Tracks first, so the SeekHead can name their positions. No
	// circularity: entries are fixed-width, so the SeekHead's length does not
	// depend on the values in it.
	info, durSlot := m.infoElement(t)
	entry := appendElement(nil, idTrackEntry, m.trackEntry(t, codecID, priv))
	tracks := appendElement(nil, idTracks, entry)
	seekHead, cueSlot := m.seekHead(int64(len(info)))

	if durSlot >= 0 {
		m.durOff = m.segDataOff + int64(len(seekHead)+durSlot)
	}
	if cueSlot >= 0 {
		m.cueSeekOff = m.segDataOff + int64(cueSlot)
	}
	dst = append(dst, seekHead...)
	dst = append(dst, info...)
	return append(dst, tracks...)
}

// unknownSizeVint is the 8-byte all-ones EBML size marking an element as
// running to the end of the stream. End patches it to a definite size, which is
// width-stable because that form is eight bytes too.
var unknownSizeVint = []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}

const (
	// seekEntryLen is one Seek entry: 2 (ID) + 1 (size) + 7 (SeekID) + 11
	// (SeekPosition). Uniform, since every target has a 4-byte ID, which lets
	// an unused entry degrade to a Void of the same width.
	seekEntryLen = 21
	// seekPosValueOff is the SeekPosition value's offset within a Seek entry.
	seekPosValueOff = 13
	// durationLen is a Duration element: 2 (ID) + 1 (size) + 8 (the double).
	durationLen = 11
)

// seekHead builds the index: entries for Info and Tracks, plus a reserved one
// for Cues when the writer is seekable. cueSlot is that entry's index in the
// returned bytes, or -1. Positions are relative to the segment's data start.
func (m *Muxer) seekHead(infoLen int64) (elem []byte, cueSlot int) {
	n := 2
	if m.patch.Seekable() {
		n = 3
	}
	// Measure from an empty body of the right size, rather than assuming the
	// size vint's width.
	shLen := int64(len(appendElement(nil, idSeekHead, make([]byte, n*seekEntryLen))))
	var body []byte
	body = appendSeekEntry(body, idInfo, uint64(shLen))
	body = appendSeekEntry(body, idTracks, uint64(shLen+infoLen))
	cueSlot = -1
	if m.patch.Seekable() {
		cueSlot = len(body)
		body = appendSeekEntry(body, idCues, 0)
	}
	elem = appendElement(nil, idSeekHead, body)
	if cueSlot >= 0 {
		cueSlot += len(elem) - len(body)
	}
	return elem, cueSlot
}

// appendSeekEntry appends one SeekHead child. The position is a fixed-width
// 8-byte integer so a reserved slot can be patched without changing length.
func appendSeekEntry(dst []byte, target uint32, pos uint64) []byte {
	var body []byte
	body = appendElement(body, idSeekID, appendID(nil, target))
	body = appendUintFixed(body, idSeekPosition, pos, 8)
	return appendElement(dst, idSeek, body)
}

// infoElement builds the Info element and reports the index of its Duration
// slot, or -1 when there is none. DateUTC is omitted for reproducibility.
//
// Duration is the presentation length, after the gapless trims, which is what
// Track.Samples and Trailer.Samples carry. Samples <= 0 is unknown: the engine
// projects -1, and a zero-valued Track declares nothing.
func (m *Muxer) infoElement(t container.Track) (elem []byte, durSlot int) {
	var body []byte
	body = appendUint(body, idTimestampScale, defaultTimestampScale)
	body = appendString(body, idMuxingApp, muxAppName)
	body = appendString(body, idWritingApp, muxAppName)
	durSlot = -1
	switch {
	case t.Samples > 0:
		// From the projection, so a plain io.Writer carries a duration too. The
		// slot is still recorded, since End repatches it from the trailer.
		durSlot = len(body)
		body = appendFloat(body, idDuration, durationTicks(t.Samples, m.rate))
	case m.patch.Seekable():
		durSlot = len(body)
		body = appendVoid(body, durationLen)
	}
	elem = appendElement(nil, idInfo, body)
	if durSlot >= 0 {
		durSlot += len(elem) - len(body)
	}
	return elem, durSlot
}

// durationTicks converts a sample count to Info Duration units, samples*1000/rate
// at this muxer's fixed 1-ms scale. It is not rounded: the read path's
// nsToSamples then recovers the exact sample count, which a whole-millisecond
// Duration would lose by up to 47 samples at 48 kHz.
func durationTicks(samples int64, rate int) float64 {
	if samples <= 0 || rate <= 0 {
		return 0
	}
	const ticksPerSecond = 1e9 / defaultTimestampScale
	return float64(samples) * ticksPerSecond / float64(rate)
}

// trackEntry builds the single audio TrackEntry: number, UID, type, codec,
// CodecPrivate, the gapless CodecDelay/SeekPreRoll, and the Audio settings.
func (m *Muxer) trackEntry(t container.Track, codecID string, priv []byte) []byte {
	var e []byte
	e = appendUint(e, idTrackNumber, muxTrackNumber)
	e = appendUint(e, idTrackUID, muxTrackUID)
	e = appendUint(e, idTrackType, trackTypeAudio)
	e = appendUint(e, idFlagLacing, 0) // one frame per block, never laced
	e = appendString(e, idCodecID, codecID)
	if len(priv) > 0 {
		e = appendElement(e, idCodecPrivate, priv)
	}
	if m.delay > 0 {
		e = appendUint(e, idCodecDelay, uint64(samplesToNs(m.delay, m.rate)))
		// Opus carries an 80 ms seek pre-roll (RFC 7845); the demuxer reads it
		// to land a seek far enough ahead for the decoder to reconverge.
		if t.Codec == codec.Opus {
			e = appendUint(e, idSeekPreRoll, uint64(samplesToNs(3840, m.rate)))
		}
	}
	e = appendElement(e, idAudio, m.audioBody(t))
	return e
}

// audioBody builds the Audio element: sampling frequency and channel count for
// every codec, plus bit depth for PCM (where the Audio element is the only
// place the sample width is declared). An HE-AAC track follows the Matroska
// SBR convention (mkvmerge's and ffmpeg's): SamplingFrequency states the core
// rate and OutputSamplingFrequency the decoded rate, with the ASC in
// CodecPrivate staying authoritative for readers that parse it.
func (m *Muxer) audioBody(t container.Track) []byte {
	var a []byte
	rate := t.Fmt.Rate
	if t.Codec == codec.HEAAC {
		if cfg, err := aac.ParseASC(t.CodecConfig); err == nil && cfg.SampleRate > 0 {
			rate = cfg.SampleRate
		}
	}
	a = appendFloat(a, idSamplingFreq, float64(rate))
	if rate != t.Fmt.Rate {
		a = appendFloat(a, idOutputFreq, float64(t.Fmt.Rate))
	}
	a = appendUint(a, idChannels, uint64(t.Fmt.Channels))
	if t.Codec == codec.PCM {
		a = appendUint(a, idBitDepth, uint64(pcmContainerBits(t.Fmt)))
	}
	return a
}

// write appends to the stream and advances m.off. The count is added before the
// error is checked: a short write would otherwise leave every later offset out
// by the shortfall.
func (m *Muxer) write(b []byte) error {
	n, err := m.w.Write(b)
	m.off += int64(n)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeOutputUnwritable, "mka: write", err)
	}
	return nil
}

// matroskaCodecID maps a waxflow codec to its Matroska CodecID string, the
// inverse of mkvCodecID. PCM resolves by the track's sample type.
func matroskaCodecID(id codec.ID, f audio.Format) (string, error) {
	switch id {
	case codec.Opus:
		return "A_OPUS", nil
	case codec.Vorbis:
		return "A_VORBIS", nil
	case codec.FLAC:
		return "A_FLAC", nil
	case codec.AACLC, codec.HEAAC:
		return "A_AAC", nil
	case codec.PCM:
		if f.Type == audio.Float {
			return "A_PCM/FLOAT/IEEE", nil
		}
		return "A_PCM/INT/LIT", nil
	}
	return "", waxerr.New(waxerr.CodeUnsupportedFormat,
		"mka: cannot mux codec "+string(id)+" (opus, vorbis, flac, aac-lc, he-aac, pcm)")
}

// codecPrivate builds the CodecPrivate blob for the codec from the encoder's
// codec config, the inverse of the demuxer's setup* functions. Opus, Vorbis,
// and AAC pass their config through unchanged; FLAC wraps STREAMINFO in the
// native "fLaC" magic plus a STREAMINFO metadata block, with one behind it for
// speakers FLAC does not assign to the count; PCM has none.
func codecPrivate(t container.Track) ([]byte, error) {
	cfg := t.CodecConfig
	switch t.Codec {
	case codec.Opus:
		if len(cfg) < 19 || string(cfg[:8]) != "OpusHead" {
			return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "mka: Opus track config is not an OpusHead")
		}
		return cfg, nil
	case codec.Vorbis:
		if len(cfg) == 0 {
			return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "mka: Vorbis track has no codec config")
		}
		return cfg, nil
	case codec.AACLC, codec.HEAAC:
		if len(cfg) == 0 {
			return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "mka: AAC track has no AudioSpecificConfig")
		}
		return cfg, nil
	case codec.FLAC:
		if len(cfg) != flac.StreamInfoLen {
			return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "mka: FLAC track config is not a STREAMINFO block")
		}
		priv := append([]byte("fLaC"), 0x80, 0x00, 0x00, byte(flac.StreamInfoLen))
		speakers := flacmask.Block(t.Fmt)
		if speakers != nil {
			priv[4] = 0x00 // STREAMINFO is not the last block
		}
		return slices.Concat(priv, cfg, speakers), nil
	case codec.PCM:
		return nil, nil
	}
	return nil, waxerr.New(waxerr.CodeUnsupportedFormat, "mka: no CodecPrivate for codec "+string(t.Codec))
}

// pcmContainerBits is the Matroska BitDepth for a PCM track: the container word
// width in bits (bytes per sample times eight), which is what the demuxer's
// setupPCM reads back to size each frame.
func pcmContainerBits(f audio.Format) int {
	if f.Type == audio.Float {
		return 32
	}
	// Round the pipeline depth up to a whole-byte container word (8/16/24/32),
	// the width the PCM encoder actually packs.
	return (f.BitDepth + 7) / 8 * 8
}
