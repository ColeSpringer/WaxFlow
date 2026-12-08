package mp4

import (
	"context"
	"sort"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

var _ container.Walker = (*Demuxer)(nil)

// maxFragments bounds the recorded fragment index. One entry is three int64s,
// so the cap is twenty-four MiB live on a hostile file and eleven days of
// one-second fragments on a real one. Past it the walk keeps counting (the
// length is still measured) and stops recording, and a seek past the last
// recorded entry scans forward from it.
var maxFragments = 1 << 20 // a variable so a test can reach it

// fragEntry is one fragment's place: the offset of its moof, the output sample
// its first sample carries, and the same instant in the media's own ticks.
//
// Both units are recorded because both are needed and neither converts back
// exactly: base is what a seek reports and what the reader's PTS must match,
// ticks is what the next fragment's absent tfdt is reconstructed from. Deriving
// one from the other would reintroduce the rounding the tick sum exists to
// avoid.
type fragEntry struct {
	offset int64
	base   int64
	ticks  int64
}

// fragCursor is where the fragment scan stands between runs: the next box to
// read and the running sums in both units, so a stopped scan resumes rather
// than reading every moof again. last is the last sample a fragment gave the
// count, its duration in output samples, which is the track's final sample
// once the scan is over; held says there is one.
type fragCursor struct {
	off, ticks, raw int64
	begun           bool
	last            fragSampleInfo
	held            bool
}

// Walk measures a fragmented movie by reading its moof headers, and is a no-op
// on a progressive one (container.Walker).
//
// One moof payload per fragment, the mdat behind it skipped by its header, so
// the cost is hundreds of bytes per fragment rather than the whole file. It
// leaves behind both things a fragmented movie lacks: an exact length, and an
// index a seek can land through instead of sweeping every moof again.
//
// # A progressive movie walks nothing and reports Walked
//
// Not "it has nothing to do", which would be the other defensible answer, but
// two concrete consequences. Settling a progressive track through SettleLength
// would flip SamplesExact on a sample table nobody verified, which caps every
// progressive AAC decode at the table's total and hands MeasureLength a fast
// path it has not earned. And projectedLength asks Walked before a pipe
// transcode commits a length into headers it cannot patch: a progressive movie
// answering false would run a no-op confirm walk, still answer false, and
// project nothing, so a streamed WAV of an mp4 would lose its exact sizes.
//
// # What it settles
//
// container.SettleLength against the raw sample run, on the raw timeline, which
// is the sample table's tickDur plus every fragment's samples. The compare that
// decides whether a declared count was right accepts two forms, because writers
// state their index on two different timelines: sum == raw (a packager that
// summed the media timeline) and Delay + sum == raw (ffmpeg, whose sidx is on
// the presentation timeline with the edit applied). Either is an intact file
// and neither is called damage. A count short of the run is an overrun the
// reader tolerated and gets a Note; a run short of the count is Damage, which
// Strict turns into the error the interface asks for.
//
// The run is the stated durations' and the length is held to it. What the
// final sample decodes past its own duration (endTrim) is the track's
// Padding, as the read trims it, so the settled length is what a read
// delivers whether or not it walked.
func (d *Demuxer) Walk(ctx context.Context) error {
	if !d.fragmented {
		return nil
	}
	if d.fragWalked {
		// Idempotent, and it still settles: SettleLength on an already-settled
		// track is the identity, and a caller that walks twice must not see the
		// length change under it.
		return nil
	}
	raw, err := d.indexFragments(ctx)
	if err == nil {
		d.fragIndexed = true
	}
	if err != nil {
		// The source could not be read to its end, or the context ended.
		// Nothing is settled and Walked stays false, so a later Walk resumes
		// at the box this one stopped on; the partial index stands, since a
		// seek into the part that was scanned is better than refusing one.
		return err
	}
	// The latch goes last, after the track is actually settled. Setting it
	// first meant a Strict compare failure left Walked true over an unsettled
	// track, and every later Walk took the idempotent early return and
	// reported success on a measurement that never happened.
	if err := d.compareDeclared(raw); err != nil {
		return err
	}
	trim, err := d.finalTrim()
	if err != nil {
		return err
	}
	t := d.track
	if d.fragSlack > 0 {
		// A coarse edit's bound caps the run as an exact length does.
		t.SamplesExact = true
	}
	// Settled on the stated run, then the trim added to the padding: the
	// packet timeline counts the final frame whole (container.Packet.Padding),
	// and SettleLength over that run with this track is the identity.
	t = container.SettleLength(t, raw)
	t.Padding += trim
	t.TrimsUnread = false
	d.track = t
	d.fragWalked = true
	return nil
}

// finalTrim is the end trim of the track's final sample as the scan found it:
// the last a fragment held, or with none, the last of the moov's own table.
func (d *Demuxer) finalTrim() (int64, error) {
	c := &d.fragScan
	if !c.held {
		return d.sel.st.lastTrim, nil
	}
	head, err := d.sampleHead(d.sel, c.last.off, c.last.size)
	if err != nil {
		return 0, err // unreadable, not measured
	}
	return endTrim(d.sel, int64(c.last.dur), head), nil
}

// Walked reports whether the payload has been measured (container.Walker). A
// progressive movie defers nothing, so it is always true there.
//
// It answers for the settlement, not for the index. A seek builds the index
// (ensureFragmentIndex) and leaves the length alone, which is the only honest
// answer it can give: format.media caches its own copy of the track and
// refreshes it from Walk, not from SeekSample, so a seek that settled the
// demuxer's track would flip this true while every length the Media reports
// stayed the open-time one. A run about to commit a count into headers it
// cannot patch reads exactly this flag (waxflow.confirmableLength), and would
// then commit the unverified number.
func (d *Demuxer) Walked() bool { return !d.fragmented || d.fragWalked }

// ensureFragmentIndex builds the fragment map once, for a seek that needs a
// landing rather than a length. It is Walk without the settlement, which is
// what keeps a seek from answering Walked's question on Walk's behalf.
func (d *Demuxer) ensureFragmentIndex(ctx context.Context) error {
	if d.fragIndexed {
		return nil
	}
	_, err := d.indexFragments(ctx)
	if err == nil {
		d.fragIndexed = true
	}
	return err
}

// indexFragments reads every moof from fragStart, building the index and
// returning the raw sample run the fragments hold plus whatever the moov's own
// table holds ahead of them.
//
// It runs on its own cursor and touches none of the reader's: fragOff,
// fragQueue and fragDecode stay where the read left them, so a Walk taken
// mid-read does not move the position.
// A nil error means the scan reached the end of the fragments, whether that
// end was EOF or a box chain that stopped making sense: an mp4 has no resync,
// so a malformed size is the end of the payload and what was counted is the
// whole of it (mpegframes.Walker.Done draws the same line at its last arm).
// Every such end past the head is Damage, so Strict refuses it and a tolerant
// open records how far the fragments got; silently settling a short count as
// exact would let a truncated file claim to have been measured. An error is
// the source failing to deliver bytes it should have, which is not an end and
// is not a measurement. A context that ends is neither: the scan pauses at
// the box it would read next (container.Walker). The cursor carries every
// stop, so a failed scan resumes too, and a finished one reads nothing more.
func (d *Demuxer) indexFragments(ctx context.Context) (raw int64, err error) {
	// The fragments continue the sample table's timeline, in both units; a
	// scan that stopped short continues from where it stood.
	c := &d.fragScan
	if !c.begun {
		*c = fragCursor{off: d.fragStart, ticks: d.sel.st.tickDur, raw: d.sel.st.totalDur, begun: true}
		d.fragIndex = d.fragIndex[:0]
	}
	off, ticks, index := c.off, c.ticks, d.fragIndex
	last, held := c.last, c.held
	raw = c.raw
	defer func() {
		c.off, c.ticks, c.raw = off, ticks, raw
		c.last, c.held = last, held
		d.fragIndex = index
	}()
	// One fragInfo across the scan. parseFragment reuses its sample slice, so
	// a file of many fragments allocates one run rather than one per moof;
	// a trun may declare up to maxSamplesPerFragment entries, and the read
	// path pays that once per fragment either way.
	var fi fragInfo
	var scratch []byte
	// stop ends the scan where the box chain does: the index stands, and the
	// damage is named so Strict refuses and tolerance records it. Tolerated,
	// the scan is over; refused, the cursor stays on the box for the retry.
	stop := func(at int64, format string, args ...any) (int64, error) {
		err := d.warn(at, format, args...)
		if err == nil {
			off = d.size
		}
		return raw, err
	}
	for off < d.size {
		if err := container.WalkCanceled(ctx, "mp4: "); err != nil {
			return raw, err
		}
		b, err := d.readBox(off, d.size)
		if err != nil {
			if waxerr.CodeOf(err) == waxerr.CodeMalformedInput {
				return stop(off, "fragment chain ends at %d: %s", d.log.At(off), err)
			}
			return raw, err
		}
		if b.typ == "moof" {
			if b.payloadLen() > maxMoofBytes {
				return stop(b.off, "moof of %d bytes exceeds the %d cap", b.payloadLen(), int64(maxMoofBytes))
			}
			if int64(cap(scratch)) < b.payloadLen() {
				scratch = make([]byte, b.payloadLen())
			}
			buf := scratch[:b.payloadLen()]
			if err := container.ReadFull(d.src, buf, b.payloadOff()); err != nil {
				return raw, err // unreadable, not ended
			}
			if err := parseFragment(&fi, buf, d.trexes, d.sel.id, b.off); err != nil {
				return stop(b.off, "fragment at %d: %s", d.log.At(b.off), err)
			}
			// The same containment rule loadFragment enforces, on the same
			// arithmetic: a fragment cut short counts the samples whose bytes
			// lie whole ahead of the cut, and the chain ends with it. Named
			// before anything is counted, so a refusal leaves the cursor on
			// this moof with nothing of it in the sums.
			whole := len(fi.samples)
			kept := d.fitting(&fi)
			if kept < whole {
				if err := d.warn(b.off, cutFragment, d.log.At(b.off), kept, whole); err != nil {
					return raw, err
				}
				fi.samples = fi.samples[:kept]
			}
			// A moof with nothing for the selected track (an interleaved
			// stream's video fragment) is not a landing place, so it is not
			// indexed and does not move the timeline.
			if len(fi.samples) > 0 {
				if fi.haveBaseTime {
					ticks = fi.baseDecodeTime
				}
				// Two sums per fragment, in the two units. ticks carries the
				// raw durations forward, because that is what the next
				// fragment's tfdt would have stated and what its absence has
				// to be reconstructed from. end is where this fragment's
				// samples finish, by the read's own arithmetic.
				var lastDur int64
				base, end, endTicks := d.placeFragment(ticks, fi.samples, func(_ int, n int64) { lastDur = n })
				// Appended only while the index stays sorted. fragmentAt binary
				// searches it, which needs base non-decreasing, and a tfdt is a
				// writer's claim that a crafted file can point backwards. Such a
				// fragment still counts toward the length below; it just is not
				// a landing place, and a seek lands on the one before it, which
				// is at or before the target either way.
				if len(index) < maxFragments && (len(index) == 0 || index[len(index)-1].base <= base) {
					index = append(index, fragEntry{offset: b.off, base: base, ticks: ticks})
				}
				ticks = endTicks
				// max rather than assignment: a backwards tfdt leaves the run
				// so far as what the reader produced.
				raw = max(raw, end)
				last, held = fi.samples[len(fi.samples)-1], true
				last.dur = uint32(lastDur)
			}
			if kept < whole {
				off = d.size // cut: nothing past it is in the file
				return raw, nil
			}
		}
		if b.toEnd {
			off = d.size // the box runs to the end: the scan is over
			break
		}
		off = b.off + b.size
	}
	return raw, nil
}

// compareDeclared reports the raw run the fragments hold against what the head
// declared, in mpegframes.Walker.compare's vocabulary: a shortfall is damage
// and an overrun is a note, and an intact file on either timeline is neither.
// Walk calls it with the run its scan measured, and a read that reaches the
// end of the fragments with the run it read (fragmentsEnded).
func (d *Demuxer) compareDeclared(raw int64) (err error) {
	if d.fragCompared {
		return nil // once: a read to the end and the walk after it say one thing
	}
	t := d.track
	if t.Samples < 0 || t.SamplesAdvisory {
		// Nothing was claimed, so nothing can disagree; latched like the
		// others, since a length Walk settles later is a measurement.
		d.fragCompared = true
		return nil
	}
	// Latched only past the refusal below: a strict compare that fails leaves
	// the next one to fail the same way.
	defer func() {
		if err == nil {
			d.fragCompared = true
		}
	}()
	// Two intact forms. A sidx is timed on the presentation timeline with the
	// edit applied (ffmpeg's +delay_moov+global_sidx sums to exactly the truns
	// less the priming), so the raw run it implies is Delay + Samples. A
	// packager that summed the media timeline states the raw run itself.
	if t.Delay+t.Samples == raw || t.Samples == raw {
		return nil
	}
	// A coarse edit's length is the longest its ticks can mean, so the
	// fragments are held to the least: a run between the two is whole.
	declared := t.Delay + t.Samples
	t.Samples -= d.fragSlack
	switch {
	case t.Delay+t.Samples > raw:
		if err := d.warn(d.fragStart, "the head declares %d samples, the fragments hold %d",
			t.Delay+t.Samples, raw); err != nil {
			return err
		}
		d.fragTruncated = container.SettleShortfall(t, raw) // what Walk's settle takes off
	case raw > declared:
		d.note(d.fragStart, "the fragments hold %d samples, %d more than the head declares",
			raw, raw-declared)
	}
	return nil
}

// fragmentAt finds the recorded fragment whose span contains sample: the last
// entry whose base is at or below it. ok is false when the index is empty or
// the target sits before the first fragment.
func (d *Demuxer) fragmentAt(sample int64) (fragEntry, bool) {
	if len(d.fragIndex) == 0 {
		return fragEntry{}, false
	}
	i := sort.Search(len(d.fragIndex), func(i int) bool { return d.fragIndex[i].base > sample })
	if i == 0 {
		return d.fragIndex[0], true // before them all: land on the first
	}
	return d.fragIndex[i-1], true
}
