package asf

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/codecname"
	"github.com/colespringer/waxflow/container/internal/diag"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/waxerr"
)

var (
	_ container.Demuxer   = (*Demuxer)(nil)
	_ container.Seeker    = (*Demuxer)(nil)
	_ container.Warner    = (*Demuxer)(nil)
	_ container.Tagger    = (*Demuxer)(nil)
	_ container.Chapterer = (*Demuxer)(nil)
	_ container.Walker    = (*Demuxer)(nil)
	_ container.Indexer   = (*Demuxer)(nil)
)

// stream is one Stream Properties Object reduced to what selection needs.
type stream struct {
	number    int
	typ       guid
	wfx       waveFormat
	haveWFX   bool
	encrypted bool
}

// object is one reassembled media object: a codec packet and the output
// position its presentation time names.
type object struct {
	data []byte
	pts  int64
	// head is the data packet the object began in.
	head int64
	// gap says an object was dropped with a warning between this one and the
	// one before it. It rides with the object rather than with the reader
	// because the lookahead finds the drop while the previous object is still
	// the one being handed out.
	gap bool
	// hole says any damage was reported there, which a frame count cannot
	// see past even when no object of this stream was dropped by name.
	hole bool
}

// set copies b into the object's own buffer. The copy is what lets the
// demuxer hold an object across the read that finds its successor, since the
// read window rebases underneath it.
func (o *object) set(b []byte, pts, head int64) {
	o.data = append(o.data[:0], b...)
	o.pts = pts
	o.head = head
}

// reader walks the data packets and reassembles the selected stream's media
// objects. The demuxer reads through one; the frame index walks with its own,
// over its own window, so a walk never moves the demuxer's position.
type reader struct {
	d *Demuxer
	w *srcwin.Window

	// The packet cursor and the current packet's payload list.
	cursor int64
	pay    []payload
	payIdx int

	// Fragment reassembly, for a media object split across packets.
	asm     []byte
	asmNum  uint32
	asmSize uint32
	asmMS   int64
	asmHead int64
	asmHave int
	asmOpen bool
	// resumeUntil is the packet up to which a just-repositioned reader steps
	// over fragments instead of reporting them. A seek lands on a packet
	// boundary, which can sit inside a media object, so the tail of that one
	// object is not damage. It expires: the object it excuses spans at most
	// objectPackets packets, and a flag that never expired would swallow
	// every later fragment error in the file, strict mode included, so
	// damage a linear read refuses would be accepted after a seek.
	resumeUntil int64

	// gap is set when an object is dropped with a warning and moves onto the
	// next object that completes, which carries it out as Discont: the decoder
	// restarts there, since what it held across the hole continues nothing.
	gap     bool
	lastPTS int64
	// sink takes the damage a reader that reads ahead of every read finds:
	// the frame count's walk holds it for Walk to report, and a restore's
	// probe refuses. Nil for the demuxer's own reader, which reports damage
	// where its read finds it.
	sink func(off int64, msg string) error
	// hole is set by damage and moves onto the next object that completes,
	// like gap.
	hole bool
}

// warn reports damage that costs data.
func (r *reader) warn(off int64, format string, args ...any) error {
	r.hole = true
	if r.sink != nil {
		return r.sink(off, fmt.Sprintf(format, args...))
	}
	return r.d.warn(off, format, args...)
}

// warnTime reports damage to the stated times, which costs no object.
func (r *reader) warnTime(off int64, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if r.sink != nil {
		return r.sink(off, msg)
	}
	if r.d.counter != nil {
		// The count keeps it too, so a sidecar of a count a read took
		// reports it on a restore as a walk's does.
		r.d.idx.hold(off, msg)
	}
	return r.d.warn(off, "%s", msg)
}

// Demuxer reads one audio stream from an ASF source, emitting one packet per
// media object.
type Demuxer struct {
	// syncOK reports whether a decoder can begin at a media object, from the
	// codec that will decode it. Nil when every object is a start point.
	syncOK func([]byte) bool
	// syncFrameLen is the sample grid a resumed decode lands on, or 0 when the
	// object's own presentation time is the answer. See codecSetup.
	syncFrameLen int
	// src backs the one-shot header and index reads; w is the streaming
	// window the packet walk runs through. Keeping them apart is what stops a
	// large header object read from becoming the window every later packet read
	// rebases out of.
	src  container.Source
	w    srcwin.Window
	size int64

	track container.Track
	tags  map[string][]string
	// tagSeen holds the key and value pairs in tags, tagText their text's
	// size, and tagsCut that a tag bound was met and said so.
	tagSeen map[[2]string]bool
	tagText int
	tagsCut bool
	// pairs is what the tag library sees under the number keys, which
	// decides the number split; records counts the Metadata records walked.
	pairs   pairSeen
	records int
	// recordsCut says the metadata record cap was met and said so.
	recordsCut bool
	log        diag.Log
	// chapters is the Marker Object's list, read as stored and moved onto
	// the playback timeline once the pre-roll is known; markerObject and
	// markersOff record that one was read and where, for the reports the
	// projection raises after the walk.
	chapters     []container.Chapter
	markerObject bool
	markersOff   int64

	sel       stream
	streams   []stream
	prerollMS int64
	// playHNS and declaredPackets are the File Properties Object's play
	// duration and packet count, zero where its Broadcast flag says the
	// writer could not fill them in; broadcast records that it did.
	playHNS         uint64
	declaredPackets uint64
	broadcast       bool
	encrypted       bool

	// Data Object geometry. Packets are fixed size, so packet i begins at
	// dataOff + i*packetLen and seeking is arithmetic on that.
	dataOff   int64
	packetLen int64
	packets   int64
	// tail is how many bytes of the last packet the file holds when its end
	// cuts that packet, else 0. The cut packet counts in packets, and its
	// payloads whose bytes are all present are read.
	tail int64

	// index holds the Simple Index Object's packet numbers, one per
	// indexInterval of presentation time; empty when the file has none, and
	// seeking then bisects on the packets' own send times instead.
	index         []uint32
	indexInterval int64 // 100-nanosecond units

	// objectPackets is how many data packets one media object spans, and
	// seekPreroll how many a seek backs up past its landing so the decoder
	// gets a whole media object of run-up.
	objectPackets int64
	seekPreroll   int64
	// runUp is the codec's own run-up in samples, for one whose resumed decode
	// converges rather than lands exact (WMA Voice); zero for the rest.
	runUp int64
	// ord is the count ordinal of the object the next read delivers: 0 at
	// the open, set by a counted landing, and -1 after any other rewind. A
	// read feeds the count only where the two agree on which object it is.
	ord int64
	// counter is the codec's frame count, for a track whose seeks count their
	// way to a landing (WMA v1/v2); nil for the rest. idx is that count.
	counter frameCounter
	idx     frameIndex

	// rd is the reader ReadPacket delivers from.
	rd reader
	// probe is the scratch a seek reads packet prologues into, off the
	// streaming window so bisection does not rebase it.
	probe [packetOverhead]byte

	// cur is the object ReadPacket delivers and nxt the one-object lookahead
	// its duration comes from: ASF states presentation times, not durations,
	// so an object's length is the distance to its successor.
	cur, nxt         object
	haveCur, haveNxt bool
	filled, emitted  bool
	lastDur          int64
	// err is sticky. Without it a strict-mode refusal mid-walk would be
	// followed by the packet whose lookahead raised it, so a caller that
	// logged the error and read on would get data after a failure.
	err error
}

// NewDemuxer parses an ASF header and positions on the first data packet. The
// returned Demuxer implements container.Seeker, container.Warner,
// container.Tagger, and container.Chapterer.
func NewDemuxer(src container.Source, opts *container.DemuxerOptions) (*Demuxer, error) {
	d := &Demuxer{src: src, size: src.Size()}
	d.log = diag.New("wma: ", opts)
	d.w = srcwin.New(src, d.size, "wma: reading packet data")
	d.rd = reader{d: d, w: &d.w}
	if err := d.parse(); err != nil {
		return nil, err
	}
	return d, nil
}

// warn records tolerated damage, or fails in strict mode.
func (d *Demuxer) warn(off int64, format string, args ...any) error {
	return d.log.Warn(off, format, args...)
}

// note records a Warning that Strict must not escalate: a limitation of this
// build against a file that is well formed, rather than damage in the file.
func (d *Demuxer) note(off int64, format string, args ...any) {
	d.log.Note(off, format, args...)
}

// Tracks returns the selected audio track.
func (d *Demuxer) Tracks() []container.Track { return []container.Track{d.track} }

// Warnings returns the tolerated oddities seen so far.
func (d *Demuxer) Warnings() []container.Warning { return d.log.List() }

// DamageCount implements container.Damaged.
func (d *Demuxer) DamageCount() int { return d.log.DamageCount() }

// Tags returns the canonical tags parsed from the header's two tag objects.
func (d *Demuxer) Tags() map[string][]string { return d.tags }

// Chapters returns the Marker Object's entries as chapters, resolved during
// the header parse, in start order; nil when the file carries none.
func (d *Demuxer) Chapters() []container.Chapter { return d.chapters }

// ReadPacket delivers the next media object. Data is borrowed until the next
// call, the container.Demuxer contract's own bound: the following call shifts
// the lookahead down and reads into the buffer handed out here.
func (d *Demuxer) ReadPacket(pkt *container.Packet) error {
	if d.err != nil {
		return d.err
	}
	if err := d.ensure(); err != nil {
		d.err = err
		return err
	}
	if !d.haveCur {
		if d.counter != nil && d.ord >= 0 {
			d.idx.readEnd(d, d.ord)
		}
		return io.EOF
	}
	if d.counter != nil && d.ord >= 0 {
		d.idx.read(d, &d.cur, d.ord)
		d.ord++
	}
	dur := d.tailDur(&d.cur)
	if d.haveNxt {
		dur = max(1, d.nxt.pts-d.cur.pts)
	}
	d.lastDur = dur
	d.emitted = true
	*pkt = container.Packet{
		Track: 0,
		// ASF's own key-frame bit is not set by every writer for audio (ffmpeg
		// leaves it clear), so the answer comes from the codec: a WMA v1/v2
		// decode resumed at any super-frame resynchronises inside it, while
		// WMA Lossless produces nothing until a seekable tile and says which
		// objects begin one in its own packet header. PTS stays the stated
		// time either way; a seek's landing is the codec's fact, this the
		// container's.
		Packet: codec.Packet{Data: d.cur.data, PTS: d.cur.pts, Dur: dur, Sync: d.objectIsSync(), Discont: d.cur.gap},
	}
	return nil
}

// ensure makes cur the next undelivered object and refills the lookahead. The
// shift happens here, at the start of the call after the one that handed a
// buffer out, so a consumer's borrowed data survives until then.
func (d *Demuxer) ensure() error {
	switch {
	case d.emitted:
		d.cur, d.nxt = d.nxt, d.cur
		d.haveCur, d.haveNxt = d.haveNxt, false
		d.emitted = false
		if !d.haveCur {
			return nil
		}
		ok, err := d.rd.fetch(context.Background(), &d.nxt)
		if err != nil {
			return err
		}
		d.haveNxt = ok
	case !d.filled:
		d.filled = true
		ok, err := d.rd.fetch(context.Background(), &d.cur)
		if err != nil {
			return err
		}
		if d.haveCur = ok; !ok {
			return nil
		}
		if ok, err = d.rd.fetch(context.Background(), &d.nxt); err != nil {
			return err
		}
		d.haveNxt = ok
	}
	return nil
}

// tailDur is the duration of an object with no successor to measure against.
// A super-frame is constant-length, so the predecessor's duration is the best
// answer there is. With none, a counted track's object lasts what its own
// frames deliver, which no walk moves and may be nothing; any other takes
// what the rounded play duration leaves.
func (d *Demuxer) tailDur(o *object) int64 {
	if d.lastDur > 0 {
		return d.lastDur
	}
	if d.counter != nil {
		f, _ := d.counter.PacketFrames(o.data)
		return d.counter.StreamSamples(1, int64(f))
	}
	if d.track.Samples > o.pts {
		return min(d.track.Samples-o.pts, maxObjectSamples)
	}
	return 1
}

// fetch advances the packet cursor until one whole media object is assembled
// into dst, reporting false at the end of the data. ctx is read before every
// packet loaded; one that has ended stops the fetch there as canceled.
func (r *reader) fetch(ctx context.Context, dst *object) (bool, error) {
	d := r.d
	for {
		if r.payIdx < len(r.pay) {
			p := r.pay[r.payIdx]
			r.payIdx++
			done, err := r.absorb(p, dst)
			if err != nil {
				return false, err
			}
			if !done {
				continue
			}
			if dst.pts < r.lastPTS {
				// No latch on this one: the warning list already drops
				// duplicates and its own cap bounds a file that folds
				// repeatedly, while a latch would have to be cleared on every
				// reposition, and one that was not turned a second walk of a
				// file strict had already refused into a clean read.
				if err := r.warnTime(d.packetOff(r.cursor-1), "presentation times run backwards"); err != nil {
					return false, err
				}
				dst.pts = r.lastPTS
			}
			r.lastPTS = dst.pts
			dst.gap, r.gap = r.gap, false
			dst.hole, r.hole = r.hole, false
			return true, nil
		}
		if r.cursor >= d.packets {
			// An object still under assembly here is a file that stops
			// mid-object, which is the same damage a broken fragment run is
			// mid-stream and has to read the same way. One begun in the packet
			// the end of the file cuts is past the cut and goes quietly.
			if r.asmOpen && d.tail > 0 && r.asmHead == d.packets-1 {
				r.dropAssembly()
			}
			if err := r.dropOpenAssembly(d.packetOff(r.cursor - 1)); err != nil {
				return false, err
			}
			return false, r.w.Err()
		}
		if err := container.WalkCanceled(ctx, "wma: "); err != nil {
			return false, err
		}
		i := r.cursor
		r.cursor++
		if err := r.loadPacket(i); err != nil {
			return false, err
		}
	}
}

// absorb feeds one payload into the object under assembly, reporting true when
// that completes an object in dst.
func (r *reader) absorb(p payload, dst *object) (bool, error) {
	d := r.d
	if p.stream != d.sel.number {
		return false, nil
	}
	pkt := r.cursor - 1
	off := d.packetOff(pkt)
	if p.objSize == 0 || p.objSize > maxObjectBytes {
		r.dropAssembly()
		r.gap = true
		return false, r.warn(off, "media object of %d bytes", p.objSize)
	}
	if p.objOff == 0 {
		r.resumeUntil = 0
	}
	switch {
	case p.objOff == 0 && int(p.objSize) == len(p.data):
		// The whole object rides in one payload, which is the common case.
		if err := r.dropOpenAssembly(off); err != nil {
			return false, err
		}
		dst.set(p.data, d.samplePos(p.presMS), pkt)
		return true, nil
	case p.objOff == 0:
		if err := r.dropOpenAssembly(off); err != nil {
			return false, err
		}
		r.asm = append(r.asm[:0], p.data...)
		r.asmNum, r.asmSize, r.asmMS, r.asmHead = p.objNum, p.objSize, p.presMS, pkt
		r.asmHave = len(p.data)
		r.asmOpen = true
	default:
		if !r.asmOpen || p.objNum != r.asmNum || p.objSize != r.asmSize || int64(p.objOff) != int64(r.asmHave) {
			r.dropAssembly()
			if r.cursor <= r.resumeUntil {
				// The tail of an object this reader never saw the head of.
				return false, nil
			}
			r.gap = true
			return false, r.warn(off, "media object %d fragment at offset %d does not continue the one in hand", p.objNum, p.objOff)
		}
		r.asm = append(r.asm, p.data...)
		r.asmHave += len(p.data)
	}
	if r.asmHave > int(r.asmSize) {
		r.dropAssembly()
		r.gap = true
		return false, r.warn(off, "media object %d overruns its declared %d bytes", p.objNum, p.objSize)
	}
	if r.asmHave < int(r.asmSize) {
		return false, nil
	}
	dst.set(r.asm, d.samplePos(r.asmMS), r.asmHead)
	r.dropAssembly()
	return true, nil
}

// dropOpenAssembly abandons a half-built object, which is damage worth a
// warning; dropAssembly is the silent reset the completion path uses.
func (r *reader) dropOpenAssembly(off int64) error {
	if !r.asmOpen {
		return nil
	}
	missing := int(r.asmSize) - r.asmHave
	num := r.asmNum
	r.dropAssembly()
	r.gap = true
	return r.warn(off, "media object %d is missing %d bytes and was dropped", num, missing)
}

func (r *reader) dropAssembly() {
	r.asmOpen = false
	r.asmHave = 0
	r.asm = r.asm[:0]
}

// samplePos converts an absolute presentation time to an output sample
// position: ASF measures presentation from the pre-roll, which is buffering
// lead-in rather than audio.
func (d *Demuxer) samplePos(presMS int64) int64 {
	return msToSamples(presMS-d.prerollMS, d.track.Fmt.Rate)
}

// packetOff is the byte offset of data packet i.
func (d *Demuxer) packetOff(i int64) int64 {
	if i < 0 {
		return d.dataOff
	}
	return d.dataOff + i*d.packetLen
}

// SeekSample repositions at or before the target and returns the position
// reads resume at. A WMA v1/v2 track lands on the media object its frame
// counts put there (seekCounted); the rest land on a packet boundary at a
// stated presentation time and back up for the codec's run-up.
func (d *Demuxer) SeekSample(ctx context.Context, track int, sample int64) (int64, error) {
	if track != 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf("wma: no track %d", track))
	}
	if sample < 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, "wma: negative seek target")
	}
	if d.packets == 0 {
		return 0, nil
	}
	if d.counter != nil {
		landed, err := d.seekCounted(ctx, sample)
		if err != nil {
			d.err = err
			return 0, err
		}
		return landed, nil
	}
	// A target past the end lands on the last packet, where reads resume and
	// immediately run out, which is what every other demuxer here does.
	target := min(d.packetFor(samplesToMS(sample, d.track.Fmt.Rate)), d.packets-1)
	landing := max(0, target-d.seekPreroll)
	if d.runUp > 0 {
		// A codec whose resumed decode converges rather than lands exact backs
		// the landing up by its measured convergence, in time rather than in
		// packets, and the pre-roll the caller discards covers the run.
		early := int64(0)
		if sample > d.runUp {
			early = max(0, d.packetFor(samplesToMS(sample-d.runUp, d.track.Fmt.Rate))-d.seekPreroll)
		}
		landing = min(landing, early)
	}
	if d.syncOK != nil {
		var err error
		if landing, err = d.syncLanding(ctx, target, sample); err != nil {
			d.err = err
			return 0, err
		}
	}
	d.rewind(landing)
	if err := d.ensure(); err != nil {
		d.err = err
		return 0, err
	}
	if landing > 0 && (!d.haveCur || d.landingPTS(d.cur.pts) > sample) {
		// The landing is checked against the position it actually produced,
		// and a failed check restarts at the start of the data. Both cases
		// are the same mistrust: a landing past the target breaks the Seeker
		// contract outright, and a landing with nothing behind it means the
		// fetch ran to the end of the data, so no packet will ever follow it
		// even though earlier ones may exist. One retry settles both, since
		// there is nowhere earlier than the start to go.
		d.rewind(0)
		if err := d.ensure(); err != nil {
			d.err = err
			return 0, err
		}
	}
	if d.haveCur {
		// The snap rounds to the nearest grid point, which can be later than
		// the object's own time. That never matters with a packet of
		// pre-roll behind the target, and it matters at the first object of
		// a stream that does not start on the grid: a seek before the start
		// must not land later than where a linear read says the stream
		// begins, so the landing never claims a position past both the
		// target and the object's own time. Real files start at zero and
		// are unaffected.
		landed := d.landingPTS(d.cur.pts)
		if landed > max(sample, d.cur.pts) {
			landed = d.cur.pts
		}
		return landed, nil
	}
	return 0, d.w.Err()
}

// objectIsSync reports whether the current object is one a decoder can begin
// at. Without a codec predicate every object is, which is the answer for every
// codec here but WMA Lossless.
func (d *Demuxer) objectIsSync() bool {
	return d.syncOK == nil || d.syncOK(d.cur.data)
}

// syncLanding walks back from the target to the newest object a decoder can
// begin at, for a codec whose objects are not all start points.
//
// Backward rather than forward because a landing must not be past the target:
// the caller pre-rolls from it by decoding and discarding, and a landing it
// cannot decode from produces no samples at all, so the discard comes up short
// and the position it reports has nothing behind it. That is the whole defect
// this exists to close.
//
// It is bounded in practice by the encoder's spacing of seekable tiles, one
// object in one to seven on stereo material and one in twenty-three to
// twenty-nine on 5.1, and in the worst case by the start of the data. Only a
// seek pays for it.
func (d *Demuxer) syncLanding(ctx context.Context, target, sample int64) (int64, error) {
	for i := target; i > 0; i-- {
		if err := container.WalkCanceled(ctx, "wma: "); err != nil {
			return 0, err
		}
		d.rewind(i)
		if err := d.ensure(); err != nil {
			return 0, err
		}
		if d.haveCur && d.landingPTS(d.cur.pts) <= sample && d.syncOK(d.cur.data) {
			return i, nil
		}
	}
	return 0, nil
}

// landingPTS snaps an object's presentation time onto the grid a resumed
// decode lands on. See Demuxer.syncFrameLen for why the object's own time is
// not that grid.
func (d *Demuxer) landingPTS(pts int64) int64 {
	if d.syncFrameLen <= 0 {
		return pts
	}
	n := int64(d.syncFrameLen)
	return (pts + n/2) / n * n
}

// rewind puts the reader at the start of packet i, discarding the lookahead
// and any half-built object.
func (d *Demuxer) rewind(i int64) {
	d.rd.reset(i)
	d.haveCur, d.haveNxt = false, false
	d.filled, d.emitted = false, false
	d.err = nil
	d.ord = -1
	// lastDur deliberately survives: it is the nominal length of a media
	// object, a property of the stream rather than of the reader's position,
	// and it is the only answer the tail object has. Clearing it left a
	// post-seek walk that ends in one object reporting a duration of 1.
}

// samplesToMS converts a sample position to milliseconds, rounded down so a
// seek target never moves forward past the packet that holds it. It saturates
// rather than wrapping: a caller's target is unbounded (the engine probes for
// the end of a stream with a near-maximum sample position), and at a low
// enough sample rate the product runs past int64.
func samplesToMS(n int64, rate int) int64 {
	if n <= 0 || rate <= 0 {
		return 0
	}
	sec := n / int64(rate)
	rem := n % int64(rate)
	if sec > (math.MaxInt64-1000)/1000 {
		return math.MaxInt64
	}
	return sec*1000 + rem*1000/int64(rate)
}

// parse reads the Header Object's children, locates the Data Object, selects
// the audio stream, and wires the track.
func (d *Demuxer) parse() error {
	head := d.w.Peek(0, headerObjectLen)
	if len(head) < headerObjectLen || guidAt(head) != guidHeader {
		if err := d.w.Err(); err != nil {
			return err
		}
		return malformed("not an ASF file")
	}
	size := le.Uint64(head[16:])
	if size < headerObjectLen || size > uint64(d.size) {
		return malformed("header object of %d bytes in a %d-byte file", size, d.size)
	}
	// Reserved1 must be 1 and Reserved2 must be 2. Neither gates anything
	// here, so a writer that got them wrong is noted rather than refused.
	if head[28] != 1 || head[29] != 2 {
		if err := d.warn(28, "header object reserved bytes are %d and %d, not 1 and 2", head[28], head[29]); err != nil {
			return err
		}
	}
	hdrEnd := int64(size)
	if err := d.walkHeader(hdrEnd); err != nil {
		return err
	}
	d.splitNumberPairs()
	if err := d.resolveChapters(); err != nil {
		return err
	}
	if err := d.selectStream(); err != nil {
		return err
	}
	if err := d.parseData(hdrEnd); err != nil {
		return err
	}
	return d.w.Err()
}

// readBytes reads n bytes at off into a fresh buffer, bounded by a cap so a
// crafted size cannot force a huge allocation.
func (d *Demuxer) readBytes(off, n, limit int64) ([]byte, error) {
	if n < 0 || n > limit {
		return nil, malformed("object of %d bytes exceeds the %d cap", n, limit)
	}
	buf := make([]byte, n)
	if err := container.ReadFull(d.src, buf, off); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeSourceUnreadable, "wma: reading the header", err)
	}
	return buf, nil
}

// headerReader serves the Header Object's bytes: from one read of its first
// headerPrefix bytes, which holds the whole header of an ordinary file, and
// past that from a read of each range asked for.
type headerReader struct {
	d      *Demuxer
	prefix []byte
}

func (d *Demuxer) newHeaderReader(end int64) (headerReader, error) {
	prefix, err := d.readBytes(0, min(end, headerPrefix), headerPrefix)
	return headerReader{d: d, prefix: prefix}, err
}

// at returns the n bytes at off, n within limit.
func (h headerReader) at(off, n, limit int64) ([]byte, error) {
	if off >= 0 && n >= 0 && off+n <= int64(len(h.prefix)) {
		return h.prefix[off : off+n], nil
	}
	return h.d.readBytes(off, n, limit)
}

// walkHeader dispatches the Header Object's children, which end at end. Each
// child is found by its own object header, and only the bodies parsed here are
// loaded, each under maxHeaderObjectBytes: Padding and every unrecognized
// object are stepped over by size unread. A description or Marker Object
// past the cap is skipped with a note rather than refusing the audio. Nothing here descends on a depth the file
// chooses, and one object budget covers this walk and the Header Extension's.
//
// Every child is read whatever the Header Object's count states, as the tag
// library reads them. Bytes at the end too few for an object are damage.
func (d *Demuxer) walkHeader(end int64) error {
	h, err := d.newHeaderReader(end)
	if err != nil {
		return err
	}
	walked := 0
	off := int64(headerObjectLen)
	for end-off >= objectHeaderLen {
		if err := d.charge(&walked, off); err != nil {
			return err
		}
		head, err := h.at(off, objectHeaderLen, objectHeaderLen)
		if err != nil {
			return err
		}
		id := guidAt(head)
		size := le.Uint64(head[16:])
		if size < objectHeaderLen || size > uint64(end-off) {
			return d.warn(off, "header object %s declares %d bytes with %d left", id, size, end-off)
		}
		// The parsers index into the body, so they are given the body's own
		// offset: handing them the object start put every warning they raise
		// 24 bytes short of the field it names.
		bodyOff, bodyLen := off+objectHeaderLen, int64(size)-objectHeaderLen
		body := func() ([]byte, error) { return h.at(bodyOff, bodyLen, maxHeaderObjectBytes) }
		// tagBody is body for an object only tags or chapters come from,
		// which is skipped past the cap.
		tagBody := func(what string) ([]byte, bool, error) {
			if bodyLen > maxHeaderObjectBytes {
				d.note(off, "%s of %d bytes is past the %d-byte cap and is not read", what, size, maxHeaderObjectBytes)
				d.pairs.blind = true // the library reads it
				return nil, false, nil
			}
			b, err := body()
			return b, err == nil, err
		}
		switch id {
		case guidFileProperties:
			b, err := body()
			if err != nil {
				return err
			}
			if err := d.parseFileProperties(b, bodyOff); err != nil {
				return err
			}
		case guidStreamProperties:
			b, err := body()
			if err != nil {
				return err
			}
			if err := d.parseStreamProperties(b, bodyOff); err != nil {
				return err
			}
		case guidContentDescription:
			b, ok, err := tagBody("the Content Description Object")
			if err != nil {
				return err
			}
			if ok {
				d.parseContentDescription(b)
			}
		case guidExtendedContentDescription:
			b, ok, err := tagBody("the Extended Content Description Object")
			if err != nil {
				return err
			}
			if ok {
				d.parseExtendedContentDescription(b)
			}
		case guidMarker:
			b, ok, err := tagBody("the Marker Object")
			if err != nil {
				return err
			}
			if ok {
				if err := d.parseMarkers(b, bodyOff); err != nil {
					return err
				}
			}
		case guidContentEncryption, guidExtendedContentEncryption:
			d.encrypted = true
		case guidHeaderExtension:
			// The one object worth descending for: the Advanced Content
			// Encryption Object is a Header Extension child by spec, and the
			// Metadata and Metadata Library Objects carry tags there.
			if err := d.walkHeaderExtension(h, bodyOff, bodyLen, &walked); err != nil {
				return err
			}
		}
		off += int64(size)
	}
	if off < end {
		return d.warn(off, "%d bytes at the end of the header are too few for an object", end-off)
	}
	return nil
}

// charge spends one object of the header walk's budget. A header past it is
// refused rather than cut short: an encryption object behind the cut would
// go unseen, and the file would be decoded as clear audio.
func (d *Demuxer) charge(walked *int, off int64) error {
	if *walked == maxHeaderObjects {
		return malformed("the header holds more than %d objects at %d", maxHeaderObjects, off)
	}
	*walked++
	return nil
}

// fileProperties field offsets within the object body.
const (
	fpDataPackets = 32
	fpPlayDur     = 40
	fpPreroll     = 56
	fpFlags       = 64
	fpMinPacket   = 68
	fpMaxPacket   = 72
	fpLen         = 80
)

func (d *Demuxer) parseFileProperties(b []byte, off int64) error {
	if len(b) < fpLen {
		return d.warn(off, "File Properties Object is %d bytes, not %d", len(b), fpLen)
	}
	d.playHNS = le.Uint64(b[fpPlayDur:])
	if pre := le.Uint64(b[fpPreroll:]); pre <= uint64(maxPrerollMS) {
		d.prerollMS = int64(pre)
	} else if err := d.warn(off+fpPreroll, "pre-roll of %d ms is implausible and was ignored", pre); err != nil {
		return err
	}
	d.declaredPackets = le.Uint64(b[fpDataPackets:])
	if le.Uint32(b[fpFlags:])&flagBroadcast != 0 {
		// A writer that cannot seek back sets the flag, and the specification
		// makes the play duration, the packet counts and the Data Object's
		// size invalid under it, true values included: ffmpeg writing to a
		// pipe leaves the duration at the pre-roll and the counts at zero.
		// Only a WMA v1/v2 walk counts a length back; every other codec's
		// stays unknown while the read delivers every packet.
		d.broadcast = true
		d.playHNS, d.declaredPackets = 0, 0
		d.note(off+fpFlags, "the Broadcast flag is set, so the header states no length or packet count: "+
			"the packets are read to the end of the data, and the length is unknown unless a WMA v1/v2 walk counts it")
	}
	minPkt, maxPkt := le.Uint32(b[fpMinPacket:]), le.Uint32(b[fpMaxPacket:])
	if minPkt != maxPkt {
		// The spec requires the two to agree in a file; they differ only in a
		// live stream, whose packets cannot be addressed by arithmetic and so
		// can be neither walked past damage nor seeked.
		return unsupported("variable-size data packets (%d to %d bytes) are not a file this build reads", minPkt, maxPkt)
	}
	if minPkt == 0 || minPkt > maxPacketBytes {
		return malformed("data packet size of %d bytes", minPkt)
	}
	d.packetLen = int64(minPkt)
	return nil
}

// streamProperties field offsets within the object body.
const (
	spErrorType   = 16
	spTypeDataLen = 40
	spErrDataLen  = 44
	spFlags       = 48
	spLen         = 54
)

func (d *Demuxer) parseStreamProperties(b []byte, off int64) error {
	if len(b) < spLen {
		return d.warn(off, "Stream Properties Object is %d bytes, not %d", len(b), spLen)
	}
	if len(d.streams) >= maxStreams {
		return d.warn(off, "more than %d streams", maxStreams)
	}
	flags := le.Uint16(b[spFlags:])
	s := stream{
		number:    int(flags & 0x7f),
		typ:       guidAt(b),
		encrypted: flags&0x8000 != 0,
	}
	tsLen := int64(le.Uint32(b[spTypeDataLen:]))
	avail := int64(len(b) - spLen)
	if tsLen > avail {
		if err := d.warn(off+spTypeDataLen, "stream %d declares %d bytes of type-specific data with %d present", s.number, tsLen, avail); err != nil {
			return err
		}
		tsLen = avail
	}
	if s.typ == guidAudioMedia {
		if w, ok := parseWaveFormat(b[spLen : spLen+tsLen]); ok {
			s.wfx, s.haveWFX = w, true
		}
		if err := d.checkErrorCorrection(b, off, s.number, tsLen); err != nil {
			return err
		}
	}
	d.streams = append(d.streams, s)
	return nil
}

// checkErrorCorrection refuses a stream whose payloads are interleaved.
//
// Audio Spread spreads one stream's audio across `span` packets so a lost
// packet costs a little of many chunks instead of all of one, and the reader
// has to put them back. Nothing here descrambles, and the failure is silent
// rather than loud: the payloads are the right length and arrive in the right
// order, so they reach the decoder looking like a stream and come out as
// full-length noise. Neither encoder this tree can drive writes span > 1
// (ffmpeg writes Audio Spread with span 1, which is the identity), so there is
// no fixture to verify a descrambler against and a named refusal is what this
// build can honestly offer.
func (d *Demuxer) checkErrorCorrection(b []byte, off int64, number int, tsLen int64) error {
	typ := guidAt(b[spErrorType:])
	if typ == guidNoErrorCorrection || typ == (guid{}) {
		return nil
	}
	ecLen := int64(le.Uint32(b[spErrDataLen:]))
	at := spLen + tsLen
	if typ != guidAudioSpread {
		// Some other scheme, or none named. Unrecognized does not mean
		// interleaved, so this is a warning rather than a refusal.
		d.note(off+spErrorType, "stream %d uses error correction %v, which this build does not interpret", number, typ)
		return nil
	}
	// Audio Spread's correction data opens with a one-byte span.
	if ecLen < 1 || at+1 > int64(len(b)) {
		return d.warn(off+spErrDataLen, "stream %d declares Audio Spread with %d bytes of correction data", number, ecLen)
	}
	if span := b[at]; span > 1 {
		return unsupported("stream %d interleaves its payload across %d packets (ASF Audio Spread), which this build does not undo", number, span)
	}
	return nil
}

// DemuxerVersion is this demuxer's term in the ADR-0004 cache key, carried
// by every track. Bump it for a change that makes the demuxer deliver other
// samples, tags or chapters for a file that has not changed.
const DemuxerVersion = "asf-demux-6"

// selectStream picks the audio stream to decode and wires the track. A file
// with no decodable stream is refused by name: the codec table exists so a
// WMA Pro or Voice file says what it is instead of "unsupported format".
func (d *Demuxer) selectStream() error {
	if d.packetLen == 0 {
		return malformed("no File Properties Object")
	}
	if len(d.streams) == 0 {
		return malformed("no Stream Properties Object")
	}
	var audio []stream
	for _, s := range d.streams {
		if s.typ == guidAudioMedia {
			audio = append(audio, s)
		}
	}
	if len(audio) == 0 {
		return unsupported("no audio stream (the file carries %s)", d.streamKinds())
	}
	// Encryption is checked ahead of the codec, since it is the more
	// fundamental blocker: a DRM-protected file is unreadable whatever is
	// inside it, and saying so beats naming a codec that is not the problem.
	if d.encrypted {
		return unsupported("the file is encrypted (DRM), which this build cannot read")
	}
	var named string
	for _, s := range audio {
		if !s.haveWFX {
			continue
		}
		id, name := asfCodecID(s.wfx.tag)
		if id == "" {
			if name != "" && named == "" {
				named = name
			}
			continue
		}
		if s.encrypted {
			return unsupported("%s stream %d is encrypted (DRM), which this build cannot read", name, s.number)
		}
		return d.wireTrack(s, id, name)
	}
	if named != "" {
		return unsupported("%s is not a codec this build decodes", named)
	}
	if !audio[0].haveWFX {
		return malformed("audio stream %d carries no WAVEFORMATEX", audio[0].number)
	}
	// Nothing in this package's own table names it, so fall through to the
	// shared WAVE vocabulary, which covers the tags no ASF file is expected
	// to carry but some do. Scoped to the container, since those are mostly
	// codecs this same binary decodes out of some other one.
	if name := codecname.WaveFormat(audio[0].wfx.tag); name != "" {
		return unsupported("this build does not read %s (audio format %#04x) from an ASF", name, audio[0].wfx.tag)
	}
	return unsupported("this build does not read audio format %#04x from an ASF", audio[0].wfx.tag)
}

// streamKinds names the stream types present, for the no-audio refusal.
func (d *Demuxer) streamKinds() string {
	seen := make([]string, 0, len(d.streams))
	for _, s := range d.streams {
		if name := streamTypeName(s.typ); !slices.Contains(seen, name) {
			seen = append(seen, name)
		}
	}
	return strings.Join(seen, ", ")
}

// wireTrack builds the container track for the selected stream.
//
// The codec's own configuration check runs here, before a track exists, which
// is where every other container in this tree puts it (container/wv probes a
// block, apen and adts parse their config objects, mka calls cfg.Format).
// Without it a header claiming six channels, 96 kHz, or nBlockAlign zero came
// back from Probe as a playable WMA track with a 5.1 layout and a duration,
// and the server's track cache remembered it that way; the refusals that name
// those shapes live in the decoder and only run once a decode starts.
func (d *Demuxer) wireTrack(s stream, id codec.ID, name string) error {
	setup, err := resolveCodec(id, s.wfx)
	if err != nil {
		return err
	}
	d.syncOK, d.syncFrameLen = setup.syncOK, setup.frameLen
	d.runUp = int64(setup.runUp)
	d.counter = setup.counter
	f := setup.fmt
	if err := f.Valid(); err != nil {
		return container.UnusableFormat("wma", f, err)
	}
	d.sel = s
	d.track = container.Track{
		ID:          0,
		Codec:       id,
		CodecConfig: append([]byte(nil), s.wfx.raw...),
		Fmt:         f,
		Samples:     d.declaredSamples(f.Rate),
		// ASF states positions in time, not samples, so the declared length is
		// a rounded total: not a hard one the decoder must be trimmed to
		// (SamplesExact), and not one any arithmetic may rely on
		// (SamplesAdvisory). Measured across both encoders' corpora it lands
		// on either side of what the packets hold.
		SamplesExact:    false,
		SamplesAdvisory: true,
		Default:         true,
	}
	d.track.DemuxerVersion = DemuxerVersion
	// How many packets one media object spans, which sizes both the seek
	// run-up and how long a resumed reader steps over fragments. A packet
	// carries less payload than its own length: the parsing information and
	// one payload header come off the top, so an object exactly as long as a
	// packet already needs two, and the naive size comparison would miss
	// every blockAlign in that gap.
	d.objectPackets = 1
	if room := d.packetLen - packetOverhead; room > 0 {
		d.objectPackets = max(1, (int64(s.wfx.blockAlign)+room-1)/room)
	}
	d.objectPackets = min(d.objectPackets, maxSeekPrerollPackets)
	// A seek lands on a packet boundary, so the run-up it owes the decoder is
	// measured in packets. When a packet holds whole media objects, backing
	// up one already clears at least one of them; when an object spans k
	// packets the landing falls inside the target's own object, so it takes k
	// to clear that and k more for a whole object of history. A counted track
	// lands on an object, a run-up object early, and needs none of this.
	if d.counter == nil {
		d.seekPreroll = 1
		if d.objectPackets > 1 {
			d.seekPreroll = min(2*d.objectPackets, maxSeekPrerollPackets)
		}
	}
	if len(d.streams) > 1 {
		d.note(0, "the file carries %d streams; %s stream %d was selected", len(d.streams), name, s.number)
	}
	return nil
}

// declaredSamples converts the File Properties play duration to a sample
// count. Play duration counts from the start of the pre-roll, which is
// buffering lead-in rather than audio, so the pre-roll comes back off.
func (d *Demuxer) declaredSamples(rate int) int64 {
	if d.playHNS == 0 || d.playHNS > math.MaxInt64 {
		return -1
	}
	dur := int64(d.playHNS) - d.prerollMS*(hundredNS/1000)
	if dur < 0 {
		return -1
	}
	n, ok := hnsToSamples(dur, rate)
	if !ok {
		return -1
	}
	return n
}

// parseData locates the Data Object, sizes the packet run, and reads the
// Simple Index Object behind it when there is one.
func (d *Demuxer) parseData(off int64) error {
	b := d.w.Peek(off, dataObjectLen)
	if len(b) < dataObjectLen {
		if err := d.w.Err(); err != nil {
			return err
		}
		return malformed("no Data Object after the header")
	}
	if id := guidAt(b); id != guidData {
		return malformed("no Data Object after the header (found %s)", id)
	}
	d.dataOff = off + dataObjectLen
	end := d.size
	size := le.Uint64(b[16:])
	switch {
	case d.broadcast && (size <= dataObjectLen || size > uint64(d.size-off)):
		// The field is invalid under the flag, so it is a size only where it
		// holds packets inside the file: ffmpeg writing to a pipe leaves the
		// object's own 50 bytes there.
	case size >= dataObjectLen && size <= uint64(d.size-off):
		end = off + int64(size)
	case size != 0:
		// A live capture leaves the size at zero or at a placeholder; either
		// way the packets run to the end of what is there.
		if err := d.warn(off+16, "Data Object declares %d bytes with %d in the file", size, d.size-off); err != nil {
			return err
		}
	}
	whole := int64(0)
	if avail := end - d.dataOff; avail > 0 {
		whole = avail / d.packetLen
		d.packets = whole
		if rem := avail % d.packetLen; rem > 0 && end == d.size {
			// The file ends inside a packet: an interrupted download. The
			// 12-byte end chunk ffmpeg writes behind a piped file reads as
			// such a packet too, and holds no payload its prologue parses.
			d.packets++
			d.tail = rem
		}
	}
	want := le.Uint64(b[40:])
	if d.broadcast {
		want = 0 // invalid under the flag
	}
	if want == 0 {
		// A live capture leaves the Data Object's count at zero; the File
		// Properties Object states the same claim independently.
		want = d.declaredPackets
	}
	if got := uint64(whole); want != 0 && want != got {
		// The one cross-check the container offers on its own body: a file
		// truncated after the header still declares its full packet count.
		if err := d.warn(off+40, "Data Object declares %d packets and holds %d", want, got); err != nil {
			return err
		}
	}
	if end < d.size && d.counter == nil {
		// A counted track lands by its frame counts and never asks the
		// index, so its open does not read the file's tail for one.
		return d.parseIndex(end)
	}
	return nil
}

// payload is one payload of a data packet, normalized: a compressed payload's
// sub-payloads are expanded into an entry each, so reassembly sees one shape.
type payload struct {
	stream  int
	objNum  uint32
	objOff  uint32
	objSize uint32
	presMS  int64
	data    []byte
}

// br is a bounds-checked cursor over one data packet. A read past the end
// leaves ok false and returns zero, so the packet parse checks once at the end
// instead of at every field.
type br struct {
	b  []byte
	p  int
	ok bool
}

func (r *br) take(n int) []byte {
	// Subtraction, not a sum: n comes from the packet and r.p+n wraps
	// negative where int is 32 bits.
	if n < 0 || !r.ok || n > len(r.b)-r.p {
		r.ok = false
		return nil
	}
	s := r.b[r.p : r.p+n]
	r.p += n
	return s
}

func (r *br) u8() byte {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *br) u16() uint16 {
	if b := r.take(2); b != nil {
		return le.Uint16(b)
	}
	return 0
}

func (r *br) u32() uint32 {
	if b := r.take(4); b != nil {
		return le.Uint32(b)
	}
	return 0
}

// vlen reads a field whose width its length type names: absent, byte, word,
// or dword. The encoding is ASF's throughout the packet header.
func (r *br) vlen(t byte) uint32 {
	switch t {
	case 1:
		return uint32(r.u8())
	case 2:
		return uint32(r.u16())
	case 3:
		return r.u32()
	}
	return 0
}

// packetInfo is a data packet's prologue: everything ahead of the payloads.
type packetInfo struct {
	payStart   int
	payEnd     int
	sendMS     int64
	multi      bool
	nPayloads  int
	payLenType byte
	repType    byte
	offType    byte
	numType    byte
}

// parsePrologue reads the error-correction and payload-parsing headers of one
// packet. It reports false for a packet this build cannot address rather than
// erroring, so the caller decides between a warning and a refusal.
// total is the packet's full length, which is not always len(b): the seek
// path reads only the prologue.
func (d *Demuxer) parsePrologue(b []byte, total int) (packetInfo, bool) {
	if len(b) < 2 {
		return packetInfo{}, false
	}
	p := 0
	if b[0]&0x80 != 0 {
		// Opaque error-correction data replaces the payload area wholesale,
		// and a non-zero length type is reserved; neither is readable here.
		if b[0]&0x10 != 0 || (b[0]>>5)&3 != 0 {
			return packetInfo{}, false
		}
		p = 1 + int(b[0]&0x0f)
	}
	r := br{b: b, p: p, ok: true}
	lenFlags := r.u8()
	propFlags := r.u8()
	pktLen := r.vlen((lenFlags >> 5) & 3)
	r.vlen((lenFlags >> 1) & 3) // sequence, which nothing here needs
	padLen := r.vlen((lenFlags >> 3) & 3)
	sendMS := int64(r.u32())
	r.u16() // packet duration: the span of its payloads, not one object's
	info := packetInfo{
		sendMS:    sendMS,
		multi:     lenFlags&0x01 != 0,
		nPayloads: 1,
		repType:   propFlags & 3,
		offType:   (propFlags >> 2) & 3,
		numType:   (propFlags >> 4) & 3,
	}
	// The stream-number length type must be 01: the field is a byte carrying
	// seven bits of stream number and the key-frame flag.
	if (propFlags>>6)&3 != 1 {
		return packetInfo{}, false
	}
	if info.multi {
		pf := r.u8()
		info.nPayloads = int(pf & 0x3f)
		info.payLenType = (pf >> 6) & 3
	}
	if !r.ok {
		return packetInfo{}, false
	}
	// Both lengths are 32-bit fields and int is 32 bits on some builds, so
	// the arithmetic runs in int64 and the result is bounded by the packet
	// before it is narrowed. A padding length near the top of its range would
	// otherwise wrap the subtraction and slip past the guard below into a
	// slice bound past the end of the packet.
	used := int64(total)
	if pktLen != 0 && int64(pktLen) < used {
		used = int64(pktLen)
	}
	end := used - int64(padLen)
	if end < int64(r.p) {
		return packetInfo{}, false
	}
	info.payStart, info.payEnd = r.p, int(end)
	return info, true
}

// reset puts the reader at the start of packet i with nothing in hand.
func (r *reader) reset(i int64) {
	r.cursor = i
	r.pay = r.pay[:0]
	r.payIdx = 0
	r.dropAssembly()
	r.resumeUntil = 0
	if i > 0 {
		r.resumeUntil = i + r.d.objectPackets
	}
	r.gap = false // a seek is its own discontinuity, and the format layer handles it
	r.hole = false
	r.lastPTS = 0
}

// loadPacket parses data packet i into the payload list the fetch loop drains.
// Damage costs the packet, not the stream: the walk moves to the next one.
func (r *reader) loadPacket(i int64) error {
	d := r.d
	r.pay = r.pay[:0]
	r.payIdx = 0
	off := d.packetOff(i)
	r.w.Trim(off)
	want := d.packetBytes(i)
	b := r.w.BytesAt(off, int(want))
	if int64(len(b)) < want {
		if err := r.w.Err(); err != nil {
			return err
		}
		return r.warn(off, "data packet %d is short", i)
	}
	return r.parsePacket(b, i)
}

// packetBytes is how many bytes of data packet i the file holds.
func (d *Demuxer) packetBytes(i int64) int64 {
	if d.tail > 0 && i == d.packets-1 {
		return d.tail
	}
	return d.packetLen
}

// parsePacket parses the bytes of data packet i into the payload list. A
// packet the end of the file cuts gives the payloads whose bytes are all
// present and stops quietly at the cut: a partial payload decodes to wrong
// audio.
func (r *reader) parsePacket(b []byte, i int64) error {
	d := r.d
	off := d.packetOff(i)
	cut := int64(len(b)) < d.packetLen
	info, ok := d.parsePrologue(b, int(d.packetLen))
	if !ok || (!cut && info.payEnd > len(b)) {
		if cut {
			return nil
		}
		return r.warn(off, "data packet %d has an unreadable header", i)
	}
	// A single payload runs to payEnd, so a cut before it fails the take.
	pb := br{b: b[:min(info.payEnd, len(b))], p: info.payStart, ok: true}
	for k := 0; k < info.nPayloads && pb.p < info.payEnd && len(r.pay) < maxPayloads; k++ {
		sn := pb.u8()
		objNum := pb.vlen(info.numType)
		objOff := pb.vlen(info.offType)
		rep := pb.take(int(pb.vlen(info.repType)))
		n := info.payEnd - pb.p
		if info.multi {
			n = int(pb.vlen(info.payLenType))
		}
		data := pb.take(n)
		if !pb.ok {
			if cut {
				return nil
			}
			return r.warn(off, "data packet %d payload %d runs past the packet", i, k)
		}
		if err := r.addPayload(off, int(sn&0x7f), objNum, objOff, rep, data); err != nil {
			return err
		}
	}
	return nil
}

// addPayload normalizes one payload onto the payload list.
func (r *reader) addPayload(off int64, sn int, objNum, objOff uint32, rep, data []byte) error {
	switch {
	case len(rep) == 1:
		// A compressed payload holds a run of length-prefixed sub-payloads,
		// each a whole media object one presentation-time delta after the
		// last; its offset field carries the first one's presentation time
		// rather than an offset.
		delta := int64(rep[0])
		for j := 0; len(data) > 0; j++ {
			if len(r.pay) >= maxPayloads {
				// The one payload form whose entry count grows with the
				// packet rather than with the six-bit count field.
				return r.warn(off, "compressed payload holds more than %d sub-objects", maxPayloads)
			}
			n := int(data[0])
			data = data[1:]
			if n == 0 || n > len(data) {
				return r.warn(off, "compressed payload sub-object of %d bytes with %d left", n, len(data))
			}
			r.pay = append(r.pay, payload{
				stream: sn, objSize: uint32(n), data: data[:n],
				presMS: int64(objOff) + int64(j)*delta,
			})
			data = data[n:]
		}
	case len(rep) >= 8:
		r.pay = append(r.pay, payload{
			stream: sn, objNum: objNum, objOff: objOff,
			objSize: le.Uint32(rep), presMS: int64(le.Uint32(rep[4:])), data: data,
		})
	default:
		return r.warn(off, "payload carries %d bytes of replicated data", len(rep))
	}
	return nil
}

// packetSendTime is packet i's send time in milliseconds, which is its first
// payload's presentation time less the pre-roll. Seeking bisects on it.
func (d *Demuxer) packetSendTime(i int64) (int64, bool) {
	// Read straight from the source rather than through the window. A seek
	// bisects, so its probes are scattered across the file, and each one
	// would pull a fresh 128 KiB chunk in and rebase the window the packet
	// walk is reading through; the prologue is a few dozen bytes.
	n := min(int64(len(d.probe)), d.packetLen)
	if err := container.ReadFull(d.src, d.probe[:n], d.packetOff(i)); err != nil {
		return 0, false
	}
	info, ok := d.parsePrologue(d.probe[:n], int(d.packetLen))
	if !ok {
		return 0, false
	}
	return info.sendMS, true
}

// walkHeaderExtension walks the children of the Header Extension whose body is
// the n bytes at off, by their object headers, for the encryption object that
// lives there and the Metadata and Metadata Library Objects' tags. It spends
// the header walk's budget, and descends exactly one level. The children run
// to the end of the object, whatever its data size field states, as the tag
// library reads them.
func (d *Demuxer) walkHeaderExtension(h headerReader, off, n int64, walked *int) error {
	// Reserved GUID (16), reserved word (2), then the data length and data.
	const prologue = 22
	if n < prologue {
		return nil
	}
	at, end := off+prologue, off+n
	for end-at >= objectHeaderLen {
		if err := d.charge(walked, at); err != nil {
			return err
		}
		head, err := h.at(at, objectHeaderLen, objectHeaderLen)
		if err != nil {
			return err
		}
		id, size := guidAt(head), le.Uint64(head[16:])
		if size < objectHeaderLen || size > uint64(end-at) {
			// What follows, an encryption object included, is out of reach.
			return d.warn(at, "Header Extension child %s declares %d bytes with %d left; the rest is not read", id, size, end-at)
		}
		switch id {
		case guidAdvancedContentEncryption:
			d.encrypted = true
		case guidMetadata, guidMetadataLibrary:
			if err := d.parseMetadataRecords(h, at+objectHeaderLen, int64(size)-objectHeaderLen); err != nil {
				return err
			}
		}
		at += int64(size)
	}
	if at < end {
		return d.warn(at, "%d bytes at the end of the Header Extension are too few for an object", end-at)
	}
	return nil
}

// parseMetadataRecords reads the descriptor records of the Metadata or
// Metadata Library Object whose body is the n bytes at off, as one file-level
// set the way the tag library reads them. Each record is read by its own
// header, and a value too large to be a tag (cover art) is stepped over
// unread. maxMetadataRecords bounds the records walked across the header.
func (d *Demuxer) parseMetadataRecords(h headerReader, off, n int64) error {
	if n < 2 {
		return nil
	}
	cb, err := h.at(off, 2, 2)
	if err != nil {
		return err
	}
	count := int(le.Uint16(cb))
	at, end := off+2, off+n
	for range count {
		if d.records == maxMetadataRecords {
			if !d.recordsCut {
				d.recordsCut = true
				d.note(at, "more than %d metadata records; the rest are not read", maxMetadataRecords)
			}
			d.pairs.blind = true // the library reads them
			return nil
		}
		d.records++
		if end-at < 12 {
			return nil
		}
		head, err := h.at(at, 12, 12)
		if err != nil {
			return err
		}
		nameLen, valType, valLen := int64(le.Uint16(head[4:])), le.Uint16(head[6:]), int64(le.Uint32(head[8:]))
		at += 12
		if nameLen > end-at || valLen > end-at-nameLen {
			return nil
		}
		nb, err := h.at(at, nameLen, nameLen)
		if err != nil {
			return err
		}
		name := utf16Text(nb)
		at += nameLen
		if valLen <= maxTagBytes {
			v, err := h.at(at, valLen, valLen)
			if err != nil {
				return err
			}
			d.addDescriptor(name, valType, v)
		} else if key := descriptorKey(name); pairKeys[key] || foldsOntoPair(name) {
			d.pairs.blind = true // a value only the library reads
		}
		at += valLen
	}
	return nil
}
