package apen_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/apen"
	"github.com/colespringer/waxflow/internal/id3"
)

// overTag is an ID3v2.3 tag holding a title frame and then body, whose header
// declares over bytes more than it holds.
func overTag(over int, body ...[]byte) []byte {
	title := slices.Concat([]byte("TIT2\x00\x00\x00\x0a\x00\x00\x00"), []byte("Tag Title"))
	b := slices.Concat(append([][]byte{title}, body...)...)
	n := len(b) + over
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, b)
}

// TestAHeaderBehindATagOfAWrongSizeIsFound: a leading ID3v2 tag whose declared
// size runs past the data or into the stream ends where its frames and padding
// do, and the header is looked for from there, past a copy of the stream's
// head a tagger left in the tag, padded or right ahead of the stream. The size
// is damage: one warning that names it, which Strict refuses.
func TestAHeaderBehindATagOfAWrongSizeIsFound(t *testing.T) {
	audio := fixture(t, "sine-s16.ape")
	_, want := walk(t, open(t, audio))
	for _, tc := range []struct {
		name string
		lead []byte
		at   int
	}{
		{"a header alone past the end", id3Lead(1<<20, 10), 10},
		{"frames past the end", overTag(len(audio) + 1000), 30},
		{"frames into the stream", overTag(100), 30},
		{"a copy of the head, into the stream", overTag(500, audio[:1000], make([]byte, 37)), 1067},
		{"a copy of the head right ahead of it", overTag(500, audio[:1000]), 1030},
		{"a copy of 64 bytes right ahead of it", overTag(500, audio[:64]), 94},
		{"a copy of 40 bytes, padded", overTag(500, audio[:40], make([]byte, 10)), 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := slices.Concat(tc.lead, audio)
			d := open(t, raw)
			if _, got := walk(t, d); got != want {
				t.Errorf("read %d samples, want the stream's own %d", got, want)
			}
			msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes, but the file header starts %d bytes in", id3.Size(raw), tc.at)
			if ws := d.Warnings(); len(ws) != 1 || ws[0].Msg != msg || ws[0].Offset != 0 || ws[0].Kind != container.Damage {
				t.Errorf("warnings %v, want %q at 0", ws, msg)
			}
			if _, err := apen.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil || !strings.Contains(err.Error(), msg) {
				t.Errorf("a strict open = %v, want the size refused", err)
			}
		})
	}
}

// TestAWholeFileAheadOfItselfIsNoCopy: a file whole in a leading tag of a
// wrong size, joined to itself, is no copy of its head: it is the file read,
// as the format layer reads it.
func TestAWholeFileAheadOfItselfIsNoCopy(t *testing.T) {
	audio := fixture(t, "sine-s16.ape")
	_, want := walk(t, open(t, audio))
	raw := slices.Concat(overTag(500, audio), audio)
	d := open(t, raw)
	if _, got := walk(t, d); got != want {
		t.Errorf("read %d samples, want the stream's own %d", got, want)
	}
	msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes, but the file header starts 30 bytes in", id3.Size(raw))
	if ws := d.Warnings(); len(ws) == 0 || ws[0].Msg != msg {
		t.Errorf("warnings %v, want %q first", ws, msg)
	}
}

// TestAStubOfTheHeadBehindACutFileIsNoFile: a file cut short behind a tag of a
// wrong size, then the first bytes of its head, a header that parses with no
// frame behind it, is the file: a copy is passed only for a file at the next
// header that holds its first frame.
func TestAStubOfTheHeadBehindACutFileIsNoFile(t *testing.T) {
	audio := fixture(t, "seek.ape")
	cut := audio[:len(audio)-100]
	_, want := walk(t, open(t, cut))
	for _, stub := range []int{100, 200, 400} {
		body := slices.Concat(cut, audio[:stub])
		raw := slices.Concat(overTag(len(body)+5000), body)
		d := open(t, raw)
		msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes, but the file header starts 30 bytes in", id3.Size(raw))
		if ws := d.Warnings(); len(ws) == 0 || ws[0].Msg != msg {
			t.Errorf("a stub of %d: warnings %v, want %q first", stub, ws, msg)
		}
		if _, got := walk(t, d); got < want {
			t.Errorf("a stub of %d: read %d samples, want the cut file's %d at least", stub, got, want)
		}
	}
}
