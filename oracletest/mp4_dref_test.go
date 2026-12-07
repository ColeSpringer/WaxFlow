package oracletest

import (
	"bytes"
	"encoding/binary"
	"testing"

	waxlabel "github.com/colespringer/waxlabel"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
)

// mp4Rebuild is raw with the n bytes at at replaced by repl, the sizes of the
// boxes holding them and the chunk offsets past them moved to match.
func mp4Rebuild(t *testing.T, raw []byte, at, n int, repl []byte) []byte {
	t.Helper()
	delta := len(repl) - n
	out := append(append(append([]byte(nil), raw[:at]...), repl...), raw[at+n:]...)
	var walk func(lo, hi int)
	walk = func(lo, hi int) {
		for off := lo; off+8 <= hi; {
			size := int(binary.BigEndian.Uint32(raw[off:]))
			if size < 8 || off+size > hi {
				t.Fatalf("box at %d declares %d bytes of %d", off, size, hi-off)
			}
			switch typ := string(raw[off+4 : off+8]); typ {
			case "moov", "trak", "mdia", "minf", "dinf":
				if off < at && at < off+size {
					binary.BigEndian.PutUint32(out[off:], uint32(size+delta))
				}
				walk(off+8, off+size)
			case "stco":
				entries := int(binary.BigEndian.Uint32(raw[off+12:]))
				for i := range entries {
					p := off + 16 + 4*i
					if v := int(binary.BigEndian.Uint32(raw[p:])); v > at {
						q := p
						if p > at {
							q += delta
						}
						binary.BigEndian.PutUint32(out[q:], uint32(v+delta))
					}
				}
			}
			off += size
		}
	}
	walk(0, len(raw))
	return out
}

// TestMP4TrackDataInAnotherFileAgrees: a movie whose only sound track keeps
// its samples in another file, as its dref says, holds no audio to either
// reader: the tag library warns it so and the container refuses it. A dref
// entry that does not name another file (flagged self-contained, an empty or
// unterminated location) leaves the track in this file for both.
func TestMP4TrackDataInAnotherFileAgrees(t *testing.T) {
	url := func(flags byte, loc string) []byte {
		return mp4Box("url ", []byte{0, 0, 0, flags}, []byte(loc))
	}
	self := mp4Box("dinf", mp4FullBox("dref", mp4U32(1), url(1, "")))
	for _, tc := range []struct {
		name     string
		entry    []byte
		external bool
	}{
		{"url", url(0, "other.m4a\x00"), true},
		{"urn", mp4Box("urn ", []byte{0, 0, 0, 0}, []byte("name\x00loc\x00")), true},
		{"alis", mp4Box("alis", []byte{0, 0, 0, 0}, []byte{1, 2, 3, 4}), true},
		{"url flagged self-contained", url(1, "other.m4a\x00"), false},
		{"url with an empty location", url(0, "\x00"), false},
		{"url with an unterminated location", url(0, "other.m4a"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := mp4Movie{}.build()
			at := bytes.Index(raw, self)
			if at < 0 {
				t.Fatal("no dinf in the movie")
			}
			raw = mp4Rebuild(t, raw, at, len(self), mp4Box("dinf", mp4FullBox("dref", mp4U32(1), tc.entry)))

			doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
			if err != nil {
				t.Fatalf("waxlabel.Parse: %v", err)
			}
			noAudio := false
			for _, w := range doc.Warnings() {
				noAudio = noAudio || w.Code == waxlabel.WarnNoAudioFrames
			}
			_, derr := mp4.NewDemuxer(container.BytesSource(raw), nil)
			if noAudio != tc.external || (derr != nil) != tc.external {
				t.Errorf("library no-audio %v, demuxer error %v; want both %v", noAudio, derr, tc.external)
			}
		})
	}
}
