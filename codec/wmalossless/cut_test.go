package wmalossless_test

import (
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/wmalossless"
)

// TestACutStreamEndsCleanly: a download cut short ends on a packet whose last
// frame runs on into the one the cut took. Drain drops that frame and emits
// the ones before it, so a decode of every prefix of a real file's packets
// ends without an error and delivers a prefix of the whole file's audio. It
// used to end in an overrun, which made a cut file untranscodable.
func TestACutStreamEndsCleanly(t *testing.T) {
	for _, name := range []string{"ll-44100-2ch-16", "ll-44100-2ch-24-pad", "ll-48000-6ch-24"} {
		t.Run(name, func(t *testing.T) {
			track, pkts := demux(t, corpusPath(t, name))
			whole := decodeAll(t, track, pkts)
			cfg, err := wmalossless.ParseConfig(track.CodecConfig)
			if err != nil {
				t.Fatal(err)
			}
			last := 0
			for k := 1; k < len(pkts); k++ {
				dec, err := wmalossless.NewDecoder(cfg, track.Fmt)
				if err != nil {
					t.Fatal(err)
				}
				var got []int32
				emit := func(b *audio.Buffer) error {
					got = append(got, interleave(b)...)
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
				if !slices.Equal(got, whole[:min(len(got), len(whole))]) || len(got) > len(whole) {
					t.Fatalf("%d packets: %d samples that are not the whole file's first", k, len(got))
				}
				if len(got) < last {
					t.Fatalf("%d packets deliver %d samples, %d packets delivered %d", k, len(got), k-1, last)
				}
				last = len(got)
			}
		})
	}
}
