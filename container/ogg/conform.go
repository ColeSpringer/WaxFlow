package ogg

import (
	"math"
	"math/bits"
	"slices"
	"time"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/dsp/gain"
	"github.com/colespringer/waxflow/dsp/mix"
	"github.com/colespringer/waxflow/internal/satmath"
)

// conformRates are the rates a later link converts between. The resampler
// keeps a filter bank for each pair of rates it converts between, so a file
// of links at rates no producer picks would make it keep one for each: a
// link at any other rate ends the track.
var conformRates = []int{8000, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000,
	64000, 88200, 96000, 176400, 192000, 352800, 384000}

// conforms reports whether a later link whose own format is f plays on as
// the track of format t: as it is, or converted to t by the engine's channel
// rules (dsp/mix) and resampler. An Ogg FLAC link of another format ends
// the track: its samples are exact integers, which a conversion would not
// keep.
func conforms(f, t audio.Format) bool {
	switch {
	case f == t:
		return true
	case f.Type != audio.Float || t.Type != audio.Float || f.BitDepth != t.BitDepth:
		return false
	case f.Rate != t.Rate && !(slices.Contains(conformRates, f.Rate) && slices.Contains(conformRates, t.Rate)):
		return false
	case f.Channels != t.Channels:
		_, err := mix.For(layoutOf(f), layoutOf(t))
		return err == nil
	}
	return layoutOf(f) == layoutOf(t)
}

// layoutOf is f's channel layout, its count's convention where it states
// none.
func layoutOf(f audio.Format) audio.ChannelMask {
	if f.Layout != 0 {
		return f.Layout
	}
	return audio.DefaultLayout(f.Channels)
}

// ratio places a link of another rate on the track's timeline: l of the
// track's samples for every m of the link's own, in lowest terms. The zero
// ratio is a link at the track's rate, whose samples are the track's.
//
// The reader converts such a link as the resampler converts a stream on its
// own (resample.OutputLen): the conversion starts afresh at the link's
// first sample and ends with it, so its own sample q, counted from its
// first after its front trim, lands at ceil(q*l/m) behind where the link
// begins. A seek restarts it on a multiple of m, where that arithmetic is
// exact, so the samples it then delivers sit where a read from the link's
// start puts them.
type ratio struct{ l, m int64 }

// ratioOf is the ratio that places a link at rate on a track at rate track.
func ratioOf(rate, track int) ratio {
	if rate == track || rate <= 0 || track <= 0 {
		return ratio{}
	}
	g := gcd(rate, track)
	return ratio{l: int64(track / g), m: int64(rate / g)}
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// on reports whether the link converts its rate.
func (r ratio) on() bool { return r.m != 0 }

// track is where the link's own sample q lands behind its start on the
// track's timeline, ceil(q*l/m), held at the top of the range.
func (r ratio) track(q int64) int64 {
	if q <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(q), uint64(r.l))
	if hi >= uint64(r.m) {
		return math.MaxInt64
	}
	n, rem := bits.Div64(hi, lo, uint64(r.m))
	if rem > 0 {
		n++
	}
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

// count is a count of the link's own samples on the track's timeline, to
// the nearest sample: what trims and truncations amount to there.
func (r ratio) count(n int64) int64 { return satmath.MulDivRound(n, r.l, r.m) }

// own is the link's own sample under the track's sample local, counted
// from where the link begins: floor(local*m/l).
func (r ratio) own(local int64) int64 { return satmath.MulDiv(local, r.m, r.l) }

// up and down round q to a multiple of m, where a conversion restarts.
func (r ratio) up(q int64) int64 {
	if rem := q % r.m; rem > 0 {
		return satmath.Add(q, r.m-rem)
	}
	return q
}

func (r ratio) down(q int64) int64 { return q - q%r.m }

// runUp is how far ahead of a seek's target, in its own samples, a link of
// format f on a track of format t lands: where its remix runs the true-peak
// limiter, as a conversion chain does for a remix that can clip, the
// limiter's settling time (dsp.Settler), so the conversion that restarts
// there delivers from the target on what a read from the link's start
// delivers. The resampler's reach needs none: a link lands a long block
// ahead of its target for its own decoder (vorbisMapping.preroll).
func runUp(f, t audio.Format) (int64, error) {
	if f.Channels == t.Channels {
		return 0, nil
	}
	mx, err := mix.For(layoutOf(f), layoutOf(t))
	if err != nil || mx.MaxGain() <= 1 {
		return 0, err
	}
	lim, err := gain.NewLimiter(t.Rate, t.Channels, gain.DefaultCeilingDB)
	if err != nil {
		return 0, err
	}
	settle := lim.Horizon()
	return (int64(settle)*int64(f.Rate) + int64(time.Second) - 1) / int64(time.Second), nil
}
