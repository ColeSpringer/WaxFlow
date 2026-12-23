package format

import (
	"bytes"
	"fmt"
	"io"
	"slices"

	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/waxerr"
)

// The leading ID3v2 tags a source opens with, resolved by the tag library's
// rules within resolve's bounded open: a tag ends where it declares when its
// frames and padding reach that far; a stream inside a size they do not reach
// ends the tag there, reported as damage, so a wrong size costs no audio.
// Not ported: looking past 64 KiB of a size, 1 MiB of padding or the window
// for units a copy repeats, and ranking two readings of v2.4 sizes. A whole
// stream, joined to another or to itself, is never passed over as a copy of a
// head within the search's window; a longer one is not looked at.

// Bounds of a run of units ahead of a stream that is a stale copy of its head,
// the library's own: no more than staleUnits whole units cut short by the
// stream, and no more than repeatCap bytes, or a run the stream holds again
// once right behind it. maxUnits bounds the units walked from one start.
const (
	repeatCap  = startScan / 4
	staleUnits = 2
	maxUnits   = 256
	// markerLen is how many bytes open every stream of a marked format, a
	// copy of one's head among them.
	markerLen = 4
	// maxCopies bounds the copies of a head stepped past.
	maxCopies = 4
	// maxFrameLen is the longest MPEG or ADTS frame: ADTS's 13-bit length.
	maxFrameLen = 8191
	// openWindow is how much is read to tell what opens at a position: every
	// start but a large Ogg page confirms within it, and it holds the sniff's
	// head. A tag is read through one at its start and one at its declared
	// end.
	openWindow = 16 << 10
	// paddingRead is what the walks of a chain of tags read on into their
	// padding together, past where each tells whether it reaches the
	// declared end: what the walk of one tag may read.
	paddingRead = 1 << 20
)

// chain is the run of leading tags resolveChain resolved: where the stream
// is looked for, and the damage met on the way, one warning for each tag
// whose declared size was not believed. front is what the first tag that says
// something of the recording says (id3.Tag.Says).
type chain struct {
	end   int64
	lead  []container.Warning
	front map[string][]string
}

// resolveChain resolves the leading ID3v2 tags of src, up to maxLeadingTags
// of them chained, src's first bytes being head. Each tag is read through an
// openWindow at its start and one at its declared end, from id3.StopLen ahead
// of a footer there, which serve what resolving a tag of a true size asks of
// its bytes: its frames, the last of its padding and what opens behind it
// (headCache). The walks share paddingRead for reading on into padding. The
// cache is returned for the sniff behind the tags.
func resolveChain(src container.Source, head []byte) (chain, *headCache, error) {
	cache := &headCache{src: src, wins: [2]heldWindow{{buf: head}}, padding: paddingRead}
	var c chain
	for range maxLeadingTags {
		hdr, err := readAt(cache, c.end, 10)
		if err != nil {
			return chain{}, nil, err
		}
		declared := id3.Size(hdr)
		if declared == 0 {
			break
		}
		if err := cache.hold(c.end, openWindow); err != nil {
			return chain{}, nil, err
		}
		if end := c.end + declared; end < src.Size() {
			at := max(c.end, end-id3.StopLen-10)
			if err := cache.hold(at, end-at+openWindow); err != nil {
				return chain{}, nil, err
			}
		}
		r, err := resolveTag(cache, c.end)
		if err != nil {
			return chain{}, nil, err
		}
		if r.next == c.end {
			break
		}
		if r.warn != nil {
			c.lead = append(c.lead, *r.warn)
		}
		if c.end = r.next; c.front == nil {
			c.front = r.says
		}
		if r.stream {
			break
		}
	}
	return c, cache, nil
}

// headCache is a source that serves a read from one of the two windows it
// holds where that holds all of it, and passes any other to src. Its padding
// is the budget the ID3v2 walks of it share for reading on into padding.
type headCache struct {
	src     container.Source
	wins    [2]heldWindow // the later held first
	padding int64
}

// heldWindow is buf, read at off.
type heldWindow struct {
	off int64
	buf []byte
}

func (c *headCache) ReadAt(p []byte, off int64) (int, error) {
	for _, w := range c.wins {
		if off >= w.off && off+int64(len(p)) <= w.off+int64(len(w.buf)) {
			return copy(p, w.buf[off-w.off:]), nil
		}
	}
	return c.src.ReadAt(p, off)
}

func (c *headCache) Size() int64 { return c.src.Size() }

func (c *headCache) PaddingBudget() *int64 { return &c.padding }

// hold makes a window hold the n bytes at off, fewer where src ends, reading
// only what it lacks where a window holds their start. It takes the place of
// the window held the earlier.
func (c *headCache) hold(off, n int64) error {
	n = max(min(n, c.src.Size()-off), 0)
	if n == 0 || c.held(off, n) != nil {
		return nil
	}
	from, kept := off, []byte(nil)
	for _, w := range c.wins {
		if end := w.off + int64(len(w.buf)); off >= w.off && off < end {
			from, kept = end, w.buf[off-w.off:]
			break
		}
	}
	b, err := readAt(c.src, from, off+n-from)
	if err != nil {
		return err
	}
	if kept != nil {
		b = append(kept[:len(kept):len(kept)], b...)
	}
	c.wins[1], c.wins[0] = c.wins[0], heldWindow{off, b}
	return nil
}

// held is the n bytes at off, fewer where src ends, nil where no window
// holds them or there are none.
func (c *headCache) held(off, n int64) []byte {
	n = max(min(n, c.src.Size()-off), 0)
	for _, w := range c.wins {
		if n > 0 && off >= w.off && off+n <= w.off+int64(len(w.buf)) {
			return w.buf[off-w.off : off-w.off+n]
		}
	}
	return nil
}

// pastChainEnd is where the chain ended when each tag was taken at its
// declared size while that fit: the end a file whose sizes are in doubt
// falls back on.
func pastChainEnd(src container.Source) (int64, error) {
	base, size := int64(0), src.Size()
	for range maxLeadingTags {
		hdr, err := readAt(src, base, 10)
		if err != nil {
			return 0, err
		}
		skip := id3.Size(hdr)
		if skip <= 0 || skip >= size-base {
			break
		}
		base += skip
	}
	return base, nil
}

// tagEnd is where resolveTag left one tag: where the chain goes on, the
// tag's own offset where none starts there, whether that is a stream found
// inside what the tag declares, the declared size as damage where it was not
// believed, and what the tag says of the recording.
type tagEnd struct {
	next   int64
	stream bool
	warn   *container.Warning
	says   map[string][]string
}

// resolveTag resolves the tag at off. A size that fits is believed where the
// frames and padding reach it (by the first reading, or by the second or with
// none where something opens there), but not through padding behind a frame
// that ran on into a stream, nothing opening there (ranOnIntoAStream). A size
// not believed keeps the stream at its end unless a whole stream, or a run of
// that format's units that is no stale copy of its head, starts inside it
// (ahead). Otherwise a stream found inside the size ends the tag there
// (streamIn), and none believes the size or, past the source's end, leaves
// the tag its header. Only formats with a FindStart count at a position; a
// stream of another behind the frames is taken where nothing else is found.
func resolveTag(src container.Source, off int64) (r tagEnd, err error) {
	size := src.Size()
	t, ok, err := id3.Walk(src, off, size, stopsWalk)
	defer func() { r.says = t.Says }()
	if err != nil {
		return tagEnd{}, unreadable(err)
	}
	if !ok {
		return tagEnd{next: off}, nil
	}
	end := t.Declared
	lo := t.Body
	for i, r := range t.Readings {
		if i == 0 || r.Last < lo {
			lo = max(r.Last, t.Body)
		}
	}
	if end < size {
		var at *opener
		openerAtEnd := func() (opener, error) {
			if at == nil {
				o, err := openerAt(src, end)
				if err != nil {
					return opener{}, err
				}
				at = &o
			}
			return *at, nil
		}
		// What opens at the declared end is asked first: its window serves
		// the sniff there, and the guard's read is spent only where nothing
		// opens.
		reached := slices.IndexFunc(t.Readings, func(r id3.Reading) bool { return r.End >= end })
		believed := false
		if reached >= 0 || len(t.Readings) == 0 {
			o, err := openerAtEnd()
			if err != nil {
				return tagEnd{}, err
			}
			believed = o.ok()
			if !believed && reached == 0 {
				ran, err := ranOnIntoAStream(src, t, t.Readings[0])
				if err != nil {
					return tagEnd{}, err
				}
				believed = !ran
			}
		}
		if believed {
			return tagEnd{next: end}, nil
		}
		o, err := openerAtEnd()
		if err != nil {
			return tagEnd{}, err
		}
		if o.ok() {
			k, err := ahead(src, o, t, lo, end)
			if err != nil || k == end {
				return tagEnd{next: end}, err
			}
			return found(t, size, k, false), nil
		}
	}
	k, o, ok, err := streamIn(src, t, lo, min(end, size))
	switch {
	case err != nil:
		return tagEnd{}, err
	case ok:
		return found(t, size, k, o.tag), nil
	case end < size:
		return tagEnd{next: end}, nil
	}
	w := container.Warning{Offset: off, Kind: container.Damage, Msg: fmt.Sprintf(
		"leading ID3v2 tag declares %d bytes%s, and no stream starts in them, so the tag is its header",
		end-off, pastTheEnd(end, size, off))}
	return tagEnd{next: off + 10, warn: &w}, nil
}

// pastTheEnd words a declared end at or past the end of the file, for the
// tag at off.
func pastTheEnd(end, size, off int64) string {
	switch {
	case end > size:
		return fmt.Sprintf(", past the %d the file holds", size-off)
	case end == size:
		return ", all the file holds"
	}
	return ""
}

// found is the tag t resolved short of its declared size, a stream or, with
// tag, another tag starting at k inside it.
func found(t id3.Tag, size, k int64, tag bool) tagEnd {
	// The tag ends where the frames and padding of a reading do short of k,
	// or its frames do, else where the first frame nothing bears out begins,
	// behind one at least, else with its header.
	m := int64(-1)
	for _, r := range t.Readings {
		for _, e := range []int64{r.End, r.Frames} {
			if e <= k {
				m = max(m, e)
			}
		}
	}
	if m < 0 {
		m = t.Off + 10
		if len(t.Readings) > 0 && t.Readings[0].Last > t.Body && t.Readings[0].Last <= k {
			m = t.Readings[0].Last
		}
	}
	msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes%s", t.Declared-t.Off, pastTheEnd(t.Declared, size, t.Off))
	what := "the stream"
	if tag {
		what = "another tag"
	}
	msg += fmt.Sprintf("; its frames and padding take %d, and %s starts %d bytes in", m-t.Off, what, k-t.Off)
	return tagEnd{next: k, stream: !tag, warn: &container.Warning{Offset: t.Off, Kind: container.Damage, Msg: msg}}
}

// opener is what opens at a position: another tag, or a driver's stream.
type opener struct {
	tag bool
	d   *driver
}

func (o opener) ok() bool { return o.tag || o.d != nil }

// openerAt reports what opens at pos in src: a tag, or a stream of a format
// a leading ID3v2 tag sits ahead of. It reads openWindow, and startConfirm
// where a sniff matches that window and its start does not confirm in it.
func openerAt(src container.Source, pos int64) (opener, error) {
	if c, ok := src.(*headCache); ok {
		if err := c.hold(pos, openWindow); err != nil {
			return opener{}, err
		}
	}
	win, err := readAt(src, pos, openWindow)
	if err != nil || len(win) == 0 {
		return opener{}, err
	}
	if id3.Size(win) > 0 {
		return opener{tag: true}, nil
	}
	d := startsAt(win)
	if d == nil && len(win) == openWindow && slices.ContainsFunc(drivers, func(x driver) bool { return x.opens != nil && !x.loose && x.match(win) }) {
		if win, err = readAt(src, pos, startConfirm); err != nil {
			return opener{}, err
		}
		d = startsAt(win)
	}
	return opener{d: d}, nil
}

// startsAt returns the driver whose stream win opens with, as its own
// structure confirms that (opens), of the formats a leading ID3v2 tag sits
// ahead of, where it begins a stream. nil for none.
func startsAt(win []byte) *driver {
	for i := range drivers {
		d := &drivers[i]
		if d.opens == nil || !d.loose && !d.match(win) {
			continue
		}
		if d.opens(win) && (d.begins == nil || d.begins(win)) {
			return d
		}
	}
	return nil
}

// sniffedAt returns the driver of a format no leading ID3v2 tag sits ahead
// of whose sniff matches win, nil for none.
func sniffedAt(win []byte) *driver {
	for i := range drivers {
		if d := &drivers[i]; d.start == nil && !d.loose && d.match(win) {
			return d
		}
	}
	return nil
}

// stopsWalk reports whether a stream opens at b, where the ID3v2 walk meets
// a frame header or ends padding at a declared end: some magics are valid
// frame IDs. A loose sniff is asked only at a sync byte, which opens no frame
// header. It is asked at every frame header, so it reads one unit (opens).
func stopsWalk(b []byte) bool {
	for i := range drivers {
		d := &drivers[i]
		switch {
		case d.loose:
			if len(b) == 0 || b[0] != 0xFF {
				continue
			}
		case !d.match(b):
			continue
		case d.opens == nil:
			return true
		}
		if d.opens(b) {
			return true
		}
	}
	return false
}

// ranOnIntoAStream reports whether the reading r of the tag t reaches the
// declared size through padding that begins behind a frame whose body holds
// a stream's marker or checksummed start: a frame whose size ran on into the
// stream behind the tag, and on through that stream's own zeros. MPEG and
// ADTS frames are no such evidence, since a tag's frame may hold some. The
// start is looked for in the body's last id3.StopLen bytes, where a
// frame that ran on holds the stream it ran into, confirmed from as many
// bytes behind it.
func ranOnIntoAStream(src container.Source, t id3.Tag, r id3.Reading) (bool, error) {
	body := r.Final + t.FrameHeaderLen()
	if r.Final < 0 || r.Frames >= t.Declared || body >= r.Frames {
		return false, nil
	}
	from := max(body, r.Frames-id3.StopLen)
	b, err := readAt(src, from, r.Frames-from+id3.StopLen)
	if err != nil {
		return false, err
	}
	for i := range drivers {
		d := &drivers[i]
		if d.start == nil || d.chain != nil {
			continue
		}
		if at, ok := d.start(b); ok && int64(at) < r.Frames-from {
			return true, nil
		}
	}
	return false, nil
}

// ahead returns where the stream is for the tag t whose declared size, not
// believed, ends where o opens: there, unless a stream of that format starts
// inside the size that is whole up to where the next of its format or the
// declared end opens (wholeAhead), or that is a run of units and no stale
// copy of the stream's head, when it is where that one starts. Behind stale
// copies of its head that open with its metadata frame (metaAgain), the
// stream starts where they end inside the size, and at the declared end past
// it. It is looked for within startScan from lo on, and from where a
// reading's padding ends past that. A start of any other format inside the
// size is no stream, since the declared end holds one.
func ahead(src container.Source, o opener, t id3.Tag, lo, end int64) (int64, error) {
	if o.tag || o.d.start == nil {
		return end, nil
	}
	from := []int64{lo}
	for _, r := range t.Readings {
		if r.End >= lo+startScan && r.End < end && (len(from) == 1 || r.End < from[1]) {
			from = append(from[:1], r.End)
		}
	}
	for _, at := range from {
		win, err := readAt(src, at, startScan+startConfirm)
		if err != nil {
			return 0, err
		}
		if k, ok := wholeAhead(o.d, win, end-at); ok {
			return at + k, nil
		}
		if o.d.units == nil {
			continue
		}
		s, ok := o.d.start(win)
		if !ok || s >= startScan || at+int64(s) >= end {
			continue
		}
		k := at + int64(s)
		b, err := readAt(src, k, startScan+startConfirm)
		if err != nil {
			return 0, err
		}
		if m := metaAgain(o.d, b); m > 0 {
			return min(k+m, end), nil
		}
		if staleAhead(o.d, b, end-k) {
			return end, nil
		}
		return k, nil
	}
	return end, nil
}

// staleAhead reports whether the run of d's units at the start of b, ahead of
// a stream of d's that starts s bytes in, is no stream of its own: units that
// land on it and copy its head or units it holds further in, units of another
// configuration that stop where it starts, units the stream starts inside of
// that are a stale copy of its head, a copy of its head cut short
// (headCopied, cutHead), copies of its metadata frame (pastMeta), or a run
// that breaks short of it. A run that goes on as far as b shows is the
// stream, and so is one that lands on it whole, the stream joined to itself
// (joinedToItself), or one whole by its metadata frame (wholeMeta).
func staleAhead(d *driver, b []byte, s int64) bool {
	if wholeMeta(d, b) {
		return false
	}
	if p := pastMeta(d, b); p > 0 && p == s {
		return true
	}
	ends := unitEnds(d, b, maxUnits)
	w, whole := before(ends, s)
	switch {
	case whole == s && w == len(ends) && !ranOut(d, b, ends):
		return true
	case whole == s:
		further, _ := furtherIn(b, ends)
		return copied(b, ends[:w], s) && !joinedToItself(d, b, ends, s, false) || further == s || headCopied(b, ends, s, true)
	case w < len(ends):
		return staleCut(w, whole, s) && s < int64(len(b)) && runsPast(d, b[s:], ends[w]-s) || copied(b, ends[:w], s) ||
			headCopied(b, ends, s, true) || cutHead(b, s)
	}
	return !ranOut(d, b, ends) || headCopied(b, ends, s, true) || len(ends) == maxUnits && cutAt(d, b, ends[len(ends)-1], s) && cutHead(b, s)
}

// laterStart returns where a stream of d's starts behind a run of its units at
// the start of b, ending at ends, that is no whole stream (wholeMeta), nor one
// joined to itself (joinedToItself), and a stale copy of its head: the last of
// the metadata frames it opens with (pastMeta); the end of copies that open
// with one (metaAgain); the first start the run copies the head of and parts
// from short of it (headCopied); the first start that is none of the run's
// units, inside the run or past where it breaks, as staleAhead tells a copy;
// the end of its first units where the stream repeats them right behind; a run
// of units of another configuration where the run breaks, within repeatCap; or
// the stream the run copies units of from further in. 0 for none.
func laterStart(d *driver, b []byte, ends []int64) int64 {
	if len(ends) == 0 {
		// No unit of d's parses at the start: a damaged one d's start leads
		// into the stream from, the stream's own.
		return 0
	}
	if wholeMeta(d, b) {
		return 0
	}
	if p := pastMeta(d, b); p > 0 {
		return p
	}
	if m := metaAgain(d, b); m > 0 {
		return m
	}
	reach := int64(repeatCap)
	if len(ends) > 0 {
		reach = max(reach, ends[min(staleUnits, len(ends))-1]+repeatCap)
	}
	reach = min(reach, int64(len(b)))
	for from := int64(1); from < reach; {
		at, ok := d.start(b[from:min(int64(len(b)), reach+startConfirm)])
		if !ok || from+int64(at) >= reach {
			break
		}
		s := from + int64(at)
		if d.begins != nil && !d.begins(b[s:]) {
			from = s + 1
			continue
		}
		if headCopied(b, ends, s, false) {
			return s
		}
		if _, isEnd := slices.BinarySearch(ends, s); !isEnd {
			w, whole := before(ends, s)
			// A run that ends short of s and recurs whole from s on is a
			// stream joined to itself, no run cut short.
			cut := w == len(ends) && !joinedToItself(d, b, ends, s, true) || w < len(ends) && runsPast(d, b[s:], ends[w]-s)
			if (staleCut(w, whole, s) && cut || copied(b, ends[:w], s) && !joinedToItself(d, b, ends, s, false)) && !isWhole(d, b[:s]) {
				return s
			}
			break
		}
		from = s + 1
	}
	for m := 3; m <= len(ends) && ends[m-1] <= repeatCap; m++ {
		if copied(b, ends[:m], ends[m-1]) && !isWhole(d, b[:ends[m-1]]) && !joinedToItself(d, b, ends, ends[m-1], false) {
			return ends[m-1]
		}
	}
	if n := len(ends); n > 0 && !ranOut(d, b, ends) {
		if e := ends[n-1]; e <= repeatCap && !isWhole(d, b[:e]) {
			if d.opens(b[e:]) && len(unitEnds(d, b[e:], 2)) == 2 {
				return e
			}
		}
	}
	if s, again := furtherIn(b, ends); s > 0 && !isWhole(d, b[:s]) && !joinedToItself(d, b, ends, again, false) {
		return s
	}
	return 0
}

// cutAt reports whether units of d's that follow one another from at, short
// of s, run on past s: one of them is cut where a stream s bytes into b
// starts. It walks no more than maxUnits of them.
func cutAt(d *driver, b []byte, at, s int64) bool {
	for range maxUnits {
		if at >= s {
			break
		}
		frames, n := d.units(b[at:], 1)
		if frames != 1 || n <= 0 {
			return false
		}
		at += int64(n)
	}
	return at > s
}

// cutHead reports whether the bytes of b up to s, a run of units one of which
// the stream s bytes in starts inside, are that stream's own as far as b
// shows: a copy of its head cut short, stale however long it runs.
func cutHead(b []byte, s int64) bool {
	n := min(s, int64(len(b))-s)
	return n > 0 && bytes.Equal(b[:n], b[s:s+n])
}

// pastMeta returns where the last of the metadata frames that open b, each
// right behind the one ahead, begins: a metadata frame holds no audio, so
// one with another right behind it describes no stream of its own, as a
// copy of a stream's own that a tagger left ahead of it does not. 0 where
// fewer than two open b.
func pastMeta(d *driver, b []byte) int64 {
	if d.meta == nil {
		return 0
	}
	at := int64(0)
	for range maxCopies {
		n, _, ok := d.meta(b[at:])
		if !ok {
			break
		}
		if _, _, next := d.meta(b[at+int64(n):]); !next {
			break
		}
		at += int64(n)
	}
	return at
}

// wholeMeta reports whether b opens with a whole stream of d's: a metadata
// frame whose stated length ends where another opens, the next stream's. A
// stale copy's stated length runs into the stream behind it, where none
// opens, so no copy rule passes over any of a whole one.
func wholeMeta(d *driver, b []byte) bool {
	if d.meta == nil {
		return false
	}
	_, stream, ok := d.meta(b)
	if !ok || stream <= 0 || stream >= int64(len(b)) {
		return false
	}
	_, _, next := d.meta(b[stream:])
	return next
}

// metaAgain returns where the stream starts behind stale copies of its head
// at the start of b, up to maxCopies of them, 0 for none. A copy opens with
// the stream's metadata frame, which a stream holds only at its start: the
// frame recurs where the copy ends, the copy's bytes recur whole there, and
// the copy is shorter than the stream the frame states, as a stream joined
// to itself, or another stream whose frame reads the same, is not. A copy the
// library calls joined to itself (joinedToItself) is left to the other rules.
func metaAgain(d *driver, b []byte) int64 {
	if d.meta == nil {
		return 0
	}
	at := 0
	for range maxCopies {
		c := b[at:]
		n, stream, ok := d.meta(c)
		if !ok {
			break
		}
		i := bytes.Index(c[n:], c[:n])
		if i < 0 {
			break
		}
		m := n + i
		if 2*m > len(c) || !bytes.Equal(c[:m], c[m:2*m]) || int64(m) >= stream ||
			joinedToItself(d, c, unitEnds(d, c, maxUnits), int64(m), false) {
			break
		}
		at += m
	}
	return int64(at)
}

// furtherIn returns where the stream starts behind a run of units at the
// start of b, ending at ends, that copies units the stream holds further in,
// as a tag writer that grew a tag in place leaves the old stream's bytes
// behind its frames: the first three units recur once, as one block, behind
// the run's start, at again, not all alike, and the stream starts at the last
// unit end where the run still matches the bytes where it recurs. 0 for none.
func furtherIn(b []byte, ends []int64) (s, again int64) {
	// A WavPack block is counted whole where its stated size runs past b.
	if len(ends) < 3 || ends[2] > int64(len(b)) {
		return 0, 0
	}
	n := ends[2]
	head := b[:n]
	if bytes.Equal(b[:ends[0]], b[ends[0]:ends[1]]) && bytes.Equal(b[:ends[0]], b[ends[1]:n]) {
		return 0, 0
	}
	i := bytes.Index(b[n:], head)
	if i < 0 {
		return 0, 0
	}
	p := n + int64(i)
	if bytes.Contains(b[p+1:], head) {
		return 0, 0
	}
	j := n
	for j < p && p+j < int64(len(b)) && b[j] == b[p+j] {
		j++
	}
	if w, whole := before(ends, j); w >= 3 && whole < p {
		return whole, p
	}
	return 0, 0
}

// joinedToItself reports whether the run of d's units at the start of b,
// ending at ends, that b holds again from again on is the stream whole,
// joined to itself, by the library's rule: the last of d's starts short of
// where the two part begins a unit that ends by there, and no start lies from
// there up to again or within startScan behind the repeat; and by ours, no
// unit of the run is cut where they part. exact asks all bytes up to again.
func joinedToItself(d *driver, b []byte, ends []int64, again int64, exact bool) bool {
	part := int64(0)
	for part < again && again+part < int64(len(b)) && b[part] == b[again+part] {
		part++
	}
	if part == 0 || exact && part < again {
		return false
	}
	if w, whole := before(ends, part); w < len(ends) && whole < part {
		return false
	}
	// Every unit of the stream opens with the byte its first does, and a try
	// is spent where a unit's header is there to confirm (opens).
	lead, tries := b[0], maxUnits
	// opensIn returns where in b, from i short of to, d's next start lies that
	// opens confirms, -1 for none or where the tries are spent.
	opensIn := func(i, to int64) int64 {
		for ; i < to; i++ {
			j := bytes.IndexByte(b[i:to], lead)
			if j < 0 || tries == 0 {
				return -1
			}
			if i += int64(j); !d.head(b[i:]) {
				continue
			}
			if tries--; d.opens(b[i:]) {
				return i
			}
		}
		return -1
	}
	// The last start short of part: one the run's next unit confirms, or one
	// behind it.
	last := int64(0)
	for _, e := range ends[:max(len(ends)-2, 0)] {
		if e < part {
			last = e
		}
	}
	for i := opensIn(last+1, part); i >= 0; i = opensIn(i+1, part) {
		last = i
	}
	if frames, n := d.units(b[last:], 1); tries == 0 || frames != 1 || last+int64(n) > part {
		return false
	}
	end := again + part
	if opensIn(part, again) >= 0 || opensIn(end, min(int64(len(b)), end+startScan)) >= 0 {
		return false
	}
	return tries > 0
}

// ranOut reports whether a run of d's units, ending at ends, stopped where b
// or the unit count did rather than at bytes that are no unit of its: at the
// end of b, or where the next unit's header states a length past it, as a
// unit counted whole (an MPEG or ADTS frame) does at the end of a window or
// of the file. A run that stops anywhere else breaks there.
func ranOut(d *driver, b []byte, ends []int64) bool {
	whole := int64(0)
	if len(ends) > 0 {
		whole = ends[len(ends)-1]
	}
	if len(ends) == maxUnits || whole >= int64(len(b)) {
		return true
	}
	if d.chain == nil {
		return false
	}
	frames, n := d.units(slices.Concat(b[whole:], make([]byte, maxFrameLen)), 1)
	return frames == 1 && int64(n) > int64(len(b))-whole
}

// before counts the units of a run, by where each ends, that end at or short
// of s, and where the last of them ends.
func before(ends []int64, s int64) (w int, whole int64) {
	for w < len(ends) && ends[w] <= s {
		w++
	}
	if w > 0 {
		whole = ends[w-1]
	}
	return w, whole
}

// headCopied reports whether the run of units at the start of b, ending at
// ends, is a copy of the head of the stream s bytes in cut short: its bytes
// are the stream's own, a whole unit at least, up into the last unit ahead
// of s, and part from the stream's there, whatever the unit headers say of
// the bytes behind the cut. Units the stream holds again whole up to s are a
// stream joined to itself. Units all alike, as silence is, tell no copy from
// the stream, and count as one only where alike says so: where a stream at
// a tag's declared end has the benefit of the doubt.
func headCopied(b []byte, ends []int64, s int64, alike bool) bool {
	if s >= int64(len(b)) {
		return false
	}
	n := int64(0)
	for n < s && s+n < int64(len(b)) && b[n] == b[s+n] {
		n++
	}
	w, whole := before(ends, s)
	last := whole // where the last unit ahead of s begins
	if w == len(ends) || whole == s {
		last = 0
		if w > 1 {
			last = ends[w-2]
		}
	}
	m, _ := before(ends, n)
	return n < s && n > last && m >= 1 && (alike || m < 2 || !allAlike(b, ends[:m]))
}

// allAlike reports whether the units of b ending at ends are all one unit's
// bytes, as silence is.
func allAlike(b []byte, ends []int64) bool {
	for i := 1; i < len(ends); i++ {
		if !bytes.Equal(b[ends[i-1]:ends[i]], b[:ends[0]]) {
			return false
		}
	}
	return true
}

// staleCut reports whether w whole units of whole bytes, ahead of a stream s
// bytes from where they start, are few enough and short enough to be what a
// tag writer that moved the stream left of its head: the unit behind them
// cut short where the stream starts, or the bytes up to it no unit.
func staleCut(w int, whole, s int64) bool {
	return w <= staleUnits && (s <= repeatCap || whole > repeatCap && s <= whole+repeatCap)
}

// copied reports whether the units of b, ending at ends, are a copy of the
// head of the stream s bytes in: their bytes recur there exactly and not
// again within as far behind, they are not all alike as silence is, and
// fewer than three of them do not recur right behind themselves, as a
// stream's first units that loop do.
func copied(b []byte, ends []int64, s int64) bool {
	w := len(ends)
	if w == 0 {
		return false
	}
	n := ends[w-1]
	if n > repeatCap && w > staleUnits || s+n > int64(len(b)) || !bytes.Equal(b[:n], b[s:s+n]) {
		return false
	}
	if w < 3 && n == s {
		return false
	}
	if w > 1 && allAlike(b, ends) {
		return false
	}
	return !bytes.Contains(b[s+1:min(int64(len(b)), 2*s+n)], b[:n])
}

// unitEnds returns where each unit of d's run at the start of b ends, up to
// limit units: units that follow one another, each kin to the one ahead.
func unitEnds(d *driver, b []byte, limit int) []int64 {
	var ends []int64
	at, prev := int64(0), int64(0)
	for len(ends) < limit {
		frames, n := d.units(b[at:], 1)
		if frames == 0 {
			break
		}
		if len(ends) > 0 {
			if kin, _ := d.units(b[prev:], 2); kin < 2 {
				break
			}
		}
		prev, at = at, at+int64(n)
		ends = append(ends, at)
		if at >= int64(len(b)) {
			break
		}
	}
	return ends
}

// runsPast reports whether units of d run on from the start of b to past
// at least: the stream a stale unit is cut short by goes on past that unit.
func runsPast(d *driver, b []byte, past int64) bool {
	ends := unitEnds(d, b, maxUnits)
	return len(ends) > 1 && ends[len(ends)-1] > past
}

// streamIn returns where a stream starts in what the tag t declares, short
// of stop: at the end of the shortest reading of its frames where one opens
// there, else the nearest a driver's own structure confirms from lo on,
// within startScan, or from that reading's end where a frame lo begins puts
// it further in, or at the end of another reading short of that. Copies of
// the stream's head ahead of the stream are passed (pastCopies), and a
// stream they put at stop or past it is none of the tag's. Where nothing is
// found, a stream of a format no leading ID3v2 tag sits ahead of, where a
// reading's frames or padding end, is taken. o says what opens there, ok
// false for nothing.
func streamIn(src container.Source, t id3.Tag, lo, stop int64) (k int64, o opener, ok bool, err error) {
	var ends []int64
	for _, r := range t.Readings {
		if r.End < stop {
			ends = append(ends, r.End)
		}
	}
	slices.Sort(ends)
	ends = slices.Compact(ends)
	from := []int64{lo}
	if len(ends) > 0 {
		if o, err = openerAt(src, ends[0]); err != nil {
			return 0, opener{}, false, err
		}
		k, ok = ends[0], o.ok()
		if ends[0] > lo {
			from = append(from, ends[0])
		}
	}
	if !ok {
		for _, at := range from {
			if ok || at >= stop {
				break
			}
			starts, window, err := findStarts(sectionSource{src, at}, true, int(min(stop-at, startScan)))
			if err != nil {
				return 0, opener{}, false, err
			}
			if len(starts) > 0 {
				st := starts[0]
				if i := slices.IndexFunc(starts, func(st start) bool { return !stray(st, starts, window) }); i > 0 {
					st = starts[i]
				}
				k, o, ok = at+st.at, opener{d: st.d}, true
			}
		}
		for _, e := range ends[min(1, len(ends)):] {
			if ok && e >= k {
				break
			}
			at, err := openerAt(src, e)
			if err != nil {
				return 0, opener{}, false, err
			}
			if at.ok() {
				k, o, ok = e, at, true
				break
			}
		}
	}
	switch {
	case ok && !o.tag:
		if k, err = pastCopies(src, o.d, k); err != nil || k >= stop {
			return 0, opener{}, false, err
		}
	case !ok:
		return sniffedIn(src, t, stop)
	}
	return k, o, ok, nil
}

// stray reports whether st, among the starts found in window, is a few
// frames another stream's bytes spell: they chain on for fewer than
// chainFrames, and a start of another format lies within repeatCap behind,
// as the library passes over units few enough to be stale ahead of a stream
// they do not lead into.
func stray(st start, starts []start, window []byte) bool {
	if st.d.chain == nil {
		return false
	}
	if frames, _ := st.d.chain(window[st.at:], chainFrames); frames >= chainFrames {
		return false
	}
	return slices.ContainsFunc(starts, func(o start) bool { return o.d != st.d && o.at > st.at && o.at-st.at <= repeatCap })
}

// sniffedIn returns where a stream of a format no leading ID3v2 tag sits
// ahead of starts where a reading of the tag t's frames ends, or its padding
// does, short of stop: the stream there is taken as it is behind a tag of a
// true size.
func sniffedIn(src container.Source, t id3.Tag, stop int64) (int64, opener, bool, error) {
	var at []int64
	for _, r := range t.Readings {
		at = append(at, r.Frames, r.End)
	}
	slices.Sort(at)
	for _, pos := range slices.Compact(at) {
		if pos >= stop {
			break
		}
		win, err := readAt(src, pos, maxSniffNeed)
		if err != nil {
			return 0, opener{}, false, err
		}
		if d := sniffedAt(win); d != nil {
			return pos, opener{d: d}, true, nil
		}
	}
	return 0, opener{}, false, nil
}

// pastCopies returns where the stream of d found at k starts past copies of
// its head ahead of it, none of them whole. Of a format of units, a run of
// them that is a stale copy of the head of a later start of d's (staleAhead's
// rules, but for a run that goes on, which is the stream); of any other
// format, a head of the same marker a later one within startScan follows
// that is no whole stream (isWhole): a copy of the stream's head, a stream
// cut short, or a marker ahead of bytes no stream holds.
func pastCopies(src container.Source, d *driver, k int64) (int64, error) {
	if d.start == nil {
		return k, nil
	}
	b, err := readAt(src, k, startScan+startConfirm)
	if err != nil {
		return 0, err
	}
	if d.units != nil {
		return k + laterStart(d, b, unitEnds(d, b, maxUnits)), nil
	}
	for range maxCopies {
		at, ok := d.start(b[1:])
		if !ok || 1+at > startScan {
			break
		}
		s := 1 + at
		if s+markerLen > len(b) || !bytes.Equal(b[:markerLen], b[s:s+markerLen]) || isWhole(d, b[:s]) {
			break
		}
		k, b = k+int64(s), b[s:]
	}
	return k, nil
}

// wholeAhead returns where in win, short of s, the earliest stream of d's
// starts whose bytes up to where the next of d's or s opens hold it to its
// end: a whole stream joined ahead of the one at s, which no tag holds, but
// for the stream at s again. A stream that runs past win is not looked at:
// the window is the bound.
func wholeAhead(d *driver, win []byte, s int64) (int64, bool) {
	if d.whole == nil {
		return 0, false
	}
	at, ok := d.start(win)
	for range maxCopies {
		if !ok || int64(at) >= min(s, startScan) {
			return 0, false
		}
		next, more := nextHead(d, win, at+1)
		to := s
		if more && int64(next) < s {
			to = int64(next)
		}
		if to <= int64(len(win)) && d.whole(win[at:to]) && !again(win, int64(at), to, s) {
			return int64(at), true
		}
		at, ok = next, more
	}
	return 0, false
}

// again reports whether the stream from at to to is the stream at s again
// where to is s: byte for byte, a stream joined to itself, whose second copy
// at the declared end reads as the first; or for most of its bytes and then
// not, a copy of it cut short whose unit headers outrun the cut.
func again(win []byte, at, to, s int64) bool {
	if to != s {
		return false
	}
	n := int64(0)
	for at+n < to && s+n < int64(len(win)) && win[at+n] == win[s+n] {
		n++
	}
	return n >= (to-at)/2
}

// nextHead returns where in win, from on, the next start of d's lies that
// begins a stream: for a format of units, one d.begins says begins one.
func nextHead(d *driver, win []byte, from int) (int, bool) {
	for from < len(win) {
		at, ok := d.start(win[from:])
		if !ok {
			return 0, false
		}
		if from += at; d.begins == nil || d.begins(win[from:]) {
			return from, true
		}
		from++
	}
	return 0, false
}

// isWhole reports whether b, from a start of d's on, holds that stream to its
// end, false for a format that does not say.
func isWhole(d *driver, b []byte) bool { return d.whole != nil && d.whole(b) }

// wvUnits counts the WavPack blocks that follow one another from the start
// of window, up to limit, each of the first's version and, holding samples,
// its sample rate, and the bytes they take. A block is counted by its
// header: its body may lie past the window.
func wvUnits(window []byte, limit int) (frames, n int) {
	var first wavpack.BlockHeader
	for frames < limit {
		b := window[n:]
		if len(b) < wavpack.BlockHeaderLen || !wavpack.SyncOK(b) {
			break
		}
		h, err := wavpack.ParseBlockHeader(b)
		if err != nil || h.Size <= 0 {
			break
		}
		if frames == 0 {
			first = h
		} else if h.StreamVersion != first.StreamVersion || h.BlockSamples > 0 && wvRate(h.Flags) != wvRate(first.Flags) {
			break
		}
		frames, n = frames+1, n+int(h.Size)
		if n >= len(window) {
			break
		}
	}
	return frames, n
}

// wvRate is the sample rate index a WavPack block's flags hold.
func wvRate(flags uint32) uint32 { return flags >> 23 & 0xF }

// readAt reads up to n bytes of src at off, fewer where src ends, none past
// it. A read that fails is the source's.
func readAt(src container.Source, off, n int64) ([]byte, error) {
	n = max(min(n, src.Size()-off), 0)
	b := make([]byte, n)
	if got, err := src.ReadAt(b, off); int64(got) < n {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, unreadable(err)
	}
	return b, nil
}

// unreadable classifies a read that failed under resolve.
func unreadable(err error) error {
	return waxerr.Wrap(waxerr.CodeSourceUnreadable, "format: reading file head", err)
}
