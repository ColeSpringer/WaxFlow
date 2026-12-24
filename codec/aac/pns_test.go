package aac

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
)

// adtsUnits are the units of a mono or stereo ADTS file of testdata, and the
// configuration that decodes them.
func adtsUnits(t *testing.T, name string) (Config, [][]byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{ObjectType: aotAACLC, SampleRate: sampleRates[raw[2]>>2&15], ChannelConfig: int(raw[3] >> 6), FrameLength: 1024}
	cfg.Channels = cfg.ChannelConfig
	var aus [][]byte
	for off := 0; off < len(raw); {
		n := int(raw[off+3]&3)<<11 | int(raw[off+4])<<3 | int(raw[off+5]>>5)
		aus = append(aus, raw[off+7:off+n])
		off += n
	}
	return cfg, aus
}

// decodeFrom decodes aus from unit from on, as a read that lands there does, by a timeline
// that puts it off samples from where it is.
func decodeFrom(t *testing.T, cfg Config, aus [][]byte, from int, off int64) (out [2][]float32) {
	t.Helper()
	f, err := cfg.Format()
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDecoder(cfg, f)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Release()
	if from > 0 {
		d.Reset()
		d.SetPosition(int64(from)*1024 + off)
	}
	for _, au := range aus[from:] {
		if err := d.Decode(au, func(b *audio.Buffer) error {
			for c := range f.Channels {
				out[c] = append(out[c], b.ChanF(c)[:b.N]...)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// bandLevels are the levels of l and r between lo and hi Hz, in dB, and how alike the two
// are there, 1 where they are one signal.
func bandLevels(l, r []float32, rate, lo, hi float64) (dl, dr, alike float64) {
	const n = 1024
	var ll, rr, lr float64
	for off := 0; off+n <= len(l); off += n {
		for k := math.Ceil(lo * n / rate); k*rate/n < hi; k++ {
			var x [2]complex128
			for i := range n {
				s, c := math.Sincos(2 * math.Pi * k * float64(i) / n)
				w := 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/n)
				x[0] += complex(w*float64(l[off+i])*c, -w*float64(l[off+i])*s)
				x[1] += complex(w*float64(r[off+i])*c, -w*float64(r[off+i])*s)
			}
			ll += real(x[0])*real(x[0]) + imag(x[0])*imag(x[0])
			rr += real(x[1])*real(x[1]) + imag(x[1])*imag(x[1])
			lr += real(x[0])*real(x[1]) + imag(x[0])*imag(x[1])
		}
	}
	return 10 * math.Log10(ll), 10 * math.Log10(rr), lr / math.Sqrt(ll*rr)
}

// TestNoiseBandsPlay: libfdk codes much of what is above 4 kHz as noise at this rate. The
// file is pink noise by fdkaac -b 64000, a second of it alike in both channels and one of
// each its own. The levels are those libfdk's decoder and faad play it at, which agree
// within 0.3 dB.
func TestNoiseBandsPlay(t *testing.T) {
	cfg, aus := adtsUnits(t, "fdk_lc_pns.aac")
	out := decodeFrom(t, cfg, aus, 0, 0)
	const second = 44100
	for _, tc := range []struct {
		from     int
		lo, hi   float64
		l, r     float64
		together bool
	}{
		{0, 5000, 9000, 35.4, 35.4, true},
		{0, 9000, 13000, 33.3, 33.3, true},
		{second, 5000, 9000, 36.0, 36.2, false},
		{second, 9000, 13000, 33.9, 34.0, false},
	} {
		from, to := tc.from+4096, tc.from+second-4096
		l, r, alike := bandLevels(out[0][from:to], out[1][from:to], 44100, tc.lo, tc.hi)
		if !(math.Abs(l-tc.l) <= 0.5 && math.Abs(r-tc.r) <= 0.5) || (alike > 0.99) != tc.together || (alike < 0.2) == tc.together {
			t.Errorf("%g to %g Hz from sample %d: %.2f and %.2f dB, alike %.2f, want %.2f and %.2f, together %v", tc.lo, tc.hi, tc.from, l, r, alike, tc.l, tc.r, tc.together)
		}
	}
}

// TestNoiseCarriesItsCodedEnergy: a band's noise has the energy coded for it in every
// window, whatever the draw.
func TestNoiseCarriesItsCodedEnergy(t *testing.T) {
	d, err := NewDecoder(Config{ObjectType: aotAACLC, SampleRate: 44100, Channels: 1, ChannelConfig: 1, FrameLength: 1024},
		audio.Format{Rate: 44100, Channels: 1, Layout: audio.DefaultLayout(1), Type: audio.Float, BitDepth: 32})
	if err != nil {
		t.Fatal(err)
	}
	cd := &channelData{info: icsInfo{windowSequence: eightShort, numWindows: 8, numWindowGroups: 1, maxSfb: 12,
		swb: swbOffsetShort[d.rateIdx], numSwb: swbCountShort(d.rateIdx)}}
	cd.info.windowGroupLen[0] = 8
	for sfb, energy := range map[int]int{3: 40, 11: 61} {
		cd.sfbCb[0][sfb], cd.sf[0][sfb] = noiseHCB, energy
	}
	d.seedPNS(0)
	d.applyPNS(cd)
	for sfb := range cd.info.maxSfb {
		want := 0.0
		if cd.sfbCb[0][sfb] == noiseHCB {
			want = math.Exp2(float64(cd.sf[0][sfb]) / 2)
		}
		for w := range 8 {
			got := 0.0
			for _, v := range cd.spec[w*128+int(cd.info.swb[sfb]) : w*128+int(cd.info.swb[sfb+1])] {
				got += v * v
			}
			if !(math.Abs(got-want) <= 1e-9*want) { // so NaN is wrong
				t.Errorf("band %d of window %d has an energy of %g, want %g", sfb, w, got, want)
			}
		}
	}
}

// TestAPairSharesItsNoise: where both channels of a pair code a band as noise, its M/S flag
// says that they play one draw, each at its own energy, and not that they are mid and side.
func TestAPairSharesItsNoise(t *testing.T) {
	d, err := NewDecoder(Config{ObjectType: aotAACLC, SampleRate: 44100, Channels: 2, ChannelConfig: 2, FrameLength: 1024},
		audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Float, BitDepth: 32})
	if err != nil {
		t.Fatal(err)
	}
	d.seedPNS(0)
	var pair [2]channelData
	for c := range pair {
		cd := &pair[c]
		cd.info = icsInfo{windowSequence: onlyLong, numWindows: 1, numWindowGroups: 1, maxSfb: 40,
			swb: swbOffsetLong[d.rateIdx], numSwb: swbCountLong(d.rateIdx)}
		cd.info.windowGroupLen[0] = 1
		for sfb, energy := range map[int]int{20: 40 + 6*c, 30: 50} {
			cd.sfbCb[0][sfb], cd.sf[0][sfb] = noiseHCB, energy
		}
		d.applyPNS(cd)
	}
	var used [maxWindowGroups][maxSFBCount]bool
	used[0][20] = true
	applyMS(&pair[0], &pair[1], 1, &used)
	for _, tc := range []struct {
		sfb    int
		shared bool
	}{{20, true}, {30, false}} {
		from, to := pair[0].info.swb[tc.sfb], pair[0].info.swb[tc.sfb+1]
		var l, r, lr float64
		for k := from; k < to; k++ {
			a, b := pair[0].spec[k], pair[1].spec[k]
			l, r, lr = l+a*a, r+b*b, lr+a*b
		}
		alike := lr / math.Sqrt(l*r)
		wantL, wantR := math.Exp2(float64(pair[0].sf[0][tc.sfb])/2), math.Exp2(float64(pair[1].sf[0][tc.sfb])/2)
		if !(math.Abs(l-wantL) <= 1e-9*wantL && math.Abs(r-wantR) <= 1e-9*wantR) || (alike > 0.999) != tc.shared {
			t.Errorf("band %d has energies of %g and %g, alike %.3f, want %g and %g, shared %v", tc.sfb, l, r, alike, wantL, wantR, tc.shared)
		}
	}
}

// TestNoiseIsDrawnByPosition: a decode that lands in the stream plays the noise one from
// its start does, or the two would not meet where one's output follows the other's. That
// holds where a timeline in milliseconds, as Matroska's, puts the landing a little off.
func TestNoiseIsDrawnByPosition(t *testing.T) {
	cfg, aus := adtsUnits(t, "fdk_lc_pns.aac")
	whole := decodeFrom(t, cfg, aus, 0, 0)
	for _, at := range []struct {
		unit int
		off  int64
	}{{1, 0}, {20, -22}, {60, 22}} {
		landed := decodeFrom(t, cfg, aus, at.unit, at.off)
		for c := range landed {
			// The first frame lacks the overlap of the unit ahead of it.
			if !slices.Equal(landed[c][1024:], whole[c][(at.unit+1)*1024:]) {
				t.Errorf("channel %d from unit %d is not what a decode from the start plays", c, at.unit)
			}
		}
	}
	// Every frame has its own draw: one repeated would buzz.
	var d Decoder
	drawn := map[float64]bool{}
	for frame := range int64(1000) {
		d.seedPNS(frame)
		drawn[d.pnsNext()] = true
	}
	if len(drawn) != 1000 {
		t.Errorf("1000 frames open with %d draws", len(drawn))
	}
}
