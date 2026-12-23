package ogg

import (
	"encoding/binary"

	"github.com/colespringer/waxflow/container"
)

var _ container.Indexer = (*Demuxer)(nil)

// linkIdxMagic heads a chain's link table snapshot, which the page checksum
// of the rest ends. Its digit moves when a link's stored numbers would.
const linkIdxMagic = "WXOGGLNK4"

// The flags a link is stored with, link's own of the same names.
const (
	idxEmpty = 1 << iota
	idxTagged
)

// Bounds on a restored link's numbers: no link's trims or count come near
// them, and the sums over maxLinks links stay inside an int64.
const (
	maxIdxTrim    = 1 << 40
	maxIdxSamples = 1 << 46
)

// KeepsIndex implements container.Indexer: an open that found a chain keeps
// its link table, which only a walk of the links builds.
func (d *Demuxer) KeepsIndex() bool { return d.chain != nil }

// IndexSnapshot implements container.Indexer: the link table of a chain
// walked to its end and whether its links differ in width (MixedWidth), nil
// before that, after a restore, and for a chain with any finding past the
// open's, whose restore would skip the walk that lists it.
func (d *Demuxer) IndexSnapshot() []byte {
	c := d.chain
	if c == nil || !c.walked || c.restored || d.log.Mark() != d.listed {
		return nil
	}
	buf := binary.AppendUvarint([]byte(linkIdxMagic), uint64(d.src.Size()))
	buf = binary.AppendUvarint(buf, uint64(len(c.links)))
	mixed := byte(0)
	if c.mixed {
		mixed = 1
	}
	buf = append(buf, mixed)
	at := d.start
	for _, l := range c.links {
		if l.start != at || l.end <= l.start {
			return nil
		}
		pg, fault, err := d.pageAt(l.start)
		if err != nil || fault != pageOK {
			return nil
		}
		buf = binary.AppendUvarint(buf, uint64(l.end-l.start))
		buf = append(buf, pg[14:18]...) // serial
		buf = append(buf, pg[22:26]...) // checksum
		for _, v := range []int64{l.delay, l.samples, l.front, l.back} {
			buf = binary.AppendUvarint(buf, uint64(v))
		}
		var flags byte
		if l.empty {
			flags |= idxEmpty
		}
		if l.tagged {
			flags |= idxTagged
		}
		buf = append(buf, flags)
		at = l.end
	}
	if at != d.src.Size() {
		return nil
	}
	return binary.LittleEndian.AppendUint32(buf, crc32(0, buf))
}

// RestoreIndex implements container.Indexer: it adopts a link table on an
// open of a chain that has not read or walked past its head, and settles
// the track from it as a walk does. The blob is untrusted: each link's
// first page has to lie where it says, a first page whose serial and
// checksum are the ones it names, the links have to tile the file, the
// counts have to stay in bounds, and the blob has to match its own
// checksum. Anything else declines it.
func (d *Demuxer) RestoreIndex(blob []byte) bool {
	c := d.chain
	if c == nil || c.walked || len(c.links) > 1 || d.walker != nil || c.read.cur != 0 ||
		!d.empty && !d.havePending {
		return false
	}
	if len(blob) < len(linkIdxMagic)+4 || string(blob[:len(linkIdxMagic)]) != linkIdxMagic {
		return false
	}
	body := blob[:len(blob)-4]
	if crc32(0, body) != binary.LittleEndian.Uint32(blob[len(body):]) {
		return false
	}
	rest := body[len(linkIdxMagic):]
	next := func() (uint64, bool) {
		v, n := binary.Uvarint(rest)
		if n <= 0 {
			return 0, false
		}
		rest = rest[n:]
		return v, true
	}
	size, ok := next()
	if !ok || size != uint64(d.src.Size()) {
		return false
	}
	n, ok := next()
	if !ok || n == 0 || n > maxLinks || len(rest) == 0 || rest[0] > 1 {
		return false
	}
	mixed := rest[0] == 1
	rest = rest[1:]
	links := make([]link, 0, min(n, 4096))
	serials := map[uint32]int64{}
	at, base := d.start, int64(0)
	var p page
	for i := range n {
		span, ok := next()
		if !ok || span == 0 || span > uint64(d.src.Size()-at) || len(rest) < 8 {
			return false
		}
		serial, sum := binary.LittleEndian.Uint32(rest), binary.LittleEndian.Uint32(rest[4:])
		rest = rest[8:]
		var v [4]uint64
		for j := range v {
			if v[j], ok = next(); !ok {
				return false
			}
		}
		delay, samples, front, back := int64(v[0]), int64(v[1]), int64(v[2]), int64(v[3])
		if v[0] > maxIdxTrim || v[1] > maxIdxSamples || v[2] > v[0] || v[3] > maxIdxTrim ||
			len(rest) == 0 || rest[0] > idxEmpty|idxTagged {
			return false
		}
		empty, tagged := rest[0]&idxEmpty != 0, rest[0]&idxTagged != 0
		rest = rest[1:]
		if found, err := d.readPage(at, &p); err != nil || !found || p.flags&flagBOS == 0 || p.serial != serial {
			return false
		}
		pg, _, _ := d.pageAt(at)
		if binary.LittleEndian.Uint32(pg[22:]) != sum {
			return false
		}
		if _, dup := serials[serial]; dup || i == 0 && (serial != d.serial || delay != d.track.Delay) {
			return false
		}
		serials[serial] = at
		end := at + int64(span)
		links = append(links, link{start: at, end: end, base: base, delay: delay, samples: samples, front: front, back: back, empty: empty, tagged: tagged})
		at, base = end, base+samples
	}
	if at != d.src.Size() || len(rest) != 0 {
		return false
	}
	c.links, c.ended, c.restored, c.mixed = links, true, true, mixed
	d.settle()
	return true
}
