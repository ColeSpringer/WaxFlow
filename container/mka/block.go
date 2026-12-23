package mka

import (
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/waxerr"
)

// frameLoc is one codec frame's byte range in the source and, once its block
// is timed (timeBlock), its decoded length and its share of the block's
// DiscardPadding. pad exceeds dur only on the last lace of a block whose trim
// is larger than the block: the excess is reported, not honoured.
type frameLoc struct {
	off  int64
	size int
	dur  int64
	pad  int64
}

// blockHeader is one parsed (Simple)Block: its track, cluster-relative
// timestamp, and the byte ranges of the frames it laces together.
type blockHeader struct {
	track   uint64
	relTime int64
	frames  []frameLoc
}

// blockWindow is the window blocks are read through. In a movie they lie among
// another track's, which a fixed read-ahead would take in whole. A read whose
// bytes it does not hold takes blockProbe of them, and twice what the last one
// took while it falls within a Chunk of where that ended, up to a Chunk: audio
// and small pictures are read as they come, in few reads, and large pictures
// are passed over.
type blockWindow struct {
	srcwin.Window
	fill, end int64 // how much the last such read took, and where it ended
}

// blockProbe holds a block's header and most codecs' frames.
const blockProbe = 4 << 10

func newBlockWindow(src container.Source) blockWindow {
	return blockWindow{Window: srcwin.New(src, src.Size(), "mka: reading block data")}
}

func (w *blockWindow) BytesAt(off int64, n int) []byte {
	if w.Holds(off, n) {
		return w.Peek(off, n)
	}
	w.fill = min(2*w.fill, srcwin.Chunk)
	if gap := off - w.end; gap > srcwin.Chunk || gap < -srcwin.Chunk {
		w.fill = 0
	}
	w.fill = max(w.fill, blockProbe)
	b := w.Peek(off, int(max(w.fill, int64(n))))
	w.end = off + int64(len(b))
	n = min(n, len(b))
	return b[:n:n]
}

// lacing selectors, from bits 0x06 of the block flags byte.
const (
	laceNone  = 0
	laceXiph  = 1
	laceFixed = 2
	laceEBML  = 3
)

// parseBlock reads the (Simple)Block header at dataOff (spanning size bytes)
// through the window and resolves its laced frames into byte ranges. It reads
// only the header and lacing table; frame payloads stay on disk until a packet
// needs them. A read failure surfaces through the window's sticky error, which
// the caller checks. frames is scratch storage the result reuses, so a linear
// read allocates nothing per block.
func parseBlock(w *blockWindow, dataOff, size int64, frames []frameLoc) (blockHeader, error) {
	var bh blockHeader
	if size < 4 {
		return bh, malformed("block of %d bytes too short", size)
	}
	if size > maxBlockData {
		return bh, malformed("block of %d bytes exceeds the %d cap", size, int64(maxBlockData))
	}
	end := dataOff + size

	// Track number: a VINT whose marker is stripped like a size.
	head := w.BytesAt(dataOff, int(min(8, size)))
	if len(head) == 0 {
		return bh, readErr(w, "block track number")
	}
	track, tlen, _, ok := parseVint(head, false)
	if !ok {
		return bh, malformed("block track number is not a valid vint")
	}
	pos := dataOff + int64(tlen)
	// Two-byte relative timestamp, then the flags byte.
	if pos+3 > end {
		return bh, malformed("block header truncated")
	}
	ht := w.BytesAt(pos, 3)
	if len(ht) < 3 {
		return bh, readErr(w, "block timestamp")
	}
	bh.track = track
	bh.relTime = int64(int16(uint16(ht[0])<<8 | uint16(ht[1])))
	flags := ht[2]
	pos += 3

	lacing := int(flags>>1) & 0x3
	if lacing == laceNone {
		bh.frames = append(frames[:0], frameLoc{off: pos, size: int(end - pos)})
		return bh, nil
	}

	// Laced: a count byte (frames minus one) precedes the size table.
	cb := w.BytesAt(pos, 1)
	if len(cb) < 1 {
		return bh, readErr(w, "block lace count")
	}
	n := int(cb[0]) + 1
	pos++
	if n < 1 || n > maxLaceFrames {
		return bh, malformed("block laces %d frames", n)
	}

	sizes := make([]int, n)
	var err error
	switch lacing {
	case laceFixed:
		// No size table: every frame is the same length, and pos already
		// points at the frame data. The shared tail fills sizes[n-1].
		total := end - pos
		if total < 0 || total%int64(n) != 0 {
			return bh, malformed("fixed-lace block of %d bytes not divisible by %d frames", total, n)
		}
		each := int(total / int64(n))
		for i := 0; i < n-1; i++ {
			sizes[i] = each
		}
	case laceXiph:
		pos, err = readXiphSizes(w, pos, end, sizes)
	case laceEBML:
		pos, err = readEBMLSizes(w, pos, end, sizes)
	}
	if err != nil {
		return bh, err
	}

	// The last frame runs from the table's end to the block's end; the earlier
	// sizes must not overrun that span.
	used := int64(0)
	for i := 0; i < n-1; i++ {
		if sizes[i] < 0 {
			return bh, malformed("negative lace size")
		}
		used += int64(sizes[i])
	}
	if pos+used > end {
		return bh, malformed("laced frame sizes overrun the block")
	}
	sizes[n-1] = int(end - pos - used)

	bh.frames = frames[:0]
	off := pos
	for _, s := range sizes {
		bh.frames = append(bh.frames, frameLoc{off: off, size: s})
		off += int64(s)
	}
	return bh, nil
}

// readXiphSizes fills all but the last of sizes from a Xiph lacing table
// (each size is a run of 0xFF bytes plus a final byte below 255) and returns
// the offset just past the table.
func readXiphSizes(w *blockWindow, pos, end int64, sizes []int) (int64, error) {
	for i := 0; i < len(sizes)-1; i++ {
		total := 0
		for {
			if pos >= end {
				return 0, malformed("xiph lace size runs past block")
			}
			b := w.BytesAt(pos, 1)
			if len(b) < 1 {
				return 0, readErr(w, "xiph lace size")
			}
			pos++
			total += int(b[0])
			if b[0] < 255 {
				break
			}
		}
		sizes[i] = total
	}
	return pos, nil
}

// readEBMLSizes fills all but the last of sizes from an EBML lacing table: the
// first size is an unsigned VINT, each following is a signed VINT difference
// from its predecessor. It returns the offset just past the table.
func readEBMLSizes(w *blockWindow, pos, end int64, sizes []int) (int64, error) {
	prev := int64(0)
	for i := 0; i < len(sizes)-1; i++ {
		avail := int(min(8, end-pos))
		b := w.BytesAt(pos, avail)
		if len(b) == 0 {
			return 0, readErr(w, "ebml lace size")
		}
		val, vlen, _, ok := parseVint(b, false)
		if !ok {
			return 0, malformed("ebml lace size is not a valid vint")
		}
		pos += int64(vlen)
		if i == 0 {
			prev = int64(val)
		} else {
			// The stored value is biased by half its range to encode a signed
			// difference (EBML lacing, Matroska spec section on Block Lacing).
			bias := int64(1)<<(7*vlen-1) - 1
			prev += int64(val) - bias
		}
		if prev < 0 {
			return 0, malformed("ebml lace produced a negative frame size")
		}
		sizes[i] = int(prev)
	}
	return pos, nil
}

// readErr reports the window's sticky read failure, or an unexpected-EOF-style
// malformed error when the window simply ran short of data.
func readErr(w *blockWindow, what string) error {
	if err := w.Err(); err != nil {
		return err
	}
	return waxerr.Malformed("mka: ", "%s runs past end of data", what)
}
