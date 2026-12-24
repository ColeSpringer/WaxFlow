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

var toneFmt = audio.Format{Rate: 44100, Channels: 1, Layout: audio.DefaultLayout(1), Type: audio.Float, BitDepth: 32}

// toneUnits are the units of a tone that comes in from silence over the frame of the
// fifth, by the encoder of LC or of HE-AAC, and the configuration that decodes them.
func toneUnits(t *testing.T, he bool) (aac.Config, [][]byte) {
	t.Helper()
	var enc codec.Encoder
	var err error
	if enc, err = aac.NewEncoder(toneFmt, nil); he {
		enc, err = aac.NewHEEncoder(toneFmt, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	var aus [][]byte
	keep := func(p codec.Packet) error { aus = append(aus, slices.Clone(p.Data)); return nil }
	size := enc.FrameSize()
	b := audio.Get(toneFmt, size)
	defer audio.Put(b)
	b.N = size
	for n := range 12 {
		for i := range size {
			at := float64(n*size + i)
			b.ChanF(0)[i] = float32(0.5 * min(max(at/float64(size)-4, 0), 1) * math.Sin(2*math.Pi*440*at/44100))
		}
		if err := enc.Encode(b, keep); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := aac.ParseASC(enc.CodecConfig())
	if err != nil {
		t.Fatal(err)
	}
	return cfg, aus
}

// louder is au with its global gain, eight bits behind the element's three and its tag's
// four, raised by steps, each a quarter of a power of two.
func louder(t *testing.T, au []byte, steps int) []byte {
	t.Helper()
	au = slices.Clone(au)
	gain := int(au[0]&1)<<7 | int(au[1]>>1) + steps
	if gain > 255 {
		t.Fatalf("no gain is %d", gain)
	}
	au[0], au[1] = au[0]&^1|byte(gain>>7), au[1]&1|byte(gain<<1)
	return au
}

// decodeUnits decodes aus as a read does, on past a unit refused as damage, those marked
// told to be torn first, and returns each one's frame, nil for one refused.
func decodeUnits(t *testing.T, cfg aac.Config, aus [][]byte, marked ...int) (frames [][]float32) {
	t.Helper()
	dec, err := aac.NewDecoder(cfg, toneFmt)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Release()
	for i, au := range aus {
		if slices.Contains(marked, i) {
			dec.Torn()
		}
		var got []float32
		err := dec.Decode(au, func(b *audio.Buffer) error { got = slices.Clone(b.ChanF(0)[:b.N]); return nil })
		if (err != nil) != (got == nil) || err != nil && !errors.Is(err, waxerr.ErrMalformedInput) {
			t.Fatalf("a unit decodes to %d samples (%v)", len(got), err)
		}
		if err != nil {
			dec.Reset()
		}
		frames = append(frames, got)
	}
	return frames
}

// TestAGoodStreamIsTakenAtAnyLevel: a float source in the range of int16 makes a stream
// 32768 times full scale, which is not damaged and plays.
func TestAGoodStreamIsTakenAtAnyLevel(t *testing.T) {
	for _, he := range []bool{false, true} {
		cfg, aus := toneUnits(t, he)
		whole := decodeUnits(t, cfg, aus)
		for _, steps := range []int{4 * 5, 4 * 15} {
			loud := make([][]byte, len(aus))
			for i, au := range aus {
				loud[i] = louder(t, au, steps)
			}
			times := math.Exp2(float64(steps) / 4)
			for i, frame := range decodeUnits(t, cfg, loud) {
				if frame == nil {
					t.Errorf("HE %v, %g times louder: unit %d is refused", he, times, i)
					continue
				}
				for k, v := range frame {
					if want := float64(whole[i][k]) * times; math.Abs(float64(v)-want) > 1e-3*times {
						t.Fatalf("HE %v, %g times louder: sample %d of unit %d is %v, want %v", he, times, k, i, v, want)
					}
				}
			}
		}
	}
}

// TestADamagedUnitOfALoudStreamIsLostAlone: what holds a torn unit's frame and the next
// to a level, whichever told that it is torn, ends with the reset behind a refusal, or the
// good units of a loud stream would be refused one after the other.
func TestADamagedUnitOfALoudStreamIsLostAlone(t *testing.T) {
	for _, he := range []bool{false, true} {
		cfg, aus := toneUnits(t, he)
		for i := range aus {
			aus[i] = louder(t, aus[i], 4*15)
		}
		aus[7] = append(aus[7], aus[8][:20]...)
		for _, marked := range []int{-1, 7} {
			for i, frame := range decodeUnits(t, cfg, aus, marked) {
				if (frame == nil) != (i == 7) {
					t.Errorf("HE %v, unit %d marked torn: unit %d is refused %v, want unit 7 alone", he, marked, i, frame == nil)
				}
			}
		}
	}
}

// TestATornUnitFarPastFullScaleIsRefused: the head of one unit with the tail of another
// can parse and decode to thousands of times full scale, in its own frame or in the good
// one that overlaps it. That frame is refused as one that does not parse is, before any of
// it goes out; one as loud as an encoder's overshoot makes a good one is not.
func TestATornUnitFarPastFullScaleIsRefused(t *testing.T) {
	for _, he := range []bool{false, true} {
		cfg, aus := toneUnits(t, he)
		for _, tc := range []struct {
			what        string
			unit, steps int
			torn        bool
			refused     int // -1 for none
		}{
			{"as loud as its stream", 6, 0, true, -1},
			{"twice full scale", 6, 4 * 2, true, -1},
			{"32 times full scale", 6, 4 * 6, true, 6},
			{"32 times full scale", 6, 4 * 6, false, -1},
			{"200 times full scale in the frame behind", 4, 4 * 10, true, 5},
			{"200 times full scale in the frame behind", 4, 4 * 10, false, -1},
		} {
			units := slices.Clone(aus)
			units[tc.unit] = louder(t, aus[tc.unit], tc.steps)
			if tc.torn {
				units[tc.unit] = append(units[tc.unit], aus[7][:20]...)
			}
			for i, frame := range decodeUnits(t, cfg, units) {
				if (frame == nil) != (i == tc.refused) {
					t.Errorf("HE %v, unit %d %s, torn %v: unit %d is refused %v, want %v", he, tc.unit, tc.what, tc.torn, i, frame == nil, i == tc.refused)
				}
			}
		}
	}
}
