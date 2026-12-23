package id3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf16"

	"github.com/colespringer/waxflow/internal/filestamp"
)

// Source is what Walk reads: a container.Source, named here so this package
// imports nothing of the container's.
type Source interface {
	io.ReaderAt
	Size() int64
}

// Walk's bounds. A tag is read through windows: one at its start, then a
// small one at each frame header past it, so a cover of any size is stepped
// over unread.
const (
	// StopLen is how many bytes from a frame header the stop callback is
	// shown, fewer only where the source ends.
	StopLen = 4 << 10
	// maxFrames bounds the frames one reading steps over.
	maxFrames = 1 << 12
	// window is the most one read takes.
	window = 64 << 10
	// maxRead bounds what one walk reads, both readings together. A walk that
	// reaches it ends where it is, short of whatever it did not read.
	maxRead = 1 << 20
)

// Header flags.
const (
	flagUnsync    = 0x80 // v2.2 and v2.3: the whole tag is unsynchronised
	flagExtended  = 0x40 // v2.3 and v2.4: an extended header follows
	flagCompress  = 0x40 // v2.2: compressed by a scheme nothing defines
	flagHasFooter = 0x10 // v2.4: a footer ends the tag
)

// Tag is what Walk read of one ID3v2 tag.
type Tag struct {
	// Off is where the tag's header starts, Declared where the header says
	// the tag ends (Off plus Size), and Body where its frames begin, past the
	// header and any extended header.
	Off, Declared, Body int64
	// Major is the tag's major version.
	Major byte
	// Readings are what the frames read to, the likelier first: one, or for
	// a v2.4 tag holding a frame whose size reads two ways, two. None where
	// the frames cannot be stepped over unread: a whole-tag unsynchronised or
	// compressed v2.2 or v2.3 tag, or a version outside 2 to 4.
	Readings []Reading
	// Says is what the frames say of the recording: its title, album and track
	// number, as far as they state them, under canonical uppercase keys. It is
	// empty where they say something else of it, as frames that cannot be
	// stepped over may, and nil where they say nothing (silent): an encoder
	// leaves a stamp or two in a file it was given no tags for.
	Says map[string][]string
}

// ContentEnd is where the tag's frames and padding end by the shortest of
// its readings, or where its header ends with none.
func (t Tag) ContentEnd() int64 {
	if len(t.Readings) == 0 {
		return t.Body
	}
	end := t.Readings[0].End
	for _, r := range t.Readings[1:] {
		end = min(end, r.End)
	}
	return end
}

// FrameHeaderLen is the length of one frame header of the tag.
func (t Tag) FrameHeaderLen() int64 {
	if t.Major == 2 {
		return 6
	}
	return 10
}

// Reading is one reading of a tag's frame sizes.
type Reading struct {
	// End is where the frames, the zero padding behind them and a flagged
	// footer end: the tag's end as its content gives it.
	End int64
	// Frames is where the frames end and the padding begins.
	Frames int64
	// Final is where the last frame stepped over begins, -1 with none.
	Final int64
	// Last is where the first frame whose size nothing bears out begins:
	// every frame ahead of it is followed by a frame of a known ID, which one
	// whose size runs into a stream seldom lands on.
	Last int64
}

// Budgeted is a Source whose walks share one budget for reading on into
// padding, past where each tells whether its padding reaches the bound: what
// a walk so reads is taken from *PaddingBudget(), and a walk that finds it
// spent ends there, as at its own read budget. A chain of tags so reads at
// most that budget of their padding, however many tags it holds.
type Budgeted interface {
	Source
	PaddingBudget() *int64
}

// Walk reads the ID3v2 tag at off in src for where its frames and padding
// end, its declared size perhaps wrong. Frames are stepped header to header
// within bound, the declared end and src, up to padding, an ID that is no
// printable ASCII, another tag, or where stop, shown StopLen bytes, says a
// stream opens. Zeros that run on past StopLen and sit ahead of a tag or a
// stream at the bound reach it unread; others are read on to where they end,
// within the read budgets. A v2.4 size reads sync-safe, but plain where a
// byte of it is 0x80 or more (TagLib), and a second, plain reading follows
// where a size reads two ways that both fit (iTunes). ok is false where src
// holds no tag at off; a read that fails is the error.
func Walk(src Source, off, bound int64, stop func(b []byte) bool) (t Tag, ok bool, err error) {
	w := &walker{src: src, size: src.Size(), stop: stop}
	if b, ok := src.(Budgeted); ok {
		w.padding = b.PaddingBudget()
	}
	if off < 0 || off >= w.size {
		return Tag{}, false, nil
	}
	w.limit = w.size
	h, err := w.at(off, HeaderLen, 2*StopLen)
	if err != nil || len(h) < HeaderLen || Size(h) == 0 {
		return Tag{}, false, err
	}
	t = Tag{Off: off, Declared: off + Size(h), Body: off + HeaderLen, Major: h[3]}
	major, flags := h[3], h[5]
	if major < 2 || major > 4 || major == 2 && flags&flagCompress != 0 || major != 4 && flags&flagUnsync != 0 {
		t.Says = map[string][]string{}
		return t, true, nil
	}
	bound = min(bound, t.Declared, w.size)
	w.limit = bound + StopLen
	frames := bound
	footer := major == 4 && flags&flagHasFooter != 0
	if footer {
		frames = min(frames, t.Declared-HeaderLen)
	}
	if major != 2 && flags&flagExtended != 0 {
		ext, err := w.at(t.Body, 4, window)
		if err != nil {
			return Tag{}, false, err
		}
		t.Body += extendedLen(ext, major, frames-t.Body)
	}
	r, differs, err := w.walk(t.Body, frames, bound, major, false, footer)
	if err != nil {
		return Tag{}, false, err
	}
	t.Readings = []Reading{r}
	if differs {
		plain, _, err := w.walk(t.Body, frames, bound, major, true, footer)
		if err != nil {
			return Tag{}, false, err
		}
		t.Readings = append(t.Readings, plain)
	}
	t.Says = w.says
	return t, true, nil
}

// walker reads a tag through a window of src, within a budget.
type walker struct {
	src   Source
	size  int64
	limit int64 // no read goes past it
	stop  func([]byte) bool
	buf   []byte
	base  int64 // where buf sits in src
	read  int64 // bytes read so far
	// says is Tag.Says of the frames stepped over so far.
	says map[string][]string
	// padding is what is left of the budget shared for reading on into
	// padding, nil for none.
	padding *int64
}

// errBudget ends a walk that has read maxRead bytes.
var errBudget = errors.New("id3: the walk's read budget is spent")

// at returns the bytes of src from pos the window holds, at least need of
// them or as many as src does, reading a window of up to want bytes at pos
// where it holds fewer.
func (w *walker) at(pos, need, want int64) ([]byte, error) {
	left := w.size - pos
	need = max(min(need, left), 0)
	if pos >= w.base && pos+need <= w.base+int64(len(w.buf)) {
		return w.buf[pos-w.base:], nil
	}
	n := max(min(want, left, w.limit-pos), need)
	if w.read+n > maxRead {
		return nil, errBudget
	}
	if int64(cap(w.buf)) < n {
		w.buf = make([]byte, n)
	}
	w.base, w.buf = pos, w.buf[:n]
	got, err := w.src.ReadAt(w.buf, pos)
	w.read += n
	if int64(got) < n {
		w.buf = w.buf[:0]
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return w.buf, nil
}

// walk steps the frames from pos, frames being where none may run past and
// bound where the padding ends at the latest, v2.4 sizes read plain or not.
// differs reports a v2.4 frame met whose size reads differently the other
// way, both readings fitting. A walk that reaches its read budget ends where
// it is.
func (w *walker) walk(pos, frames, bound int64, major byte, plain, footer bool) (r Reading, differs bool, err error) {
	hdr, idLen := int64(10), 4
	if major == 2 {
		hdr, idLen = 6, 3
	}
	r = Reading{Final: -1, Last: pos}
	vouched := true
	for n := 0; n < maxFrames && pos+hdr <= frames; n++ {
		// A frame stepped over past the window is read past with a small one.
		want := int64(window)
		if pos >= w.base+int64(len(w.buf)) {
			want = StopLen
		}
		b, err := w.at(pos, StopLen, want)
		if err == errBudget {
			break
		}
		if err != nil {
			return Reading{}, false, err
		}
		if b[0] == 0 || !printable(b[:idLen]) || string(b[:3]) == "ID3" || w.stop != nil && w.stop(b[:min(len(b), StopLen)]) {
			break
		}
		size := frameSize(b, major, plain)
		known := knownID(b[:idLen], major)
		if n > 0 {
			if vouched = vouched && known; vouched {
				r.Last = pos
			}
		}
		if major == 4 && !differs {
			other := frameSize(b, 4, !plain)
			differs = other != size && min(size, other) <= frames-pos-hdr
		}
		if size > frames-pos-hdr {
			break
		}
		if size > 1 {
			held := int64(len(b))
			w.say(string(b[:idLen]), b[min(hdr, held):min(hdr+size, held)], major == 2 || b[9] == 0)
		}
		r.Final, pos = pos, pos+hdr+size
	}
	r.Frames = pos
	near := min(bound, max(pos+StopLen, w.base+int64(len(w.buf))))
	pos, unread, err := w.zeros(pos, near, near-pos, nil)
	if err != nil {
		return Reading{}, false, err
	}
	if !unread && pos == near && pos < bound {
		opens, err := w.opensBehindZeros(bound, footer)
		switch {
		case err != nil:
			return Reading{}, false, err
		case opens && footer:
			// The footer is stepped over below.
			pos = bound - HeaderLen
		case opens:
			pos = bound
		default:
			if pos, _, err = w.zeros(pos, bound, window, w.padding); err != nil {
				return Reading{}, false, err
			}
		}
	}
	if footer && pos+HeaderLen <= bound {
		b, err := w.at(pos, HeaderLen, HeaderLen)
		if err != nil && err != errBudget {
			return Reading{}, false, err
		}
		if opensFooter(b) {
			pos += HeaderLen
		}
	}
	r.End = pos
	return r, differs, nil
}

// opensBehindZeros reports whether the StopLen bytes ahead of at, or with
// footer ahead of a footer that ends at at, are zeros and another tag or, as
// stop says, a stream opens at at: padding that ends there, where a stream's
// own zeros, as a FLAC PADDING block holds, are followed by more of that
// stream. With no stop, zeros alone say so.
func (w *walker) opensBehindZeros(at int64, footer bool) (bool, error) {
	end := at // where the zeros end
	if footer {
		end -= HeaderLen
	}
	from := end - StopLen
	n := at + StopLen - from
	b, err := w.at(from, min(n, w.size-from), n)
	if err == errBudget {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	b = b[:min(int64(len(b)), n)]
	if len(bytes.TrimLeft(b[:StopLen], "\x00")) > 0 || footer && !opensFooter(b[StopLen:]) {
		return false, nil
	}
	next := b[at-from:]
	return Size(next) > 0 || w.stop == nil || len(next) > 0 && w.stop(next), nil
}

// opensFooter reports whether b opens with a v2.4 footer.
func opensFooter(b []byte) bool {
	return len(b) >= 4 && string(b[:3]) == "3DI" && b[3] == 4
}

// zeros returns where the zeros from pos end, up to to, read in windows of
// want bytes, and whether a budget stopped the walk short of that: its read
// budget, or budget where that is given, which each read is taken from.
func (w *walker) zeros(pos, to, want int64, budget *int64) (int64, bool, error) {
	for pos < to {
		if budget != nil {
			if held := pos >= w.base && pos < w.base+int64(len(w.buf)); *budget <= 0 && !held {
				return pos, true, nil
			}
			want = max(min(want, *budget), 1)
		}
		read := w.read
		b, err := w.at(pos, 1, want)
		if budget != nil {
			*budget -= w.read - read
		}
		if err == errBudget {
			return pos, true, nil
		}
		if err != nil {
			return 0, false, err
		}
		b = b[:min(int64(len(b)), to-pos)]
		n := len(b) - len(bytes.TrimLeft(b, "\x00"))
		pos += int64(n)
		if n < len(b) {
			break
		}
	}
	return pos, false, nil
}

// say takes a frame, its ID id and body opening with what b holds, into says.
// plain says that no flag of it changes how the body is stored.
func (w *walker) say(id string, b []byte, plain bool) {
	if silent(id, b) {
		return
	}
	if w.says == nil {
		w.says = map[string][]string{}
	}
	if key := namingFrames[id]; key != "" && plain && w.says[key] == nil {
		for v := range strings.SplitSeq(frameText(b), "\x00") {
			if v = strings.TrimRight(strings.TrimPrefix(v, "\ufeff"), " "); v != "" {
				w.says[key] = append(w.says[key], v)
			}
		}
	}
}

// namingFrames are the frames one recording is told from another by, v2.2's
// among them.
var namingFrames = map[string]string{
	"TIT2": "TITLE", "TALB": "ALBUM", "TRCK": "TRACKNUMBER",
	"TT2": "TITLE", "TAL": "ALBUM", "TRK": "TRACKNUMBER",
}

// silent reports whether a frame says nothing of the recording
// (filestamp.Speaks): the encoder, the length, a level, a TXXX frame named for
// one of these, or a program's private data, as the timestamp of an HLS
// stream's audio segment.
func silent(id string, b []byte) bool {
	switch id {
	case "TSSE", "TSS", "TLEN", "TLE", "PRIV", "RVA2", "RVAD", "RVA":
		return true
	case "TXXX", "TXX":
		name, _, _ := strings.Cut(frameText(b[:min(len(b), 256)]), "\x00") // longer is none of them
		return !filestamp.Speaks(strings.ToUpper(strings.TrimPrefix(name, "\ufeff")))
	}
	return false
}

// frameText is what a text frame's body b says, a NUL between two values and
// any byte order mark left in: Latin-1, UTF-16 or UTF-8, as its first byte says.
func frameText(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	enc, b := b[0], b[1:]
	switch enc {
	case 0:
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r)
	case 1, 2:
		order := binary.ByteOrder(binary.BigEndian)
		if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
			order = binary.LittleEndian
		}
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = order.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

// frameSize reads the size of the frame header b of a tag of major: 24 bits
// in v2.2, 32 plain bits in v2.3, and in v2.4 a sync-safe integer unless
// plain says otherwise or a byte of it is 0x80 or more, which no sync-safe
// writer writes.
func frameSize(b []byte, major byte, plain bool) int64 {
	switch major {
	case 2:
		return int64(b[3])<<16 | int64(b[4])<<8 | int64(b[5])
	case 3:
		return int64(binary.BigEndian.Uint32(b[4:8]))
	}
	size := b[4:8]
	if plain || (size[0]|size[1]|size[2]|size[3])&0x80 != 0 {
		return int64(binary.BigEndian.Uint32(size))
	}
	return int64(size[0])<<21 | int64(size[1])<<14 | int64(size[2])<<7 | int64(size[3])
}

// extendedLen is the length of the extended header b opens with, in a frame
// region of n bytes: v2.3's size counts the bytes behind it, v2.4's sync-safe
// one the whole header. A size that does not fit gives 0, so no frame is
// stepped over with it.
func extendedLen(b []byte, major byte, n int64) int64 {
	if len(b) < 4 || n < 4 {
		return 0
	}
	size := 4 + int64(binary.BigEndian.Uint32(b[:4]))
	if major == 4 {
		size = int64(b[0]&0x7F)<<21 | int64(b[1]&0x7F)<<14 | int64(b[2]&0x7F)<<7 | int64(b[3]&0x7F)
	}
	if size < 4 || size > n {
		return 0
	}
	return size
}

// printable reports whether id is printable ASCII throughout. A frame ID
// should be A-Z and 0-9, but one that is not is stepped over by its size, as
// readers do.
func printable(id []byte) bool {
	for _, c := range id {
		if c < 0x20 || c > 0x7E {
			return false
		}
	}
	return true
}

// knownID reports whether id is a frame ID the specifications of major
// define, or one iTunes and its peers write.
func knownID(id []byte, major byte) bool {
	if major == 2 {
		return knownV22[string(id)]
	}
	return knownV23[string(id)]
}

// knownV23 are the v2.3 and v2.4 frame IDs, and the ones iTunes and its peers
// write.
var knownV23 = set(
	"AENC", "APIC", "ASPI", "COMM", "COMR", "ENCR", "EQU2", "EQUA", "ETCO", "GEOB", "GRID",
	"IPLS", "LINK", "MCDI", "MLLT", "OWNE", "PCNT", "POPM", "POSS", "PRIV", "RBUF", "RVA2",
	"RVAD", "RVRB", "SEEK", "SIGN", "SYLT", "SYTC", "TALB", "TBPM", "TCOM", "TCON", "TCOP",
	"TDAT", "TDEN", "TDLY", "TDOR", "TDRC", "TDRL", "TDTG", "TENC", "TEXT", "TFLT", "TIME",
	"TIPL", "TIT1", "TIT2", "TIT3", "TKEY", "TLAN", "TLEN", "TMCL", "TMED", "TMOO", "TOAL",
	"TOFN", "TOLY", "TOPE", "TORY", "TOWN", "TPE1", "TPE2", "TPE3", "TPE4", "TPOS", "TPRO",
	"TPUB", "TRCK", "TRDA", "TRSN", "TRSO", "TSIZ", "TSOA", "TSOP", "TSOT", "TSRC", "TSSE",
	"TSST", "TXXX", "TYER", "UFID", "USER", "USLT", "WCOM", "WCOP", "WOAF", "WOAR", "WOAS",
	"WORS", "WPAY", "WPUB", "WXXX",
	"CHAP", "CTOC", "GRP1", "MVIN", "MVNM", "PCST", "TCAT", "TCMP", "TDES", "TGID", "TKWD",
	"TSO2", "TSOC", "WFED",
)

// knownV22 are the v2.2 frame IDs, and the ones iTunes writes.
var knownV22 = set(
	"BUF", "CNT", "COM", "CRA", "CRM", "ETC", "EQU", "GEO", "IPL", "LNK", "MCI", "MLL", "PIC",
	"POP", "REV", "RVA", "SLT", "STC", "TAL", "TBP", "TCM", "TCO", "TCP", "TCR", "TDA", "TDY",
	"TEN", "TFT", "TIM", "TKE", "TLA", "TLE", "TMT", "TOA", "TOF", "TOL", "TOR", "TOT", "TP1",
	"TP2", "TP3", "TP4", "TPA", "TPB", "TRC", "TRD", "TRK", "TS2", "TSA", "TSC", "TSI", "TSP",
	"TSS", "TST", "TT1", "TT2", "TT3", "TXT", "TXX", "TYE", "UFI", "ULT", "WAF", "WAR", "WAS",
	"WCM", "WCP", "WPB", "WXX",
)

func set(ids ...string) map[string]bool {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}
