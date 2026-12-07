// Package mpa demuxes the MP3 elementary stream: a bare sequence of
// Layer III frames, usually wrapped in ID3 tags, often led by a Xing,
// Info, or VBRI metadata frame.
//
// MP3 frames carry no position, so sample-exact seeking needs an exact
// frame index. The walk that builds one, its resyncs, its seek backoff and
// its persistable index live in container/internal/mpegframes, since a WAV
// data chunk and an AIFF-C SSND payload hold the same frames; what is this
// package's own is the tag baggage around them (leading ID3v2, a trailing
// ID3v1 or APEv2) and the track those frames describe.
package mpa

import (
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container/internal/mpegframes"
)

// Match reports whether head begins with an MP3 elementary stream: a
// parsable Layer III header confirmed by a second one right behind it
// (the sync word alone false-positives on arbitrary binaries, which is
// also why this driver sniffs last). A leading ID3v2 tag was already
// skipped by the caller (format's sniff) or by NewDemuxer. A free-format
// header is confirmed by the length its stream's headers bear out
// (mp3.FreeLength), or where head is too short to show it, at the very start
// by its own side information.
func Match(head []byte) bool {
	tries := maxFreeTries
	for off := 0; off < maxLeadingJunk && off+mp3.HeaderLen <= len(head); off++ {
		h, err := mp3.ParseHeader(head[off:])
		if err != nil {
			continue
		}
		if h.Bitrate == 0 {
			if free, ok := freeLength(head[off:], &tries); ok && free > 0 {
				return true
			} else if ok && off == 0 && len(head) < mp3.FreeSpan(h) && mp3.OpensFree(head) {
				return true
			}
			continue
		}
		next := off + h.Size()
		if next+mp3.HeaderLen > len(head) {
			// The confirming frame lies past the sniff window; a lone
			// candidate at the very start is convincing enough, junk
			// deeper in is not.
			return off == 0
		}
		if n, err := mp3.ParseHeader(head[next:]); err == nil && h.Kin(n) {
			return true
		}
	}
	return false
}

// maxFreeTries bounds the free-format length searches one look at a window
// makes, each of them up to mp3.FreeSpan bytes, so bytes dense with such
// headers cost a constant.
const maxFreeTries = 16

// freeLength is mp3.FreeLength of the frame b opens with, the window's end
// not the stream's, while tries lasts; ok is false once it has not.
func freeLength(b []byte, tries *int) (free int, ok bool) {
	if *tries <= 0 {
		return 0, false
	}
	*tries--
	return mp3.FreeLength(b, false), true
}

// FindStart returns the offset of the first frame window holds whole with a
// kin header right behind it. Unlike Match it takes no frame on its own word
// and looks as far as window reaches: it is how a stream behind stray bytes
// is told from a sync word in them. A free-format frame's length is the one
// its stream's headers bear out (mp3.FreeLength).
func FindStart(window []byte) (int, bool) {
	tries := maxFreeTries
	for off := 0; off+mp3.HeaderLen <= len(window); off++ {
		if window[off] == 0xFF && opens(window[off:], &tries) {
			return off, true
		}
	}
	return 0, false
}

// Head reports whether b opens with a frame header, read alone: no length
// search for a free-format frame.
func Head(b []byte) bool {
	_, err := mp3.ParseHeader(b)
	return err == nil
}

// Opens reports whether b opens with a stream FindStart takes: a frame and a
// kin header right behind it.
func Opens(b []byte) bool {
	tries := maxFreeTries
	return opens(b, &tries)
}

// opens is Opens, its free-format length searches taken from tries.
func opens(b []byte, tries *int) bool {
	h, err := mp3.ParseHeader(b)
	if err != nil {
		return false
	}
	size := h.Size()
	if h.Bitrate == 0 {
		free, _ := freeLength(b, tries)
		size = h.SizeWith(free)
	}
	if size == 0 || size+mp3.HeaderLen > len(b) {
		return false
	}
	n, err := mp3.ParseHeader(b[size:])
	return err == nil && h.Kin(n)
}

// Chain counts the kin frames that follow one another from the start of
// window, up to limit, and the bytes they take. A stream chains to its end;
// a frame pair that some other format's payload spells does not go on. A
// free-format stream's frames are as long as its first one's headers bear
// out (mp3.FreeLength).
func Chain(window []byte, limit int) (frames, n int) {
	var first mp3.Header
	var free int
	for frames < limit {
		h, err := mp3.ParseHeader(window[n:])
		if err != nil || frames > 0 && !first.Kin(h) {
			break
		}
		if frames == 0 {
			first = h
			if h.Bitrate == 0 {
				free = mp3.FreeLength(window, false)
			}
		}
		size := h.SizeWith(free)
		if size == 0 || n+size > len(window) {
			break
		}
		frames, n = frames+1, n+size
	}
	return frames, n
}

// maxLeadingJunk bounds the Match scan; the tolerant demuxer itself
// scans further (maxResync) once the driver is chosen.
const maxLeadingJunk = 8 << 10

// MatchNeed is the sniff window Match wants: room for leading junk plus
// two maximum-size frames.
const MatchNeed = maxLeadingJunk + 2*1441 + mp3.HeaderLen

// DecoderDelay is the fixed Layer III decoder latency in samples
// (528 plus 1) that gapless trims add to the encoder delay signaled in
// the LAME tag; every mainstream decoder applies the same constant, so
// trimmed output lines up across implementations.
//
// It is exported because it is the difference between the two conventions a
// caller of this package may be holding: the LAME tag states the encoder's
// share alone, while container.Track and codec.Trailer state the samples a
// decoder drops. MuxerOptions.DecodedTrims is how a caller says which it
// has.
const DecoderDelay = mpegframes.DecoderDelay
