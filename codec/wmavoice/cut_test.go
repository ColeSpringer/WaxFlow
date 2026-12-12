//go:build !wmavoicetablesgen

package wmavoice_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/wmavoice"
)

// TestACutStreamEndsCleanly: a download cut short ends on a packet whose
// carry is the head of a superframe the next packet finishes. Drain drops it,
// so a decode of every prefix of a real file's packets ends without an error
// and delivers a prefix of the whole file's audio. It used to end in an
// overrun, which made a cut file untranscodable.
func TestACutStreamEndsCleanly(t *testing.T) {
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			track, pkts := demux(t, corpusPath(t, c.name))
			whole := decodeAll(t, track, pkts)
			for k := 1; k < len(pkts); k++ {
				dec := newDecoder(t, track)
				var got []float32
				emit := func(b *audio.Buffer) error {
					got = append(got, b.ChanF(0)[:b.N]...)
					return nil
				}
				for i, p := range pkts[:k] {
					if err := dec.Decode(p, emit); err != nil {
						t.Fatalf("%d packets: packet %d: %v", k, i, err)
					}
				}
				if err := dec.Drain(emit); err != nil {
					t.Fatalf("%d packets: the drain refused: %v", k, err)
				}
				dec.Release()
				if len(got) > len(whole) || !slices.Equal(got, whole[:len(got)]) {
					t.Fatalf("%d packets: %d samples that are not the whole file's first", k, len(got))
				}
			}
		})
	}
}

// TestAnEmptyPacketStillRefusesAShortCarry: an empty packet flushes the carry
// mid-stream, where a carry the walk runs out of is damage, not the end of
// the data.
func TestAnEmptyPacketStillRefusesAShortCarry(t *testing.T) {
	track, pkts := demux(t, corpusPath(t, "voice-16000-16k"))
	cfg, err := wmavoice.ParseConfig(track.CodecConfig)
	if err != nil {
		t.Fatal(err)
	}
	w := wmavoice.SpilloverBits(cfg)
	for k := 1; k < len(pkts); k++ {
		// The spillover count follows the sequence number, the LSP flag and
		// a single six-bit superframe count, which is every packet here.
		var v uint64
		for _, b := range pkts[k][:8] {
			v = v<<8 | uint64(b)
		}
		if v>>(64-11-w)&(1<<w-1) == 0 {
			continue
		}
		dec := newDecoder(t, track)
		defer dec.Release()
		drop := func(*audio.Buffer) error { return nil }
		for _, p := range pkts[:k] {
			if err := dec.Decode(p, drop); err != nil {
				t.Fatal(err)
			}
		}
		if err := dec.Decode(nil, drop); err == nil || !strings.Contains(err.Error(), "reads past the end") {
			t.Fatalf("an empty packet after packet %d flushed a carry its spillover finishes: %v", k-1, err)
		}
		return
	}
	t.Fatal("no packet carries spillover bits")
}
