package aac_test

import (
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/waxerr"
)

// TestAFrameFarPastFullScaleIsRefused: a damaged access unit that still parses can decode
// to thousands of times full scale. It is refused as one that does not parse is, before
// any of it goes out; one as loud as an encoder's overshoot makes a good one is not.
func TestAFrameFarPastFullScaleIsRefused(t *testing.T) {
	f := audio.Format{Rate: 44100, Channels: 1, Type: audio.Float, BitDepth: 32}
	enc, err := aac.NewEncoder(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var aus [][]byte
	keep := func(p codec.Packet) error { aus = append(aus, slices.Clone(p.Data)); return nil }
	for n := range 8 {
		b := audio.Get(f, 1024)
		b.N = 1024
		for i := range 1024 {
			b.ChanF(0)[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(n*1024+i)/44100))
		}
		if err := enc.Encode(b, keep); err != nil {
			t.Fatal(err)
		}
		audio.Put(b)
	}
	cfg, err := aac.ParseASC(enc.CodecConfig())
	if err != nil {
		t.Fatal(err)
	}
	// The global gain, eight bits behind the element's three and its tag's four, is a
	// quarter of a power of two a step.
	louder := func(au []byte, steps int) []byte {
		au = slices.Clone(au)
		gain := int(au[0]&1)<<7 | int(au[1]>>1)
		gain = min(gain+steps, 255)
		au[0], au[1] = au[0]&^1|byte(gain>>7), au[1]&1|byte(gain<<1)
		return au
	}
	for _, tc := range []struct {
		steps   int
		refused bool
	}{{0, false}, {4 * 3, false}, {4 * 6, true}, {255, true}} { // as it is, 4, 32 and countless times full scale
		dec, err := aac.NewDecoder(cfg, f)
		if err != nil {
			t.Fatal(err)
		}
		out := 0
		for i, au := range aus[:6] {
			if i == 5 {
				au = louder(au, tc.steps)
			}
			err = dec.Decode(au, func(b *audio.Buffer) error { out += b.N; return nil })
		}
		if tc.refused != errors.Is(err, waxerr.ErrMalformedInput) || tc.refused == (out == 6*1024) {
			t.Errorf("a unit %d steps louder: %d samples (%v), want it refused %v", tc.steps, out, err, tc.refused)
		}
		dec.Release()
	}
}
