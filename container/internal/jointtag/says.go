package jointtag

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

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

// tally counts the joined streams that hold tags nothing reads. A reader of the
// file takes the ID3v2 tag it opens with (front), or, where it opens with none,
// the APEv2 and ID3v1 tags it ends with (back).
type tally struct {
	front, back Says
	joints      int
	unread      int // of the streams in front of the newest
	// opens says that the newest stream is one of them by the ID3v2 tag it opens
	// with, and last that it is one where the run ends with it.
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

// Took counts a joint the run went on behind, whose tags say closes of the file
// in front and opens of the one behind (Result).
func (t *tally) Took(closes, opens Says) {
	switch {
	case t.joints == 0 && t.front != nil:
		// The first file's own closing tag stands where the whole was tagged
		// over its opening one.
		if closes != nil && apart(t.front, closes) {
			t.unread++
		}
	case closes != nil || t.opens:
		t.unread++
	}
	t.joints, t.opens = t.joints+1, opens != nil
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

// Unread is how many streams hold tags nothing reads, as far as the joints
// taken go (container.JoinedTags). ended says that the newest stream is the
// run's last, whose the tags at the end of the file are.
func (t *tally) Unread(ended bool) int {
	if ended && t.last || !ended && t.opens {
		return t.unread + 1
	}
	return t.unread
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
