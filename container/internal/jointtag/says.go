package jointtag

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/apev2"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/internal/trailer"
	"github.com/colespringer/waxflow/internal/filestamp"
)

// Says is what tags say of the recording they came with, under canonical
// uppercase keys: nil for nothing, as an encoder stamps a file it was given no
// tags for and mp3gain leaves its figures behind one it levels, and empty for
// what this package does not read.
type Says = map[string][]string

// MaxStreams bounds the streams a tally lists. What the joints past it open is
// the last one's.
const MaxStreams = 1 << 12

// Part is one of a run's streams as the joints taken tell them apart: where its
// bytes begin in the source, its owner's number for its first frame, and whether
// it holds tags nothing reads (container.JoinedStream.Unread).
type Part struct {
	At, Frame int64
	Unread    bool
}

// tally lists the joined streams and says which hold tags nothing reads. A
// reader of the file takes the ID3v2 tag it opens with (front), or, where it
// opens with none, the APEv2 and ID3v1 tags it ends with (back).
type tally struct {
	front, back Says
	// parts is nil until a joint is taken. The newest's Unread waits for the
	// next joint or the run's end; full says it is not listed (MaxStreams).
	parts []Part
	full  bool
	// opens says that the newest stream is unread by the ID3v2 tag it opens
	// with, and last that it is where the run ends with it.
	opens, last bool
}

// Front takes what an ID3v2 tag the file opens with says, the first's standing.
func (t *tally) Front(says Says) {
	if t.front == nil {
		t.front = says
	}
}

// Back takes the tags the file ends with, an APEv2 tag's items and the 128 bytes
// of an ID3v1 tag, nil for either, before a joint is taken.
func (t *tally) Back(ape map[string][]string, v1 []byte) {
	t.back = both(speaking(ape), id3v1Says(v1))
}

// Took lists the stream behind a joint the run went on past, its bytes from at
// on (Result.Split) and its first frame number frame. The joint's tags say
// closes of the file in front and opens of the one behind (Result).
func (t *tally) Took(closes, opens Says, at, frame int64) {
	unread := closes != nil || t.opens
	if t.parts == nil {
		t.parts = []Part{{}}
		if t.front != nil {
			// The first file's own closing tag stands where the whole was
			// tagged over its opening one.
			unread = closes != nil && apart(t.front, closes)
		}
	}
	if !t.full {
		t.parts[len(t.parts)-1].Unread = unread
		if t.full = len(t.parts) == MaxStreams; !t.full {
			t.parts = append(t.parts, Part{At: at, Frame: frame})
		}
	}
	t.opens = opens != nil
	switch {
	case t.back == nil:
		t.last = t.opens
	case t.front != nil:
		t.last = t.opens || apart(t.front, t.back)
	case len(t.back) == 0:
		t.last = true // an ID3v1 tag nothing reads (oddID3v1)
	default:
		t.last = t.opens && apart(opens, t.back)
	}
}

// Streams is the run's streams as far as the joints taken go, nil while none is.
// ended says that the newest is the run's last, whose the tags at the end of the
// file are. The slice is the tally's own, good until the next joint.
func (t *tally) Streams(ended bool) []Part {
	if t.parts != nil && !t.full {
		t.parts[len(t.parts)-1].Unread = ended && t.last || !ended && t.opens
	}
	return t.parts
}

// List is parts as container.Joined lists them, those the track plays any of.
// start places a stream's first frame on the track's timeline, and at maps a
// source offset to the file's. end is the file's size once the run has ended, -1
// before. total is the track's length, -1 while nothing states it: a head's count
// can end the track in front of streams the run holds.
func List(parts []Part, start func(frame int64) int64, at func(off int64) int64, end, total int64) []container.JoinedStream {
	if len(parts) == 0 {
		return nil
	}
	starts := func(i int) int64 {
		n := start(parts[i].Frame)
		if total >= 0 {
			n = min(n, total)
		}
		return n
	}
	out := make([]container.JoinedStream, 0, len(parts))
	next := starts(0)
	for i, p := range parts {
		s := container.JoinedStream{Start: next, Samples: -1, End: end, Unread: p.Unread}
		if i > 0 { // the first begins with the file, whatever tags lie there
			s.Offset = at(p.At)
		}
		if i+1 < len(parts) {
			next = starts(i + 1)
			s.Samples, s.End = next-s.Start, at(parts[i+1].At)
		} else if end >= 0 {
			s.Samples = total - s.Start
		}
		if s.Samples != 0 && s.Start != total {
			out = append(out, s)
		}
	}
	return out
}

// Listed is a run's list as its owner hands it out: built again once a joint is
// taken, the newest stream's tags are settled or the run's end is met, and the
// same slice until then.
type Listed struct {
	list []container.JoinedStream
	of   listedOf
}

// listedOf is what a list was built of: how many parts, whether the newest was
// unread, and whether the run had ended.
type listedOf struct {
	parts        int
	unread, done bool
}

// Of is the List of parts. done says the run has ended, and extent answers for
// List's end and total.
func (l *Listed) Of(parts []Part, done bool, start func(frame int64) int64, at func(off int64) int64, extent func() (end, total int64)) []container.JoinedStream {
	of := listedOf{parts: len(parts), done: done}
	if len(parts) > 0 {
		of.unread = parts[len(parts)-1].Unread
	}
	if of != l.of {
		end, total := extent()
		l.list, l.of = List(parts, start, at, end, total), of
	}
	return l.list
}

// speaking is tags where they say something of a recording, else nil. An ID3v1
// tag has a genre whether it was given one or not.
func speaking(tags map[string][]string) Says {
	for key := range tags {
		if key != "GENRE" && filestamp.Speaks(key) {
			return tags
		}
	}
	return nil
}

// id3v1Says is what the ID3v1 tag b says, nil for bytes that are none.
func id3v1Says(b []byte) Says {
	tags, ok := trailer.ReadID3v1(b)
	if !ok && len(b) == trailer.ID3v1Len && string(b[:3]) == "TAG" {
		return Says{} // oddID3v1
	}
	return speaking(tags)
}

// An APEv2 tag is read itemWindow bytes at a time, at most itemReads times.
const (
	itemWindow = 16 << 10
	itemReads  = 8
)

// apeItems are the text items of the APEv2 tag of n bytes at at. One longer
// than a window, a cover, is stepped over unread: taggers that write the items
// by name put it in front of the title.
func apeItems(read Reader, at, n int64) (tags map[string][]string) {
	end := at + n - apev2.FooterLen
	for reads := 0; at < end && reads < itemReads; reads++ {
		b := read(at, int(min(end-at, itemWindow)))
		if reads == 0 && apev2.StartsTag(b) {
			at, b = at+apev2.FooterLen, b[apev2.FooterLen:]
		}
		whole, next := int64(0), apev2.ItemLen(b) // the items b holds whole, and the one behind them
		for next > 0 && whole+next <= int64(len(b)) {
			whole += next
			next = apev2.ItemLen(b[whole:])
		}
		tags = both(tags, apev2.ParseItems(b[:whole], -1))
		switch {
		case next > itemWindow:
			at += whole + next
		case whole > 0:
			at += whole
		default:
			return tags // the tag's end cuts the item
		}
	}
	return tags
}

// APE reads the text items of the APEv2 tag of n bytes at at, for Back.
func (j *Joints) APE(at, n int64) (map[string][]string, error) {
	w := srcwin.New(j.src, at+n, j.prefix+"reading a tag")
	return apeItems(w.Peek, at, n), w.Err()
}

// both is what two tags of one file say, a's word going over b's.
func both(a, b Says) Says {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	all := maps.Clone(b)
	maps.Copy(all, a)
	return all
}

// apart reports whether an ID3v2 tag that says front and an APEv2 or ID3v1 tag
// that says back are two files': a title, an album or a track number both state
// is not the same. A tagger writes one file's alike, but for an artist, whose
// several names it joins in ways of its own.
func apart(front, back Says) bool {
	for _, key := range [...]string{"TITLE", "ALBUM"} {
		if f, b := front[key], back[key]; len(f) == 1 && len(b) == 1 && !alike(f[0], b[0]) {
			return true
		}
	}
	f, ok := trackNumber(front)
	b, too := trackNumber(back)
	return ok && too && f != b
}

// trackNumber is the track number says holds, its total aside.
func trackNumber(says Says) (int, bool) {
	if len(says["TRACKNUMBER"]) == 0 {
		return 0, false
	}
	s, _, _ := strings.Cut(says["TRACKNUMBER"][0], "/")
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return n, err == nil
}

// alike reports whether a closing tag's value back is the ID3v2 tag's front, or
// what an ID3v1 field keeps of it: 30 bytes, read as Latin-1, of whichever code
// page the tagger had, so one or two to a character past ASCII, or its UTF-8.
// id3lib keeps the low bits of each, and a NUL among those ends the field.
func alike(front, back string) bool {
	if front == back {
		return true
	}
	field := []rune(back)
	if slices.ContainsFunc(field, func(r rune) bool { return r > 0xFF }) {
		return false // no ID3v1 field's
	}
	return keeps(field, front, func(rune) int { return 1 }, true) || keeps(field, front, func(rune) int { return 2 }, false) ||
		keeps(field, front, utf8.RuneLen, false)
}

// keeps reports whether field is what an ID3v1 field keeps of s, a character
// past ASCII taking width bytes, whatever they are, and one the field's end
// cuts left out or not. nul says that one of the bytes may be a NUL.
func keeps(field []rune, s string, width func(rune) int, nul bool) bool {
	const (
		size = 30
		wild = -1
	)
	var kept []rune
	whole := 0 // the length of kept that ends with a character
	for _, r := range s {
		n := 1
		if r >= utf8.RuneSelf {
			n, r = width(r), wild
		}
		for range n {
			kept = append(kept, r)
		}
		if len(kept) > size {
			break
		}
		whole = len(kept)
	}
	is := func(kept []rune) bool {
		for len(kept) > 0 && kept[len(kept)-1] == ' ' {
			kept = kept[:len(kept)-1]
		}
		if n := len(field); nul && n < len(kept) && kept[n] == wild {
			kept = kept[:n]
		}
		return slices.EqualFunc(kept, field, func(k, f rune) bool { return k == wild || k == f })
	}
	return is(kept[:whole]) || is(kept[:min(len(kept), size)])
}
