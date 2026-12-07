package mpc_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpc"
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

// TestAStreamBehindATagOfAWrongSizeIsFound: a leading ID3v2 tag whose declared
// size runs past the data or into the stream ends where its frames and padding
// do, and the magic is looked for from there, past a copy of the stream's head
// a tagger left in the tag, padded or right ahead of the stream, though not
// past the stream whole ahead of itself. The size is damage: one warning that
// names it, which Strict refuses.
func TestAStreamBehindATagOfAWrongSizeIsFound(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc"} {
		audio := fixture(t, name)
		want := decodeAll(t, open(t, audio, false))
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
			{"the stream whole ahead of itself", overTag(500, audio), 30},
			{"a copy of 200 bytes, zeros behind it", overTag(500, audio[:200], make([]byte, 3000)), 3230},
			{"a copy of 40 bytes, zeros behind it", overTag(500, audio[:40], make([]byte, 3000)), 3070},
		} {
			t.Run(name+", "+tc.name, func(t *testing.T) {
				raw := slices.Concat(tc.lead, audio)
				d := open(t, raw, false)
				if got := decodeAll(t, d); !slices.Equal(got, want) {
					t.Errorf("decoded %d samples, other than the stream's own %d", len(got), len(want))
				}
				msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes, but the stream starts %d bytes in", id3.Size(raw), tc.at)
				if ws := d.Warnings(); len(ws) != 1 || ws[0].Msg != msg || ws[0].Offset != 0 || ws[0].Kind != container.Damage {
					t.Errorf("warnings %v, want %q at 0", ws, msg)
				}
				if _, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil || !strings.Contains(err.Error(), msg) {
					t.Errorf("a strict open = %v, want the size refused", err)
				}
			})
		}
	}
}

// TestBytesThatRepeatTheMagicAreNoCopy: a stream cut short behind a tag of a
// wrong size, then its magic again with nothing the format confirms behind it,
// is the stream: bytes that repeat its head no further than the magic are no
// copy of it.
func TestBytesThatRepeatTheMagicAreNoCopy(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc"} {
		audio := fixture(t, name)
		cut := audio[:len(audio)-50]
		raw := slices.Concat(overTag(len(audio)+1000), cut, audio[:4], make([]byte, 200))
		d, err := mpc.NewDemuxer(container.BytesSource(raw), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes, but the stream starts 30 bytes in", id3.Size(raw))
		if ws := d.Warnings(); len(ws) == 0 || ws[0].Msg != msg {
			t.Errorf("%s: warnings %v, want %q first", name, ws, msg)
		}
	}
}

// TestAStubOfTheHeadBehindACutStreamIsNoStream: a stream cut short behind a
// tag of a wrong size, then the first bytes of its head with no audio behind
// them, is the stream: a copy is passed only for a stream at the next magic
// that holds its first audio.
func TestAStubOfTheHeadBehindACutStreamIsNoStream(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc"} {
		audio := fixture(t, name)
		cut := audio[:len(audio)-100]
		want := len(readAll(t, open(t, cut, false)))
		for _, stub := range []int{40, 200} {
			body := slices.Concat(cut, audio[:stub])
			raw := slices.Concat(overTag(len(body)+5000), body)
			d, err := mpc.NewDemuxer(container.BytesSource(raw), nil)
			if err != nil {
				t.Fatalf("%s, a stub of %d: %v", name, stub, err)
			}
			msg := fmt.Sprintf("leading ID3v2 tag declares %d bytes, but the stream starts 30 bytes in", id3.Size(raw))
			if ws := d.Warnings(); len(ws) == 0 || ws[0].Msg != msg {
				t.Errorf("%s, a stub of %d: warnings %v, want %q first", name, stub, ws, msg)
			}
			if got := len(readAll(t, d)); got < want {
				t.Errorf("%s, a stub of %d: %d packets, want the cut stream's %d at least", name, stub, got, want)
			}
		}
	}
}

// TestAZeroLengthFrameIsNoFrame: zeros behind an SV7 head cut short read as no
// frames, so the head holds no whole stream, where its header counts frames as
// where it counts none.
func TestAZeroLengthFrameIsNoFrame(t *testing.T) {
	audio := fixture(t, "seek-sv7.mpc")
	if !mpc.Whole(audio) {
		t.Fatal("the stream itself is not whole")
	}
	for _, head := range []int{40, 200} {
		if mpc.Whole(slices.Concat(audio[:head], make([]byte, 3000))) {
			t.Errorf("%d bytes of its head and zeros read as a whole stream", head)
		}
	}
}
