package mp4

import (
	"github.com/colespringer/waxflow/codec/aac"
)

// The first access units an implicit-HE probe reads: the adts demuxer's
// depth (three times fdk's header interval), and a byte cap above what that
// many stereo units can hold, which bounds what a crafted table can make the
// open read.
const (
	heProbeUnits = 32
	heProbeBytes = 64 << 10
)

// implicitHE reports whether an AAC config leaves HE-AAC for the access units
// to signal: an AAC-LC config at a core rate an SBR layer doubles, which is
// the config an ADTS header implies and so what a stream copy of an ADTS
// radio rip into MP4 writes (ffmpeg -c copy, MP4Box -add), and an SBR config
// over a mono core that does not say whether parametric stereo rides in it.
// A config that states either absent outright is taken at its word, as
// ffmpeg takes it.
func implicitHE(cfg aac.Config) bool {
	if cfg.FrameLength != 1024 || cfg.ChannelConfig < 1 || cfg.ChannelConfig > 6 {
		return false
	}
	noSBR, noPS := statedAbsent(cfg.ASC)
	if !cfg.SBR {
		return cfg.SampleRate <= 24000 && !noSBR
	}
	return !cfg.PS && !noPS && cfg.ChannelConfig == 1 && cfg.ExtensionRate == 2*cfg.SampleRate
}

// statedAbsent reads the backward-compatible signalling an AAC-LC config can
// end with (ISO/IEC 14496-3): the SBR sync extension with its present flag
// clear says no SBR, and the PS one behind a set SBR flag with its flag clear
// says no PS. MP4Box -add with :ps writes the first. aac.ParseASC reads a
// clear flag as no extension at all, so the two are told apart here.
func statedAbsent(asc []byte) (noSBR, noPS bool) {
	r := ascBits{b: asc}
	if r.read(5) != 2 { // AAC-LC: neither escaped nor hierarchical
		return false, false
	}
	if r.read(4) == 15 {
		r.read(24)
	}
	chanConfig := r.read(4)
	r.read(1) // frameLengthFlag
	if r.read(1) != 0 {
		r.read(14) // coreCoderDelay
	}
	// Where aac.ParseASC searches for the extension, and nowhere else.
	if r.read(1) != 0 || chanConfig == 0 || r.left() < 16 || r.read(11) != 0x2b7 || r.read(5) != 5 {
		return false, false
	}
	if r.read(1) == 0 {
		return true, false
	}
	if r.read(4) == 15 {
		r.read(24)
	}
	if r.left() < 12 || r.read(11) != 0x548 {
		return false, false
	}
	return false, r.read(1) == 0
}

// ascBits reads an AudioSpecificConfig MSB first; past the end it reads zeros.
type ascBits struct {
	b   []byte
	pos int
}

func (r *ascBits) read(n int) uint32 {
	var v uint32
	for range n {
		bit := uint32(0)
		if r.pos < 8*len(r.b) {
			bit = uint32(r.b[r.pos/8]>>(7-r.pos%8)) & 1
		}
		v = v<<1 | bit
		r.pos++
	}
	return v
}

func (r *ascBits) left() int { return 8*len(r.b) - r.pos }

// probeImplicitHE settles a track whose config leaves HE-AAC implicit
// (implicitHE) from its first access units, as the adts demuxer settles a
// stream: SBR found in them, or PS over a mono core, restates the track as
// the explicit config would have stated it, at the doubled rate, stereo for
// PS, 2048 samples an access unit. Then the time base the sample table holds
// back is built at the rate settled.
func (d *Demuxer) probeImplicitHE(t *track) {
	defer func() {
		if st := &t.st; st.stts != nil {
			rate := t.timescale
			if t.fmt.Rate > 0 {
				rate = int64(t.fmt.Rate)
			}
			d.buildTimeBase(st, st.stts, t.timescale, rate)
			st.stts = nil
		}
	}()
	cfg, err := aac.ParseASC(t.codecConfig)
	if err != nil {
		return
	}
	units := d.firstUnits(t, heProbeUnits, heProbeBytes)
	if len(units) == 0 {
		return
	}
	at := units[0].off
	sbr, ps, err := aac.DetectSBR(cfg, d.unitFeed(units))
	switch {
	case err != nil:
		if !cfg.SBR {
			d.note(at, "SBR probe failed on the first access unit (%v); reading the stream as AAC-LC", err)
		}
		return
	case !sbr, cfg.SBR && !ps:
		return
	}
	ps = ps && cfg.Channels == 1
	asc, err := aac.BuildHEASC(cfg.SampleRate, cfg.ChannelConfig, ps)
	var he aac.Config
	if err == nil {
		he, err = aac.ParseASC(asc)
	}
	f := t.fmt
	if err == nil {
		f, err = he.Format()
	}
	if err != nil {
		// A core rate whose double has no sampling-frequency index: the stream
		// plays at its core rate and width, which must not pass unsaid.
		d.note(at, "implicit SBR detected but not expressible (%v); reading the stream as AAC-LC", err)
		return
	}
	t.fmt = f
	t.codec = aac.TrackID(he)
	t.codecConfig = asc
	t.perAU = int64(he.OutputSamplesPerAU())
	t.note = he.SBRWarning()
}

// firstUnits places up to n of a track's first samples that lie back to back
// from the first and come to at most limit bytes: from its sample table, or in
// a fragmented movie whose table is empty, from the first run its first
// fragment holds (moofHead). nil when nothing places one.
func (d *Demuxer) firstUnits(t *track, n int, limit int64) []fragSampleInfo {
	var units []fragSampleInfo
	switch {
	case t.st.total > 0 && !t.st.uniform:
		for i := 0; i < n && int64(i) < t.st.total; i++ {
			units = append(units, fragSampleInfo{off: t.st.offsets[i], size: t.st.sizes[i]})
		}
	case t.st.total == 0 && d.fragmented:
		run, _ := d.firstFragmentRun(t, n)
		units = run.samples
	}
	var bytes int64
	for i, u := range units {
		bytes += int64(u.size)
		if u.size == 0 || bytes > limit || u.off < 0 || u.off > d.size-int64(u.size) ||
			i > 0 && u.off != units[i-1].off+int64(units[i-1].size) {
			return units[:i]
		}
	}
	return units
}

// firstFragmentRun is the head of the first run the fragments hold for t, up
// to n samples, from the first moof head in the window that holds a traf for
// it (firstRun). ok is false when none does.
func (d *Demuxer) firstFragmentRun(t *track, n int) (headRun, bool) {
	for i := 0; ; i++ {
		h, ok := d.moofHead(i)
		if !ok {
			return headRun{}, false
		}
		if h.holds(t.id) {
			return h.firstRun(t.id, d.trexes, n)
		}
	}
}

// unitFeed hands DetectSBR the units one at a time and nil after the last: the
// first read alone, since one settles a plain AAC-LC stream, and the rest in
// one more read when the PS question needs them. Through the read window, so
// the read that follows the open finds them there.
func (d *Demuxer) unitFeed(units []fragSampleInfo) func() []byte {
	i := 0
	return func() []byte {
		if i >= len(units) {
			return nil
		}
		u := units[i]
		if i == 1 {
			last := units[len(units)-1]
			d.w.Peek(u.off, int(last.off+int64(last.size)-u.off))
		}
		i++
		b := d.w.Peek(u.off, int(u.size))
		if len(b) != int(u.size) {
			i = len(units) // cut short or unreadable: the probe has what it has
			return nil
		}
		return b
	}
}
