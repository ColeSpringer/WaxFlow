package wv

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/container/internal/srcwin"
)

// A block whose marker or size is damaged, or whose size is wrong, is read
// where its header places it in the stream: past its marker and size, the
// stream's version, flags and shape, and an index carrying on from the block
// in front (waxlabel's internal/wavpack damagedHeader and leadsInto, ported).
// Where a block lies is told from headers alone, so every walk finds the same
// blocks; only the read decodes, and a block read past damage that does not
// decode is a hole, its samples silence on the packet behind it.

// streamFlags are the header flags every block of one stream shares: the
// sample width, hybrid, float, the rate index and DSD.
const streamFlags uint32 = 0x3 | 0x8 | 0x80 | 0xf<<23 | 1<<31

// maxSpan is the most bytes one block spans: SyncOK holds its size field
// even and under a megabyte, and the field leaves out the first eight bytes.
const maxSpan = 1<<20 - 2 + 8

// even is n cut to the even length a block's size field can state.
func even(n int64) int64 { return n &^ 1 }

// Kinds of fix.
const (
	fixNone    = iota
	fixDamaged // the marker or size is damaged
	fixLoose   // the same, read to the end of the data: the read alone takes it
	fixLong    // the stated size runs into the block behind it
	fixShort   // the stated size falls short of the block behind it
	fixTail    // the stated size falls short of the end of the data
)

// fix is how a block read past damage is read: the spans tried, shortest
// first, each from the block's start, and the length its header states. A
// span other than the stated one, or any span of a damaged header, is read
// from a copy with the marker and size restored.
type fix struct {
	kind   int8
	spans  [2]int64 // 0 for none
	stated int64    // 0 where the size field states no length a block has
}

// damaged reports whether the block's marker or size is damaged.
func (f fix) damaged() bool { return f.kind == fixDamaged || f.kind == fixLoose }

// shortest is the spans stated and n, each cut even, the shorter first;
// stated only where it is a block's length short of n.
func shortest(stated, n int64) [2]int64 {
	if s, n := even(stated), even(n); s >= wavpack.BlockHeaderLen && s < n {
		return [2]int64{s, n}
	}
	return [2]int64{even(n)}
}

// damagedHead parses the header b opens with past its marker and size,
// either of which may be damaged. stated is the length its size field gives,
// 0 where that is no length a block can have.
func damagedHead(b []byte) (h wavpack.BlockHeader, stated int64, ok bool) {
	if len(b) < wavpack.BlockHeaderLen {
		return h, 0, false
	}
	var c [wavpack.BlockHeaderLen]byte
	copy(c[:], b)
	copy(c[:], magic)
	binary.LittleEndian.PutUint32(c[4:], wavpack.BlockHeaderLen-8)
	h, err := wavpack.ParseBlockHeader(c[:])
	if err != nil || !h.Audio() {
		return h, 0, false
	}
	if n := int64(binary.LittleEndian.Uint32(b[4:])) + 8; n >= wavpack.BlockHeaderLen && n <= maxSpan {
		stated = n
	}
	h.Size = stated
	return h, stated, true
}

// sameStream reports whether a and b are of one stream: one version, the
// flags every block shares, one shape.
func sameStream(a, b wavpack.BlockHeader) bool {
	return a.StreamVersion == b.StreamVersion && a.Flags&streamFlags == b.Flags&streamFlags &&
		a.Channels() == b.Channels() && a.BytesPerSample() == b.BytesPerSample()
}

// leads reports whether b is the audio block of a's stream that a's samples
// lead into: its index is where a's end.
func leads(a, b wavpack.BlockHeader) bool {
	return a.Audio() && b.Audio() && sameStream(a, b) && a.BlockIndex+int64(a.BlockSamples) == b.BlockIndex
}

// damagedAt reports whether b, at a position where no whole block starts,
// opens a block of this stream whose marker or size is damaged: past them its
// header is the first block's version, flags and shape, and its index carries
// on from own, the absolute index the audio block in front ends at.
func (d *Demuxer) damagedAt(b []byte, own int64) (wavpack.BlockHeader, int64, bool) {
	h, stated, ok := damagedHead(b)
	if !ok || !sameStream(h, d.first) || !d.fits(h) || h.BlockIndex != own {
		return h, 0, false
	}
	return h, stated, true
}

// look reads the header at an offset: the read's through BytesAt, the
// header walk's by an exact read alone (walkLook).
type look func(off int64) []byte

func (d *Demuxer) readLook(off int64) []byte { return d.w.BytesAt(off, wavpack.BlockHeaderLen) }

// walkLook is the header walk's read: the window drops what lies in front, so
// a step reads the header alone.
func (d *Demuxer) walkLook(off int64) []byte {
	d.w.Trim(off)
	return d.w.Peek(off, wavpack.BlockHeaderLen)
}

// damagedSpan settles the span of the damaged block h at at, next being the
// block a resync from at finds (found false for none): what it states where
// that lands on next, a damaged block carrying on or the data's end; else to
// next where it leads into it; else, at the stream's end, to the data's end
// (fixLoose, which a cut stream looks like, so only a read's decode takes it).
func (d *Demuxer) damagedSpan(at int64, h wavpack.BlockHeader, stated, next int64, nh wavpack.BlockHeader, found bool, read look) (wavpack.BlockHeader, fix, bool) {
	limit := d.w.DataEnd()
	if found {
		limit = next
	}
	f := fix{kind: fixDamaged, stated: stated}
	end := int64(-1)
	switch s := at + stated; {
	case stated > 0 && s == limit:
		end, f.spans = s, [2]int64{even(stated)}
	case stated > 0 && s+wavpack.BlockHeaderLen <= limit && d.chained(s, h, read):
		end, f.spans = s, [2]int64{even(stated)}
	case found && leads(h, nh) && next-at >= wavpack.BlockHeaderLen && next-at <= maxSpan:
		end, f.spans = next, shortest(stated, next-at)
	case !found && limit-at <= maxSpan && !d.markerIn(at+1, limit):
		end, f.kind, f.spans = limit, fixLoose, shortest(stated, limit-at)
	}
	if end < 0 || f.spans[0] < wavpack.BlockHeaderLen || d.w.Err() != nil {
		return h, fix{}, false
	}
	h.Size = end - at
	return h, f, true
}

// chained reports whether a damaged block of the stream opens at s that the
// block h's samples lead into.
func (d *Demuxer) chained(s int64, h wavpack.BlockHeader, read look) bool {
	b := read(s)
	if _, ok := d.block(s, b); ok {
		return false
	}
	_, _, ok := d.damagedAt(b, h.BlockIndex+int64(h.BlockSamples))
	return ok
}

// markerIn reports whether a block marker lies in [from, to), which is at
// most a block's span.
func (d *Demuxer) markerIn(from, to int64) bool {
	if from >= to {
		return false
	}
	return bytes.Contains(d.w.Peek(from, int(to-from)), magic)
}

// extent settles the span of the whole audio block h at off where its stated
// end lands on no block: cut at a block inside it that it leads into
// (fixLong), read on to one behind it (fixShort), or at the stream's end to
// the data's end, which only a read's decode decides (fixTail). scanned is
// what that search read past what the step behind it reads itself.
func (d *Demuxer) extent(off int64, h wavpack.BlockHeader, read look) (_ wavpack.BlockHeader, _ fix, scanned int64) {
	s, end := off+h.Size, d.w.DataEnd()
	if !h.Audio() || !d.fits(h) || s >= end {
		return h, fix{}, 0
	}
	b := read(s)
	if _, ok := d.block(s, b); ok || d.w.Err() != nil {
		return h, fix{}, 0
	}
	if _, _, ok := d.damagedAt(b, h.BlockIndex+int64(h.BlockSamples)); ok {
		return h, fix{}, 0
	}
	f := fix{stated: h.Size}
	c, ok := d.inside(off, h)
	if scanned = h.Size - wavpack.BlockHeaderLen; ok {
		f.kind, f.spans = fixLong, [2]int64{even(c - off), h.Size}
		h.Size = c - off
		return h, f, c - off - wavpack.BlockHeaderLen
	}
	next, nh, found := d.nextCandidate(s, s+maxResync)
	switch {
	case d.w.Err() != nil:
		return h, fix{}, scanned
	case found && leads(h, nh) && next-off <= maxSpan:
		f.kind, f.spans = fixShort, [2]int64{h.Size, even(next - off)}
		scanned += next - s
		h.Size = next - off
	case !found && end-off <= maxSpan && !d.markerIn(s, end):
		f.kind, f.spans = fixTail, [2]int64{h.Size, even(end - off)}
	default:
		return h, fix{}, scanned
	}
	return h, f, scanned
}

// inside is where, inside the stated span of the block h at off, a block of
// the stream that h's samples lead into starts: one a resync confirms.
func (d *Demuxer) inside(off int64, h wavpack.BlockHeader) (int64, bool) {
	at, ok := d.w.Scan(off+wavpack.BlockHeaderLen, off+h.Size, magic, wavpack.BlockHeaderLen, func(c int64, hdr []byte) srcwin.Verdict {
		if nh, ok := d.confirm(c, hdr); ok && leads(h, nh) {
			return srcwin.Take
		}
		return srcwin.Skip
	})
	return at, ok && d.w.Err() == nil
}

// step is the block a read steps to from end, where the one in front of it
// ended, own being the absolute index the audio block in front ends at: the
// whole block there, a damaged block of the stream there with its span
// settled, or the first block a resync confirms. A whole block comes as it
// states itself, its span settled when the walk leaves it (extent). A
// damaged block whose span only a decode settles comes only to a read,
// loose.
func (d *Demuxer) step(end, own int64, read look, loose bool) (int64, wavpack.BlockHeader, fix, bool) {
	if end >= d.w.DataEnd() {
		return 0, wavpack.BlockHeader{}, fix{}, false
	}
	b := read(end)
	if h, ok := d.block(end, b); ok {
		return end, h, fix{}, true
	}
	if d.w.Err() != nil {
		return 0, wavpack.BlockHeader{}, fix{}, false
	}
	dh, stated, damaged := d.damagedAt(b, own)
	off, h, ok := d.nextCandidate(end, end+maxResync)
	if damaged && d.w.Err() == nil {
		if mh, f, found := d.damagedSpan(end, dh, stated, off, h, ok, read); found && (loose || f.kind != fixLoose) {
			return end, mh, f, true
		}
	}
	return off, h, fix{}, ok
}

// mendAt is the damaged block of the stream at at, own being the absolute
// index the audio block in front ends at, with its span settled.
func (d *Demuxer) mendAt(at, own int64) (wavpack.BlockHeader, fix, bool) {
	dh, stated, ok := d.damagedAt(d.readLook(at), own)
	if !ok {
		return dh, fix{}, false
	}
	next, nh, found := d.nextCandidate(at, at+maxResync)
	if d.w.Err() != nil {
		return dh, fix{}, false
	}
	return d.damagedSpan(at, dh, stated, next, nh, found, d.readLook)
}

// spanBytes is span bytes of the block at off as fix f reads them: the
// window's own where they are the block as it states itself, else a copy
// with the marker and the size restored.
func (d *Demuxer) spanBytes(off, span int64, f fix) []byte {
	b := d.w.BytesAt(off, int(span))
	if int64(len(b)) != span || !f.damaged() && span == f.stated {
		return b
	}
	d.mended = append(d.mended[:0], b...)
	copy(d.mended, magic)
	binary.LittleEndian.PutUint32(d.mended[4:], uint32(span-8))
	return d.mended
}

// decodes reports whether block decodes whole: every sample comes out and
// the samples pass the CRC its header carries.
func (d *Demuxer) decodes(block []byte) bool {
	dec, err := wavpack.NewDecoder(d.cfg, d.cfg.Format())
	if err != nil {
		return false
	}
	defer dec.Release()
	return dec.Decode(block, func(*audio.Buffer) error { return nil }) == nil
}

// pick is the span of the block at off, read as f says, that decodes first,
// 0 for none.
func (d *Demuxer) pick(off int64, f fix) int64 {
	for _, span := range f.spans {
		if span == 0 {
			break
		}
		if b := d.spanBytes(off, span, f); int64(len(b)) == span && d.decodes(b) {
			return span
		}
		if d.w.Err() != nil {
			return 0
		}
	}
	return 0
}

// damagedFinding is what a walk tells, before any decode, as it steps onto
// the damaged block h at off.
func damagedFinding(h wavpack.BlockHeader) string {
	return fmt.Sprintf("a block of %d samples opens with a damaged marker or size", h.BlockSamples)
}

// junk is the words for bytes that are no block, from at to next.
func (d *Demuxer) junk(at, next int64) string {
	if next >= d.w.DataEnd() {
		return fmt.Sprintf("%d trailing bytes are not a block, dropped", next-at)
	}
	return fmt.Sprintf("%d unparsable bytes between blocks", next-at)
}

// readMended is the current block, read past damage, as its packet carries
// it: the first span tried that decodes, nil for none, when the block is a
// hole.
func (d *Demuxer) readMended() ([]byte, error) {
	span, err := d.settleMended()
	if err != nil || span == 0 {
		return nil, err
	}
	return d.spanBytes(d.off, span, d.fix), nil
}

// settleMended settles the current block read past damage, as a read and a
// walk that leaves it unread both do: the first span that decodes, 0 for
// none, told in one set of words, so Strict refuses here, and where the walk
// goes on, at the block behind or past bytes that are no block.
func (d *Demuxer) settleMended() (int64, error) {
	off, h, f := d.off, d.cur, d.fix
	span := d.pick(off, f)
	if err := d.w.Err(); err != nil {
		return 0, err
	}
	next := off + h.Size // the block behind, or with fixTail where the bytes behind start
	if f.kind == fixTail || f.kind == fixLoose {
		next = d.w.DataEnd()
	}
	n := h.BlockSamples
	type said struct {
		at  int64
		msg string
	}
	var says []said
	junkAt := int64(-1) // where bytes that are no block start, -1 for none
	switch {
	case span == 0 && f.kind == fixLoose:
		// No block a decode bears out: what a cut stream leaves too.
		says = append(says, said{off, d.junk(off, next)})
	case span == 0 && f.kind == fixDamaged:
		says = append(says, said{off, fmt.Sprintf("a block of %d samples read past a damaged marker or size does not decode: %d samples lost", n, n)})
	case span == 0:
		to := "the block behind it"
		if f.kind == fixTail {
			to = "the end of the data"
		}
		says = append(says, said{off, fmt.Sprintf("a block of %d samples states %d bytes and does not decode as stated or as the bytes to %s: %d samples lost", n, f.stated, to, n)})
	case f.kind == fixLoose:
		says = append(says, said{off, damagedFinding(h)})
		junkAt = off + span
	case f.kind == fixDamaged:
		junkAt = off + span // told as the walk stepped onto it
	case f.kind == fixLong:
		says = append(says, said{off, fmt.Sprintf("a block of %d samples states %d bytes and runs into the block behind it at offset %d",
			n, f.stated, d.log.At(off+h.Size))})
		if span < h.Size {
			junkAt = off + span
		}
	case span == f.stated:
		junkAt = off + span // as it states itself, bytes that are no block behind
	case f.kind == fixTail:
		says = append(says, said{off, fmt.Sprintf("a block of %d samples states %d bytes and runs to the end of the data; read as %d", n, f.stated, span)})
		junkAt = off + span
	default:
		says = append(says, said{off, fmt.Sprintf("a block of %d samples states %d bytes and runs to the block behind it; read as %d", n, f.stated, span)})
		junkAt = off + span
	}
	if junkAt >= 0 && junkAt < next {
		says = append(says, said{junkAt, d.junk(junkAt, next)})
	}
	for _, s := range says {
		if err := d.warn(s.at, "%s", s.msg); err != nil {
			return 0, err
		}
	}
	d.cur.Size, d.reported = next-off, true
	return span, nil
}

// damagedLead reads b, bytes from where a stream's first audio block is due,
// as that block with its marker or size damaged, the whole block behind it
// at next: past them its header leads into that block's, within a block's
// span, and a span of it, its marker and size restored, decodes. It returns
// the block, how it is read and the config it decodes as.
func damagedLead(b []byte, next int) (wavpack.BlockHeader, fix, wavpack.Config, bool) {
	var cfg wavpack.Config
	if next < wavpack.BlockHeaderLen || next > maxSpan || len(b) < next+wavpack.BlockHeaderLen {
		return wavpack.BlockHeader{}, fix{}, cfg, false
	}
	h, stated, ok := damagedHead(b)
	nh, err := wavpack.ParseBlockHeader(b[next:])
	if !ok || err != nil || !leads(h, nh) {
		return h, fix{}, cfg, false
	}
	f := fix{kind: fixDamaged, stated: stated, spans: shortest(stated, int64(next))}
	for _, span := range f.spans {
		if span == 0 {
			break
		}
		c := slices.Clone(b[:span])
		copy(c, magic)
		binary.LittleEndian.PutUint32(c[4:], uint32(span-8))
		if cfg, ok = decodesAs(c); ok {
			h.Size, f.spans = int64(next), [2]int64{span}
			return h, f, cfg, true
		}
	}
	return h, fix{}, cfg, false
}

// decodesAs reports whether block, a stream's first, decodes whole, and the
// config it decodes as.
func decodesAs(block []byte) (wavpack.Config, bool) {
	cfg, err := wavpack.ProbeBlock(block)
	if err != nil {
		return cfg, false
	}
	dec, err := wavpack.NewDecoder(cfg, cfg.Format())
	if err != nil {
		return cfg, false
	}
	defer dec.Release()
	return cfg, dec.Decode(block, func(*audio.Buffer) error { return nil }) == nil
}

// damagedFirst reads the bytes at off, where the stream's first audio block
// is due and no whole block starts, as that block with its marker or size
// damaged (damagedLead), behind it the first block header the reference's
// sync predicate holds for, as FindStart finds one. A source that opens with
// a damaged marker, marked false, is read so only behind a tag.
func (d *Demuxer) damagedFirst(off int64, marked bool) (wavpack.BlockHeader, fix, wavpack.Config, bool) {
	var cfg wavpack.Config
	if !marked && !d.behind {
		return wavpack.BlockHeader{}, fix{}, cfg, false
	}
	next, ok := d.w.Scan(off+1, min(d.w.DataEnd(), off+maxSpan), magic, wavpack.BlockHeaderLen, func(_ int64, hdr []byte) srcwin.Verdict {
		if whole(hdr) {
			return srcwin.Take
		}
		return srcwin.Skip
	})
	if !ok || d.w.Err() != nil {
		return wavpack.BlockHeader{}, fix{}, cfg, false
	}
	if _, ok := d.blockPeek(next); !ok {
		return wavpack.BlockHeader{}, fix{}, cfg, false
	}
	return damagedLead(d.w.Peek(off, int(next-off)+wavpack.BlockHeaderLen), int(next-off))
}
