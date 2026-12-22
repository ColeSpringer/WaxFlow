package ogg

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/codec/vorbis"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/flacmask"
	"github.com/colespringer/waxflow/waxerr"
)

// muxMapping is the codec-specific half of the Ogg muxer, the write-side mirror
// of the demux-side mapping (mapping.go). The Muxer owns page framing, packet
// batching, and the running granule; a mapping writes its header pages, reports
// each audio packet's granule increment, and states the final page's granule.
//
// The per-packet hook is load-bearing, not cosmetic. Every encoder stamps
// pkt.Dur and the muxer accumulated it generically, which is right for Opus and
// FLAC but not Ogg-Vorbis, whose per-packet output length telescopes across
// block-size changes and can only be read off the packet itself. Routing
// accumulation through writePacket lets each mapping own that accounting.
type muxMapping interface {
	codecID() codec.ID
	// check refuses a track the mapping cannot write, keeping what it parsed
	// for writeHeaders, which runs only after it passes.
	check(t container.Track) error
	// writeHeaders emits the codec's header pages (identification, comment) via
	// emit, whose signature matches Muxer.emitPage. t is the track being
	// written; the muxer owns the comment header, so it passes vendor and tags
	// for the mapping to build one (the encoder never sees tags).
	//
	// wroteTotal is the sample count the mapping stamped into its own headers,
	// or 0 for a mapping that states none (Opus and Vorbis carry no such
	// field). The muxer checks it against the run at End and either patches it
	// or refuses, exactly as the native FLAC muxer does with STREAMINFO.
	writeHeaders(t container.Track, tags []container.Tag, vendor string,
		emit func(payload, seg []byte, granule int64, headerType byte) error) (wroteTotal int64, err error)
	// writePacket returns the bytes the muxer writes for pkt, which the next
	// call may overwrite, and the granule increment they add. Opus and Vorbis
	// write pkt.Data and FLAC numbers its frames from 0; Opus and FLAC add
	// pkt.Dur.
	writePacket(pkt container.Packet) (data []byte, granuleIncrement int64, err error)
	// endGranule is the final page's granule position: the gapless end point.
	endGranule(trailer codec.Trailer) int64
}

// muxMappingFor selects the mux mapping for a codec, or nil when the Ogg muxer
// does not carry it.
func muxMappingFor(id codec.ID) muxMapping {
	switch id {
	case codec.Opus:
		return opusMuxMapping{}
	case codec.FLAC:
		return &flacMuxMapping{}
	case codec.Vorbis:
		return &vorbisMuxMapping{}
	}
	return nil
}

// opusMuxMapping writes the Ogg-Opus mapping (RFC 7845): an OpusHead BOS page
// and an OpusTags comment page, then audio pages whose granule is the running
// 48 kHz sample count including pre-skip.
type opusMuxMapping struct{}

func (opusMuxMapping) codecID() codec.ID { return codec.Opus }

func (opusMuxMapping) check(t container.Track) error {
	if len(t.CodecConfig) < 19 || string(t.CodecConfig[:8]) != "OpusHead" {
		return waxerr.New(waxerr.CodeUnsupportedFormat, "ogg: track CodecConfig is not an OpusHead")
	}
	return nil
}

func (opusMuxMapping) writeHeaders(t container.Track, tags []container.Tag, vendor string,
	emit func(payload, seg []byte, granule int64, headerType byte) error) (int64, error) {
	cfg := t.CodecConfig
	// The comment is built before anything is emitted: a refusal here must
	// leave the destination untouched rather than stranding a BOS page in
	// front of a stream that never arrives.
	comment, err := buildComment(opusTagsMagic, vendor, tags)
	if err != nil {
		return 0, err
	}
	// BOS page: OpusHead alone.
	if err := emit(cfg, lacing(len(cfg)), 0, flagBOS); err != nil {
		return 0, err
	}
	// Second page: the OpusTags comment header (the "OpusTags" magic followed
	// by the Vorbis-comment body). OpusHead states no sample total, so the
	// stream declares nothing for End to verify; the final page granule is the
	// whole of what it says about its length.
	return 0, emit(comment, lacing(len(comment)), 0, 0)
}

func (opusMuxMapping) writePacket(pkt container.Packet) ([]byte, int64, error) {
	return pkt.Data, pkt.Dur, nil
}

// endGranule is the pre-skip plus the true length: the final page granule the
// decoder clamps its output to (RFC 7845 section 4.4).
func (opusMuxMapping) endGranule(trailer codec.Trailer) int64 {
	return trailer.Delay + trailer.Samples
}

// flacMuxMapping writes the Xiph FLAC-in-Ogg mapping (version 1): an
// identification BOS page carrying STREAMINFO, then a VORBIS_COMMENT page, then
// audio pages whose granule is the running sample count (FLAC self-times). It
// reuses the existing FLAC encoder; no Vorbis encoder is involved.
type flacMuxMapping struct {
	si     flac.StreamInfo // the track's, from check
	number *flac.Numberer  // numbers the frames from 0
}

func (*flacMuxMapping) codecID() codec.ID { return codec.FLAC }

// check parses the STREAMINFO for the frames' numbering, which its block
// bounds settle; it is the parse every reader of the stream makes.
func (m *flacMuxMapping) check(t container.Track) error {
	if len(t.CodecConfig) != flac.StreamInfoLen {
		return waxerr.New(waxerr.CodeUnsupportedFormat, "ogg: FLAC CodecConfig is not a STREAMINFO block")
	}
	si, err := flac.ParseStreamInfo(t.CodecConfig)
	if err != nil {
		return err
	}
	m.si = si
	return nil
}

// writeHeaders stamps the run's own projected length into STREAMINFO rather
// than passing the source's total through.
//
// The total in a source's STREAMINFO is a claim about a different run: a
// truncated source's headers overstate what its frames hold, and a cut's
// describe the whole rip. Passing one through wrote an Ogg-FLAC that declared
// a length it did not carry, which the demuxer now reads back as damage (see
// mapflac.go). The projection is what describes this run, and End makes it
// good: a seekable destination patches the page when the run misses it, an
// unseekable one refuses.
//
// The MD5 is not written here, for the reason the native muxer does not either:
// an encoder's signature exists only once it has seen every sample, so it is
// End's to patch in.
func (m *flacMuxMapping) writeHeaders(t container.Track, tags []container.Tag, vendor string,
	emit func(payload, seg []byte, granule int64, headerType byte) error) (int64, error) {
	m.number = flac.NewNumberer(m.si, 0, 0)
	// The block's own bytes with one field rewritten, rather than a parse and a
	// re-marshal. flac.StreamInfo.MarshalBinary validates more than
	// ParseStreamInfo does (block bounds, the rate's upper end), so a
	// round-trip would refuse at Begin a stream this tree opens and decodes
	// happily, which is a refusal the copy rung must not invent.
	cfg := append([]byte(nil), t.CodecConfig...)
	total := declaredTotal(t.Samples)
	setStreamInfoTotal(cfg, total)
	// Built before the identification page is emitted, so a refusal leaves the
	// destination untouched.
	tags, speakers := flacmask.Fit(tags, t.Fmt)
	body, err := buildComment("", vendor, tags)
	if err != nil {
		return 0, err
	}
	body = flacmask.Append(body, speakers)
	// Identification packet (the inverse of flacMapping.parseID): the mapping
	// header 0x7F"FLAC" version 1.0, the count of following header packets (1,
	// the comment), the native "fLaC" marker, then the STREAMINFO metadata
	// block (type 0, not the last block).
	id := []byte{0x7F, 'F', 'L', 'A', 'C', 1, 0, 0, 1, 'f', 'L', 'a', 'C',
		0x00, 0x00, 0x00, byte(flac.StreamInfoLen)}
	id = append(id, cfg...)
	if err := emit(id, lacing(len(id)), 0, flagBOS); err != nil {
		return 0, err
	}
	// Comment packet: a VORBIS_COMMENT metadata block (type 4) marked as the
	// last block. The body is the plain Vorbis-comment structure, no magic and
	// no framing bit (FLAC metadata blocks carry neither).
	comment := append([]byte{0x84, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	return total, emit(comment, lacing(len(comment)), 0, 0)
}

// declaredTotal is the sample count a STREAMINFO may state for a run of n
// samples: n itself, or 0 for a length that is unknown or past the 36-bit
// field. Zero is FLAC's "unknown", which every reader must handle anyway.
func declaredTotal(n int64) int64 {
	if n > 0 && n < 1<<36 {
		return n
	}
	return 0
}

// setStreamInfoTotal rewrites the 36-bit total-samples field of a 34-byte
// STREAMINFO block in place. The field is the last 36 bits of the 64-bit word
// at offset 10, so it spans bytes 13 through 17 and the top nibble of byte 13
// belongs to the bit depth, which is preserved.
func setStreamInfoTotal(si []byte, total int64) {
	si[13] = si[13]&0xF0 | byte(total>>32)&0x0F
	binary.BigEndian.PutUint32(si[14:18], uint32(total))
}

// writePacket numbers the frame from 0 in the stream's own blocking strategy,
// as RFC 9639 section 9.1.5 numbers a stream's. A copy of a stream that starts
// past frame 0 would keep its source's numbers otherwise, which the granules,
// counted from 0, would contradict. A frame already numbered so goes out as it
// came.
func (m *flacMuxMapping) writePacket(pkt container.Packet) ([]byte, int64, error) {
	data, _, err := m.number.Number(pkt.Data)
	if err != nil {
		return nil, 0, err
	}
	return data, pkt.Dur, nil
}

// endGranule is the true length: FLAC self-times, so the final page granule is
// just the sample total, which the demuxer reads back as the stream length when
// STREAMINFO carries none.
func (*flacMuxMapping) endGranule(trailer codec.Trailer) int64 { return trailer.Samples }

// vorbisMuxMapping writes the Ogg-Vorbis mapping (Vorbis I spec section A.2):
// an identification BOS page, then a page carrying the comment and setup headers
// together (the standard libvorbis layout), then audio pages. Vorbis timing
// accumulates, so this mapping owns the per-packet granule accounting rather
// than trusting pkt.Dur: the first (priming) audio packet emits nothing and
// advances the granule by 0, and each later packet by the (prevBlock+block)/4
// telescoping increment. granulepos is thus the decoded output count, matching
// libvorbis. The muxer never sees tags on the encoder side; this mapping rebuilds
// the comment header from vendor+tags exactly as the Opus mapping rebuilds
// OpusTags.
type vorbisMuxMapping struct {
	id, setup []byte // the identification and setup headers, from check
	cfg       vorbis.Config
	modeBits  int
	haveCfg   bool
	prevBlock int // previous audio packet's block size, 0 before the first
}

func (m *vorbisMuxMapping) codecID() codec.ID { return codec.Vorbis }

// check splits the config and parses it now, so writePacket can read each
// packet's block size (ModeBits + PacketBlockSize) without a full decode.
func (m *vorbisMuxMapping) check(t container.Track) error {
	id, _, setup, err := vorbis.SplitConfig(t.CodecConfig)
	if err != nil {
		return err
	}
	if len(id) < 7 || id[0] != 0x01 || string(id[1:7]) != "vorbis" {
		return waxerr.New(waxerr.CodeUnsupportedFormat, "ogg: track CodecConfig is not a Vorbis identification header")
	}
	c, err := vorbis.ParseConfig(t.CodecConfig)
	if err != nil {
		return err
	}
	m.id, m.setup, m.cfg = id, setup, c
	return nil
}

func (m *vorbisMuxMapping) writeHeaders(_ container.Track, tags []container.Tag, vendor string,
	emit func(payload, seg []byte, granule int64, headerType byte) error) (int64, error) {
	// Rebuild the comment header from vendor+tags: type byte 0x03, the "vorbis"
	// signature, the Vorbis-comment structure, then the framing bit (a
	// byte-aligned 0x01), matching the encoder's commentHeader byte-for-byte.
	// Built before anything is emitted, so a refusal leaves the destination
	// untouched rather than stranding a BOS page in front of nothing.
	body, err := buildComment("", vendor, tags)
	if err != nil {
		return 0, err
	}
	m.modeBits = vorbis.ModeBits(m.cfg)
	m.haveCfg = true

	// BOS page: the identification packet alone (the demuxer sniffs it as the
	// whole page body, so it must not share a page).
	if err := emit(m.id, lacing(len(m.id)), 0, flagBOS); err != nil {
		return 0, err
	}
	comment := append([]byte{0x03, 'v', 'o', 'r', 'b', 'i', 's'}, body...)
	comment = append(comment, 0x01)
	// The comment and setup headers share the next page(s), spilling only if
	// setup is large enough to overflow one page's 255x255-byte segment table.
	// The identification header states no sample total, so nothing here is a
	// claim for End to make good.
	return 0, emitHeaderPages([][]byte{comment, m.setup}, emit)
}

// writePacket returns pkt's granule increment. The first audio packet primes the
// decoder overlap and emits nothing, so it advances the granule by 0; from the
// second packet on the increment is the (prevBlock+block)/4 the decoder actually
// emits. Every page granule is therefore the cumulative decoded output through
// that page's last completed packet, which is what libvorbis writes.
func (m *vorbisMuxMapping) writePacket(pkt container.Packet) ([]byte, int64, error) {
	if !m.haveCfg {
		return nil, 0, waxerr.New(waxerr.CodeInternal, "ogg: vorbis writePacket before writeHeaders")
	}
	block, ok := vorbis.PacketBlockSize(m.cfg, m.modeBits, pkt.Data)
	if !ok {
		return nil, 0, waxerr.New(waxerr.CodeUnsupportedFormat, "ogg: not a valid Vorbis audio packet")
	}
	var inc int64
	if m.prevBlock != 0 {
		inc = int64(m.prevBlock+block) / 4
	}
	m.prevBlock = block
	return pkt.Data, inc, nil
}

// endGranule is the true length: the final page granule the decoder end-trims
// to, in the same output timeline the intermediate page granules use, so the
// demuxer recovers Samples as lastGranule (finalizeTrack in mapvorbis.go).
func (m *vorbisMuxMapping) endGranule(trailer codec.Trailer) int64 {
	return trailer.Samples
}

// emitHeaderPages frames whole header packets into Ogg pages via emit, packing
// as many per page as the segment table allows and continuing an oversized one
// onto further pages, so comment and setup ride one page in the common case.
// The caller emits the BOS identification page itself.
func emitHeaderPages(pkts [][]byte,
	emit func(payload, seg []byte, granule int64, headerType byte) error) error {
	var body, laces []byte
	for _, pkt := range pkts {
		body = append(body, pkt...)
		laces = appendLacing(laces, len(pkt))
	}
	return paginate(body, laces, 0, 0, emit)
}

// paginate frames body, laced as seg, into pages of at most maxPageSegEntries
// segments via emit. A page is continued when the one before it ended
// mid-packet, and states granule when a packet completes on it, -1 when none
// does (RFC 3533); the last page also carries flags.
func paginate(body, seg []byte, granule int64, flags byte,
	emit func(payload, seg []byte, granule int64, headerType byte) error) error {
	var cont byte
	for {
		n := min(len(seg), maxPageSegEntries)
		size, g, f := 0, int64(-1), cont
		for _, l := range seg[:n] {
			size += int(l)
			if l < 255 {
				g = granule
			}
		}
		if n == len(seg) {
			f |= flags
		}
		if err := emit(body[:size], seg[:n], g, f); err != nil || n == len(seg) {
			return err
		}
		cont = 0
		if seg[n-1] == 255 {
			cont = flagContinued
		}
		body, seg = body[size:], seg[n:]
	}
}

// buildComment builds a Vorbis-comment structure: an optional magic prefix
// (OpusTags for Opus; empty for a bare FLAC metadata-block body), the vendor
// string, and the KEY=value user comments, dropping invalid keys. This is the
// exact byte layout the old inline OpusTags builder produced, factored out so
// Opus stays byte-identical and FLAC reuses it.
//
// A comment that would push the header past its single-page budget is an error
// rather than a skip, for the reason apev2.Build refuses one: writing the page
// without it reports a tag the stream does not carry.
//
// Keys are written as given but for the date: the canonical RECORDINGDATE is
// the DATE field, the name every Vorbis comment reader looks for and the tag
// library writes. A literal DATE key is that field too, so the two together
// write one DATE per distinct value, in the order they come.
func buildComment(magic, vendor string, tags []container.Tag) ([]byte, error) {
	out := make([]byte, 0, len(magic)+4+len(vendor)+4)
	out = append(out, magic...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(vendor)))
	out = append(out, vendor...)
	countAt := len(out)
	out = binary.LittleEndian.AppendUint32(out, 0) // user comment count, patched below
	count := uint32(0)
	var dates []string
	for _, t := range tags {
		if !container.ValidTagKey(t.Key) {
			continue
		}
		key := t.Key
		if strings.EqualFold(key, "RECORDINGDATE") || strings.EqualFold(key, "DATE") {
			if slices.Contains(dates, t.Value) {
				continue
			}
			dates = append(dates, t.Value)
			key = "DATE"
		}
		c := key + "=" + t.Value
		// The whole header's size, not this value's: a comment can overflow by
		// being large or by being the one that crossed a running total.
		if need := len(out) + 4 + len(c); need > maxTagsPageBytes {
			return nil, waxerr.New(waxerr.CodeUnsupportedFormat,
				fmt.Sprintf("ogg: %s does not fit: the comment header would need %d bytes, over its %d-byte limit",
					key, need, maxTagsPageBytes))
		}
		out = binary.LittleEndian.AppendUint32(out, uint32(len(c)))
		out = append(out, c...)
		count++
	}
	binary.LittleEndian.PutUint32(out[countAt:], count)
	return out, nil
}
