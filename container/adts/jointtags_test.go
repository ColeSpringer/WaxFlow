package adts

import (
	"bytes"
	"context"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// titleTag is an ID3v2.3 tag holding a title frame and body behind it, its
// header declaring the frame, body and more bytes behind them.
func titleTag(body []byte, more int) []byte {
	frame := slices.Concat([]byte("TIT2\x00\x00\x00\x08\x00\x00\x00between"), body)
	n := len(frame) + more
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, frame)
}

// reserved sets byte at of tag's header to 0xFF, a version or revision
// ID3v2 reserves; such a tag between joined streams is passed all the same.
func reserved(tag []byte, at int) []byte {
	tag[at] = 0xFF
	return tag
}

// samePackets holds raw's packets to ref's, read from the start and behind a
// seek to from, byte for byte.
func samePackets(t *testing.T, raw, ref []byte, from int64) {
	t.Helper()
	for _, at := range []int64{0, from} {
		d, err := NewDemuxer(container.BytesSource(raw), nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := NewDemuxer(container.BytesSource(ref), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, gotEnd := readFrom(t, d, at)
		want, wantEnd := readFrom(t, r, at)
		if gotEnd != io.EOF || wantEnd != io.EOF {
			t.Fatalf("from %d: reads ended with %v and %v", at, gotEnd, wantEnd)
		}
		if !slices.Equal(got.pts, want.pts) || !slices.EqualFunc(got.data, want.data, bytes.Equal) {
			t.Errorf("from %d: %d packets, want the %d of the frames alone, byte for byte", at, len(got.pts), len(want.pts))
		}
	}
}

// TestATagBetweenJoinedStreamsIsANote: a file joined behind another opens
// with its ID3 tags, perhaps behind the ID3v1 tag the file in front ends
// with, and Strict reads it: the tags are noted, not damage, and the stream
// plays through them as the frames do with nothing between. A tag whose size
// claims frames behind its own ends where its frames end when frames run on
// from there to where its size lands.
func TestATagBetweenJoinedStreamsIsANote(t *testing.T) {
	clean := fixture(t, "stereo.aac")
	offs, _ := frameSpans(t, clean)
	v1 := v1Tag()
	for name, between := range map[string][]byte{
		"a tag":                        titleTag(nil, 0),
		"a tag that claims frames":     titleTag(nil, int(offs[3])),
		"an ID3v1 tag and a tag":       slices.Concat(v1, titleTag(nil, 0)),
		"a tag padded with zeros":      titleTag(make([]byte, 300), 0),
		"a tag that claims the end":    titleTag(nil, len(clean)),
		"a tag of a reserved version":  reserved(titleTag(nil, 0), 3),
		"a tag of a reserved revision": reserved(titleTag(nil, 0), 4),
	} {
		t.Run(name, func(t *testing.T) {
			raw := slices.Concat(clean, between, clean)
			d, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatalf("a strict walk refused a joined stream: %v", err)
			}
			ws := d.Warnings()
			if len(ws) != 1 || ws[0].Kind != container.Note || ws[0].Offset != int64(len(clean)) {
				t.Errorf("findings %v, want one note at %d", ws, len(clean))
			}
			if got, want := d.Tracks()[0].Samples, int64(2*len(offs))*1024; got != want {
				t.Errorf("a walk counted %d samples, want both streams' %d", got, want)
			}
			samePackets(t, raw, slices.Concat(clean, clean), int64(len(offs))*1024-2000)
		})
	}
}

// TestTagsThatReachTheEndOfTheStreamEndIt: a tag with no footer that runs to
// the end of the file ends the stream, frames inside a frame of it the tag's,
// with nothing reported; frames past its own frames that run to its end are
// a stream joined there, and play.
func TestTagsThatReachTheEndOfTheStreamEndIt(t *testing.T) {
	clean := fixture(t, "stereo.aac")
	offs, _ := frameSpans(t, clean)
	frames4 := clean[:offs[4]]
	priv := slices.Concat([]byte("PRIV"), []byte{0, 0, byte((len(frames4) + 2) >> 8), byte(len(frames4) + 2), 0, 0, 'x', 0}, frames4)
	for name, tag := range map[string][]byte{
		"a tag":                       titleTag(make([]byte, 100), 0),
		"frames inside a frame of it": titleTag(priv, 0),
	} {
		t.Run(name, func(t *testing.T) {
			sameOnEveryPath(t, slices.Concat(clean, tag), clean)
		})
	}
	raw := slices.Concat(clean, titleTag(frames4, 0))
	d, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatalf("a strict walk refused frames past a trailing tag's frames: %v", err)
	}
	if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Note {
		t.Errorf("findings %v, want one note", ws)
	}
	samePackets(t, raw, slices.Concat(clean, frames4), int64(len(offs))*1024-2000)
}

// TestATagThatHidesFramesStepsOverNone: a tag whose size claims frames behind
// its own, where damage among them keeps them from running to where it
// lands, is not taken at its size: nothing in it bears that out, and the
// frames it would hide play behind the damage, found as they are with no tag
// there.
func TestATagThatHidesFramesStepsOverNone(t *testing.T) {
	clean := fixture(t, "stereo.aac")
	offs, _ := frameSpans(t, clean)
	damaged := slices.Clone(clean)
	damaged[offs[1]] = 0
	raw := slices.Concat(clean, titleTag(nil, int(offs[3])), damaged)
	d, err := NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, end := readFrom(t, d, 0)
	ws := d.Warnings()
	if end != io.EOF || len(got.pts) != 2*len(offs)-2 || len(ws) != 1 || ws[0].Kind != container.Damage || ws[0].Offset != int64(len(clean)) {
		t.Errorf("a read delivered %d packets, ended with %v, findings %v; want %d, the frames behind the damage found at %d",
			len(got.pts), end, ws, 2*len(offs)-2, len(clean))
	}
}

// TestATagWhoseSizeNothingBearsOutIsANote: a tag between joined streams that
// nothing in it bears out the size of, as an unsynchronised v2.3 tag's frames
// are not read, is a note where its size lands on the stream and a scan finds
// no frame inside it, as in the MP3 walk: Strict reads it, and the stream
// behind plays however long the tag.
func TestATagWhoseSizeNothingBearsOutIsANote(t *testing.T) {
	clean := fixture(t, "stereo.aac")
	offs, _ := frameSpans(t, clean)
	for name, body := range map[string][]byte{
		"a title":                     nil,
		"past the scan's reach":       make([]byte, maxResync+1000),
		"a frame cut short inside it": clean[:offs[1]-1],
	} {
		t.Run(name, func(t *testing.T) {
			tag := titleTag(body, 0)
			tag[5] |= 0x80 // unsynchronised
			raw := slices.Concat(clean, tag, clean)
			d, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatalf("a strict walk refused a joined stream: %v", err)
			}
			if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Note || ws[0].Offset != int64(len(clean)) {
				t.Errorf("findings %v, want one note at %d", ws, len(clean))
			}
			samePackets(t, raw, slices.Concat(clean, clean), int64(len(offs))*1024-2000)
		})
	}
}
