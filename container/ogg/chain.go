package ogg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/satmath"
	"github.com/colespringer/waxflow/waxerr"
)

var _ container.Walker = (*Demuxer)(nil)

// maxLinks bounds the links of a chain a track plays.
const maxLinks = 1 << 16

// otherStream is a later link that does not play on as the first link's
// track: another codec, or a format that does not convert to the first
// link's (conforms).
type otherStream struct {
	codec codec.ID
	fmt   audio.Format
	want  container.Track
}

func (e otherStream) Error() string {
	return fmt.Sprintf("a chained stream of %s %v follows, where the track is %s %v", e.codec, e.fmt, e.want.Codec, e.want.Fmt)
}

// chain is a chained file's links (RFC 3533 section 4), which play as one
// track: the first link and every one behind it of its codec, each read
// from its own first packet to its own end (linkAt). A later link of
// another rate or channel count plays converted to the first link's format
// (conforms), placed on the track's timeline by its ratio. A later link's
// front trim comes off its first packets (Packet.Skip), and every link's
// last page, flagged as the end of its stream, states where its audio ends,
// which trims the packets that complete on it (Packet.Padding). A link
// plays where the links before it end, so its length is what a read of it
// delivers.
//
// No open reads past a link's head. A read follows the links as it meets
// them, and the walk (Walk) reads them through once to count them, which a
// seek needs and the track's exact length waits for. Whichever pass meets a
// link or a seam first lists what it finds there.
type chain struct {
	links []link
	// ended says no link plays behind the last of links, walked that every
	// link is counted and the track settled, and restored that a saved link
	// table did that (RestoreIndex). mixed says a pass met a link of another
	// channel count than the first's (MixedWidth).
	ended, walked, restored, mixed bool
	// first is the first link's own track, and track the chain's: the
	// open's until the walk settles it.
	first, track container.Track
	// stated is the length a seek is held to, the walk's, -1 before it.
	stated    int64
	truncated int64
	unplayed  int64  // what the file goes on for behind the last link played
	read      cursor // the read's
	sent      int    // the link the packets delivered so far came from
	// joined is the list playing last built, and seen what it was built of.
	joined []container.JoinedStream
	seen   linksSeen
}

// linksSeen is what a pass changes in the links: how many there are, and the
// last of them.
type linksSeen struct {
	n    int
	last link
}

// link is one link of a chain.
type link struct {
	// start is its first page and end the next link's, or the end of the
	// file; -1 until a pass reaches it.
	start, end int64
	// base is where its first packet's samples go on the track's raw
	// timeline.
	base  int64
	delay int64 // its own front trim, in its own samples
	// samples is what a read of it delivers, -1 until a pass read it whole,
	// and front and back are the trims that read took off its first and
	// last packets. truncated is what its header declares past samples.
	// All four are counts on the track's timeline.
	samples, front, back, truncated int64
	// empty says it plays nothing, and tagged that its comment header holds
	// tags (holdsTags).
	empty, tagged bool
}

// cursor is a pass through the links: the read's, or the walk's.
type cursor struct {
	rd  *Demuxer // the reader of the link it is in
	cur int      // that link
	// pos is where the next packet's samples go on the track's raw
	// timeline, and owed the silence the next packet owes in front of it.
	pos, owed int64
	// whole says the pass entered the link at its first packet, so it
	// counts the link; front and back are the trims it took so far.
	whole       bool
	front, back int64
	// counting says pos counts what the pass delivered from the first
	// packet of the first link, where one that landed in it takes the
	// link's own positions, which damaged FLAC frames may not count.
	counting bool
	live     bool // the read's: it carries the configurations and notes
	// pause says the pass stops at a link's end once the link that holds
	// until is counted, before it opens the next.
	pause bool
	until int64
	// conv places the link the pass is in, where its rate is not the
	// track's. lpos is then where the link's next sample lies on its own
	// timeline, counted from its first behind its front trim, and from
	// where its conversion restarts: the samples in front of it are skipped.
	conv       ratio
	lpos, from int64
}

// errPaused ends a step at a link's end where its pass pauses.
var errPaused = errors.New("ogg: the walk pauses")

// openChain makes d, whose open found a stream beginning behind its first
// link, the first link of a chain. Its length waits for the walk.
func (d *Demuxer) openChain() {
	t := d.track
	t.Samples, t.SamplesExact, t.SamplesAdvisory = -1, false, false
	t.Padding, t.MidPadding, t.MidTrims, t.TrimsUnread, t.Chained = 0, 0, nil, true, 1
	d.chain = &chain{first: d.track, track: t, stated: -1, truncated: d.truncated,
		links: []link{{start: d.start, end: -1, delay: d.track.Delay, samples: -1, empty: d.empty, tagged: d.tagged}},
		read:  cursor{rd: d, whole: true, counting: true, live: true}}
}

// seam is what lies behind a stream's last page, up to the next link.
type seam struct {
	at int64 // the next link's first page, -1 for none
	// junk is the bytes in front of it that are not pages, and orphans the
	// bytes of pages of streams whose first page is missing, the first of
	// them at orphanAt.
	junk, orphans, orphanAt int64
}

// nextLink is what lies behind the stream's end, once a read has reached
// it: where the next link begins, the first page of another stream that
// ended the read or the first first page behind the stream's last page, and
// what is in front of it. It looks once.
func (d *Demuxer) nextLink() (seam, error) {
	if !d.looked {
		s := seam{at: d.stopAt}
		if d.stopAt <= 0 {
			var err error
			if s, err = d.firstPageAfter(d.off); err != nil {
				return seam{at: -1}, err
			}
		}
		d.next, d.looked = s, true
	}
	return d.next, nil
}

// firstPageAfter is what lies from off to the first page at or after it
// that begins a stream: that page, -1 for none or for damage no resync
// reaches past, and the bytes on the way that are not pages or are pages of
// a stream whose first page is missing.
func (d *Demuxer) firstPageAfter(off int64) (seam, error) {
	s, prev := seam{at: -1}, off
	err := d.walkPagesFrom(off, d.src.Size(), true, func(o int64, p *page, resynced bool) bool {
		if resynced {
			s.junk += o - prev
		}
		prev = o + p.size
		switch {
		case p.flags&flagBOS != 0:
			s.at = o
			return false
		case !slices.Contains(d.group, p.serial):
			if s.orphans == 0 {
				s.orphanAt = o
			}
			s.orphans += p.size
		}
		return true
	})
	if waxerr.CodeOf(err) == waxerr.CodeMalformedInput {
		err = nil // no page past the damage: no stream follows
	}
	if s.at < 0 {
		s.junk = 0
	}
	return s, err
}

// seamFound lists what lies between a link's last page and the next link:
// bytes that are not pages, and pages of a stream whose first page is
// missing. Both are damage.
func (d *Demuxer) seamFound(s seam) error {
	if s.junk > 0 {
		if err := d.warn(s.at, "%d bytes in front of this chained stream are not pages, skipped", s.junk); err != nil {
			return err
		}
	}
	if s.orphans > 0 {
		return d.warn(s.orphanAt, "%d bytes of pages of a stream whose first page is missing, passed over", s.orphans)
	}
	return nil
}

// playing is the links that play as container.Joined lists them, at mapping a
// source offset to the file's; nil for fewer than two. It is built again once a
// link is met, counted or ended.
func (c *chain) playing(at func(off int64) int64) []container.JoinedStream {
	seen := linksSeen{len(c.links), c.links[len(c.links)-1]}
	if seen == c.seen {
		return c.joined
	}
	starts := func(raw int64) int64 { return max(raw-c.first.Delay, 0) } // on the track's timeline
	var out []container.JoinedStream
	for i, l := range c.links {
		if l.empty {
			continue
		}
		s := container.JoinedStream{Start: starts(l.base), Samples: -1, End: at(l.end), Unread: l.tagged && len(out) > 0}
		if i > 0 { // the file's first begins with the file, whatever lies there
			s.Offset = at(l.start)
		}
		if i+1 < len(c.links) {
			s.Samples = starts(c.links[i+1].base) - s.Start
		} else if l.samples >= 0 {
			s.Samples = starts(l.base+l.samples) - s.Start
		}
		out = append(out, s)
	}
	if len(out) < 2 {
		out = nil
	}
	c.joined, c.seen = out, seen
	return out
}

// openLink opens the link whose first page is at start as a link behind the
// first, from its first packet, and lists its open's findings where list is
// set: where no pass met it before. It is nil where the track ends in
// front of it, at a stream of another codec, of a format that does not
// convert to the track's, or of one this build does not play, which is
// noted, or at one that does not open, warned of.
func (d *Demuxer) openLink(start int64, list bool) (*Demuxer, error) {
	c := d.chain
	r := linkAt(d.src, d.win, d.log, start, d.src.Size())
	r.want = &c.first
	var err error
	if list {
		err = r.parse()
	} else {
		d.log.Probe(func() { err = r.parse() })
	}
	if err == nil && (r.mapping.codecID() != c.first.Codec || !conforms(r.track.Fmt, c.first.Fmt)) {
		err = otherStream{codec: r.mapping.codecID(), fmt: r.track.Fmt, want: c.first}
	}
	var other otherStream
	switch {
	case err == nil:
		r.opened = true
		return r, nil
	case !list && waxerr.CodeOf(err) != waxerr.CodeSourceUnreadable:
		return nil, nil
	case errors.As(err, &other):
		d.note(start, "%v; the track ends in front of it", other)
		c.unplayed = d.src.Size() - start
	case waxerr.CodeOf(err) == waxerr.CodeUnsupportedFormat:
		d.note(start, "a chained stream this build does not play follows (%v); the track ends in front of it", err)
		c.unplayed = d.src.Size() - start
	case waxerr.CodeOf(err) == waxerr.CodeMalformedInput:
		if werr := d.warn(start, "a chained stream that does not open follows (%v); the track ends in front of it", err); werr != nil {
			return nil, werr
		}
	default:
		return nil, err
	}
	return nil, nil
}

// reopen is a reader of the chain's known link i from its first packet:
// the Demuxer itself for the first, and a fresh open of a later one, whose
// findings were listed when a pass first met it. Its seeks bisect inside
// the link.
func (d *Demuxer) reopen(i int) (*Demuxer, error) {
	l := d.chain.links[i]
	r := d
	if i > 0 {
		var err error
		if r, err = d.openLink(l.start, false); err != nil {
			return nil, err
		}
		if r == nil {
			return nil, waxerr.New(waxerr.CodeInternal, fmt.Sprintf("ogg: the chained stream at offset %d opened once and no longer does", d.log.At(l.start)))
		}
	}
	r.bound = l.end
	return r, nil
}

// step is k's next packet, placed on the track's timeline, the links
// followed as k reaches their ends.
func (d *Demuxer) step(k *cursor, pkt *container.Packet) error {
	for {
		err := k.rd.readLink(pkt)
		if err == nil {
			d.chain.place(k, pkt)
			return nil
		}
		if err != io.EOF {
			return d.failed(k, err)
		}
		if ok, err := d.advance(k); err != nil || !ok {
			if err == nil {
				err = io.EOF
			}
			return err
		}
	}
}

// failed ends the track inside the link k is in, where a read of it failed
// on malformed bytes: warned of, as a link that does not open is, the link
// counted to the failure, and no link behind it played. Another failure, or
// one under Strict, is returned as it is.
func (d *Demuxer) failed(k *cursor, err error) error {
	if waxerr.CodeOf(err) != waxerr.CodeMalformedInput || d.log.Strict() {
		return err
	}
	if werr := d.warn(k.rd.page.off, "the chained stream fails here (%v); the track ends with it", err); werr != nil {
		return werr
	}
	if err := d.closeLink(k); err != nil {
		return err
	}
	c := d.chain
	if l := &c.links[k.cur]; l.end < 0 {
		// A seek bisects in front of the packet that failed, whose pages
		// place nothing.
		l.end = k.rd.off
		if k.rd.pktPage > l.start {
			l.end = k.rd.pktPage
		}
	}
	c.ended = true
	d.settle()
	return io.EOF
}

// closeLink takes in what k delivered of the link it is in, which has ended
// for it: where k read all of it, that is the link's count.
func (d *Demuxer) closeLink(k *cursor) error {
	l := &d.chain.links[k.cur]
	if k.cur == 0 && k.pos < l.delay {
		// The first link ended short of the front trim the reader takes
		// off the track, which silence pays rather than the next link.
		k.owed = l.delay - k.pos
	}
	if !k.whole || l.samples >= 0 {
		return nil
	}
	l.samples, l.front, l.back = k.pos+k.owed-l.base, k.front, k.back
	if k.conv.on() {
		// Its trims took its own samples.
		l.front, l.back = k.conv.count(k.front), k.conv.count(k.back)
	}
	return d.counted(l, k.rd)
}

// advance moves k from the end of the link it is in to the next: it counts
// the link where k read all of it, finds where the next begins, and opens
// that one from its first packet. It reports false at the end of the track.
func (d *Demuxer) advance(k *cursor) (bool, error) {
	c := d.chain
	if err := d.closeLink(k); err != nil {
		return false, err
	}
	l := &c.links[k.cur]
	if l.end < 0 {
		s, err := k.rd.nextLink()
		if err != nil {
			return false, err
		}
		if err := d.seamFound(s); err != nil {
			return false, err
		}
		if s.at < 0 {
			s.at = d.src.Size()
		}
		l.end = s.at
	}
	paused := k.pause && c.holds(k.until)
	var r *Demuxer
	switch {
	case k.cur+1 < len(c.links) && paused:
		return false, errPaused
	case k.cur+1 < len(c.links):
		var err error
		if r, err = d.reopen(k.cur + 1); err != nil {
			return false, err
		}
		if b := c.links[k.cur+1].base; !k.whole {
			// A pass that landed in the link goes on where the walk placed
			// the next: what it falls short of is silence, and what it ran
			// past is off its count.
			if b >= k.pos {
				k.owed = b - k.pos
			} else {
				k.pos, k.owed = b, 0
			}
		}
	case c.ended || l.end >= d.src.Size():
		c.ended = true
		d.settle()
		return false, nil
	case len(c.links) == maxLinks:
		c.ended = true
		d.note(l.end, "more than %d chained streams; the rest are not played", maxLinks)
		d.settle()
		return false, nil
	case paused:
		return false, errPaused
	default:
		var err error
		if r, err = d.openLink(l.end, true); err != nil {
			return false, err
		}
		if r == nil {
			c.ended = true
			d.settle()
			return false, nil
		}
		c.links = append(c.links, link{start: l.end, end: -1, base: k.pos + k.owed, delay: r.track.Delay, samples: -1, empty: r.empty, tagged: r.tagged})
	}
	k.rd, k.cur, k.whole, k.front, k.back = r, k.cur+1, true, 0, 0
	k.conv, k.lpos, k.from = ratioOf(r.track.Fmt.Rate, c.first.Fmt.Rate), 0, 0
	c.mixed = c.mixed || r.track.Fmt.Channels != c.first.Fmt.Channels
	return true, nil
}

// counted takes in what a whole read of link l, read by rd, delivered: a
// FLAC link whose STREAMINFO declares more than that is cut short, damage
// counted truncated as a lone stream's shortfall is (flac.Settle). A FLAC
// link plays at the track's rate (conforms), so its count is its own.
func (d *Demuxer) counted(l *link, rd *Demuxer) error {
	fm, ok := rd.mapping.(*flacMapping)
	if !ok || l.samples < 0 {
		return nil
	}
	st, err := flac.Settle(fm.codecConfig, fm.origin, l.samples)
	if err != nil || st.Damage == "" {
		return nil
	}
	l.truncated = st.Truncated
	return d.warn(l.start, "the chained stream here holds less than it declares: %s", st.Damage)
}

// place puts a packet of the link k is in on the track's timeline. A later
// link's positions follow the links before it, and its front trim comes off
// its first packets; a packet completing on its link's last page is trimmed
// to where that page says the link's audio ends. The first link keeps its
// own positions, its front trim the reader's to take (Track.Delay).
func (c *chain) place(k *cursor, pkt *container.Packet) {
	i, rd := k.cur, k.rd
	p, dur := pkt.PTS, pkt.Dur
	var skip, pad int64
	if i > 0 {
		skip = min(max(c.links[i].delay-p, 0), dur)
	}
	if pg := &rd.page; pg.flags&flagEOS != 0 && pg.off != rd.disowned && !rd.mapping.selfTiming() {
		if end := rd.raw(pg.granule); end >= 0 {
			pad = min(max(p+dur-end, 0), dur)
		}
	}
	k.front, k.back = k.front+skip, k.back+min(pad, dur-skip)
	if skip > 0 && skip+pad >= dur {
		skip, pad = 0, dur // trimmed whole
	}
	switch {
	case k.conv.on():
		c.placeConverted(k, pkt, skip, pad)
	case i == 0 && !k.counting:
		k.pos = p - pkt.Lost
	case i == 0:
		pkt.PTS = k.pos + pkt.Lost
	default:
		pkt.Lost += k.owed
		pkt.PTS = k.pos + pkt.Lost
		if k.owed > 0 {
			pkt.Discont, k.owed = true, 0
		}
	}
	if !k.conv.on() {
		k.pos += pkt.Lost + dur - skip - pad
		pkt.Skip, pkt.Padding = skip, pad
	}
	if k.live && i != c.sent {
		pkt.Config, c.sent = rd.track.CodecConfig, i
	}
}

// placeConverted places a packet of a link that converts its rate (ratio):
// a Vorbis link, whose packets lose none of its own samples (Packet.Lost).
// Its duration and trims stay its own samples, which the reader takes off
// before the conversion, and its position is where the conversion puts the
// first sample it delivers on the track's timeline. Samples in front of
// where the conversion restarts are skipped with its front trim, and what
// lies between where the samples in front of the link end and where its own
// land is silence it owes.
func (c *chain) placeConverted(k *cursor, pkt *container.Packet, skip, pad int64) {
	r, base, dur := k.conv, c.links[k.cur].base, pkt.Dur
	n := dur - skip - pad
	drop := min(max(k.from-k.lpos, 0), n)
	first := max(k.lpos+drop, k.from)
	k.lpos += n
	at := satmath.Add(base, r.track(first))
	pkt.PTS, pkt.Lost = at, max(at-k.pos, 0)
	if pkt.Lost > 0 {
		pkt.Discont = true
	}
	k.pos, k.owed = satmath.Add(base, r.track(max(k.lpos, k.from))), 0
	if skip += drop; skip > 0 && skip+pad >= dur {
		skip, pad = 0, dur
	}
	pkt.Skip, pkt.Padding = skip, pad
}

// settle puts the count on the track once a pass that reached the end
// leaves every link counted: its length exact, the last link's end trim the
// track's, the trims at the seams in MidPadding, the links behind the first
// in Chained, and whether their widths differ in LinkWidthsDiffer. A read to
// the end settles it as the walk does.
func (d *Demuxer) settle() {
	c := d.chain
	var mid int64
	for i, l := range c.links {
		if l.samples < 0 {
			return
		}
		if i > 0 {
			mid += l.front
		}
		if i < len(c.links)-1 {
			mid += l.back
		}
	}
	last := c.links[len(c.links)-1]
	t := c.first
	t.Samples = last.base + last.samples - t.Delay
	t.SamplesExact, t.SamplesAdvisory, t.TrimsUnread = true, false, false
	t.Padding, t.MidPadding, t.MidTrims, t.Chained = last.back, mid, nil, len(c.links)-1
	t.LinkWidthsDiffer, t.LinkWidthsKnown = c.mixed, true
	c.truncated = 0
	for _, l := range c.links {
		c.truncated += l.truncated
	}
	c.track, c.stated, c.walked = t, t.Samples, true
	// A seek bisects inside the first link, held to the chain's length.
	d.bound = c.links[0].end
}

// Walk implements container.Walker. For a chain the open found, it reads
// the file's links through once, as a read does, counting what each
// delivers, and settles the track: its length exact, and the links a seek
// lands in. Damage inside a link is warned of where the walk meets it, as a
// read warns of it, so Strict refuses it here. A context that ends pauses
// the walk, which the next Walk resumes where it stopped. An open that read
// one stream owes no walk.
func (d *Demuxer) Walk(ctx context.Context) error {
	if d.chain == nil {
		return nil
	}
	return d.walk(ctx, -1)
}

// walk is Walk, which with target at 0 or past pauses once the link that
// holds that sample is counted: a seek's walk.
func (d *Demuxer) walk(ctx context.Context, target int64) error {
	if c := d.chain; c.walked || target >= 0 && c.holds(target) {
		return nil
	}
	if d.walkErr != nil {
		return d.walkErr
	}
	k := d.walker
	if k == nil {
		// The first link opened again, as the open opened it.
		r := linkAt(d.src, d.win, d.log, d.start, d.src.Size())
		r.walking = true
		var err error
		d.log.Probe(func() { err = r.parse() })
		if err != nil {
			return err
		}
		r.opened = true
		k = &cursor{rd: r, whole: true, counting: true}
		d.walker = k
	}
	defer func() {
		// What the walk found is no damage between the read's packets.
		d.lostAt = d.log.DamageCount()
		d.chain.read.rd.lostAt = d.lostAt
	}()
	k.pause, k.until = target >= 0, target
	var pkt container.Packet
	for target < 0 || !d.chain.holds(target) {
		if err := container.WalkCanceled(ctx, "ogg: "); err != nil {
			return err
		}
		err := d.step(k, &pkt)
		if err == errPaused {
			return nil
		}
		if err == io.EOF {
			d.walker = nil
			return nil
		}
		if err != nil {
			if waxerr.CodeOf(err) != waxerr.CodeSourceUnreadable {
				d.walkErr = err
			}
			return err
		}
	}
	return nil
}

// holds reports whether the link that holds sample, on the track's raw
// timeline, is counted: a seek can land there. Past the end that is every
// link.
func (c *chain) holds(sample int64) bool {
	if c.walked {
		return true
	}
	i := max(sort.Search(len(c.links), func(i int) bool { return c.links[i].base > sample })-1, 0)
	l := c.links[i]
	return l.samples >= 0 && l.end >= 0 && l.base+l.samples > sample
}

// Walked implements container.Walker: true for an open that read one
// stream, which owes no walk.
func (d *Demuxer) Walked() bool {
	return d.chain == nil || d.chain.walked
}

// MixedWidth reports whether a read or the walk has met a link of another
// channel count than the first's, which plays converted to the first link's
// width: the track's samples then come from several widths, which a
// conversion of its own width would fold or place again (format.MixedWidth).
// A restored link table says what the walk that saved it met.
func (d *Demuxer) MixedWidth() bool {
	return d.chain != nil && d.chain.mixed
}

// seekChain is SeekSample through the links of a chain, walked first as far
// as the link that holds sample: that link lands on it on its own timeline,
// from its own headers. A seek canceled on the way leaves the read where it
// stood.
func (d *Demuxer) seekChain(ctx context.Context, sample int64) (int64, error) {
	if err := d.walk(ctx, sample); err != nil {
		return 0, err
	}
	c := d.chain
	if end := c.track.Delay + c.stated; c.walked && c.stated > 0 && sample >= end {
		sample = end - 1
	}
	// The last link that starts at or before sample and holds any.
	i := max(sort.Search(len(c.links), func(i int) bool { return c.links[i].base > sample })-1, 0)
	for i > 0 && c.links[i].samples == 0 {
		i--
	}
	l, rd := c.links[i], c.read.rd
	if i != c.read.cur {
		var err error
		if rd, err = d.reopen(i); err != nil {
			return 0, err
		}
	}
	rd.bound = l.end
	if f := rd.track.Fmt; i > 0 && f != c.first.Fmt {
		return d.seekConverted(ctx, rd, i, sample, ratioOf(f.Rate, c.first.Fmt.Rate))
	}
	own := sample
	if i > 0 {
		own = sample - l.base + l.delay
	}
	landed, err := rd.seekLink(ctx, own)
	if err != nil {
		return 0, err
	}
	if i > 0 {
		landed = l.base + max(landed-l.delay, 0)
	}
	c.read = cursor{rd: rd, cur: i, pos: landed, live: true}
	return landed, nil
}

// seekConverted is seekChain landing in link i, read by rd, whose format
// converts to the track's. The link lands on its own timeline a run-up
// ahead of the target (runUp), so the conversion that restarts there
// delivers from the target on what a read from the link's start delivers.
// A link of another rate (ratio) restarts on a multiple of r.m, where its
// samples in front of it are skipped. The landing is reported on the
// track's timeline.
func (d *Demuxer) seekConverted(ctx context.Context, rd *Demuxer, i int, sample int64, r ratio) (int64, error) {
	c := d.chain
	l := c.links[i]
	ahead, err := runUp(rd.track.Fmt, c.first.Fmt)
	if err != nil {
		return 0, err
	}
	local := sample - l.base
	if r.on() {
		local = r.own(local)
	}
	from := max(local-ahead, 0)
	if r.on() {
		from = r.down(from)
	}
	landed, err := rd.seekLink(ctx, satmath.Add(from, l.delay))
	if err != nil {
		return 0, err
	}
	q := max(landed-l.delay, 0)
	at := satmath.Add(l.base, q)
	if r.on() {
		from = r.up(q)
		at = satmath.Add(l.base, r.track(from))
	}
	c.read = cursor{rd: rd, cur: i, pos: at, live: true, conv: r, lpos: q, from: from}
	return at, nil
}
