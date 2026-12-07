package mpegframes

import (
	"encoding/binary"

	"github.com/colespringer/waxflow/codec/mp3"
)

// Index snapshot format, versioned independently of anything else:
// magic, a completeness flag, the entry count, then the frame offsets
// as unsigned varint deltas (the first entry is absolute).
//
// The layout is the one container/mpa wrote before the walk moved here. The
// magic moved to 2 when a run with mid-run damage stopped being snapshotted
// (see Snapshot): a 1 blob may describe such a run with the damage never
// recorded, and nothing in it can say, so those are declined once and
// rebuilt by a cold walk. It moved to 3 when a joined run stopped being
// snapshotted for the same reason: its streams are found by the walk, and a 2
// blob may cover a join a restore would then read as frames.
const idxMagic = "WXMPAIDX3\x00"

// IndexMagic opens every snapshot blob. Tests build blobs from it, so a bump
// cannot leave a refusal test passing on the magic alone.
const IndexMagic = idxMagic

// IdxMinFrames is the snapshot threshold: below this, rebuilding the
// index costs less than a disk round trip (a header-hop walk covers
// thousands of frames per millisecond).
const IdxMinFrames = 4096

// idxProbes is how many restored offsets get header-verified beyond the
// endpoints.
const idxProbes = 8

// Snapshot serializes the index built so far, or returns nil when it is not
// worth keeping (too small, or unchanged since Restore) or must not be kept:
// a run the walk stepped over damage inside of, or one it found a joined
// stream in, whose trims a restore would not know. Every other finding survives
// a restore (the head is re-parsed on every open, a declared count is
// compared at restore, and a run that ended on damage is restored incomplete
// so the tail re-walks), but the blob has no room for a skip between two
// indexed frames, and a read through the restored index would report a clean
// file where the cold walk reported damage. Such a run re-walks on every
// open instead, and reports the same finding every time.
func (w *Walker) Snapshot() []byte {
	if len(w.idx) < IdxMinFrames || !w.grew || w.skipped || len(w.streams) > 1 || len(w.frees) > w.headFrees {
		return nil
	}
	buf := make([]byte, 0, len(idxMagic)+2+10+len(w.idx)*2)
	buf = append(buf, idxMagic...)
	// A run that ended on damage is never persisted as complete, and that is
	// what keeps a sidecar from changing a verdict. The blob has no room for
	// the finding itself, so a restore of one would compare the declared count
	// against the run with the damage forgotten and call a one-frame shortfall
	// a Note where the cold walk called it damage. Marking it incomplete costs
	// the restore only the tail: the walk resumes from the last entry, finds
	// the same damage, and reports it the same way.
	if w.Done() && !w.endFinding {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	buf = binary.AppendUvarint(buf, uint64(len(w.idx)))
	prev := int64(0)
	for _, off := range w.idx {
		buf = binary.AppendUvarint(buf, uint64(off-prev))
		prev = off
	}
	return buf
}

// Restore adopts a previously snapshotted index and reports whether the blob
// was accepted. The blob is untrusted data: beyond shape checks (monotonic,
// in bounds, count plausible for the source size), the first offset must
// equal the parsed run head and a spread of sampled offsets (endpoints
// included) must parse as kin frame headers, so a blob for a different or
// changed file is rejected and the walk just runs. The completeness flag is
// verified, not adopted: a blob claiming done while a frame continues past
// its last entry only downgrades to an extendable index, never to a
// truncated stream.
func (w *Walker) Restore(blob []byte) bool {
	if len(w.idx) > 1 {
		return false // restoring over a progressed walk would move delivered frames
	}
	if len(blob) < len(idxMagic)+2 || string(blob[:len(idxMagic)]) != idxMagic {
		return false
	}
	rest := blob[len(idxMagic):]
	done := rest[0] == 1
	rest = rest[1:]
	count, n := binary.Uvarint(rest)
	if n <= 0 || count == 0 || count > uint64(w.w.DataEnd()/minFrameLen)+2 {
		return false
	}
	rest = rest[n:]
	// The claimed count is bounded loosely by the source size, which for
	// a large source would let a tiny poisoned blob force a huge
	// allocation; cap the pre-size and let append grow against the
	// blob's actual content (one varint per entry bounds it naturally).
	idx := make([]int64, 0, min(count, 4096))
	prev := int64(-1)
	pos := int64(0)
	for range count {
		delta, n := binary.Uvarint(rest)
		if n <= 0 || delta > uint64(w.w.DataEnd()) {
			return false
		}
		rest = rest[n:]
		// pos stayed at or below dataEnd last iteration and the delta is
		// bounded by it, so the sum cannot overflow int64.
		pos += int64(delta)
		if pos <= prev || pos > w.w.DataEnd()-mp3.HeaderLen {
			return false
		}
		prev = pos
		idx = append(idx, pos)
	}
	if idx[0] != w.first || len(w.streams) > 1 {
		return false
	}
	// No snapshot covers a join, so a blob reaching one the head names was
	// not taken from this file.
	for _, c := range w.chain {
		if c.off <= idx[len(idx)-1] {
			return false
		}
	}
	// Sample interior offsets as well as the endpoints: full validation
	// would cost the walk the sidecar exists to avoid, but eight header
	// probes catch gross interior corruption. Each probe is an exact read,
	// so a restore costs nine headers rather than nine windows.
	for i := 0; i <= idxProbes; i++ {
		probe := idx[i*(len(idx)-1)/idxProbes]
		if _, ok := w.headerPeek(probe); !ok {
			return false
		}
	}
	// The last entry's frame must fit inside the data, which extend() would
	// have required before indexing it: a blob whose does not describes a
	// source that has since been truncated, and Frame would fail on that
	// entry where a fresh walk drops it with a warning. The probe loop above
	// has already parsed this header; what is new is its length.
	last := idx[len(idx)-1]
	h, ok := w.headerPeek(last)
	size := int64(h.SizeWith(int(w.freeAt(int64(len(idx) - 1)))))
	if !ok || size == 0 || last+size > w.w.DataEnd() {
		return false
	}
	if done {
		// Trust but verify: if a kin frame parses right after the last
		// indexed frame, the run continues and done is a lie.
		if next := last + size; next <= w.w.DataEnd()-mp3.HeaderLen {
			if _, more := w.headerPeek(next); more {
				done = false
			}
		}
	}
	prevIdx, prevDone, prevRefused := w.idx, w.done, w.refused
	w.idx, w.done, w.grew = idx, done, false
	if done {
		// A complete blob makes the run's count known without walking it, so
		// the declared count is settled against it here rather than at an end
		// the walk will never reach. A strict owner that refuses the result
		// declines the blob instead, and the rebuild reports it at its own
		// end, where the walk can also say what the run actually holds.
		//
		// Declining costs a good sidecar nothing on the path that keeps one:
		// the engine's index cache rides on OpenStream, which is always
		// tolerant, so this arm is a direct caller's to reach.
		if err := w.compare(); err != nil {
			w.idx, w.done, w.compared, w.refused = prevIdx, prevDone, false, prevRefused
			return false
		}
	}
	return true
}
