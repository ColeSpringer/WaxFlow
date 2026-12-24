package aac

import (
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
)

// TestApplyHeaderBadDeriveConceals: a header whose band tables cannot be
// derived mutes the tool. Keeping the old tables live would parse the payload
// that carries it against the wrong band counts.
func TestApplyHeaderBadDeriveConceals(t *testing.T) {
	el := buildTestElement(t)
	bad := el.hdr
	bad.startFreq, bad.stopFreq = 15, 0
	if _, err := deriveFreqTables(bad, 48000); err == nil {
		t.Fatal("the test header must be underivable; pick another shape")
	}
	el.applyHeader(bad)
	if el.haveTbl || el.haveHdr {
		t.Error("an underivable header left stale tables live")
	}
	good := buildTestElement(t).hdr
	el.applyHeader(good)
	if !el.haveTbl || !el.pendingReset {
		t.Error("a usable header after a bad one must re-arm the element")
	}
}

// TestApplyHeaderLimiterOnlyRederive: a header changing only limiterBands
// takes the no-reset path but still re-derives the limiter table (ffmpeg's
// rule); everything else, envelope state included, is untouched.
func TestApplyHeaderLimiterOnlyRederive(t *testing.T) {
	el := buildTestElement(t)
	el.pendingReset = false
	el.ch[0].prevEnv[0] = 42
	oldKx, oldM := el.tbl.kx, el.tbl.m
	oldLim := append([]int(nil), el.tbl.fLim[:el.tbl.nL+1]...)

	h2 := el.hdr
	h2.limiterBands = 1
	el.applyHeader(h2)
	if el.hdr.limiterBands != 1 {
		t.Fatal("header not installed")
	}
	if el.pendingReset {
		t.Error("a limiter-only change must not reset the element")
	}
	if el.ch[0].prevEnv[0] != 42 {
		t.Error("a limiter-only change cleared envelope state")
	}
	if el.tbl.kx != oldKx || el.tbl.m != oldM {
		t.Errorf("band structure moved: kx/m %d/%d -> %d/%d", oldKx, oldM, el.tbl.kx, el.tbl.m)
	}
	newLim := el.tbl.fLim[:el.tbl.nL+1]
	same := len(newLim) == len(oldLim)
	if same {
		for i := range newLim {
			same = same && newLim[i] == oldLim[i]
		}
	}
	if same {
		t.Errorf("fLim unchanged (%v) after limiterBands 2 -> 1; the limiter table was not re-derived", newLim)
	}
}

// TestDamagedPayloadRestoresAnchors: the delta-coding anchors update while
// a payload parses, so a payload rejected after its envelope run (an
// out-of-range noise run, a declared length shorter than the data) must
// roll them back or the next frame's delta-time references anchor on
// garbage.
func TestDamagedPayloadRestoresAnchors(t *testing.T) {
	el := buildTestElement(t)
	good := sceSBRFill(t, &el.tbl, sbrPayloadOpts{envStart: 60, noiseStart: 20})
	el.beginFrame()
	el.parseFill(newBitReader(good), len(good))
	if !el.dataOK {
		t.Fatal("the good payload must parse")
	}
	anchorEnv, anchorNoise, anchorRes := el.ch[0].prevEnv, el.ch[0].prevNoise, el.ch[0].prevRes

	check := func(name string, payload []byte, count int) {
		el.beginFrame()
		el.parseFill(newBitReader(payload), count)
		if el.dataOK {
			t.Fatalf("%s: damaged payload accepted", name)
		}
		if el.ch[0].prevEnv != anchorEnv || el.ch[0].prevNoise != anchorNoise || el.ch[0].prevRes != anchorRes {
			t.Errorf("%s: delta anchors poisoned by a rejected payload", name)
		}
	}
	// Valid envelope (start 120), then a noise run stepping past 30: the
	// envelope anchors are written before the noise run fails.
	bad := sceSBRFill(t, &el.tbl, sbrPayloadOpts{envStart: 120, noiseStart: 20, noiseDelta: 11})
	check("noise range", bad, len(bad))
	// The same failure by truncation: a fill whose declared length ends
	// before the data does.
	check("truncated fill", good, len(good)-2)

	// And the range rule itself: an envelope run stepping past 127 fails
	// the frame (the dequant of the clamped 254 this replaced overflowed
	// float32 into the synthesis).
	over := sceSBRFill(t, &el.tbl, sbrPayloadOpts{envStart: 120, envDelta: 30, noiseStart: 20})
	check("envelope range", over, len(over))
}

// TestDamagedPayloadRestoresHeader: the header a rejected payload carries is as damaged as
// the rest of it. Left in force, it would have the good payloads up to the stream's next
// one, half a second off, read against other bands than theirs, or not at all.
func TestDamagedPayloadRestoresHeader(t *testing.T) {
	for _, tc := range []struct {
		what        string
		start, stop int
	}{{"of other bands", 3, 4}, {"of no bands", 15, 0}} {
		el := buildTestElement(t)
		good := sceSBRFill(t, &el.tbl, sbrPayloadOpts{envStart: 60, noiseStart: 20})
		el.beginFrame()
		el.parseFill(newBitReader(good), len(good))
		hdr, tbl, anchor, frame := el.hdr, el.tbl, el.ch[0].prevEnv, el.ch[0].frame

		other := sbrHeader{
			ampRes: 1, startFreq: tc.start, stopFreq: tc.stop,
			freqScale: 2, alterScale: 1, noiseBands: 2,
			limiterBands: 2, limiterGains: 2, interpolFreq: 1, smoothingMode: 1,
		}
		bands, err := deriveFreqTables(other, 48000)
		if err != nil {
			bands = tbl
		}
		if (err != nil) != (tc.stop == 0) {
			t.Fatalf("a header %s derives %+v (%v)", tc.what, bands, err)
		}
		var w sbrTestBits
		w.put(extSBRData, 4)
		w.put(1, 1) // bs_header_flag
		writeSBRHeader(&w.w, other)
		writeSCESBRData(&w, &bands, sbrPayloadOpts{envStart: 120, noiseStart: 20, noiseDelta: 11})
		w.w.align()
		el.beginFrame()
		el.parseFill(newBitReader(w.w.buf), len(w.w.buf))
		if el.dataOK {
			t.Fatalf("a damaged payload with a header %s is accepted", tc.what)
		}
		if !el.haveHdr || !el.haveTbl || el.hdr != hdr || !reflect.DeepEqual(el.tbl, tbl) {
			t.Errorf("a rejected payload left its header %s in force: %+v, want %+v", tc.what, el.hdr, hdr)
		}
		if el.ch[0].prevEnv != anchor {
			t.Errorf("a rejected payload's header %s cleared the delta anchors", tc.what)
		}
		el.beginFrame()
		el.parseFill(newBitReader(good), len(good))
		if !el.dataOK || !reflect.DeepEqual(el.ch[0].frame, frame) {
			t.Errorf("behind a header %s, the good payload does not parse as it did", tc.what)
		}
	}
}

// heUnits are the units of a stream with sound in its high band, mono or in parametric
// stereo that moves, by our encoder, and the configuration that decodes them.
func heUnits(t *testing.T, bitrate int, ps bool) (Config, [][]byte) {
	t.Helper()
	f := audio.Format{Rate: 44100, Channels: 1, Type: audio.Float, BitDepth: 32}
	if ps {
		f.Channels = 2
	}
	f.Layout = audio.DefaultLayout(f.Channels)
	enc, err := NewHEEncoder(f, &EncoderOptions{Bitrate: bitrate, ParametricStereo: ps})
	if err != nil {
		t.Fatal(err)
	}
	var aus [][]byte
	b := audio.Get(f, 2048)
	defer audio.Put(b)
	b.N = 2048
	for n := range 12 {
		for c := range f.Channels {
			for i := range 2048 {
				at := 2 * math.Pi * float64(n*2048+i) / 44100
				b.ChanF(c)[i] = float32((0.3*math.Sin(440*at) + 0.3*math.Sin(13000*at)) / float64(1+(n+c)%4))
			}
		}
		if err := enc.Encode(b, func(p codec.Packet) error { aus = append(aus, slices.Clone(p.Data)); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := ParseASC(enc.CodecConfig())
	if err != nil {
		t.Fatal(err)
	}
	return cfg, aus
}

// TestAWholeUnitMarkedTornPlays: a good frame ahead of junk ends where no other begins, as
// one that lost bytes does. It reads to its own end, so it plays as ever, high band and all.
func TestAWholeUnitMarkedTornPlays(t *testing.T) {
	cfg, aus := heUnits(t, 48000, false)
	play := func(marked int) (out []float32) {
		f, err := cfg.Format()
		if err != nil {
			t.Fatal(err)
		}
		d, err := NewDecoder(cfg, f)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Release()
		for i, au := range aus {
			if i == marked {
				d.Torn()
			}
			if err := d.Decode(au, func(b *audio.Buffer) error { out = append(out, b.ChanF(0)[:b.N]...); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	if !slices.Equal(play(6), play(-1)) {
		t.Error("a whole unit marked torn plays otherwise than unmarked")
	}
}

// TestADamagedUnitLeavesNothing: the head of one unit with the tail of another can hold
// what reads as an SBR payload. Its header, in force, would have the good units up to the
// stream's next one, half a second off, read against other bands than theirs, and its
// envelopes and stereo image are what the next unit's would be coded against.
func TestADamagedUnitLeavesNothing(t *testing.T) {
	for _, ps := range []bool{false, true} {
		cfg, aus := heUnits(t, 48000, ps)
		_, others := heUnits(t, 16000, ps)
		for _, tc := range []struct {
			what   string
			steps  int // of a quarter of a power of two, its gain
			marked bool
		}{
			{"marked by its container", 0, true},
			{"refused", 4 * 8, false},
		} {
			f, err := cfg.Format()
			if err != nil {
				t.Fatal(err)
			}
			d, err := NewDecoder(cfg, f)
			if err != nil {
				t.Fatal(err)
			}
			none := func(*audio.Buffer) error { return nil }
			for _, au := range aus[:6] {
				if err := d.Decode(au, none); err != nil {
					t.Fatal(err)
				}
			}
			el := d.sbrEls[0]
			hdr, tbl, anchor, image := el.hdr, el.tbl, el.ch[0].prevEnv, psData{}
			if ps {
				image = el.ps.data
			}
			// The global gain is the eight bits behind the element's three and its tag's four.
			bad := append(slices.Clone(others[7]), others[8][:20]...)
			gain := int(bad[0]&1)<<7 | int(bad[1]>>1) + tc.steps
			bad[0], bad[1] = bad[0]&^1|byte(gain>>7), bad[1]&1|byte(gain<<1)
			if tc.marked {
				d.Torn()
			}
			if err := d.Decode(bad, none); (err != nil) == tc.marked {
				t.Fatalf("%s: a damaged unit decodes to %v", tc.what, err)
			}
			if el.hdr != hdr || !reflect.DeepEqual(el.tbl, tbl) || el.ch[0].prevEnv != anchor {
				t.Errorf("PS %v, %s: a damaged unit leaves its header %+v and envelopes %v, want %+v and %v", ps, tc.what, el.hdr, el.ch[0].prevEnv[:4], hdr, anchor[:4])
			}
			if ps && el.ps.data != image {
				t.Errorf("%s: a damaged unit leaves its stereo image", tc.what)
			}
			d.Release()
		}
	}
}

// TestStaleEnvelopeConceals: an envelope coded in time that jumps far past full scale over
// a core nowhere near it was coded against a frame the stream lacks. The high band stays
// out, and what is coded against this one finds nothing to build on. It plays within full
// scale, over a core that is as loud, and where the stream stated it outright.
func TestStaleEnvelopeConceals(t *testing.T) {
	for _, tc := range []struct {
		what  string
		first uint32 // stated outright; 64 is 1.2 RMS over the test's 23 subbands, 72 is 4.8
		jump  int    // coded in time against it
		core  float32
		stale bool
	}{
		{"as loud as full scale allows", 40, 24, 0.01, false},
		{"far past full scale", 40, 32, 0.01, true},
		{"far past full scale over a core as loud as clipped noise", 40, 32, 3.5, true},
		{"far past full scale over a core that is too", 40, 32, 5, false},
		{"far past full scale, as the stream stated", 72, 0, 0.01, false},
	} {
		el := buildTestElement(t)
		var fills [][]byte
		for _, o := range []sbrPayloadOpts{{envStart: tc.first}, {timed: true, envDelta: tc.jump}, {timed: true}, {timed: true}} {
			o.noiseStart = 20
			fills = append(fills, sceSBRFill(t, &el.tbl, o))
		}
		core, out := make([]float32, 1024), make([]float32, 2048)
		for i := range core {
			core[i] = tc.core * float32(1-2*(i*i/7%2))
		}
		power := func(with bool) (p float64) {
			for _, fill := range fills {
				el.beginFrame()
				if with {
					el.parseFill(newBitReader(fill), len(fill))
				}
				el.process([][]float32{core}, [][]float32{out})
			}
			for _, v := range out {
				p += float64(v) * float64(v) / float64(len(out))
			}
			return p
		}
		band := power(true)
		if (el.ch[0].prevEnv == [64]int32{}) != tc.stale {
			t.Errorf("%s: the anchors are %v, want them dropped %v", tc.what, el.ch[0].prevEnv[:4], tc.stale)
		}
		if band -= power(false); (band < 0.5) != tc.stale {
			t.Errorf("%s: the high band adds a power of %.3g, want it dropped %v", tc.what, band, tc.stale)
		}
	}
}

// TestAnEnvelopeOfALostFrameConceals: behind a payload that was dropped, the next may be
// coded in time against it. The levels known last stand in for it, but not those of another
// resolution: 31 is -48 dB of full scale in steps of 1.5 dB and -1 dB in steps of 3.
func TestAnEnvelopeOfALostFrameConceals(t *testing.T) {
	const bad = 11 // a noise floor out of its range, which drops the payload
	for _, tc := range []struct {
		what     string
		payloads []sbrPayloadOpts
		envelope int32 // that the last leaves behind, 0 where it is not taken
	}{
		{"in another resolution than the levels known", []sbrPayloadOpts{{envStart: 31}, {envStart: 15, coarse: true, noiseDelta: bad}, {timed: true, coarse: true}}, 0},
		{"in the same", []sbrPayloadOpts{{envStart: 31}, {envStart: 31, noiseDelta: bad}, {timed: true}}, 31},
		{"stated outright", []sbrPayloadOpts{{envStart: 31}, {envStart: 15, coarse: true, noiseDelta: bad}, {envStart: 15, coarse: true}}, 15},
		{"behind one stated outright", []sbrPayloadOpts{{envStart: 31}, {envStart: 15, coarse: true, noiseDelta: bad}, {envStart: 31}, {timed: true, coarse: true}}, 31},
		{"with none lost", []sbrPayloadOpts{{envStart: 31}, {timed: true, coarse: true}}, 31},
	} {
		el := buildTestElement(t)
		core, out := make([]float32, 1024), make([]float32, 2048)
		for _, o := range tc.payloads {
			o.noiseStart = 20
			fill := sceSBRFill(t, &el.tbl, o)
			el.beginFrame()
			el.parseFill(newBitReader(fill), len(fill))
			if el.dataOK != (o.noiseDelta != bad) {
				t.Fatalf("%s: %+v is taken %v", tc.what, o, el.dataOK)
			}
			el.process([][]float32{core}, [][]float32{out})
		}
		if el.dataOK != (tc.envelope > 0) || el.ch[0].prevEnv[0] != tc.envelope {
			t.Errorf("%s: an envelope is taken %v and leaves %d, want %d", tc.what, el.dataOK, el.ch[0].prevEnv[0], tc.envelope)
		}
	}
}

// TestConcealKeepsResetPending pins the reset lifecycle: consumed only by
// a frame that decodes data, re-armed by concealment (the FIFO and
// crossover continuity a concealed frame breaks), and armed by a seek.
func TestConcealKeepsResetPending(t *testing.T) {
	el := buildTestElement(t)
	in := make([]float32, 1024)
	out := make([]float32, 2048)
	fill := sceSBRFill(t, &el.tbl, sbrPayloadOpts{envStart: 60, noiseStart: 20})
	run := func(withFill bool) {
		el.beginFrame()
		if withFill {
			el.parseFill(newBitReader(fill), len(fill))
			if !el.dataOK {
				t.Fatal("fill rejected")
			}
		}
		el.process([][]float32{in}, [][]float32{out})
	}

	if !el.pendingReset {
		t.Fatal("a fresh header must arm a reset")
	}
	run(true)
	if el.pendingReset {
		t.Error("a decoded frame must consume the reset")
	}
	run(false)
	if !el.pendingReset {
		t.Error("a concealed frame must re-arm the reset for the resume")
	}
	run(true)
	if el.pendingReset {
		t.Error("the resume frame must consume the re-armed reset")
	}
	el.resetForSeek()
	if !el.pendingReset {
		t.Error("a seek must arm a reset")
	}
}

// TestGainSmoothingFIFO drives the smoothing FIFO directly (no committed
// stream uses bs_smoothing_mode 0, so no differential reaches it). The
// hard-coded expectations pin the tap order: the window's largest
// coefficient weights the current slot, matching ffmpeg's h_smooth, so a
// mirrored table or a reversed FIFO index fails these numbers.
func TestGainSmoothingFIFO(t *testing.T) {
	const w0 = 0.33333333333333       // h_smooth[0], the current slot's tap
	const w01 = w0 + 0.30150283239582 // plus h_smooth[1]
	el := buildTestElement(t)
	hdrOn := el.hdr
	hdrOn.smoothingMode = 0
	st := &el.ch[0]
	tbl := &el.tbl

	// Two 8-border envelopes over a constant unit high band: gains are
	// sqrt(eOrig) exactly (no noise, no limiter or boost engagement).
	frame := func(e0, e1 float64) *sbrChanDequant {
		fd := &st.frame
		*fd = sbrFrameData{}
		fd.grid = sbrGrid{frameClass: fixfix, numEnv: 2, lA: -1, numNoise: 2}
		fd.grid.tE[0], fd.grid.tE[1], fd.grid.tE[2] = 0, 8, 16
		fd.grid.tQ[0], fd.grid.tQ[1], fd.grid.tQ[2] = 0, 8, 16
		fd.ampRes = 1
		dq := &sbrChanDequant{}
		for b := 0; b < tbl.nLow; b++ {
			dq.eOrig[0][b], dq.eOrig[1][b] = e0, e1
		}
		return dq
	}
	fillX := func() {
		for l := range st.xhighRe {
			for k := range st.xhighRe[l] {
				st.xhighRe[l][k] = 1
				st.xhighIm[l][k] = 0
			}
		}
	}
	y := func(slot int) float64 { return float64(st.yRe[slot+sbrTHFAdj][tbl.kx]) }
	expect := func(name string, cases [][2]float64) {
		t.Helper()
		for _, c := range cases {
			if got := y(int(c[0])); math.Abs(got-c[1]) > 1e-5 {
				t.Errorf("%s: slot %d = %.8f, want %.8f", name, int(c[0]), got, c[1])
			}
		}
	}

	// Frame 1, reset: gain steps 1 -> 2 at slot 16. The seed rows hold the
	// first envelope's gains, so the head is flat; the step spreads over
	// the window with the current slot carrying the big tap.
	fillX()
	hfAdjust(st, tbl, hdrOn, frame(1, 4), true)
	expect("frame 1", [][2]float64{
		{0, 1}, {15, 1},
		{16, 1 + w0}, {17, 1 + w01},
		{20, 2}, {31, 2},
	})

	// Frame 2, no reset: constant gain 1. The carry seeds the lead rows
	// from frame 1's final gain-2 rows, so the boundary smooths down.
	fillX()
	hfAdjust(st, tbl, hdrOn, frame(1, 1), false)
	expect("frame 2 carry", [][2]float64{
		{0, 2 - w0}, {1, 2 - w01},
		{4, 1}, {31, 1},
	})

	// Smoothing off (the shipped streams' mode): the same step lands whole
	// at its border.
	el2 := buildTestElement(t)
	st2, tbl2 := &el2.ch[0], &el2.tbl
	st = st2
	tbl = tbl2
	fillX()
	hfAdjust(st2, tbl2, el2.hdr, frame(1, 4), true)
	expect("unsmoothed", [][2]float64{{15, 1}, {16, 2}})
}
