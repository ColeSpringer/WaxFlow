package mpegframes

import (
	"sort"

	"github.com/colespringer/waxflow/codec/mp3"
)

// A free-format frame's header states no bit rate, and its length is its
// stream's, which the walk finds where the stream's headers stand
// (mp3.FreeSearch) and then hands on from frame to frame, as a reader of such
// a stream does: a frame of it is as long as the length handed on where a
// frame of the run, or the end of the data, stands behind it there. Where
// none does, the frame may open a stream of another length, which a search
// finds, reconciled with the length handed on as waxlabel reconciles them
// (sizeAt); with none found it keeps the length handed on, as the last frame
// of a stream has nothing behind it. Only an owner that reads the free format
// (Options.Free) meets one; for the rest such a header is no frame.

// maxFreeTries bounds the searches for a free-format length one walk makes,
// and so what bytes dense with such headers cost: a search reads at most
// mp3.FreeSpan bytes, under 30 KiB. A stream takes up to three: where it
// opens, one frame on, and at its last frame, so the bound holds the joins of
// any real file. Past it frames keep the length handed on, and a note says so.
const maxFreeTries = 1 << 8

// freeRun is the unpadded length of the free-format frames from frame at on.
type freeRun struct{ at, n int64 }

// curFree is the free-format length the walk hands on: the last one it took,
// 0 for none.
func (w *Walker) curFree() int64 {
	if len(w.frees) == 0 {
		return 0
	}
	return w.frees[len(w.frees)-1].n
}

// freeAt is the free-format length frame k was indexed at, 0 for none.
func (w *Walker) freeAt(k int64) int64 {
	i := sort.Search(len(w.frees), func(i int) bool { return w.frees[i].at > k }) - 1
	if i < 0 {
		return 0
	}
	return w.frees[i].n
}

// sizeOf is the length of frame k, whose header is h.
func (w *Walker) sizeOf(k int64, h mp3.Header) int64 {
	return int64(h.SizeWith(int(w.freeAt(k))))
}

// takeFree records that the free-format frames from frame k on are n long.
func (w *Walker) takeFree(k, n int64) {
	if n > 0 && n != w.curFree() {
		w.frees = append(w.frees, freeRun{k, n})
	}
}

// sizeAt is how long the frame h at off is, read through read, and the
// free-format length that makes it so: cur, the length handed on, for a
// sized frame; 0 where nothing gives it a length or free format is off. A
// free frame is cur long where a kin frame or the data's end stands there.
// Else a search decides, as waxlabel's sized does: a longer length loses to
// the stream going on at cur, none found keeps cur, and a length taken anew
// yields to a shorter one more headers bear out at the frame it reaches.
func (w *Walker) sizeAt(off int64, h mp3.Header, cur int64, read func(off int64, n int) []byte) (size, free int64) {
	if h.Bitrate > 0 {
		return int64(h.Size()), cur
	}
	if !w.opts.Free {
		return 0, 0
	}
	keep := int64(h.SizeWith(int(cur)))
	if cur > 0 && (off+keep == w.w.DataEnd() || kinAt(off+keep, h, read)) {
		return keep, cur
	}
	found := w.searchFree(off, h, read)
	n := int64(found.N)
	switch {
	case n == 0 || n == cur:
		return keep, cur
	case cur > 0 && n > cur:
		at := off + int64(found.At)
		if b := read(at, mp3.HeaderLen); len(b) == mp3.HeaderLen {
			if g, err := mp3.ParseHeader(b); err == nil && kinAt(at+int64(g.SizeWith(int(cur))), h, read) {
				return keep, cur
			}
		}
	}
	if next := w.searchFree(off+int64(h.SizeWith(int(n))), h, read); next.Sure && next.N > 0 && int64(next.N) < n {
		n = int64(next.N)
	}
	return int64(h.SizeWith(int(n))), n
}

// kinAt reports whether a frame header kin to h opens at off.
func kinAt(off int64, h mp3.Header, read func(off int64, n int) []byte) bool {
	nh, err := mp3.ParseHeader(read(off, mp3.HeaderLen))
	return err == nil && h.Kin(nh)
}

// searchFree is what mp3.FreeSearch finds for the free-format frame h at off,
// nothing where the walk has spent its searches, which a note says once.
func (w *Walker) searchFree(off int64, h mp3.Header, read func(off int64, n int) []byte) mp3.FreeFound {
	if w.tries >= maxFreeTries {
		if !w.triesNoted {
			w.triesNoted = true
			w.note(off, "%d searches for a free-format frame length spent; frames keep the length handed on", maxFreeTries)
		}
		return mp3.FreeFound{}
	}
	w.tries++
	b := read(off, mp3.FreeSpan(h))
	return mp3.FreeSearch(b, off+int64(len(b)) >= w.w.DataEnd())
}

// FreeFormat reports whether the run holds frames of the free format, whose
// length no muxer's header can state: its first audio frame, or any frame the
// walk has indexed. A stream joined on can be one behind frames of stated
// rates, so only a finished walk answers for the whole run.
func (w *Walker) FreeFormat() bool { return w.headFree || len(w.frees) > 0 }
