package aac

import "slices"

// SBR per-element decoding state and frame orchestration (ISO/IEC 14496-3
// 4.6.18): each SCE or CPE with SBR carries its own header, derived band
// tables, and channel histories. A frame runs core decode into staging,
// parses the following fill element's SBR payload, then per channel: QMF
// analysis of the core, high-frequency generation and adjustment into the
// Y buffer, and 64-band synthesis of low band plus Y into 2048 output
// samples. A frame with no usable payload conceals: the high band stays
// zero and the output keeps its shape.

const (
	sbrSlots    = 32 // QMF slots per frame (16 time slots * RATE 2)
	sbrTHFAdj   = 2  // adjuster lead-in slots
	sbrBufSlots = 40 // slots + 8 history slots (T_HFGEN)
)

// sbrChanState is one channel's persistent SBR state.
type sbrChanState struct {
	frame sbrFrameData

	ana qmfAnalyzer32
	syn qmfSynthesizer64

	// Subband buffers, [slot][band], slot 0 aligned sbrTHFGen slots before
	// the current frame; shifted by sbrSlots each frame.
	xlowRe, xlowIm   [sbrBufSlots][32]float32
	xhighRe, xhighIm [sbrBufSlots][64]float32
	yRe, yIm         [sbrBufSlots][64]float32

	// Delta-coding anchors and chirp memory across frames.
	prevEnv   [64]int32
	prevRes   int
	prevNoise [5]int32
	prevInvf  [5]int
	bw        [5]float64
	prevLoud  bool // the envelopes were past sbrLoud
	prevAmp   int  // the resolution prevEnv is in, as sbrFrameData.ampRes
	lost      bool // a payload behind prevEnv was dropped

	// Envelope-gain smoothing FIFO, rows indexed by absolute slot plus the
	// smoothing lead, and the previous frame's last envelope border that
	// anchors the cross-frame carry.
	gTemp, qTemp [44][64]float64
	prevEnvEnd   int

	idxNoise int
	idxSine  int

	sIndexPrev [64]bool // sine active in the last envelope, per m
	prevLaEnd  bool     // previous frame's sinusoid ramp ended at its last border
}

// clear wipes everything a seek invalidates: resetTables' envelope state
// plus the QMF banks, the subband histories, and the tone indices. The
// parsed header and tables survive on the element.
func (st *sbrChanState) clear() {
	st.resetTables()
	st.ana.reset()
	st.syn.reset()
	st.xlowRe = [sbrBufSlots][32]float32{}
	st.xlowIm = [sbrBufSlots][32]float32{}
	st.xhighRe = [sbrBufSlots][64]float32{}
	st.xhighIm = [sbrBufSlots][64]float32{}
	st.idxNoise = 0
	st.idxSine = 0
}

// sbrElement is one SCE's or CPE's SBR decoder.
type sbrElement struct {
	chans   int
	sbrRate int // the extension (output) rate the 64-band bank runs at

	hdr     sbrHeader
	haveHdr bool
	tbl     sbrFreqTables
	haveTbl bool

	coupled bool // this frame's channel pair coupling
	dataOK  bool // this frame carries a usable payload
	before  sbrCoded

	kxPrev, mPrev int
	pendingReset  bool

	ch [2]sbrChanState

	// ps widens this element's mono chain to stereo when the config
	// signalled explicit PS; nil otherwise, and ps_data found in the
	// extension stream is then skipped (implicit PS decodes as v1).
	ps *psDec

	// sawSBR/sawPS record that an SBR fill extension (and a PS payload
	// inside it) appeared, whether or not anything consumed it: DetectSBR
	// reads them to resolve implicit ADTS signalling.
	sawSBR, sawPS bool

	// downsampled selects the single-rate synthesis: the chain runs in the
	// dual-rate QMF domain either way, and the output decimates to 32
	// samples per slot.
	downsampled bool
}

// sbrCoded is what a payload is read against and changes as it parses: the header and its
// band tables, the delta anchors, and the PS parameters.
type sbrCoded struct {
	hdr              sbrHeader
	tbl              sbrFreqTables
	haveHdr, haveTbl bool

	prevEnv   [2][64]int32
	prevNoise [2][5]int32
	prevRes   [2]int
	ps        psData
}

func newSBRElement(chans, sbrRate int, ps, downsampled bool) *sbrElement {
	el := &sbrElement{chans: chans, sbrRate: sbrRate, kxPrev: 64, downsampled: downsampled}
	if ps {
		el.ps = &psDec{}
	}
	return el
}

// outChans is the element's output channel count: the core channels, or
// the stereo pair PS widens the mono core to.
func (el *sbrElement) outChans() int {
	if el.ps != nil {
		return 2
	}
	return el.chans
}

// applyHeader installs a newly received sbr_header. A change in any
// table-shaping field re-derives the band tables and resets the envelope
// state (the time-continuous QMF banks keep running); gain-side fields
// update in place, except limiterBands, which re-derives the limiter
// table without a reset (ffmpeg's rule, and fLim is derived state).
func (el *sbrElement) applyHeader(h sbrHeader) {
	if el.haveHdr && el.haveTbl && h.freqFieldsEqual(el.hdr) {
		if h.limiterBands != el.hdr.limiterBands {
			// Same band structure, new limiter split: rebuild the tables in
			// place. The freq fields agree, so everything but fLim/nL comes
			// out identical and no envelope state is invalidated.
			if tbl, err := deriveFreqTables(h, el.sbrRate); err == nil {
				el.tbl = tbl
			}
		}
		el.hdr = h
		return
	}
	tbl, err := deriveFreqTables(h, el.sbrRate)
	if err != nil {
		// An unusable header mutes the tool: the data behind it is coded
		// against bands we could not derive, and would parse against the old
		// ones as garbage. It rejects the payload it opens, which puts back
		// the header before it.
		el.haveHdr = false
		el.haveTbl = false
		return
	}
	el.hdr = h
	el.haveHdr = true
	el.tbl = tbl
	el.haveTbl = true
	el.pendingReset = true
	for c := range el.ch {
		el.ch[c].resetTables()
	}
}

// resetTables clears the state a band-table change invalidates, before
// this frame's payload decodes against it: delta anchors, chirp memory,
// smoothing history, sine continuation, and the Y overlap.
func (st *sbrChanState) resetTables() {
	st.yRe = [sbrBufSlots][64]float32{}
	st.yIm = [sbrBufSlots][64]float32{}
	st.prevEnv = [64]int32{}
	st.prevRes = 0
	st.prevNoise = [5]int32{}
	st.prevInvf = [5]int{}
	st.bw = [5]float64{}
	st.prevLoud = false
	st.lost = false
	st.gTemp = [44][64]float64{}
	st.qTemp = [44][64]float64{}
	st.prevEnvEnd = 0
	st.sIndexPrev = [64]bool{}
	st.prevLaEnd = false
}

// beginFrame clears the per-frame payload markers before the unit is parsed,
// and keeps what rollback puts back.
func (el *sbrElement) beginFrame() {
	el.dataOK = false
	el.coupled = false
	b := &el.before
	b.hdr, b.haveHdr, b.tbl, b.haveTbl = el.hdr, el.haveHdr, el.tbl, el.haveTbl
	for c := range el.ch {
		b.prevEnv[c], b.prevNoise[c], b.prevRes[c] = el.ch[c].prevEnv, el.ch[c].prevNoise, el.ch[c].prevRes
	}
	if el.ps != nil {
		b.ps = el.ps.data
	}
}

// rollback drops the frame's payload as damage, and with it all it changed of
// what the next is read against: garbage for that one's delta-time references
// to anchor on, band tables the frames up to the next header would be read
// against, or a latched PS start.
func (el *sbrElement) rollback() {
	el.dataOK = false
	b := &el.before
	el.hdr, el.haveHdr, el.tbl, el.haveTbl = b.hdr, b.haveHdr, b.tbl, b.haveTbl
	for c := range el.ch {
		el.ch[c].prevEnv, el.ch[c].prevNoise, el.ch[c].prevRes = b.prevEnv[c], b.prevNoise[c], b.prevRes[c]
		el.ch[c].lost = true
	}
	if el.ps != nil {
		el.ps.data = b.ps
	}
}

// process runs one frame for every channel: in holds each channel's 1024
// core samples, out receives 2048 at the extension rate.
func (el *sbrElement) process(in, out [][]float32) {
	for c := 0; c < el.chans; c++ {
		st := &el.ch[c]
		st.shiftBuffers()
		for slot := range sbrSlots {
			base := 8 + slot
			st.ana.analyze(in[c][32*slot:32*slot+32], st.xlowRe[base][:], st.xlowIm[base][:])
		}
	}
	kxCur, mCur := el.kxPrev, el.mPrev
	var lTemp [2]int
	var deq sbrDequant
	if el.dataOK && el.haveTbl {
		dequantElement(el, &deq)
		if el.stale(&deq, in) {
			// The high band stays out until the stream codes an envelope
			// that refers to no other.
			el.dataOK = false
			for c := range el.ch {
				el.ch[c].resetTables()
			}
		}
	}
	if el.dataOK && el.haveTbl {
		kxCur, mCur = el.tbl.kx, el.tbl.m
		for c := 0; c < el.chans; c++ {
			st := &el.ch[c]
			// Below lTemp the band split stays the previous frame's: the
			// slots its last envelope reached into this frame keep its
			// crossover. Captured before adjustment advances the border.
			if !el.pendingReset {
				lTemp[c] = max(st.prevEnvEnd-sbrSlots, 0)
			}
			hfGenerate(st, &el.tbl)
			hfAdjust(st, &el.tbl, el.hdr, &deq.ch[c], el.pendingReset)
		}
		el.pendingReset = false
	} else if el.haveTbl {
		// A concealed frame breaks the envelope continuity the smoothing
		// FIFO and the crossover splice describe, so the next usable frame
		// restarts as a reset does. Pending resets stay pending: clearing
		// one here would let a header change be consumed by a frame that
		// never applied it.
		el.pendingReset = true
	}
	if el.ps != nil {
		el.processPS(kxCur, mCur, lTemp[0], out)
		el.kxPrev, el.mPrev = kxCur, mCur
		return
	}
	for c := 0; c < el.chans; c++ {
		st := &el.ch[c]
		var xr, xi [64]float32
		for l := range sbrSlots {
			kx, m := kxCur, mCur
			if l < lTemp[c] {
				kx, m = el.kxPrev, el.mPrev
			}
			kx = min(kx, 64)
			m = min(m, 64-kx)
			src := l + sbrTHFAdj
			clear(xr[:])
			clear(xi[:])
			for k := 0; k < kx && k < 32; k++ {
				xr[k] = st.xlowRe[src][k]
				xi[k] = st.xlowIm[src][k]
			}
			for k := kx; k < kx+m; k++ {
				xr[k] = st.yRe[src][k]
				xi[k] = st.yIm[src][k]
			}
			if el.downsampled {
				st.syn.synthesizeDown(xr[:], xi[:], out[c][32*l:32*l+32])
			} else {
				st.syn.synthesize(xr[:], xi[:], out[c][64*l:64*l+64])
			}
		}
	}
	el.kxPrev, el.mPrev = kxCur, mCur
}

// sbrLoud is the energy, summed over the subbands of the high band, that puts it at twice
// full scale, RMS; full scale has an amplitude of 64 in this domain. Envelopes are measured
// from the source, and the loudest within full scale reaches about a quarter of it.
// coreLoud is more than the core of such a source decodes to.
const (
	sbrLoud  = (2 * 64) * (2 * 64)
	coreLoud = 4
)

// stale reports whether the envelopes were coded against a frame that is not there. Most
// are coded in time against the one before. Where that one's payload was dropped, the last
// levels taken stand in for it, near enough unless they are in the other resolution, which
// reads them at twice the decibels or half. Where a recording lacks whole units nothing
// tells but the level: the high band is far past full scale, though a source that is itself
// so loud has a core as loud, or had its envelopes there where the stream last stated them
// outright.
func (el *sbrElement) stale(deq *sbrDequant, core [][]float32) bool {
	high, timed, was, other := 0.0, false, false, false
	for c := range el.chans {
		st := &el.ch[c]
		fd := &st.frame
		grid := &fd.grid
		timed = timed || fd.dfEnv[0]
		was = was || st.prevLoud
		other = other || st.lost && fd.dfEnv[0] && fd.ampRes != st.prevAmp
		st.lost = st.lost && !slices.Contains(fd.dfEnv[:grid.numEnv], false)
		st.prevAmp = fd.ampRes
		st.prevLoud = false
		for l := range grid.numEnv {
			bands, sum := el.tbl.fLow, 0.0
			if grid.freqRes[l] == 1 {
				bands = el.tbl.fHigh
			}
			for b, e := range deq.ch[c].eOrig[l][:len(bands)-1] {
				sum += e * float64(bands[b+1]-bands[b])
			}
			st.prevLoud = st.prevLoud || sum > sbrLoud
			high = max(high, sum)
		}
	}
	if other {
		return true
	}
	if high <= sbrLoud || was || !timed {
		return false
	}
	for _, ch := range core {
		for _, v := range ch {
			if !(v <= coreLoud && v >= -coreLoud) {
				return false
			}
		}
	}
	return true
}

// processPS is the v2 tail of process: the mono chain's spectrum is
// assembled over 38 slots (32 plus the hybrid filter's lookahead, exactly
// the slots the persistent QMF buffers already hold), widened by the PS
// machinery, and synthesized through the two banks. Until ps_data has
// arrived (or after a damaged payload dropped it) the element emits dual
// mono, the spec's answer for a v2 decoder holding no parameters; the
// right bank is fed either way so a mid-stream start is seamless.
func (el *sbrElement) processPS(kxCur, mCur, lTemp int, out [][]float32) {
	st := &el.ch[0]
	ps := el.ps
	for l := range 38 {
		kx, m := kxCur, mCur
		if l < lTemp {
			kx, m = el.kxPrev, el.mPrev
		}
		kx = min(kx, 64)
		m = min(m, 64-kx)
		src := l + sbrTHFAdj
		row := &ps.xBuf[l]
		*row = [64][2]float32{}
		for k := 0; k < kx && k < 32; k++ {
			row[k][0] = st.xlowRe[src][k]
			row[k][1] = st.xlowIm[src][k]
		}
		if l < sbrSlots {
			for k := kx; k < kx+m; k++ {
				row[k][0] = st.yRe[src][k]
				row[k][1] = st.yIm[src][k]
			}
		}
	}
	widened := ps.data.start
	if widened {
		ps.apply(min(kxCur+mCur, 64))
	}
	var lr, li, rr, ri [64]float32
	for l := range sbrSlots {
		for k := range 64 {
			lr[k], li[k] = ps.xBuf[l][k][0], ps.xBuf[l][k][1]
		}
		if widened {
			for k := range 64 {
				rr[k], ri[k] = ps.rBuf[l][k][0], ps.rBuf[l][k][1]
			}
		} else {
			rr, ri = lr, li
		}
		if el.downsampled {
			st.syn.synthesizeDown(lr[:], li[:], out[0][32*l:32*l+32])
			ps.syn.synthesizeDown(rr[:], ri[:], out[1][32*l:32*l+32])
		} else {
			st.syn.synthesize(lr[:], li[:], out[0][64*l:64*l+64])
			ps.syn.synthesize(rr[:], ri[:], out[1][64*l:64*l+64])
		}
	}
}

// shiftBuffers carries the analysis and adjuster tails across the frame
// boundary: the last 8 slots become the new history, and the Y slots past
// the frame (envelopes may extend into it) slide down likewise.
func (st *sbrChanState) shiftBuffers() {
	for i := range sbrBufSlots - sbrSlots {
		st.xlowRe[i] = st.xlowRe[i+sbrSlots]
		st.xlowIm[i] = st.xlowIm[i+sbrSlots]
		st.yRe[i] = st.yRe[i+sbrSlots]
		st.yIm[i] = st.yIm[i+sbrSlots]
	}
	for i := sbrBufSlots - sbrSlots; i < sbrBufSlots; i++ {
		st.yRe[i] = [64]float32{}
		st.yIm[i] = [64]float32{}
	}
}

// resetForSeek clears channel histories after a container seek, keeping
// the parsed header and tables: headers repeat only every half second or
// so, and dropping them would mute the high band until the next one. The
// reset stays pending so the first decoded frame seeds its smoothing FIFO
// and sinusoid state fresh instead of reading the rows just zeroed.
func (el *sbrElement) resetForSeek() {
	for c := range el.ch {
		el.ch[c].clear()
	}
	if el.ps != nil {
		// The PS parameter state survives like the header: delta-time
		// coding anchors on it, and the container's pre-roll re-reads the
		// frames that rebuild the signal path cleared here.
		el.ps.clearSignal()
	}
	el.kxPrev, el.mPrev = 64, 0
	el.dataOK = false
	el.pendingReset = true
}
