package mpegframes

import (
	"context"
	"sort"

	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
)

// A bare stream may be several files joined end to end, and each plays as it
// plays alone: a stream's metadata frame is no audio, its front trim comes off
// its first frames and its end trim off its last, at the joint as at the ends
// of the run. The first stream's front trim is the track's Delay; every other
// trim rides on the frames it covers (container.Packet.Skip and Padding), and
// the packet timeline leaves them out.
//
// The walk tells the streams apart as it indexes them. A join the head's
// counts name (joined) opens a stream wherever the walk meets it; where the
// head states no total, a metadata frame anywhere in the run opens one too, and
// so does the frame behind the last one a metadata frame vouches for.
// Where it states one, the count bounds the run, and what lies past it is no
// stream of the track.

const (
	// maxStreams bounds the streams a walk tells apart. Past it a metadata
	// frame is read as a frame of the stream in front of it.
	maxStreams = 1 << 12
	// maxMidTrims bounds the trims a settled track lists (Track.MidTrims).
	maxMidTrims = 1 << 12
	// trimReach is how far past a frame the index reaches before the frame's
	// trims are read: a front trim (LAME's 12-bit delay and the decoder's)
	// covers at most 9 frames of 576 samples and an end trim 7, and a stream
	// whose end the index has not reached is longer than either.
	trimReach = (1<<12-1+DecoderDelay)/576 + 2
)

// joinedStream is one of a joined run's streams.
type joinedStream struct {
	// at is the index of the stream's first frame: its metadata frame where
	// head is set, its first audio frame otherwise.
	at   int64
	head bool
	// front and back are the trims its metadata frame states, as samples a
	// decode drops, and counted the frames it counts, 0 for none.
	front, back, counted int64
	// ends is the index of the frame behind its last, by a count its metadata
	// frame vouches for and where no join is named behind it, 0 for none.
	ends int64
}

// chainJoin is a join the head's byte counts name: where the joined stream's
// first frame begins, its metadata frame, if it opens with one, and the
// frames that frame counts, a claim or not.
type chainJoin struct {
	off     int64
	head    bool
	info    VBRInfo
	counted int64
}

// decodedTrims are the trims a metadata frame states, as samples a decode
// drops: the decoder's fixed latency joins the encoder delay at the front and
// comes off the padding at the back. A frame with no LAME extension states
// none.
func decodedTrims(i VBRInfo) (front, back int64) {
	if i.Delay < 0 {
		return 0, 0
	}
	return i.Delay + DecoderDelay, max(i.Padding-DecoderDelay, 0)
}

// statedJoined is the track a bare run's head states: lone is the first
// stream's metadata frame and run the walk's sum over the joins (joined).
// The first stream's front trim is the Delay and the last named stream's end
// trim the Padding. The trims at each join are MidPadding, each kept inside
// the stream it belongs to as far as its stated count says. Where every
// stream states its count, the length is their sum; where one does not,
// nothing states where the run ends.
//
// A lone stream is what VBRInfo.Gapless says, but for one whose metadata
// frame states no count: its trims stand, the end trim riding on the last
// frames. One whose frame counts frames it does not vouch for states no end
// trim, which comes off only where the frames reach the count (streamTrims).
func (w *Walker) statedJoined(lone, run VBRInfo) container.Track {
	if len(w.chain) == 0 {
		if lone.Frames == 0 && lone.Delay >= 0 {
			delay, padding := decodedTrims(lone)
			if !lone.Vouched {
				padding = 0
			}
			return container.Track{Samples: -1, Delay: delay, Padding: padding}
		}
		samples, delay, padding := lone.Gapless(w.spf)
		return container.Track{Samples: samples, Delay: delay, Padding: padding}
	}
	delay, back := decodedTrims(lone)
	if lone.Frames > 0 {
		// A first stream shorter than its front trim plays nothing, and the
		// trim must not reach into the stream behind it.
		delay = min(delay, lone.Frames*w.spf)
	}
	front, frames := delay, lone.Frames
	var mid int64
	for _, c := range w.chain {
		// The stream in front of the join loses its end trim there.
		if frames > 0 {
			room := frames * w.spf
			back = min(back, max(room-min(front, room), 0))
		}
		mid += back
		front, back, frames = 0, 0, c.info.Frames
		if c.head {
			front, back = decodedTrims(c.info)
			if frames > 0 {
				front = min(front, frames*w.spf)
			}
			mid += w.spf + front
		}
	}
	t := container.Track{Samples: -1, Delay: delay, Padding: back, MidPadding: mid}
	if run.Frames > 0 {
		t.Samples = max(run.Frames*w.spf-delay-back-mid, 0)
	}
	return t
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// openStream records the stream frame k, at off, opens, if it opens one: a
// join the head named, or where the head states no total a metadata frame, or
// any frame behind a stream whose frames are counted out. frame reads the
// frame's bytes, size of them. It is called as each frame enters the index, in
// order, and reports whether the frame opens a stream.
//
// A named join opens at the first frame at or past where it begins. Where
// damage took its metadata frame the stream still opens, with that frame's
// trims, at the frame the walk found next, so the length the head stated
// still holds the frames the walk keeps.
func (w *Walker) openStream(k, off int64, h mp3.Header, size int64, frame func(off int64, n int) []byte) bool {
	if w.streams == nil {
		return false
	}
	s, ok, vouched := joinedStream{at: k}, false, false
	for w.joins < len(w.chain) && w.chain[w.joins].off <= off {
		c := w.chain[w.joins]
		w.joins++
		s.head, ok = c.head && c.off == off, true
		s.front, s.back = decodedTrims(c.info)
		s.counted, vouched = c.counted, c.info.Vouched && w.joins == len(w.chain)
	}
	if !ok && w.open {
		if t, meta := parseVBRTag(h, frame(off, int(size)), true); meta {
			s.head, ok = true, true
			s.front, s.back = decodedTrims(t)
			s.counted, vouched = t.Frames, t.Vouched
		} else {
			ok = k > 0 && k == w.streams[len(w.streams)-1].ends
		}
	}
	if !ok {
		return false
	}
	if vouched && s.counted > 0 {
		s.ends = k + boolInt(s.head) + s.counted
	}
	if len(w.streams) == maxStreams {
		if !w.capped {
			w.capped = true
			w.note(off, "more than %d streams joined end to end; the rest read as frames of the last", maxStreams)
		}
		return true
	}
	w.streams = append(w.streams, s)
	return true
}

// trimless reports whether no frame of the run can carry a trim: a wrapped
// run, and a bare one whose head states its total and names no join. Its
// reads and seeks look no further ahead than the frame they want.
func (w *Walker) trimless() bool { return w.streams == nil || !w.open && len(w.chain) == 0 }

// joinWithin is the index of the frame that opens a second stream within the
// frames the first stream's front trim spans, 0 where none does: a join the
// head named, or a metadata frame where it states no total. Begin asks it of
// the run's first frame h at first, size bytes long at free, so the Delay
// never runs past the first stream's frames into another's audio. It hops
// the headers through exact reads, the few frames a delay of 12 bits spans
// at most, and only where a join can stand there at all.
func (w *Walker) joinWithin(first int64, h mp3.Header, size, free int64) int64 {
	if w.streams == nil || w.stated.Delay <= w.spf || !w.open && len(w.chain) == 0 {
		return 0
	}
	off := first + size
	for k := int64(1); k*w.spf < w.stated.Delay && off < w.w.DataEnd(); k++ {
		nh, err := mp3.ParseHeader(w.w.Peek(off, mp3.HeaderLen))
		if err != nil || !h.Kin(nh) {
			return 0
		}
		n, nfree := w.sizeAt(off, nh, free, w.w.Peek)
		if n == 0 {
			return 0
		}
		if len(w.chain) > 0 && off >= w.chain[0].off {
			return k
		}
		if w.open {
			if _, ok := parseVBRTag(nh, w.w.Peek(off, int(n)), true); ok {
				return k
			}
		}
		off, free = off+n, nfree
	}
	return 0
}

// streamEnd is where stream s's frames end, the next stream's first frame or
// the end of the run, and whether the walk has found it.
func (w *Walker) streamEnd(s int) (int64, bool) {
	if s+1 < len(w.streams) {
		return w.streams[s+1].at, true
	}
	return int64(len(w.idx)), w.done
}

// streamTrims is stream s's trims as its frames take them: the front trim
// inside its audio, the end trim inside what the front trim leaves. A stream
// holding fewer frames than its metadata frame counts loses the end trim the
// missing frames held, since a decoder trims it only at the count. A stream
// whose end the walk has not found is longer than any trim reaches.
func (w *Walker) streamTrims(s int) (front, back int64) {
	st := w.streams[s]
	front, back = st.front, st.back
	if e, ok := w.streamEnd(s); ok {
		held := max(e-st.at-boolInt(st.head), 0)
		if st.counted > held {
			back = max(back-(st.counted-held)*w.spf, 0)
		}
		room := held * w.spf
		front = min(front, room)
		back = min(back, room-front)
	}
	return front, back
}

// endTrimmed reports whether stream s's end trim rides on its frames: every
// stream's but the last's, and the last's too where nothing else trims the
// end of the run (the head stated no total).
func (w *Walker) endTrimmed(s int) bool { return s+1 < len(w.streams) || w.open }

// overlap is how much of [lo, hi) lies inside [from, to).
func overlap(lo, hi, from, to int64) int64 { return max(min(hi, to)-max(lo, from), 0) }

// runsOf is stream s's trims on the frame timeline, each [lo, hi): its head
// run (its metadata frame and front trim; the first stream's front trim is the
// Delay) and its tail run (its end trim, empty where that does not ride on its
// frames). The Delay, fixed at open, may run past a short first stream: what
// it takes from the trims that follow (lent) comes off them here.
func (w *Walker) runsOf(s int) (headLo, headHi, tailLo, tailHi int64) {
	st := w.streams[s]
	front, back := w.streamTrims(s)
	headLo = st.at * w.spf
	headHi = headLo
	if s > 0 {
		headHi += boolInt(st.head)*w.spf + front
	}
	if e, ok := w.streamEnd(s); ok && w.endTrimmed(s) {
		tailLo, tailHi = e*w.spf-back, e*w.spf
	}
	lentHead, lentTail := w.lent(s)
	return headLo, headHi - lentHead, tailLo + lentTail, tailHi
}

// lent is how much of stream s's head run and tail run the Delay takes past
// the first stream's frames, the earliest first, through streams holding no
// audio. A Delay past every trim ahead of the next audio still takes audio:
// no file a real encoder wrote is that short.
func (w *Walker) lent(s int) (head, tail int64) {
	if s == 0 || len(w.streams) < 2 {
		return 0, 0
	}
	excess := max(w.streams[0].front-w.streams[1].at*w.spf, 0)
	for t := 1; t <= s && excess > 0; t++ {
		front, back := w.streamTrims(t)
		h := min(excess, boolInt(w.streams[t].head)*w.spf+front)
		excess -= h
		e, ok := w.streamEnd(t)
		audio := !ok || (e-w.streams[t].at)*w.spf > boolInt(w.streams[t].head)*w.spf+front+back
		var b int64
		if !audio && w.endTrimmed(t) {
			b = min(excess, back)
			excess -= b
		}
		if t == s {
			return h, b
		}
		if audio {
			break
		}
	}
	return 0, 0
}

// frameTrims is what frame n's decoded output loses at its head and at its
// tail; a frame trimmed whole is stated as its Padding. The index must reach
// trimReach frames past n, or the end of the run, for it to be final.
func (w *Walker) frameTrims(n int64) (skip, pad int64) {
	if w.trimless() {
		return 0, 0
	}
	s := sort.Search(len(w.streams), func(i int) bool { return w.streams[i].at > n }) - 1
	headLo, headHi, tailLo, tailHi := w.runsOf(s)
	lo, hi := n*w.spf, (n+1)*w.spf
	skip, pad = overlap(headLo, headHi, lo, hi), overlap(tailLo, tailHi, lo, hi)
	if skip+pad >= w.spf {
		return 0, w.spf
	}
	return skip, pad
}

// trimmedBefore is the samples the trims take off frames 0 to n-1, which is
// how far frame n's position on the packet timeline lies short of n frames.
func (w *Walker) trimmedBefore(n int64) int64 {
	var sum int64
	lim := n * w.spf
	for s, st := range w.streams {
		if st.at >= n {
			break
		}
		headLo, headHi, tailLo, tailHi := w.runsOf(s)
		sum += overlap(headLo, headHi, 0, lim) + overlap(tailLo, tailHi, 0, lim)
	}
	return sum
}

// rawOf maps a position on the packet timeline onto the frame timeline: past
// every trim that starts at or before it, as cut's rawStart steps a span's
// first sample past the trims inside a run.
func (w *Walker) rawOf(pos int64) int64 {
	raw := pos
	for s := range w.streams {
		headLo, headHi, tailLo, tailHi := w.runsOf(s)
		for _, r := range [2][2]int64{{headLo, headHi}, {tailLo, tailHi}} {
			if r[1] <= r[0] {
				continue
			}
			if r[0] > raw {
				return raw
			}
			raw += r[1] - r[0]
		}
	}
	return raw
}

// frameOf is the frame holding pos on the packet timeline, the index walked
// far enough past it that every trim before it is final. A run with no trims
// walks nothing here: Landing walks to the frame.
func (w *Walker) frameOf(ctx context.Context, pos int64) (int64, error) {
	if w.trimless() {
		return pos / w.spf, nil
	}
	for {
		k := w.rawOf(pos) / w.spf
		if w.done || k+trimReach < int64(len(w.idx)) {
			return k, nil
		}
		if _, err := w.frameNo(ctx, k+trimReach); err != nil {
			return 0, err
		}
	}
}

// reach extends the index trimReach frames past n, for frame n's trims,
// keeping frame n's bytes in the window meanwhile. A failure is the frame's
// own to report when a read reaches it, and so a read meets one up to
// trimReach frames early: a read error sticks in the window, so frames
// already indexed past n read no more, and damage warns or, under Strict,
// refuses as the walk reaches it, ahead of the frames a read delivers.
func (w *Walker) reach(n int64) {
	if w.trimless() {
		return
	}
	// A read carries no context.
	if _, err := w.frameNo(context.Background(), n); err != nil || n >= int64(len(w.idx)) {
		return
	}
	w.hold = w.idx[n]
	_, _ = w.frameNo(context.Background(), n+trimReach)
	w.hold = -1
}

// rawSamples is the run's length on the timeline a settle counts
// (container.SettleLength): every frame's samples less the trims its frames
// carry, the end trim still in where it is the track's Padding, which it is
// where the head stated no total. Where it stated one, the Padding is the
// stated stream's, and trims the frames carry at the run's end (a run cut
// short behind a join) are the frames', out of the length like any other.
func (w *Walker) rawSamples() int64 {
	n := w.Frames() * w.spf
	if w.streams == nil {
		return n
	}
	all, end := w.packetTrims()
	if !w.open {
		return n - all
	}
	return n - (all - end)
}

// Stated is the track the run's head states: its length and its trims, and
// for a bare run the trims at the joins its byte counts name (MidPadding).
func (w *Walker) Stated() container.Track { return w.stated }

// packetTrims is what the trims take off the whole run once the walk is done:
// all of them, and of those the ones that run unbroken to its end, which are
// the track's end trim where they ride on the frames (container.Packet).
func (w *Walker) packetTrims() (all, end int64) {
	n := int64(len(w.idx))
	all = w.trimmedBefore(n)
	for k := n - 1; k >= 0; k-- {
		skip, pad := w.frameTrims(k)
		if skip+pad < w.spf {
			end += pad
			break
		}
		end += w.spf
	}
	return all, end
}

// midTrims lists the trims inside the run, at most maxMidTrims of them, each
// placed on the frame timeline: every trim but those that run to its end.
func (w *Walker) midTrims(inner int64) []container.PacketTrim {
	var out []container.PacketTrim
	var listed int64
	add := func(pos, n int64) bool {
		if n <= 0 {
			return true
		}
		if listed >= inner || len(out) == maxMidTrims {
			return false
		}
		n = min(n, inner-listed)
		out = append(out, container.PacketTrim{Pos: pos, Samples: n})
		listed += n
		return true
	}
	for s, st := range w.streams {
		headLo, headHi, tailLo, tailHi := w.runsOf(s)
		e, _ := w.streamEnd(s)
		// The frames a trim of this stream can touch: its head run's and its
		// tail run's, each frame once.
		to := st.at
		if headHi > headLo {
			to = min((headHi+w.spf-1)/w.spf, e)
		}
		tail := e
		if tailHi > tailLo {
			tail = max(tailLo/w.spf, to)
		}
		for _, span := range [2][2]int64{{st.at, to}, {tail, e}} {
			for k := span[0]; k < span[1]; k++ {
				skip, pad := w.frameTrims(k)
				if !add(k*w.spf, skip) || !add((k+1)*w.spf-pad, pad) {
					return out
				}
			}
		}
	}
	return out
}

// settle is t settled against the finished walk of a joined run: its trims
// split into the end trim and those inside the run, and its length what the
// frames deliver, all of them out.
//
// Where the head stated no total, the trims that run to the end are the
// Padding. Where it stated one, the length settles against what the frames
// deliver, since a run cut short behind a join ends on trims its frames
// carry, and those join the Padding the settle derives.
func (w *Walker) settle(t container.Track) container.Track {
	all, end := w.packetTrims()
	inner := all - end
	t.MidPadding, t.MidTrims = inner, w.midTrims(inner)
	if w.open {
		t.Padding = end
		return container.SettleLength(t, w.Frames()*w.spf-inner)
	}
	t = container.SettleLength(t, w.Frames()*w.spf-all)
	t.Padding += end
	return t
}
