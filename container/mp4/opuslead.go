package mp4

import (
	"errors"
	"io"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/internal/satmath"
)

// opusLead is how far short of what it decodes a writer timed an Opus
// track's first sample, where that is the pre-skip: GStreamer's mp4mux times
// the first packet's 960 samples as 648, so its timeline already leaves out
// the 312 the decoder discards, progressive or fragmented. The track then
// counts the lead back in ahead of everything after the first sample, so the
// timeline is the decoder's and the pre-skip comes off it once.
//
// Read only where nothing in the head trims the pre-skip already, which is
// where a writer that times its first sample whole (ffmpeg) states it in an
// edit list's media_time: an edit that starts at or past it costs nothing to
// open. start is where the first sample begins on the media clock, in ticks.
func (d *Demuxer) opusLead(t *track) (lead, start int64, err error) {
	if t.codec != codec.Opus || t.preSkip <= 0 || t.hasEdit && editDelay(t) >= t.preSkip {
		return 0, 0, nil
	}
	var off int64
	var size uint32
	var dur int64
	switch {
	case !d.fragmented && t.st.total > 0 && !t.st.uniform:
		off, size = t.st.offsets[0], t.st.sizes[0]
		_, dur = t.st.timeOf(0)
	case d.fragmented && t.st.total == 0:
		run, ok := d.firstFragmentRun(t, 1)
		if !ok {
			return 0, 0, nil
		}
		s := run.samples[0]
		if run.haveStart {
			start = run.start
		}
		off, size = s.off, s.size
		dur = d.ticksToSamples(satmath.Add(start, int64(s.dur))) - d.ticksToSamples(start)
	default:
		return 0, 0, nil
	}
	if off < 0 || off > d.size-int64(min(size, 2)) {
		return 0, 0, nil
	}
	head, err := d.sampleHead(t, off, size)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, 0, nil // a source shorter than its size, as tableTrim reads it
	}
	if err != nil || head == nil {
		return 0, 0, err
	}
	n, perr := opus.PacketSamples(head)
	if perr != nil || int64(n)-dur != t.preSkip {
		return 0, 0, nil
	}
	return t.preSkip, start, nil
}

// stretchFirst lengthens the table's first sample by n output samples and
// moves every later one along with it (opusLead).
func (st *sampleTable) stretchFirst(n int64) {
	if len(st.runCount) == 0 || n <= 0 {
		return
	}
	if st.runCount[0] > 1 {
		// The first sample becomes a run of its own.
		st.runStart = append([]int64{0}, st.runStart...)
		st.runPTS = append([]int64{0}, st.runPTS...)
		st.runDelta = append([]int64{st.runDelta[0]}, st.runDelta...)
		st.runCount = append([]int64{1}, st.runCount...)
		st.runStart[1], st.runPTS[1], st.runCount[1] = 1, st.runDelta[0], st.runCount[1]-1
	}
	st.runDelta[0] += n
	for k := 1; k < len(st.runPTS); k++ {
		st.runPTS[k] += n
	}
	st.totalDur += n
}
