package aac

import (
	"math"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
)

var (
	_ codec.Decoder    = (*Decoder)(nil)
	_ codec.Mender     = (*Decoder)(nil)
	_ codec.Positioner = (*Decoder)(nil)
	_ codec.Releaser   = (*Decoder)(nil)
)

// Syntactic element types (ISO 14496-3 Table 4.85).
const (
	elSCE = 0
	elCPE = 1
	elCCE = 2
	elLFE = 3
	elDSE = 4
	elPCE = 5
	elFIL = 6
	elEND = 7
)

const (
	maxWindowGroups = 8
	maxSFBCount     = 64
	sfOffset        = 100 // scalefactor gain offset (2^0.25 steps)
)

// icsInfo is the per-channel window and grouping description.
type icsInfo struct {
	windowSequence  int
	windowShape     int
	maxSfb          int
	numWindows      int
	numWindowGroups int
	windowGroupLen  [maxWindowGroups]int
	swb             []uint16 // scalefactor-band offsets for this window type
	numSwb          int
}

// channelData holds one channel's parsed ICS and decoded spectrum.
type channelData struct {
	info       icsInfo
	globalGain int
	sfbCb      [maxWindowGroups][maxSFBCount]uint8
	sf         [maxWindowGroups][maxSFBCount]int
	spec       [1024]float64
	tns        tnsInfo
	hasTNS     bool
	hasPulse   bool
	pulse      pulseInfo
}

// Decoder decodes AAC-LC and HE-AAC v1/v2 access units into planar float
// buffers. Each packet is one frame: 1024 samples, or 2048 at the doubled
// rate when SBR decode is active. The IMDCT's overlap (and the SBR QMF
// state) makes frame N depend on frame N-1, so Reset clears that state
// after a seek and the container pre-rolls.
type Decoder struct {
	cfg      Config
	fmt      audio.Format
	rateIdx  int
	frameLen int
	// slots routes each element in the frame's channel sequence to its
	// output channel (waveSlots). Its length is the output channel count,
	// which is why there is no separate field for that: one source for
	// both cannot drift from the other. elems is the element type expected
	// at each of those positions, or nil where the routing is the identity
	// and the order cannot matter.
	slots []int
	elems []int

	buf      *audio.Buffer
	ch       [audio.MaxChannels]channelData
	overlap  [audio.MaxChannels][1024]float64
	prevWin  [audio.MaxChannels]int // previous window_shape per output channel
	frame    int64                  // the next unit's, by which its noise is drawn
	pnsState uint32                 // perceptual-noise PRNG state

	// SBR state, nil/unused for plain LC. Core samples land in stage
	// (per core channel) instead of the output buffer; each SCE/CPE
	// gets a persistent sbrElement, keyed by its position in the frame's
	// element sequence, that upsamples staging into the output buffer.
	// psActive marks the v2 shape: the single SCE's element widens its
	// mono chain into output channels 0 and 1.
	sbrActive bool
	psActive  bool
	outLen    int
	stage     [audio.MaxChannels][]float32
	sbrEls    []*sbrElement

	// torn counts the frames, from the one being decoded on, that are held to maxLevel:
	// that of a unit that is cut or does not read to its own end, and the one behind it,
	// which overlaps it. cut is whether the container found the unit to be torn (Torn).
	torn int
	cut  bool
}

// NewDecoder returns a Decoder for a stream. The track format must be what
// Config.Format produces.
func NewDecoder(cfg Config, f audio.Format) (*Decoder, error) {
	if err := f.Valid(); err != nil {
		return nil, err
	}
	if cfg.ObjectType != aotAACLC {
		return nil, malformed("object type %d is not AAC-LC", cfg.ObjectType)
	}
	if cfg.FrameLength != 1024 {
		return nil, unsupported("frame length %d unsupported (only 1024)", cfg.FrameLength)
	}
	rateIdx := samplingIndex(cfg.SampleRate)
	if rateIdx < 0 || rateIdx >= len(swbOffsetLong) {
		return nil, malformed("sample rate %d has no scalefactor-band table", cfg.SampleRate)
	}
	// The element routing covers the CORE channels; PS widens the output
	// to a stereo pair past it, so the two counts differ exactly there.
	coreCh := f.Channels
	if cfg.psDecode() {
		if f.Channels != 2 {
			return nil, malformed("parametric stereo decodes to 2 channels, format says %d", f.Channels)
		}
		coreCh = cfg.Channels
	}
	slots := waveSlots(cfg.ChannelConfig, coreCh)
	if len(slots) != coreCh {
		return nil, malformed("channel configuration %d with %d channels has no known element order",
			cfg.ChannelConfig, coreCh)
	}
	elems := channelElements(cfg.ChannelConfig)
	if elems != nil && len(elems) != len(slots) {
		return nil, malformed("channel configuration %d maps %d elements onto %d channels",
			cfg.ChannelConfig, len(elems), len(slots))
	}
	d := &Decoder{cfg: cfg, fmt: f, rateIdx: rateIdx,
		frameLen: int(cfg.FrameLength), slots: slots, elems: elems}
	d.sbrActive = cfg.heDecode()
	d.psActive = cfg.psDecode()
	d.outLen = cfg.OutputSamplesPerAU()
	if d.sbrActive {
		for c := 0; c < coreCh; c++ {
			d.stage[c] = make([]float32, d.frameLen)
		}
	}
	return d, nil
}

// sbrElem returns the persistent SBR element at a position in the frame's
// element sequence, rebuilding it if the stream changes its element shape.
func (d *Decoder) sbrElem(idx, chans int) *sbrElement {
	for len(d.sbrEls) <= idx {
		d.sbrEls = append(d.sbrEls, nil)
	}
	if el := d.sbrEls[idx]; el != nil && el.chans == chans {
		return el
	}
	// The SBR band tables always derive in the dual-rate QMF domain, even
	// for downsampled synthesis (the element decimates on the way out).
	el := newSBRElement(chans, 2*d.cfg.SampleRate, d.psActive && chans == 1,
		d.cfg.downsampledSBR())
	d.sbrEls[idx] = el
	return el
}

// checkElement rejects an element that is not the one Table 1.19 puts at
// this position in the channel sequence. Positions are routed by index
// (see channelElements), so a deviant order would write every channel
// somewhere plausible and wrong rather than fail.
func (d *Decoder) checkElement(pos int, tag uint32) error {
	if d.elems == nil {
		// Mono and stereo route through the identity, so their element
		// order is unconstrained here on purpose. An LFE is not an order
		// question though: these layouts carry no low-frequency channel,
		// so there is nowhere for one to land but a full-range front
		// channel, at the full-range level.
		if tag == elLFE {
			return malformed("channel configuration %d has no LFE channel", d.cfg.ChannelConfig)
		}
		return nil
	}
	if d.elems[pos] == int(tag) {
		return nil
	}
	return malformed("channel configuration %d codes %s at channel %d, found %s",
		d.cfg.ChannelConfig, elementName(d.elems[pos]), pos, elementName(int(tag)))
}

// Decode decodes one access unit and emits one frame buffer: 1024 samples,
// or 2048 at the extension rate when SBR decode is active.
func (d *Decoder) Decode(pkt []byte, emit func(*audio.Buffer) error) error {
	if d.buf == nil || d.buf.Cap() < d.outLen || d.buf.Fmt != d.fmt {
		audio.Put(d.buf)
		d.buf = audio.Get(d.fmt, d.outLen)
	}
	d.buf.N = d.outLen
	for c := 0; c < d.fmt.Channels; c++ {
		clear(d.buf.ChanF(c)[:d.outLen])
	}

	d.seedPNS(d.frame)
	d.frame++
	for _, el := range d.sbrEls {
		el.beginFrame()
	}
	r := newBitReader(pkt)
	reached := d.torn
	d.torn = 2 // until the unit has read to its end
	var whole bool
	var err error
	if d.sbrActive {
		whole, err = d.decodeSBRFrame(r)
	} else {
		whole, err = d.decodeFrame(r)
	}
	if whole && !d.cut {
		d.torn = reached
	}
	d.cut = false
	if err == nil {
		err = d.checkLevel()
	}
	if err != nil {
		for _, el := range d.sbrEls {
			el.rollback()
		}
		return err
	}
	return emit(d.buf)
}

// decodeFrame is the AAC-LC element loop. whole is whether the unit read to its own end.
func (d *Decoder) decodeFrame(r *bitReader) (whole bool, err error) {
	// elem walks the frame's channel sequence; d.slots turns that position
	// into the output channel, which past stereo is not the same number.
	elem := 0
	for {
		if r.left() < 3 {
			return false, nil
		}
		tag := r.read(3)
		switch tag {
		case elSCE, elLFE:
			r.read(4) // element_instance_tag
			if elem >= len(d.slots) {
				return false, malformed("more channels in bitstream than configured")
			}
			if err := d.checkElement(elem, tag); err != nil {
				return false, err
			}
			cd := &d.ch[0]
			if err := d.decodeChannelData(r, cd, false); err != nil {
				return false, err
			}
			d.dequant(cd)
			d.applyPNS(cd)
			d.finishChannel(cd, d.slots[elem])
			elem++
		case elCPE:
			r.read(4) // element_instance_tag
			if elem+2 > len(d.slots) {
				return false, malformed("channel pair exceeds configured channels")
			}
			if err := d.checkElement(elem, tag); err != nil {
				return false, err
			}
			// The pair's two output slots are passed explicitly: a coupled
			// pair is adjacent in the bitstream but need not be adjacent in
			// WAVE order (configuration 6 sends L/R to 0 and 1, then Ls/Rs to
			// 4 and 5, straddling the LFE).
			if err := d.decodePair(r, d.slots[elem], d.slots[elem+1]); err != nil {
				return false, err
			}
			elem += 2
		case elDSE:
			skipDSE(r)
		case elPCE:
			skipPCE(r)
		case elFIL:
			skipFIL(r)
		case elEND:
			r.byteAlign()
			return r.left() == 0, nil
		default: // CCE
			return false, unsupported("unsupported element type %d", tag)
		}
		if r.overrun() {
			return false, malformed("access unit overruns packet")
		}
		if elem >= len(d.slots) {
			return endsWhole(r), nil
		}
	}
}

// endsWhole passes the elements behind the last channel (fill, padding), which add no
// audio, and reports whether END closes the unit in its last byte, as an encoder's does.
// The head of one unit with the tail of another all but never does.
func endsWhole(r *bitReader) bool {
	for r.left() >= 3 {
		switch r.read(3) {
		case elDSE:
			skipDSE(r)
		case elPCE:
			skipPCE(r)
		case elFIL:
			skipFIL(r)
		case elEND:
			r.byteAlign()
			return r.left() == 0
		default:
			return false
		}
	}
	return false
}

// maxLevel is the most a torn unit's frame, or the one that overlaps it, may decode to,
// full scale being 1: what clipped noise at a low rate reaches. The head of one unit with
// the tail of another, as a dropped connection leaves them, can parse and decode to
// thousands. No other frame is held to a level: a float source in the range of int16 makes
// a good one 32768 times full scale.
const maxLevel = 4

// checkLevel refuses the decoded frame as damage: a torn one past maxLevel, or one that is
// not finite.
func (d *Decoder) checkLevel() error {
	limit := float32(math.MaxFloat32)
	if d.torn > 0 {
		d.torn--
		limit = maxLevel
	}
	for c := range d.fmt.Channels {
		for _, v := range d.buf.ChanF(c)[:d.outLen] {
			if !(v <= limit && v >= -limit) { // so NaN is
				return malformed("a frame decodes to %g times full scale", v)
			}
		}
	}
	return nil
}

// decodePair decodes a channel-pair element, applying the shared window and
// M/S stereo before the per-channel filterbank. leftCh and rightCh are the
// output channels the pair's two members land in, which need not be
// adjacent.
func (d *Decoder) decodePair(r *bitReader, leftCh, rightCh int) error {
	common := r.bit() != 0
	var shared icsInfo
	msMask := 0
	var msUsed [maxWindowGroups][maxSFBCount]bool
	if common {
		if !d.parseICSInfo(r, &shared) {
			return malformed("bad shared ics_info")
		}
		msMask = int(r.read(2))
		if msMask == 1 {
			for g := 0; g < shared.numWindowGroups; g++ {
				for sfb := 0; sfb < shared.maxSfb; sfb++ {
					msUsed[g][sfb] = r.bit() != 0
				}
			}
		}
	}
	left, right := &d.ch[0], &d.ch[1]
	if common {
		left.info = shared
		right.info = shared
	}
	if err := d.decodeChannelData(r, left, common); err != nil {
		return err
	}
	if err := d.decodeChannelData(r, right, common); err != nil {
		return err
	}
	d.dequant(left)
	d.dequant(right)
	// PNS fills noise bands before the stereo tools so intensity, which
	// copies the left channel, sees the filled spectrum (ISO 14496-3 order:
	// dequant, PNS, M/S, intensity).
	d.applyPNS(left)
	d.applyPNS(right)
	if common && msMask != 0 {
		applyMS(left, right, msMask, &msUsed)
	}
	applyIntensity(left, right, msMask, &msUsed)
	d.finishChannel(left, leftCh)
	d.finishChannel(right, rightCh)
	return nil
}

// decodeSBRFrame is the SBR-configured element loop. Unlike the LC loop it
// runs past the filled channel slots, consuming fill, data, and end
// elements, because the SBR payload rides in a fill element after the
// channel element it extends. Core samples land in staging; each element's
// SBR machine then writes the doubled-rate output, with a zero high band
// when its fill is missing or damaged (concealment keeps the AU shape). whole
// is whether the unit read to its own end.
func (d *Decoder) decodeSBRFrame(r *bitReader) (whole bool, err error) {
	elem, elIdx := 0, 0
	var pend *sbrElement
	var pendFill bool
	var pendIn, pendOut [2][]float32
	flush := func(whole bool) {
		if pend == nil {
			return
		}
		if d.cut && !whole {
			pend.rollback() // the payload is another unit's, or none
		}
		pend.process(pendIn[:pend.chans], pendOut[:pend.outChans()])
		pend = nil
	}
	for {
		if r.left() < 3 {
			break
		}
		tag := r.read(3)
		// Once every channel slot is filled the LC loop takes the frame,
		// whatever follows, so its acceptance envelope includes AUs with
		// trailing junk. This loop must keep reading (the last element's SBR
		// payload is still ahead), so it matches that envelope the other
		// way: junk past the last slot ends the frame rather than failing an
		// AU LC would have emitted.
		full := elem >= len(d.slots)
		switch tag {
		case elSCE, elLFE:
			flush(false)
			if full {
				return false, nil
			}
			r.read(4) // element_instance_tag
			if err := d.checkElement(elem, tag); err != nil {
				return false, err
			}
			cd := &d.ch[0]
			if err := d.decodeChannelData(r, cd, false); err != nil {
				return false, err
			}
			d.dequant(cd)
			d.applyPNS(cd)
			outCh := d.slots[elem]
			d.finishChannel(cd, outCh)
			el := d.sbrElem(elIdx, 1)
			pend = el
			// The LFE cannot carry SBR data, so its element permanently
			// conceals (a pure QMF upsample) and a fill after it is not its
			// payload: routing one in would activate a high band the spec
			// says the LFE does not have.
			pendFill = tag == elSCE
			pendIn[0] = d.stage[outCh]
			pendOut[0] = d.buf.ChanF(outCh)[:d.outLen]
			if el.ps != nil {
				// The PS element widens its mono chain in place: channel 0
				// is the core's slot, channel 1 the pair it synthesizes.
				pendOut[1] = d.buf.ChanF(1)[:d.outLen]
			}
			elem++
			elIdx++
		case elCPE:
			flush(false)
			if full {
				return false, nil
			}
			r.read(4) // element_instance_tag
			if elem+2 > len(d.slots) {
				return false, malformed("channel pair exceeds configured channels")
			}
			if err := d.checkElement(elem, tag); err != nil {
				return false, err
			}
			leftCh, rightCh := d.slots[elem], d.slots[elem+1]
			if err := d.decodePair(r, leftCh, rightCh); err != nil {
				return false, err
			}
			pend = d.sbrElem(elIdx, 2)
			pendFill = true
			pendIn[0], pendIn[1] = d.stage[leftCh], d.stage[rightCh]
			pendOut[0] = d.buf.ChanF(leftCh)[:d.outLen]
			pendOut[1] = d.buf.ChanF(rightCh)[:d.outLen]
			elem += 2
			elIdx++
		case elDSE:
			skipDSE(r)
		case elPCE:
			skipPCE(r)
		case elFIL:
			count := filCount(r)
			if pend != nil && pendFill {
				pend.parseFill(r, count)
			} else {
				r.skip(count * 8)
			}
		case elEND:
			r.byteAlign()
			whole = r.left() == 0
			flush(whole)
			return whole, nil
		default: // CCE
			if full {
				flush(false)
				return false, nil
			}
			return false, unsupported("unsupported element type %d", tag)
		}
		if r.overrun() {
			if full {
				flush(false)
				return false, nil
			}
			return false, malformed("access unit overruns packet")
		}
	}
	flush(false)
	return false, nil
}

// PacketSamples implements codec.Mender: an access unit is one frame, whatever it holds.
func (d *Decoder) PacketSamples() int64 { return int64(d.outLen) }

// Torn implements codec.Mender: the next unit is torn, wherever it seems to end.
func (d *Decoder) Torn() { d.cut = true }

// Drain is a no-op: each access unit emits its full frame, and the
// trailing filterbank overlap belongs to no further frame.
func (d *Decoder) Drain(func(*audio.Buffer) error) error { return nil }

// SetPosition implements codec.Positioner: the next unit is the one whose frame
// carries the given sample, and its noise is drawn as that one's.
func (d *Decoder) SetPosition(sample int64) {
	d.frame = (max(sample, 0) + int64(d.outLen)/2) / int64(d.outLen)
}

// Reset clears the filterbank overlap, window history, and SBR channel
// state after a seek. Parsed SBR headers and band tables survive: they
// repeat only every half second or so, and dropping them would mute the
// high band until the next one.
func (d *Decoder) Reset() {
	d.torn = 0 // with the overlap
	for c := range d.overlap {
		d.overlap[c] = [1024]float64{}
		d.prevWin[c] = shapeSine
	}
	for _, el := range d.sbrEls {
		if el != nil {
			el.resetForSeek()
		}
	}
}

// Release returns the output buffer to the pool (codec.Releaser).
func (d *Decoder) Release() {
	audio.Put(d.buf)
	d.buf = nil
}
