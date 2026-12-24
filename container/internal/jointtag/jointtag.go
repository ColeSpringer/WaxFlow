// Package jointtag passes the tags between files joined end to end in a bare
// run of frames. An ID3 tag ends by waxlabel's rule (its id3.PassJoint): where
// its frames and padding end, short of its size, when a metadata frame opens
// there or frames run from there to exactly where its size lands; otherwise
// it is as long as it declares. An APEv2 tag, which mp3gain and other taggers
// leave behind a file, is as long as its header and its footer both declare. An
// ID3v1 tag is known by its magic alone where the stream goes on behind it.
// The package lists the streams the joints tell apart, and which hold tags
// nothing reads, too (says.go).
package jointtag

import (
	"context"
	"io"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/apev2"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/internal/trailer"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/waxerr"
)

const (
	// MaxTags bounds the tags passed at one joint.
	MaxTags = 8
	// A run's passes read probeFloor bytes and one in probeShare of the bytes
	// in front of the tags passed, at most; past that share a tag is as long
	// as it declares. waxlabel reads a tag in the 64 KiB its walk holds for
	// nothing and 64 KiB and a quarter of the walk more; here every byte
	// counts, so the floor is both.
	probeFloor = 128 << 10
	probeShare = 4
	// runWindow is what Runs reads at a time, and runSlack how far past its
	// end: an MPEG header, or an ADTS one with its CRC.
	runWindow = 16 << 10
	runSlack  = 16
)

// Reader returns up to n bytes at off: fewer where the data ends, none past
// what the pass may read.
type Reader func(off int64, n int) []byte

// Stream is the stream that goes on past the tags, F its frame. Opens returns
// the frame of the stream that opens at at, borne out by a frame behind it or
// by running to the end of the data, and whether it is a metadata frame, which
// opens a stream of its own. Runs reports whether frames of the stream run on
// one behind another from at to exactly to; its read goes forward.
type Stream[F any] interface {
	Opens(read Reader, at int64) (f F, frame, head bool)
	Runs(read Reader, at, to int64) bool
}

// Result is what Pass finds: At, where the tags it passed end; Split, where
// those of the file behind begin, its first ID3v2 tag or At where it opens with
// none; Tags, how many; On, whether the stream goes on at At, Frame being the
// frame it opens with there; Over, whether a tag was taken as long as it
// declares though nothing read in it bears that out; Closes, what the APEv2 and
// ID3v1 tags say, which the file in front ends with, and Opens the ID3v2 ones,
// which the one behind opens with.
type Result[F any] struct {
	At, Split     int64
	Tags          int
	On            bool
	Over          bool
	Closes, Opens Says
	Frame         F
}

// Joints is a run's passes, what they have read, and the streams they told
// apart. They read the source a run's window reads through windows of their
// own, so the walk's stays where it is.
type Joints struct {
	tally
	src    container.Source
	win    *srcwin.Window
	prefix string
	spent  int64
}

// New returns the passes of a run read through win, a window over src, whose
// owner's public name and separator is prefix.
func New(src container.Source, win *srcwin.Window, prefix string) Joints {
	return Joints{src: src, win: win, prefix: prefix}
}

// OpensTag reports whether b opens with the magic of a tag Pass knows, the
// bytes a pass is worth asking about.
func OpensTag(b []byte) bool {
	if len(b) < 3 {
		return false
	}
	magic := string(b[:3])
	return magic == "ID3" || magic == "TAG" || magic == "APE"
}

// Pass passes the tags at off, short of the end of the window's data, at most
// MaxTags of them, and reports whether s goes on past them. What it reads
// telling where tags end is charged to the run's share, read by read: once it
// is spent, the pass takes each tag as long as it declares. A read that fails
// is the error, and so is ctx ending while frames are followed.
func Pass[F any](ctx context.Context, j *Joints, off int64, s Stream[F]) (Result[F], error) {
	end := j.win.DataEnd()
	p := &pass{j: j, ctx: ctx, end: end, share: probeFloor + off/probeShare,
		probe: srcwin.New(j.src, end, j.prefix+"reading frame data")}
	p.tight = j.spent >= p.share
	r := passTags(p, off, s)
	if err := p.probe.Err(); err != nil {
		return Result[F]{}, err
	}
	if p.err != nil {
		return Result[F]{}, p.err
	}
	if r.Split < 0 {
		r.Split = r.At
	}
	return r, nil
}

// pass is one Pass: the share it may read to, and whether it is spent
// (tight).
type pass struct {
	j          *Joints
	ctx        context.Context
	end, share int64
	probe      srcwin.Window
	tight      bool
	err        error
	buf        []byte // what Runs reads into
}

// charge takes n bytes from the share and reports whether it had them; a
// pass that runs out is tight from then on.
func (p *pass) charge(n int64) bool {
	if p.tight || p.j.spent+n > p.share {
		p.tight = true
		return false
	}
	p.j.spent += n
	return true
}

// look reads for telling where a tag ends, charged; read reads what taking a
// size as declared reads, uncharged.
func (p *pass) look(at int64, n int) []byte {
	if at >= p.end {
		return nil
	}
	n = int(min(int64(n), p.end-at))
	if !p.charge(int64(n)) {
		return nil
	}
	return p.bytes(at, n)
}

func (p *pass) read(at int64, n int) []byte {
	if at >= p.end {
		return nil
	}
	return p.bytes(at, int(min(int64(n), p.end-at)))
}

func (p *pass) bytes(at int64, n int) []byte {
	if p.j.win.Holds(at, n) {
		return p.j.win.Peek(at, n)
	}
	return p.probe.Peek(at, n)
}

// runs asks s whether frames run from at to to, reading runWindow bytes at a
// time, each window charged and read only while ctx lasts.
func (p *pass) runs(follow func(read Reader, at, to int64) bool, at, to int64) bool {
	lim, base := min(p.end, to+runSlack), int64(-1)
	read := func(off int64, n int) []byte {
		if off >= lim || p.err != nil {
			return nil
		}
		n = int(min(int64(n), lim-off))
		if base >= 0 && off >= base && off+int64(n) <= base+int64(len(p.buf)) {
			return p.buf[off-base:][:n]
		}
		if p.err = container.WalkCanceled(p.ctx, p.j.prefix); p.err != nil {
			return nil
		}
		want := min(max(int64(n), runWindow), lim-off)
		if !p.charge(want) {
			return nil
		}
		if int64(cap(p.buf)) < want {
			p.buf = make([]byte, want)
		}
		p.buf = p.buf[:want]
		if err := container.ReadFull(p.j.src, p.buf, off); err != nil {
			p.err = waxerr.Wrap(waxerr.CodeSourceUnreadable, p.j.prefix+"reading frame data", err)
			return nil
		}
		base = off
		return p.buf[:n]
	}
	return follow(read, at, to) && p.err == nil
}

// passTags is Pass's rule, its Split -1 where no ID3v2 tag was met.
func passTags[F any](p *pass, off int64, s Stream[F]) Result[F] {
	r := Result[F]{At: off, Split: -1}
	for range MaxTags {
		n, kind := jointTag(p.read, r.At)
		to := r.At + n
		if n == 0 || kind == oddID3v1 && !landsAt(p.read, to, p.end, s) {
			break
		}
		switch kind {
		case id3v1, oddID3v1:
			r.Closes = both(r.Closes, id3v1Says(p.read(r.At, trailer.ID3v1Len)))
		case ape:
			r.Closes = both(r.Closes, speaking(apeItems(p.read, r.At, n)))
		case id3v2:
			if r.Split < 0 {
				r.Split = r.At
			}
			landed, asked := false, false
			lands := func() bool {
				if !asked {
					landed, asked = landsAt(p.look, to, p.end, s), true
				}
				return landed
			}
			short, sure, says := to, false, Says{}
			if !p.tight {
				short, sure, says = shortEnd(p.look, r.At, to, p.end, lands)
			}
			r.Opens = both(r.Opens, says)
			if short < to {
				if f, frame, head := s.Opens(p.look, short); frame && (head || lands() && p.runs(s.Runs, short, to)) {
					r.At, r.Tags, r.On, r.Frame = short, r.Tags+1, true, f
					return r
				}
			}
			r.Over = r.Over || !sure || short < to
		}
		if to > p.end {
			return r // a tag past the end stops the pass
		}
		r.At, r.Tags = to, r.Tags+1
	}
	if r.At < p.end {
		r.Frame, r.On, _ = s.Opens(p.read, r.At)
	}
	return r
}

// shortEnd is where the ID3v2 tag at off, whose size ends it at to, ends by
// its frames and padding, read within end, and whether they bear that out: to
// where they reach it, and where only the reading behind the likelier does and
// something opens there (lands); to unborne where they cannot be read, and
// where a v2.4 tag's two readings of its frame sizes end apart, neither
// reaching it. says is what they say of the recording, empty where nothing can
// be read of it.
func shortEnd(read Reader, off, to, end int64, lands func() bool) (short int64, sure bool, says Says) {
	t, ok, err := id3.Walk(tagSource{read: read, end: min(end, to)}, off, end, nil)
	if err != nil || !ok || len(t.Readings) == 0 {
		return to, false, Says{}
	}
	r := t.Readings
	switch {
	case r[0].End >= to:
		return to, true, t.Says
	case len(r) > 1 && r[1].End >= to:
		if lands() {
			return to, true, t.Says
		}
	case len(r) > 1 && r[1].End != r[0].End:
		return to, false, t.Says
	}
	return r[0].End, true, t.Says
}

// landsAt reports whether something opens at to, where a tag's size lands:
// another tag, a frame of s, or the end of the data at end.
func landsAt[F any](read Reader, to, end int64, s Stream[F]) bool {
	if to >= end {
		return to == end
	}
	if n, _ := jointTag(read, to); n > 0 {
		return true
	}
	_, frame, _ := s.Opens(read, to)
	return frame
}

// tagKind is the kind of tag jointTag found.
type tagKind int

const (
	id3v1 tagKind = iota
	// oddID3v1 opens with an ID3v1 tag's magic and holds what no such tag
	// should: id3lib's id3v2 keeps the low bits of a character past Latin-1, a
	// curly quote's a control byte, and any year its user types.
	oddID3v1
	id3v2
	ape
)

// jointTag is the length and the kind of the tag at at, 0 for none, as one
// file ends with or the next opens with: an ID3v1 tag's, an ID3v2 tag's by its
// header, or an APEv2 tag's where its footer states what its header does.
func jointTag(read Reader, at int64) (int64, tagKind) {
	b := read(at, trailer.ID3v1Len)
	if len(b) == trailer.ID3v1Len && string(b[:3]) == "TAG" {
		if _, ok := trailer.ReadID3v1(b); !ok {
			return trailer.ID3v1Len, oddID3v1
		}
		return trailer.ID3v1Len, id3v1
	}
	if n := id3.Size(b); n > 0 {
		return n, id3v2
	}
	n := apev2.HeaderSize(b)
	if n == 0 {
		return 0, ape
	}
	if total, _ := apev2.Size(read(at+n-apev2.FooterLen, apev2.FooterLen)); total != n {
		return 0, ape
	}
	return n, ape
}

// tagSource is the bytes read serves, up to end, as id3.Walk reads a source.
type tagSource struct {
	read Reader
	end  int64
}

func (s tagSource) Size() int64 { return s.end }

func (s tagSource) ReadAt(p []byte, off int64) (int, error) {
	n := copy(p, s.read(off, len(p)))
	if n < len(p) {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}
