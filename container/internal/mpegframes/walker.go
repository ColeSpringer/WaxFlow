// Package mpegframes walks a run of MPEG audio frames and keeps the exact
// frame index that walk produces.
//
// An MPEG audio frame carries no position, so sample-exact seeking needs an
// exact frame index: each frame header gives the next frame's offset, and
// nothing else in a stream of them says where frame n begins. That walk is
// the same wherever the frames are, and this tree finds them in three places
// (bare in container/mpa, inside a WAV data chunk, inside an AIFF-C SSND
// payload). What differs is the range, the vocabulary a finding is reported
// in, and what counts as the end of the run, so the walker takes a range and
// two hooks and owns everything between them.
//
// Seek landings back off from the target far enough that the codec's bit
// reservoir (up to 511 bytes of backward reference) and filterbank history
// converge before the target frame: the frames in between decode (or silence
// out) and are discarded by format.Media's pre-roll, so post-seek output is
// bit-identical to a linear decode.
//
// A bare stream may be files joined end to end, and each plays as it plays
// alone (joints.go): the walk tells the streams apart, and a read puts each
// one's trims on the frames they cover. It may be of the free format too,
// frames whose length is their stream's (free.go).
//
// The package is internal to the container tree: it is plumbing shared by
// demuxers, not API, and it must not become one (the v1.0 surface audit
// prunes exactly this kind of helper when exported).
package mpegframes

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/jointtag"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/internal/trailer"
	"github.com/colespringer/waxflow/waxerr"
)

// Hostile-input caps.
const (
	// maxResync bounds the scan for the next frame sync after damage.
	maxResync = 1 << 20
	// minFrameLen is the smallest compliant frame, the hostile-input bound
	// on index entry counts.
	minFrameLen = mp3.MinFrameLen
	// reservoirCover is the main-data backlog a seek backoff must
	// accumulate before the target region: the reservoir's 511-byte
	// reach plus a margin.
	reservoirCover = 511 + 64
	// stateFrames is how many frames before the target must decode from
	// a satisfied reservoir for the filterbank history (IMDCT overlap
	// plus synthesis window) to converge exactly.
	stateFrames = 3
	// maxJoins bounds the streams a joined run is followed through at open.
	maxJoins = 8
)

// Options are the owner's vocabulary and hooks.
type Options struct {
	// Prefix is the owner's public container name with its separator
	// ("mp3: ", "wav: "), which every error the walk returns carries: these
	// messages reach users verbatim, and they must name the format the
	// request asked for rather than this package.
	Prefix string
	// Warn records tolerated damage at an offset. The message arrives already
	// formatted, which is what keeps the walk's own call sites inside go
	// vet's printf analysis: a hook taking a format string and arguments
	// would make every one of them invisible to it. The owner adds its
	// prefix and applies its own Strict policy, so a non-nil return aborts
	// the walk. A nil hook drops findings, which only a test does.
	Warn func(off int64, msg string) error
	// Note records a finding Strict must not escalate, at an offset, with
	// the message already formatted for the same reason Warn's is. A count
	// that overruns the run is the file being loose rather than damaged, and
	// the walk settles the length either way. A nil hook drops findings.
	Note func(off int64, msg string)
	// Trailer reports whether the region from off to the end of data is tag
	// baggage rather than damage. It is nil wherever the container bounds
	// the run, which is every wrapper: only a bare stream can have tags
	// appended to the frames themselves.
	Trailer func(off int64) bool
	// Trailers is the kinds of tag a bare stream can have appended to its
	// frames. Begin peels them, so the walk ends where they begin and a last
	// frame cut short in front of them is not completed with their bytes;
	// Trailer still answers for what lies between the frames and that point.
	// Zero wherever the container bounds the run.
	Trailers trailer.Kind
	// Joined says the run may be several streams end to end, as a file
	// joined from others is. A metadata frame's byte count that ends on
	// another stream's first frame then stops counting for the run (see
	// VBRInfo.Joined), tags between two frames are passed as the baggage the
	// joined files brought, and tags that reach the end of the data end the
	// run, frames inside them included (jointtag). Each stream plays as
	// it plays alone, trimmed by its own metadata frame, which keeps its
	// trims where it states no frame count (joints.go). A protected metadata
	// frame's tag is looked for where its writer put it with no CRC too
	// (parseVBRTag). False wherever the container bounds the run.
	Joined bool
	// Front is what a tag left out in front of the source says
	// (container.DemuxerOptions.Front), for a bare run's joined streams.
	Front map[string][]string
	// Free says the run may be of the free format, frames whose headers
	// state no bit rate (free.go); where it is false such a header is no
	// frame and a run that opens with one is refused, as before.
	Free bool
}

// Walker owns the lazy exact frame index over a run of frames. Construct
// with New and parse the head with Begin; the zero value is unusable.
type Walker struct {
	w    srcwin.Window
	opts Options

	hdr   mp3.Header // reference header: the first audio frame's
	spf   int64      // samples per frame
	first int64      // offset of the first audio frame

	// idx is the lazy exact frame index: idx[i] is the absolute byte
	// offset of frame i. It grows as the walk advances and is complete
	// once done is set; sizes come from neighboring entries. grew marks
	// growth since Begin or Restore, so snapshots are taken only when
	// there is something new to keep.
	idx  []int64
	done bool
	grew bool

	// declared is the frame count a metadata frame stated, 0 when there was
	// none, it was too large for the payload to hold, or it is a bare
	// stream's that the frame does not vouch for and whose byte count the
	// data holds (cutShort). compared marks the one comparison of it against
	// the finished index as run, and endFinding records that the run ended on
	// damage rather than cleanly, which a snapshot must not mark complete
	// (see Snapshot). skipped records a mid-run finding, bytes the walk
	// stepped over between two indexed frames, which is the one finding a
	// restored index would omit.
	declared   int64
	compared   bool
	endFinding bool
	skipped    bool
	// stated is the track the head states, whose trims put a shortfall on
	// the played timeline, and truncated is that shortfall where compare
	// found it to be damage and the owner took the warning.
	stated    container.Track
	truncated int64
	// refused is the error the owner's hook returned, kept: the walk is not
	// done while it stands, and every extension returns it again.
	refused error

	// A bare run's streams (joints.go): those the walk has told apart, the
	// joins the head's byte counts named and how many of them it has passed,
	// whether the head states no total (open), and whether more streams than
	// are kept were met. streams is nil
	// on a wrapped run, which is one stream whatever it holds.
	streams []joinedStream
	chain   []chainJoin
	joins   int // the chain's joins the walk has passed
	open    bool
	capped  bool
	// hold is an offset the window keeps while the index walks ahead of a
	// read, -1 for none.
	hold int64

	// frees is the free-format length of the frames from each index on
	// where the walk took one (free.go), headFrees how many Begin took, tries
	// the searches for one the walk has spent, and triesNoted whether it has
	// said it spent them all. headFree is whether the first audio frame's
	// header is of the free format.
	frees      []freeRun
	headFrees  int
	headFree   bool
	tries      int
	triesNoted bool

	// joints passes the tags between a bare run's joined streams.
	joints jointtag.Joints
}

// New returns a Walker reading up to end, which is the logical end of frame
// data: the source's size for a bare stream, the end of the payload chunk
// for a wrapped one. Nothing is read until Begin.
func New(src container.Source, end int64, opts Options) *Walker {
	w := &Walker{w: srcwin.New(src, end, opts.Prefix+"reading frame data"), opts: opts, hold: -1}
	w.joints = jointtag.New(src, &w.w, opts.Prefix)
	return w
}

// Bytes returns up to n bytes at off, clamped to the end of data, from the
// walk's own window. Owners read their surrounding structure through it
// (leading tags, a trailer) rather than opening a second one; those are
// fixed structures read once, so the read is exact rather than a window.
func (w *Walker) Bytes(off int64, n int) []byte { return w.w.Peek(off, n) }

// DataEnd returns the logical end of frame data.
func (w *Walker) DataEnd() int64 { return w.w.DataEnd() }

// Err returns the sticky read failure, nil while reads work.
func (w *Walker) Err() error { return w.w.Err() }

// Header returns the reference header: the first audio frame's, which every
// later frame must be kin to.
func (w *Walker) Header() mp3.Header { return w.hdr }

// SamplesPerFrame is what one frame decodes to, and so the multiplier
// between the frame timeline and the sample timeline.
func (w *Walker) SamplesPerFrame() int64 { return w.spf }

// FirstFrame is the offset the run's first audio frame begins at, past any
// leading junk and past a consumed metadata frame.
func (w *Walker) FirstFrame() int64 { return w.first }

// MaxFrames bounds how many frames a payload of n bytes can hold, which is
// the only thing a container can know about a frame run without walking it:
// no Layer III frame is shorter than mp3.MinFrameLen, so a declared length
// above this many frames' worth is one the payload cannot be describing.
func MaxFrames(n int64) int64 { return n / minFrameLen }

func (w *Walker) malformed(format string, args ...any) error {
	return waxerr.Malformed(w.opts.Prefix, format, args...)
}

func (w *Walker) warn(off int64, format string, args ...any) error {
	if w.opts.Warn == nil {
		return nil
	}
	if err := w.opts.Warn(off, fmt.Sprintf(format, args...)); err != nil {
		w.refused = err
		return err
	}
	return nil
}

func (w *Walker) note(off int64, format string, args ...any) {
	if w.opts.Note == nil {
		return
	}
	w.opts.Note(off, fmt.Sprintf(format, args...))
}

// Begin parses the head of the run at off and positions on the first audio
// frame: a free-format stream is refused, junk at the head and behind a
// metadata frame is scanned past and reported, and a Xing, Info, or VBRI
// metadata frame is consumed rather than delivered. It reports what that
// frame declared, summed over the joins its byte counts name where it
// vouches for its counts (VBRInfo.Vouched), and whether there was one;
// Stated is the track that states.
func (w *Walker) Begin(off int64) (VBRInfo, bool, error) {
	none := VBRInfo{Delay: -1, Padding: -1}
	w.joints.Front(w.opts.Front)
	if off > 0 {
		w.joints.Front(jointtag.Says{}) // a tag, which nothing here reads
	}

	// A free-format stream's frame length is the stream's, not its
	// header's. An owner that does not read the free format refuses one at
	// the head (the candidate scan below treats unsized frames as junk).
	if fh, err := mp3.ParseHeader(w.w.Peek(off, mp3.HeaderLen)); err == nil && fh.Size() == 0 && !w.opts.Free {
		return none, false, waxerr.Unsupported(w.opts.Prefix, "free-format stream")
	}

	// Find the first frame: parse at off, else bounded junk scan.
	first, h, size, free, ok := w.nextCandidate(off, off+maxResync)
	var closing closingTags
	if w.opts.Trailers != 0 && w.w.Err() == nil {
		// A trailing tag starts no lower than the end of a first frame the
		// header behind it confirms. With no such frame (none found, or one
		// taken only because it runs to the end of the data), a header is all
		// that has to survive, and the look is taken again without the tags:
		// a lone frame in front of them has nothing else to confirm it.
		floor := off + mp3.HeaderLen
		if ok && first+size < w.w.DataEnd() {
			floor = first + size
		}
		var err error
		if closing, err = w.peel(floor); err != nil {
			return none, false, err
		}
		if floor == off+mp3.HeaderLen {
			first, h, size, free, ok = w.nextCandidate(off, off+maxResync)
		}
	}
	if !ok {
		if w.w.Err() != nil {
			return none, false, w.w.Err()
		}
		if mp3.FreeFormatHead(w.w.Peek(off, mp3.HeaderLen)) {
			return none, false, w.malformed("no Layer III frames found: the free-format frames' headers bear out no length")
		}
		return none, false, w.malformed("no Layer III frames found")
	}
	if first != off {
		if err := w.warn(off, "%d unparsable bytes before the first frame", first-off); err != nil {
			return none, false, err
		}
	}

	// A Xing, Info, or VBRI frame is metadata, not audio: consume it.
	tag, hasTag, tagOff := none, false, int64(0)
	if frame := w.w.Peek(first, int(size)); int64(len(frame)) == size {
		if t, ok := parseVBRTag(h, frame, w.opts.Joined); ok {
			tag, hasTag, tagOff = t, true, first
			first += size
			fh, err := mp3.ParseHeader(w.w.Peek(first, mp3.HeaderLen))
			var fsize, ffree int64
			if err == nil && h.Kin(fh) {
				fsize, ffree = w.sizeAt(first, fh, free, w.w.Peek)
			}
			if fsize == 0 {
				// Tag frame with no audio behind it (or damage): scan. A
				// header of no length is damage too: taken as the reference
				// it would index a frame that Frame cannot read.
				tagEnd := first
				var ok bool
				first, fh, fsize, ffree, ok = w.nextCandidate(tagEnd, tagEnd+maxResync)
				if !ok {
					if w.w.Err() != nil {
						return none, false, w.w.Err()
					}
					return none, false, w.malformed("no audio frames after the VBR tag")
				}
				if first != tagEnd {
					if err := w.warn(tagEnd, "%d unparsable bytes after the metadata frame", first-tagEnd); err != nil {
						return none, false, err
					}
				}
			}
			h, size, free = fh, fsize, ffree
		}
	}
	if w.w.Err() != nil {
		return none, false, w.w.Err()
	}

	// A bare stream's count is a claim only where the metadata frame vouches
	// for it (VBRInfo.Vouched). Where it does not, the walk measures the run,
	// which is open: the delay still comes off the head, and the end trim
	// comes off only as far as the frames reach the count (streamTrims). Its
	// byte count still ends the stream where another is joined on (joined).
	//
	// LAME 3.97 and earlier counted the tags it wrote around a file into the
	// byte count, and the stream alone into the music length: where that
	// runs from the metadata frame to the tags at the end of the data, the
	// counts stand, and the stream ends there.
	if hasTag && w.opts.Joined && !tag.Vouched && tag.Music > 0 && tag.Bytes > tag.Music &&
		tagOff+tag.Music == w.w.DataEnd() {
		tag.Bytes, tag.Vouched = tag.Music, true
	}
	// A stream holding fewer bytes than its byte count states was cut: its
	// count is the claim the cut falls short of (cutShort).
	if hasTag && w.opts.Joined && !tag.Vouched && w.cutShort(tagOff, tag) {
		tag.Vouched = true
	}
	unvouched := hasTag && w.opts.Joined && !tag.Vouched

	// Bound the declared count by what the payload can hold, the way riff
	// bounds its fact chunk: the smallest compliant frame puts a ceiling on
	// the run at O(1), and a count above it is one the bytes are not
	// describing. The padding goes with it, since a stream cut that short
	// holds none of its end. The delay is still the encoder's, as on a file
	// cut later, and a bare stream keeps it (statedJoined).
	if hasTag && !unvouched {
		if room := w.w.DataEnd() - first; tag.Frames > MaxFrames(room) {
			if err := w.warn(tagOff, "the metadata frame declares %d frames, more than %d bytes can hold; ignored",
				tag.Frames, room); err != nil {
				return none, false, err
			}
			tag.Frames, tag.Padding = 0, -1
		}
	}
	lone, counted := tag, tag.Frames
	if unvouched {
		lone.Frames = 0
	}
	if hasTag && w.opts.Joined {
		var err error
		if tag, err = w.joined(tagOff, first, h, free, tag); err != nil {
			return none, false, err
		}
	}
	if !unvouched {
		w.declared = tag.Frames
	}

	w.hdr = h
	w.spf = int64(h.SamplesPerFrame())
	w.first = first
	if w.opts.Joined {
		w.stated = w.statedJoined(lone, tag)
		w.open = w.stated.Samples < 0
		_, back := decodedTrims(lone)
		w.streams = []joinedStream{{front: w.stated.Delay, back: back, counted: counted}}
		if w.open || len(w.chain) > 0 {
			// Streams may be joined on, whose tags the ones here are told from.
			ape, err := w.joints.APE(closing.ape, closing.apeLen)
			if err != nil {
				return none, false, err
			}
			w.joints.Back(ape, closing.v1)
		}
	} else {
		samples, delay, padding := tag.Gapless(w.spf)
		w.stated = container.Track{Samples: samples, Delay: delay, Padding: padding}
	}
	if first+size <= w.w.DataEnd() {
		w.idx = append(w.idx, first)
		w.takeFree(0, free)
		w.openStream(0, first, h, size, w.w.Peek)
		if len(w.streams) > 1 {
			// The first frame opens another stream: the first holds no
			// audio, so it has nothing to trim.
			w.streams[0].front, w.streams[0].back, w.stated.Delay = 0, 0, 0
		} else if k := w.joinWithin(first, h, size, free); k > 0 {
			// A stream opens inside the frames the Delay spans: the Delay
			// ends with the first stream's frames.
			d := min(w.stated.Delay, k*w.spf)
			w.streams[0].front, w.stated.Delay = d, d
		}
	} else {
		w.endFinding = true
		if err := w.warn(first, "the only frame is truncated, dropped"); err != nil {
			return none, false, err
		}
	}
	w.headFrees = len(w.frees)
	w.headFree = mp3.FreeFormatHead(w.w.Peek(first, mp3.HeaderLen))
	return tag, hasTag, nil
}

// closingTags are the tags peel took off the end of the data that say what the
// recording is: the 128 bytes of the last ID3v1 tag, nil for none, and where the
// last APEv2 tag starts and its length, 0 for none.
type closingTags struct {
	v1          []byte
	ape, apeLen int64
}

// peel takes the tags Options.Trailers names off the end of the data, none of
// them starting below floor, through a window of its own so the head stays
// where it is. The probes decide where the frames end, so a read that fails
// is the caller's.
func (w *Walker) peel(floor int64) (closing closingTags, err error) {
	end := w.w.DataEnd()
	if _, err := w.w.Try(false, func() bool {
		for range trailer.Max {
			start, kind, ok := trailer.Peel(&w.w, w.opts.Trailers, floor, end)
			if !ok {
				break
			}
			switch {
			case kind == trailer.ID3v1 && closing.v1 == nil:
				closing.v1 = slices.Clone(w.w.Peek(start, trailer.ID3v1Len))
			case kind == trailer.APEv2 && closing.apeLen == 0:
				closing.ape, closing.apeLen = start, end-start
			}
			end = start
		}
		return true
	}); err != nil {
		return closingTags{}, err
	}
	w.w.SetDataEnd(end)
	return closing, nil
}

// joined follows the byte counts of a run's metadata frames from stream to
// stream, from the frame at at, whose header is ref and whose fields are tag;
// first is where the run's audio frames begin. A count that ends on a frame
// of the same stream, or on the tags a joined file opens with and one behind
// them (jointtag), ends its stream where a file joined onto it begins: the
// frame count beside it covers only its own stream. So does one that ends on
// bytes that are neither, where a metadata frame is the first behind them
// (metaBehind). A frame count with no byte count ends its stream behind that
// many frames (countedOut).
//
// Where every stream states its own counts and vouches for them
// (VBRInfo.Vouched), the run's count is their sum, each later stream's
// metadata frame counted as the frame it is delivered as, and the end
// padding is the last stream's. Where one does not, nothing says where the
// run ends: the count and the padding are dropped. So it is where a count, or
// the sum, is more than the bytes behind it can hold, which is reported as it
// is for a lone stream, and as there the padding goes with that count and the
// delay stays. A count that ends on no such frame is merely a count, and tag
// comes back as it was, less a frame count it does not vouch for.
//
// Each join is recorded where the joined stream's first frame begins, with
// its metadata frame (chain), so the walk opens a stream there and the head
// states the trims the join takes (statedJoined).
//
// Every frame of a stream but its last has a frame behind it, so a count that
// lands on one is a join only where something says the stream ends there:
// tags, a metadata frame, or its own frame count (countsAgree).
func (w *Walker) joined(at, first int64, ref mp3.Header, free int64, tag VBRInfo) (VBRInfo, error) {
	out, open, run := tag, false, w.w.DataEnd()-first
	if !tag.Vouched {
		out.Frames = 0
	}
	var refused, failed error
	_, err := w.w.Try(false, func() bool {
		for i := 0; ; i++ {
			f, ok, err := w.joinedBehind(at, first, ref, free, tag)
			if failed = err; !ok {
				return true
			}
			next, size, nfree, t, meta := f.at, f.size, f.nfree, f.tag, f.meta
			out.Joined = true
			var counted int64
			switch {
			case !meta:
				t = VBRInfo{Delay: -1, Padding: -1}
			case !t.Vouched && !w.cutShort(next, t):
				// A count the frame does not vouch for is no claim: the run
				// is open from here, as behind a stream that states none.
				counted, t.Frames = t.Frames, 0
			}
			// What the bytes behind this stream's metadata frame can hold,
			// and what the whole run's can.
			if room := w.w.DataEnd() - next - size; t.Frames > MaxFrames(room) {
				refused = w.warn(next, "the metadata frame declares %d frames, more than %d bytes can hold; ignored", t.Frames, room)
				t.Frames, t.Padding = 0, -1
			} else if sum := out.Frames + 1 + t.Frames; out.Frames > 0 && t.Frames > 0 && sum > MaxFrames(run) {
				refused = w.warn(next, "the joined metadata frames declare %d frames, more than %d bytes can hold; ignored", sum, run)
				t.Frames, t.Padding = 0, -1
			}
			if t.Frames > 0 {
				counted = t.Frames
			}
			w.chain = append(w.chain, chainJoin{off: next, head: meta, info: t, counted: counted})
			if i == maxJoins || t.Frames <= 0 || t.Bytes <= 0 || out.Frames <= 0 || refused != nil {
				open = true
				return true
			}
			out.Frames += 1 + t.Frames
			out.Padding = t.Padding
			at, tag = next, t
			// The next stream's audio starts behind its metadata frame, at
			// frames of its own size.
			first, free = next+size, nfree
			if fh, err := mp3.ParseHeader(w.w.Peek(first, mp3.HeaderLen)); err == nil && fh.SizeWith(int(free)) > 0 {
				ref = fh
			}
		}
	})
	switch {
	case err != nil:
		return out, err
	case failed != nil:
		return out, failed
	case refused != nil:
		return out, refused
	case open:
		out.Frames, out.Padding = 0, -1
	}
	return out, nil
}

// cutShort reports whether the stream whose metadata frame, tag, begins at
// at states a byte count the data does not hold: a download cut short of a
// stream whose count the frame does not vouch for, as waxlabel finds one from
// the same byte count. Such a count is the claim the cut falls short of, and
// the walk reports the shortfall against it (compare). A byte count the data
// holds leaves the count no claim.
func (w *Walker) cutShort(at int64, tag VBRInfo) bool {
	return tag.Frames > 0 && tag.Bytes > 0 && at+tag.Bytes > w.w.DataEnd()
}

// countsAgree reports whether a stream's frame count ends its audio where
// its byte count does, at end: the bytes from first are what frames frames
// at unit's bit rate take, or one frame fewer, so frames joined behind a
// count one past its stream's still play. No frame count is nothing to
// disagree with. A stream of varying frame sizes agrees where its frames,
// walked, are that many (framesAgree).
func (w *Walker) countsAgree(first, end int64, unit mp3.Header, free, frames int64) bool {
	return frames <= 0 || w.agreeAtOneRate(first, end, unit, free, frames) || w.framesAgree(first, end, unit, frames)
}

// agreeAtOneRate is countsAgree of frames that are all of unit's bit rate,
// which reads none of them.
//
// An encoder holds a bit rate by padding some frames a byte, so a run of
// frames is within a byte of their count times the average frame; a window
// of a byte a frame would take a count several frames short for the end. A
// free-format stream states no bit rate to average, and free is its frames'
// unpadded length: its frames take that and up to a byte more each.
func (w *Walker) agreeAtOneRate(first, end int64, unit mp3.Header, free, frames int64) bool {
	span := end - first
	if unit.Bitrate == 0 {
		for _, n := range [2]int64{frames, frames - 1} {
			if n > 0 && free > 0 && n*free <= span && span <= n*(free+1) {
				return true
			}
		}
		return false
	}
	size := int64(unit.Size())
	if unit.Padding {
		size--
	}
	// Bytes against frames in units of 1/(8*rate) byte, so nothing rounds.
	perFrame, scale := int64(unit.SamplesPerFrame())*int64(unit.Bitrate), 8*int64(unit.Rate)
	for _, n := range [2]int64{frames, frames - 1} {
		if n <= 0 {
			continue
		}
		if d := span*scale - n*perFrame; perFrame > 0 && -scale <= d && d <= scale {
			return true
		}
		// A stream that never pads runs under its bit rate, and is held to
		// its last frame being unpadded, which one that pads seldom is.
		if size > 0 && span == n*size {
			if h, err := mp3.ParseHeader(w.w.Peek(end-size, mp3.HeaderLen)); err == nil && unit.Kin(h) && !h.Padding {
				return true
			}
		}
	}
	return false
}

// framesAgree reports whether frames frames kin to unit, or one fewer, run
// from first to exactly end.
func (w *Walker) framesAgree(first, end int64, unit mp3.Header, frames int64) bool {
	n, at := w.framesFrom(first, end, unit, frames)
	return at == end && n > 0 && n >= frames-1
}

// framesFrom steps over the whole frames kin to unit from first to end, at most
// frames of them, and reports how many it met and where the last one ends. It
// reads them through the window the caller set aside, trimming behind itself, so
// the walk costs a read per window and holds one whatever the stream's length.
func (w *Walker) framesFrom(first, end int64, unit mp3.Header, frames int64) (n, at int64) {
	for at = first; n < frames && at < end; n++ {
		w.w.Trim(at)
		h, err := mp3.ParseHeader(w.w.BytesAt(at, mp3.HeaderLen))
		if err != nil || !unit.Kin(h) || h.Size() == 0 || at+int64(h.Size()) > end {
			break
		}
		at += int64(h.Size())
	}
	return n, at
}

// opensAt reports the frame a joined stream opens with at off, or behind the
// tags that start there (jointtag): one kin to ref that a frame behind it
// bears out, or behind tags the end of the data. A count that ends on the
// run's last frame names no join: that frame is as likely the stream's own.
// free is the free-format length the stream before it hands on. A read that
// fails is the error.
func (w *Walker) opensAt(off int64, ref mp3.Header, free int64) (runFrame, bool, error) {
	r, err := jointtag.Pass(context.Background(), &w.joints, off, &runStream{w: w, ref: ref, free: free})
	if err != nil || !r.On || r.Tags == 0 && r.At+r.Frame.size+mp3.HeaderLen > w.w.DataEnd() {
		return runFrame{}, false, err
	}
	return r.Frame, true, nil
}

// joinedFrame is the frame a joined stream opens with, and its metadata where it
// is a metadata frame (meta).
type joinedFrame struct {
	runFrame
	tag  VBRInfo
	meta bool
}

// joinedBehind is the frame a stream joined behind the one whose metadata frame,
// tag, begins at at, and whose first frame, ref, at first, opens with, as joined
// finds it.
func (w *Walker) joinedBehind(at, first int64, ref mp3.Header, free int64, tag VBRInfo) (joinedFrame, bool, error) {
	end := at + tag.Bytes
	if tag.Bytes <= 0 {
		end = w.countedOut(first, ref, free, tag)
	}
	if end >= w.w.DataEnd() {
		return joinedFrame{}, false, nil
	}
	f, ok, err := w.opensAt(end, ref, free)
	if !ok && err == nil {
		f, ok = w.metaBehind(end, ref, free)
	}
	if !ok {
		return joinedFrame{}, false, err
	}
	j := joinedFrame{runFrame: f}
	if b := w.w.Peek(f.at, int(f.size)); int64(len(b)) == f.size {
		j.tag, j.meta = parseVBRTag(f.h, b, true)
	}
	return j, tag.Bytes <= 0 || f.at > end || j.meta || w.countsAgree(first, end, ref, free, tag.Frames), nil
}

// countedOut is where a stream ends whose metadata frame, tag, vouches for a
// frame count and states no bytes, as this tree's muxer leaves one where it
// cannot seek back: behind that many frames from first, or the end of the data
// where the stream holds the last of them. The frames are walked, unless their
// bit rate answers: an Info frame's stream is of one, so data that ends by where
// it puts the stream's end is that stream, whole or cut short, and data of any
// stream that ends right there is too.
func (w *Walker) countedOut(first int64, ref mp3.Header, free int64, tag VBRInfo) int64 {
	dataEnd := w.w.DataEnd()
	if !tag.Vouched || tag.Frames <= 0 || w.agreeAtOneRate(first, dataEnd, ref, free, tag.Frames) {
		return dataEnd
	}
	if tag.Constant && ref.Bitrate > 0 {
		span := tag.Frames * int64(ref.SamplesPerFrame()) * int64(ref.Bitrate) / (8 * int64(ref.Rate))
		if first+span+int64(ref.Size()) >= dataEnd {
			return dataEnd
		}
	}
	n, end := w.framesFrom(first, dataEnd, ref, tag.Frames)
	if n < tag.Frames {
		return dataEnd
	}
	return end
}

// metaBehind is the first frame kin to ref behind the bytes at off, which are no
// frame's, where it is a metadata frame: that opens a stream, whatever the file
// joined on in front left there, a lyrics block or zeros it was padded with. The
// walk reports the bytes when it steps past them.
func (w *Walker) metaBehind(off int64, ref mp3.Header, free int64) (f runFrame, ok bool) {
	w.w.Scan(off, off+maxResync, []byte{0xFF}, mp3.HeaderLen, func(at int64, hdr []byte) srcwin.Verdict {
		h, size, nfree, frame := w.confirmedAs(at, hdr, w.w.Ahead, &ref, free)
		if !frame {
			return srcwin.Skip
		}
		if b := w.w.Ahead(at, int(size)); int64(len(b)) == size {
			_, ok = parseVBRTag(h, b, true)
		}
		f = runFrame{at, h, size, nfree}
		return srcwin.Take
	})
	return f, ok
}

// runFrame is a frame of the run where it opens: its offset, header and
// length, and the free-format length that makes it so.
type runFrame struct {
	at          int64
	h           mp3.Header
	size, nfree int64
}

// runStream is the run's stream as jointtag asks of it: frames kin to ref, the
// free-format length free handed on to them.
type runStream struct {
	w    *Walker
	ref  mp3.Header
	free int64
}

func (s *runStream) Opens(read jointtag.Reader, at int64) (f runFrame, frame, head bool) {
	h, size, free, ok := s.w.confirmedAs(at, read(at, mp3.HeaderLen), read, &s.ref, s.free)
	if !ok {
		return runFrame{}, false, false
	}
	if b := read(at, int(size)); int64(len(b)) == size {
		_, head = parseVBRTag(h, b, true)
	}
	return runFrame{at, h, size, free}, true, head
}

func (s *runStream) Runs(read jointtag.Reader, at, to int64) bool {
	free := s.free
	for at < to {
		h, err := mp3.ParseHeader(read(at, mp3.HeaderLen))
		if err != nil || !s.ref.Kin(h) {
			return false
		}
		size, nfree := s.w.sizeAt(at, h, free, read)
		if size == 0 {
			return false
		}
		at, free = at+size, nfree
	}
	return at == to
}

// latchDone marks the index complete and settles the declared count against
// it. Every arm that ends the walk goes through it, on the read path as on
// the walk path, so a strict read and a strict walk of the same run reach
// the same answer.
func (w *Walker) latchDone() error {
	w.done = true
	return w.compare()
}

// compare checks the count a metadata frame declared against the frames the
// finished index holds, once. A shortfall shrinks the length the walk
// settles, so it is damage: the file promised audio its bytes do not hold,
// by however many frames. An overrun, where the tag simply undercounts a run
// that is all there, is the file being loose rather than damaged, and is a
// Note. An intact file whose count misses its frames has a metadata frame
// that does not vouch for the count, and a bare stream's such count is never
// declared (Begin).
func (w *Walker) compare() error {
	if w.compared {
		return nil
	}
	w.compared = true
	if w.declared <= 0 {
		return nil
	}
	n := w.Frames()
	if n == w.declared {
		return nil // runEnd reads a header; the agreeing case must not pay it
	}
	end := w.runEnd()
	switch {
	case n > w.declared:
		w.note(end, "the run holds %d frames past the %d the metadata frame declares", n-w.declared, w.declared)
		return nil
	default:
		if err := w.warn(end, "the metadata frame declares %d frames but the run holds %d", w.declared, n); err != nil {
			return err
		}
		// What settling the declared track against the run takes off its
		// length, by the rule that settles it: the frames short of the
		// count, less whatever of them was the encoder's padding.
		w.truncated = container.SettleShortfall(w.stated, w.rawSamples())
		return nil
	}
}

// Truncated is how many samples of audio the metadata frame's count declares
// past the end of the run (container.Truncated), on the played timeline: what
// settling the declared length against the run takes off it. It is 0 until
// the walk has reached that end and compared the two, 0 when the count holds
// or is merely loose, and 0 when the frames missing were only padding.
func (w *Walker) Truncated() int64 { return w.truncated }

// Streams is a bare run's streams as far as the joints the walk passed tell them
// apart, nil for one. The walk stands in the last once the run has ended, or
// behind the last join where the head names them all.
func (w *Walker) Streams() []jointtag.Part {
	return w.joints.Streams(w.done || !w.open && w.joins == len(w.chain))
}

// StreamStart is where the stream whose first frame is frame starts on the
// track's timeline, which leaves out the trims of the streams in front of it.
func (w *Walker) StreamStart(frame int64) int64 {
	return max(frame*w.spf-w.trimmedBefore(frame)-w.stated.Delay, 0)
}

// runEnd is where the last indexed frame ends, which is where a count that
// disagrees with the run is reported: the offset the frames it promised
// would have continued from. An empty index reports at the head of the run.
func (w *Walker) runEnd() int64 {
	if len(w.idx) == 0 {
		return w.first
	}
	n := int64(len(w.idx)) - 1
	return w.idx[n] + w.frameSize(n)
}

// nextCandidate scans [from, limit) for a parsable, sized frame header; when
// a reference header exists it must also be kin, and a candidate is confirmed
// by the header its size points at (the end of data counts).
//
// The header at from is tried first, through exact reads, so a clean run
// costs the header and one frame. Only junk pays the scan.
//
// It reports the frame's length too, and the free-format length that makes
// it so (sizeAt).
func (w *Walker) nextCandidate(from, limit int64) (int64, mp3.Header, int64, int64, bool) {
	limit = min(limit, w.w.DataEnd())
	if from >= limit {
		return 0, mp3.Header{}, 0, 0, false
	}
	if h, size, free, ok := w.confirmed(from, w.w.Peek(from, mp3.HeaderLen), w.w.Peek); ok {
		return from, h, size, free, true
	}
	var h mp3.Header
	var size, free int64
	off, ok := w.w.Scan(from, limit, []byte{0xFF}, mp3.HeaderLen, func(off int64, hdr []byte) srcwin.Verdict {
		got, n, f, ok := w.confirmed(off, hdr, w.w.Ahead)
		if !ok {
			return srcwin.Skip
		}
		h, size, free = got, n, f
		return srcwin.Take
	})
	return off, h, size, free, ok
}

// confirmed parses the candidate header hdr found at off and confirms it by
// the header its length points at, read with the frame in one read that
// starts inside the window and so extends it. read is Peek for the one offset
// a caller knows and Ahead inside a scan. It reports the frame's length and
// the free-format length that makes it so (sizeAt).
func (w *Walker) confirmed(off int64, hdr []byte, read func(off int64, n int) []byte) (mp3.Header, int64, int64, bool) {
	var ref *mp3.Header
	if w.spf != 0 {
		ref = &w.hdr
	}
	return w.confirmedAs(off, hdr, read, ref, w.curFree())
}

// confirmedAs is confirmed of a frame kin to ref, any frame for nil, whose
// stream hands on the free-format length cur.
func (w *Walker) confirmedAs(off int64, hdr []byte, read func(off int64, n int) []byte, ref *mp3.Header, cur int64) (mp3.Header, int64, int64, bool) {
	h, err := mp3.ParseHeader(hdr)
	if err != nil || ref != nil && !ref.Kin(h) {
		return mp3.Header{}, 0, 0, false
	}
	size, free := w.sizeAt(off, h, cur, read)
	if size == 0 {
		return mp3.Header{}, 0, 0, false
	}
	next := off + size
	if next >= w.w.DataEnd() {
		return h, size, free, true // runs to the end: nothing to confirm against
	}
	frame := read(off, int(size)+mp3.HeaderLen)
	if int64(len(frame)) < size+mp3.HeaderLen {
		return mp3.Header{}, 0, 0, false
	}
	if nh, err := mp3.ParseHeader(frame[size:]); err != nil || !h.Kin(nh) {
		return mp3.Header{}, 0, 0, false
	}
	return h, size, free, true
}

// headerAt parses and validates the frame header at the exact offset. It is
// the packet path's read: a miss loads a window of read-ahead, which is what
// makes a linear walk cost one read per window.
func (w *Walker) headerAt(off int64) (mp3.Header, bool) {
	return w.kin(w.w.BytesAt(off, mp3.HeaderLen))
}

// headerPeek is headerAt through an exact read, for the open path: a
// restore's spread of probes costs a header each rather than a window each.
func (w *Walker) headerPeek(off int64) (mp3.Header, bool) {
	return w.kin(w.w.Peek(off, mp3.HeaderLen))
}

// headerAfter parses the header behind the frame at off, reading it with
// the frame rather than on its own. The read starts inside the window and so
// extends it in place; one starting at the next frame would rebase into
// fresh storage at every window boundary the index walk crosses, which is a
// window allocated per window walked on the measure pass.
func (w *Walker) headerAfter(off, size int64) (mp3.Header, bool) {
	b := w.w.BytesAt(off, int(size)+mp3.HeaderLen)
	if int64(len(b)) < size+mp3.HeaderLen {
		return mp3.Header{}, false
	}
	return w.kin(b[size:])
}

// kin parses a header and requires it kin to the reference, and sized but
// where the owner reads the free format (Options.Free), whose frames are as
// long as their stream's.
func (w *Walker) kin(b []byte) (mp3.Header, bool) {
	h, err := mp3.ParseHeader(b)
	if err != nil || !w.hdr.Kin(h) || h.Size() == 0 && !w.opts.Free {
		return mp3.Header{}, false
	}
	return h, true
}

// extend grows the frame index by one frame and reports whether it did.
// Only whole frames enter the index (Frame trusts it), so a final frame
// cut off by the end of data is dropped with a warning. Once the walk
// cannot continue (clean end, trailing tags, or damage), done latches and
// the index is complete. ctx ending while a joint's tags are passed is the
// error (jointtag.Pass).
//
// The window is trimmed to the last indexed frame first. Nothing holds a
// view across extend (Frame takes its own after its own Trim), and without
// it a walk that never reads a packet, which is what a seek to the end or a
// measure pass is, has nothing else keeping the window from growing.
func (w *Walker) extend(ctx context.Context) (bool, error) {
	if w.refused != nil {
		return false, w.refused
	}
	if w.done {
		return false, nil
	}
	if w.w.Err() != nil {
		return false, w.w.Err()
	}
	if len(w.idx) == 0 {
		return false, w.latchDone() // Begin dropped a truncated lone frame
	}
	last := w.idx[len(w.idx)-1]
	if w.hold >= 0 {
		w.w.Trim(min(last, w.hold))
	} else {
		w.w.Trim(last)
	}
	h, ok := w.headerAt(last)
	var size int64
	if ok {
		size = w.sizeOf(int64(len(w.idx)-1), h)
	}
	if size == 0 {
		// A read that failed is no end: the walk is not done.
		if err := w.w.Err(); err != nil {
			return false, err
		}
		// The indexed frame itself went unreadable (shrinking source);
		// treat as end.
		w.done, w.endFinding = true, true
		return false, w.compare()
	}
	next := last + size
	if next >= w.w.DataEnd() {
		// The last frame ends exactly at (or is clamped by) dataEnd.
		return false, w.latchDone()
	}
	cand := next
	nh, ok := w.headerAfter(last, size)
	var nsize, free int64
	if ok {
		nsize, free = w.sizeAt(cand, nh, w.curFree(), w.w.BytesAt)
		ok = nsize > 0
	}
	took := false // whether tags were passed here
	if !ok && w.opts.Joined && jointtag.OpensTag(w.w.BytesAt(next, 3)) {
		// Tags with the stream's frames behind them are what a file joined on
		// here opened with. The step is not snapshotted, so a restored index
		// never reads it without this note. Tags that reach the end of the
		// data end the run, frames inside their frames theirs, where what
		// they hold bears out their sizes: where it does not, the scan below
		// finds what they may hide.
		r, err := jointtag.Pass(ctx, &w.joints, next, &runStream{w: w, ref: w.hdr, free: w.curFree()})
		switch {
		case err != nil:
			return false, err
		case r.On:
			w.note(next, "%d bytes of tags between frames, where another stream was joined on", r.At-next)
			w.joints.Took(r.Closes, r.Opens, r.Split, int64(len(w.idx)))
			took = true
			cand, nh, nsize, free, ok, w.skipped = r.At, r.Frame.h, r.Frame.size, r.Frame.nfree, true, true
		case r.Tags > 0 && r.At == w.w.DataEnd() && !r.Over:
			return false, w.latchDone()
		}
	}
	if !ok {
		// Damage: resync within bounds, or recognize a trailer and end.
		cand, nh, nsize, free, ok = w.nextCandidate(next, next+maxResync)
		if !ok {
			if w.w.Err() != nil {
				return false, w.w.Err()
			}
			w.done = true
			if tail := w.w.DataEnd() - next; tail > 0 && !w.recognizedTrailer(next) {
				w.endFinding = true
				if err := w.warn(next, "%d trailing bytes are not frames, dropped", tail); err != nil {
					return false, err
				}
			}
			return false, w.compare()
		}
		w.skipped = true
		if err := w.warn(next, "%d unparsable bytes skipped", cand-next); err != nil {
			return false, err
		}
	}
	if cand+nsize > w.w.DataEnd() {
		w.done, w.endFinding = true, true
		if err := w.warn(cand, "truncated final frame dropped"); err != nil {
			return false, err
		}
		return false, w.compare()
	}
	w.idx = append(w.idx, cand)
	w.grew = true
	k := int64(len(w.idx) - 1)
	w.takeFree(k, free)
	if w.openStream(k, cand, nh, nsize, w.w.BytesAt) && !took {
		w.joints.Took(nil, nil, cand, k)
	}
	return true, nil
}

// recognizedTrailer asks the owner whether the tail is tag baggage. A
// container that bounds the run passes no hook, and for it the answer is no:
// bytes inside the payload that are not frames are damage.
func (w *Walker) recognizedTrailer(off int64) bool {
	return w.opts.Trailer != nil && w.opts.Trailer(off)
}

// Complete finishes the walk: the index is extended until it stops growing,
// each finding reported through the owner's hook as it is reached, and the
// first error the hook returns ends it, for this call and every later one.
// ctx is read before every frame; one that has ended pauses the walk there
// (container.Walker). Nothing is delivered, so the window slides behind the
// walk at one window of residency whatever the run's length.
func (w *Walker) Complete(ctx context.Context) error {
	if w.refused != nil {
		return w.refused
	}
	for !w.done {
		if err := container.WalkCanceled(ctx, w.opts.Prefix); err != nil {
			return err
		}
		grew, err := w.extend(ctx)
		if err != nil {
			return err
		}
		if !grew {
			break
		}
	}
	return nil
}

// Done reports whether the index reaches the end of the run, by a walk or by
// a verified restore of a complete snapshot. A walk the hook refused is not
// done, wherever the refusal fell: Complete refuses again, and nothing settles
// a length the owner refused.
func (w *Walker) Done() bool { return w.done && w.refused == nil }

// Frames is the number of frames the index holds, the run's whole count
// once Done.
func (w *Walker) Frames() int64 { return int64(len(w.idx)) }

// frameNo extends the index up to frame n and reports the highest frame
// number available (which is n when the run is long enough). ctx is read
// before every frame extended, as Complete reads it.
func (w *Walker) frameNo(ctx context.Context, n int64) (int64, error) {
	for int64(len(w.idx)) <= n {
		if w.refused != nil {
			return 0, w.refused
		}
		if w.done {
			break // nothing left to index, whatever ctx says
		}
		if err := container.WalkCanceled(ctx, w.opts.Prefix); err != nil {
			return 0, err
		}
		grew, err := w.extend(ctx)
		if err != nil {
			return 0, err
		}
		if !grew {
			break
		}
	}
	return int64(len(w.idx)) - 1, nil
}

// Frame is one frame of the run: its bytes, its header, and whether it
// decodes in isolation.
type Frame struct {
	Data   []byte
	Header mp3.Header
	Sync   bool
}

// Frame returns frame n, walking the index out to it. The data is the
// window's own bytes and is reused by later calls, which is the contract
// container.Packet.Data already carries. Past the last frame the walk can
// reach it returns io.EOF.
func (w *Walker) Frame(n int64) (Frame, error) {
	lastNo, err := w.frameNo(context.Background(), n) // a read carries no context
	if err != nil {
		return Frame{}, err
	}
	if n > lastNo || lastNo < 0 {
		if w.w.Err() != nil {
			return Frame{}, w.w.Err()
		}
		return Frame{}, io.EOF
	}
	off := w.idx[n]
	h, ok := w.headerAt(off)
	var size int64
	if ok {
		size = w.sizeOf(n, h)
	}
	if size == 0 {
		if w.w.Err() != nil {
			return Frame{}, w.w.Err()
		}
		return Frame{}, waxerr.New(waxerr.CodeSourceUnreadable, w.opts.Prefix+"indexed frame vanished")
	}
	w.w.Trim(off)
	data := w.w.BytesAt(off, int(size))
	if int64(len(data)) != size {
		if w.w.Err() != nil {
			return Frame{}, w.w.Err()
		}
		return Frame{}, waxerr.New(waxerr.CodeSourceUnreadable, w.opts.Prefix+"reading frame data")
	}
	return Frame{Data: data, Header: h, Sync: syncFrame(h, data)}, nil
}

// syncFrame reports whether a frame is decodable in isolation: its main
// data reaches zero bytes back into the reservoir.
func syncFrame(h mp3.Header, frame []byte) bool {
	off := mp3.HeaderLen
	if h.Protected {
		off += 2
	}
	if len(frame) <= off+1 {
		return false
	}
	if h.Version == mp3.MPEG1 {
		return frame[off] == 0 && frame[off+1]&0x80 == 0 // 9 bits
	}
	return frame[off] == 0 // 8 bits
}

// Landing reports the frame a decode aiming at target must begin at: far
// enough before it that decoder state converges, which is stateFrames for
// the filterbank plus however many frames the bit reservoir's reach needs.
// The caller decodes and discards from there, so the seek is sample-exact
// regardless of the backoff depth.
//
// A target past the end of the run lands on the last frame's backoff; a run
// with no frames at all lands at 0, where reads stay EOF. The index walk to
// the target reads ctx per frame (container.Seeker).
func (w *Walker) Landing(ctx context.Context, target int64) (int64, error) {
	lastNo, err := w.frameNo(ctx, target)
	if err != nil {
		return 0, err
	}
	if lastNo < 0 {
		return 0, nil
	}
	target = min(target, lastNo)

	// Back off: stateFrames for the filterbank, then keep going until
	// the skipped frames carry enough main data to satisfy any reservoir
	// reference at the state frames themselves. Only bytes past the
	// header, the optional CRC, and the side info feed the reservoir.
	overhead := int64(mp3.HeaderLen + w.hdr.SideInfoLen())
	if w.hdr.Protected {
		overhead += 2
	}
	land := max(target-stateFrames, 0)
	cover := int64(0)
	for land > 0 && cover < reservoirCover {
		land--
		cover += max(w.frameSize(land)-overhead, 0)
	}
	return land, nil
}

// frameSize is the byte length of indexed frame n.
func (w *Walker) frameSize(n int64) int64 {
	if n+1 < int64(len(w.idx)) {
		return w.idx[n+1] - w.idx[n]
	}
	if h, ok := w.headerAt(w.idx[n]); ok {
		return w.sizeOf(n, h)
	}
	return 0
}
