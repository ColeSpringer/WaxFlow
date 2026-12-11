package format

import (
	"fmt"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/codec/vorbis"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/dsp/gain"
	"github.com/colespringer/waxflow/dsp/mix"
	"github.com/colespringer/waxflow/dsp/resample"
	"github.com/colespringer/waxflow/waxerr"
)

// streamFormat is the format the chained stream t's configuration states,
// for the codecs whose chains change it (container.Packet.Config): a later
// link of a chained Ogg file can be at another rate or channel count than
// the track.
func streamFormat(t container.Track) (audio.Format, bool) {
	switch t.Codec {
	case codec.Vorbis:
		cfg, err := vorbis.ParseConfig(t.CodecConfig)
		return cfg.Format(), err == nil
	case codec.Opus:
		cfg, err := opus.ParseOpusHead(t.CodecConfig)
		return cfg.Format(), err == nil
	}
	return audio.Format{}, false
}

// ConformVersions is the cache-key terms (ADR-0004) of the conversion a read
// of t may run: a chained Vorbis or Opus track (container.Track.Chained)
// plays a later link of another rate or channel count converted to its
// first link's format, by the HQ resampler, the channel matrix and the
// true-peak limiter (conformer). Whether a link converts is known only once
// a pass meets it, so every such chain keys on them; any other track keys on
// none.
func ConformVersions(t container.Track) []string {
	if t.Chained == 0 || t.Codec != codec.Vorbis && t.Codec != codec.Opus {
		return nil
	}
	return []string{resample.HQ.Version(), mix.Version, gain.LimiterVersion}
}

// conformer converts a stream of float samples in one format to another as
// a conversion chain does (dsp.NewChain): resampled by the engine's
// resampler (dsp/resample, its HQ profile), remixed by its channel rules
// (dsp/mix), and held under the true-peak limiter where the remix can
// clip. It keeps the resampler's and the limiter's state between pushes,
// so a stream pushed in parts converts as it does whole.
type conformer struct {
	rs  *resample.Resampler // nil where the rates agree
	mx  *mix.Matrix         // nil where the channel counts agree
	lim *gain.Limiter       // nil where the remix cannot clip
	// rated holds what the resampler makes, at the input's channel count,
	// mixed what the matrix makes, and out what the limiter makes.
	rated, mixed, out                 *audio.Buffer
	srcV, ratedV, mixedV, outV, pendV [][]float32
}

// newConformer builds the conversion from in to out, which differ.
func newConformer(in, out audio.Format) (*conformer, error) {
	if in.Type != audio.Float || out.Type != audio.Float {
		return nil, waxerr.New(waxerr.CodeUnsupportedFormat,
			fmt.Sprintf("format: a chained stream of %v does not convert to the track's %v", in, out))
	}
	if in == out {
		return nil, waxerr.New(waxerr.CodeInternal, "format: a conversion of a stream to its own format")
	}
	c := &conformer{srcV: make([][]float32, in.Channels)}
	rated := out
	rated.Channels, rated.Layout = in.Channels, in.Layout
	if in.Rate != out.Rate {
		rs, err := resample.New(in.Rate, out.Rate, in.Channels, resample.HQ)
		if err != nil {
			return nil, err
		}
		c.rs = rs
		c.rated = audio.Get(rated, audio.StandardChunk)
		c.ratedV = views(c.rated)
	}
	if rated != out {
		mx, err := mix.For(layoutOf(rated), layoutOf(out))
		if err != nil {
			c.release()
			return nil, err
		}
		c.mx = mx
		c.mixed = audio.Get(out, audio.StandardChunk)
		c.mixedV = views(c.mixed)
		if mx.MaxGain() > 1 {
			if c.lim, err = gain.NewLimiter(out.Rate, out.Channels, gain.DefaultCeilingDB); err != nil {
				c.release()
				return nil, err
			}
			c.out = audio.Get(out, audio.StandardChunk)
			c.outV, c.pendV = views(c.out), make([][]float32, out.Channels)
		}
	}
	return c, nil
}

// layoutOf is f's channel layout, its count's convention where it states
// none, as dsp.NewChain reads it.
func layoutOf(f audio.Format) audio.ChannelMask {
	if f.Layout != 0 {
		return f.Layout
	}
	return audio.DefaultLayout(f.Channels)
}

// views are b's channels at their whole capacity.
func views(b *audio.Buffer) [][]float32 {
	v := make([][]float32, b.Fmt.Channels)
	for c := range v {
		v[c] = b.F[c*b.Stride : (c+1)*b.Stride]
	}
	return v
}

// push converts frames [from, to) of b and emits what that makes.
func (c *conformer) push(b *audio.Buffer, from, to int, emit func(*audio.Buffer) error) error {
	if c.rs == nil {
		for from < to {
			n := min(to-from, c.mixed.Cap())
			for ch := range c.srcV {
				c.srcV[ch] = b.F[ch*b.Stride+from : ch*b.Stride+from+n]
			}
			if err := c.remix(c.srcV, n, emit); err != nil {
				return err
			}
			from += n
		}
		return nil
	}
	for {
		for ch := range c.srcV {
			c.srcV[ch] = b.F[ch*b.Stride+from : ch*b.Stride+to]
		}
		made, used := c.rs.Process(c.ratedV, c.srcV)
		from += used
		if err := c.remix(c.ratedV, made, emit); err != nil {
			return err
		}
		// Short of a full buffer, the resampler took every frame and made
		// all it can of them.
		if made < len(c.ratedV[0]) && from == to || made == 0 && used == 0 {
			return nil
		}
	}
}

// remix hands on n frames of src at the output's rate, remixed where the
// channel counts differ.
func (c *conformer) remix(src [][]float32, n int, emit func(*audio.Buffer) error) error {
	switch {
	case n == 0:
		return nil
	case c.mx == nil:
		c.rated.N = n
		return emit(c.rated)
	}
	c.mx.Apply(c.mixedV, src, n)
	if c.lim == nil {
		c.mixed.N = n
		return emit(c.mixed)
	}
	for used := 0; ; {
		for ch := range c.pendV {
			c.pendV[ch] = c.mixedV[ch][used:n]
		}
		made, took := c.lim.Process(c.outV, c.pendV)
		used += took
		if made > 0 {
			c.out.N = made
			if err := emit(c.out); err != nil {
				return err
			}
		}
		if made < c.out.Cap() && used == n || made == 0 && took == 0 {
			return nil
		}
	}
}

// drain ends the stream pushed since the conversion last started: the
// resampler makes its last samples, as many as the stream's length converts
// to (resample.OutputLen), the limiter hands on what it holds back, and the
// conversion starts afresh.
func (c *conformer) drain(emit func(*audio.Buffer) error) error {
	for c.rs != nil {
		made := c.rs.Drain(c.ratedV)
		if made == 0 {
			break
		}
		if err := c.remix(c.ratedV, made, emit); err != nil {
			return err
		}
	}
	for c.lim != nil {
		made := c.lim.Drain(c.outV)
		if made == 0 {
			break
		}
		c.out.N = made
		if err := emit(c.out); err != nil {
			return err
		}
	}
	c.restart()
	return nil
}

// restart drops what the conversion holds, for a stream that starts again
// elsewhere.
func (c *conformer) restart() {
	if c.rs != nil {
		c.rs.Reset(0)
	}
	if c.lim != nil {
		c.lim.Reset()
	}
}

// release returns the conversion's buffers. A nil conformer has none.
func (c *conformer) release() {
	if c == nil {
		return
	}
	audio.Put(c.rated)
	audio.Put(c.mixed)
	audio.Put(c.out)
	c.rated, c.mixed, c.out = nil, nil, nil
}
