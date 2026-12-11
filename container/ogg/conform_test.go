package ogg

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/dsp/resample"
)

// The ezstream fixtures are Icecast rips of ezstream 1.0 streaming a
// playlist of files without encoding them again, so each file is a link in
// its own format. Icecast 2.5 served each mount and curl read it from where
// it joined, which can be inside the first link: its header pages, then a
// page from its middle or its end, whose granules start high. The files are
// sox sines at -3 to -6 dB, except where named loud: pink noise peaking at
// -1 dB in both channels, which a fold into one channel takes past full
// scale.
//
//   - ezstream-vorbis.ogg: oggenc -q 0 of 44.1 kHz stereo, and -q -1 of
//     48 kHz mono and 32 kHz stereo, joined 1.3 s in, at the first link's
//     last page;
//   - ezstream-opus.opus: opusenc --bitrate 16 of stereo, mono and stereo,
//     joined 1.3 s in;
//   - ezstream-mono-vorbis.ogg: oggenc -q -1 of 22.05 kHz mono, 44.1 kHz
//     stereo of a loud burst and then a tone at -20 dB, and 32 kHz stereo,
//     joined at its start;
//   - ezstream-mono-opus.opus: opusenc --bitrate 16 of mono, loud stereo and
//     mono, joined 1.3 s in.
//
// waxlabel v1.12.0 reads 197904, 120000, 125685 and 240000 samples, each
// link's length at the first link's rate, and opusdec plays the Opus rips
// to 120000 and 240000. Their links run whole seconds; where a link of
// another rate does not, waxlabel rounds the sum once and can read a sample
// short of the conversion.
var ezstreamFixtures = []struct {
	name   string
	played int64
}{
	{"ezstream-vorbis.ogg", 197904},
	{"ezstream-opus.opus", 120000},
	{"ezstream-mono-vorbis.ogg", 125685},
	{"ezstream-mono-opus.opus", 240000},
}

// TestALinkOfAnotherRateOrChannelCountPlaysConverted: a later link of the
// track's codec at another rate or channel count plays on, converted to the
// first link's format, which Strict walks with nothing to say. Its packets
// are its own, its trims its own samples, and it sits on the track's
// timeline where the links in front of it end, holding what the conversion
// of its own length delivers (resample.OutputLen). A read and the walk
// settle the same length, and the trims at the seams and the end on the
// track's timeline.
func TestALinkOfAnotherRateOrChannelCountPlaysConverted(t *testing.T) {
	for _, fx := range ezstreamFixtures {
		t.Run(fx.name, func(t *testing.T) {
			raw := fixtureLocal(t, fx.name)
			parts := links(t, raw)
			var (
				tracks []container.Track
				each   [][]container.Packet
			)
			for _, p := range parts {
				tr, pkts := alone(t, p)
				tracks, each = append(tracks, tr), append(each, pkts)
			}
			first := tracks[0]
			bases := []int64{0, first.Delay + first.Samples}
			for _, tr := range tracks[1:] {
				bases = append(bases, bases[len(bases)-1]+resample.OutputLen(tr.Samples, tr.Fmt.Rate, first.Fmt.Rate))
			}
			want := bases[len(bases)-1] - first.Delay
			if want != fx.played {
				t.Fatalf("the links alone convert to %d samples, the reference decoders play %d", want, fx.played)
			}
			if slices.IndexFunc(tracks, func(tr container.Track) bool { return tr.Fmt != first.Fmt }) < 0 {
				t.Fatal("every link is in the first link's format")
			}

			d := open(t, raw, true)
			walk(t, d)
			if tr := d.Tracks()[0]; tr.Samples != want || !tr.SamplesExact || tr.Chained != len(parts)-1 || tr.Fmt != first.Fmt {
				t.Errorf("the walk says %d samples (exact %v) of %v, %d chained; want %d of %v, %d",
					tr.Samples, tr.SamplesExact, tr.Fmt, tr.Chained, want, first.Fmt, len(parts)-1)
			}
			if ws := d.Warnings(); len(ws) > 0 {
				t.Errorf("findings %v, want none", ws)
			}

			r := open(t, raw, false)
			got, end := readEvery(r)
			if end != io.EOF {
				t.Fatalf("the read ended %v", end)
			}
			// The trims each link's packets take, on the track's timeline.
			skips, pads := make([]int64, len(parts)), make([]int64, len(parts))
			onTrack := func(k int, n int64) int64 {
				if r := ratioOf(tracks[k].Fmt.Rate, first.Fmt.Rate); r.on() {
					return r.count(n)
				}
				return n
			}
			k, j := 0, 0
			var own int64
			for i, p := range got {
				for j == len(each[k]) {
					if k > 0 && own != tracks[k].Samples {
						t.Errorf("link %d delivers %d of its samples, alone %d", k, own, tracks[k].Samples)
					}
					k, j, own = k+1, 0, 0
				}
				skips[k], pads[k] = skips[k]+p.Skip, pads[k]+p.Padding
				if q := each[k][j]; !bytes.Equal(p.Data, q.Data) || p.Dur != q.Dur {
					t.Fatalf("packet %d is not link %d's packet %d", i, k, j)
				}
				if j == 0 && k > 0 {
					if p.PTS-p.Lost != bases[k] || !bytes.Equal(p.Config, tracks[k].CodecConfig) {
						t.Errorf("link %d opens at %d owing %d with config %x; want %d and its own", k, p.PTS, p.Lost, p.Config, bases[k])
					}
				}
				if k > 0 {
					own += p.Dur - p.Skip - p.Padding
				}
				j++
			}
			if k != len(each)-1 || j != len(each[k]) || own != tracks[k].Samples {
				t.Fatalf("the read ended in link %d at packet %d, %d of its samples delivered", k, j, own)
			}
			var mid int64
			for k := range parts {
				if k > 0 {
					mid += onTrack(k, skips[k])
				}
				if k < len(parts)-1 {
					mid += onTrack(k, pads[k])
				}
			}
			tail := onTrack(len(parts)-1, pads[len(parts)-1])
			for _, tr := range []container.Track{r.Tracks()[0], d.Tracks()[0]} {
				if tr.Samples != want || !tr.SamplesExact || tr.MidPadding != mid || tr.Padding != tail {
					t.Errorf("the track says %d samples (exact %v), %d and %d of trims; want %d, %d and %d",
						tr.Samples, tr.SamplesExact, tr.MidPadding, tr.Padding, want, mid, tail)
				}
			}
		})
	}
}

// TestASeekIntoAConvertedLinkLandsOnItsGrid: a seek into a link of another
// rate lands at or before its target, where the samples the link's
// conversion restarts on, a multiple of its ratio's m, fall on the track's
// timeline, and the packet read next is placed there. The bisection window
// is lowered so these short rips land inside their links, as a seek into a
// link of any song's length does.
func TestASeekIntoAConvertedLinkLandsOnItsGrid(t *testing.T) {
	defer LowerBisectWindowForTest(512)()
	inside := 0
	for _, fx := range ezstreamFixtures {
		t.Run(fx.name, func(t *testing.T) {
			raw := fixtureLocal(t, fx.name)
			d := open(t, raw, false)
			walk(t, d)
			c := d.chain
			total := c.track.Delay + c.track.Samples
			for i := 1; i < len(c.links); i++ {
				l := c.links[i]
				rd, err := d.reopen(i)
				if err != nil {
					t.Fatal(err)
				}
				r := ratioOf(rd.track.Fmt.Rate, c.first.Fmt.Rate)
				for target := l.base; target < min(l.base+l.samples, total); target += 1499 {
					landed, err := d.SeekSample(context.Background(), 0, target)
					if err != nil {
						t.Fatal(err)
					}
					if landed > l.base && d.chain.read.cur == i {
						inside++
						if r.on() && (landed-l.base)%r.l != 0 {
							t.Errorf("a seek to %d landed at %d, %d into link %d, off its grid of %d", target, landed, landed-l.base, i, r.l)
						}
					}
					var p container.Packet
					if err := d.ReadPacket(&p); err != nil {
						t.Fatalf("a read behind a seek to %d: %v", target, err)
					}
					if landed > target || p.PTS-p.Lost != landed {
						t.Errorf("a seek to %d landed at %d, then read a packet at %d owing %d", target, landed, p.PTS, p.Lost)
					}
				}
			}
		})
	}
	if inside == 0 {
		t.Error("no seek landed inside a link behind the first: this pins nothing")
	}
}

// vorbisAtRate is raw with the identification header on the first page at
// off stating rate, the page signed again.
func vorbisAtRate(t testing.TB, raw []byte, off int, rate uint32) []byte {
	t.Helper()
	out := bytes.Clone(raw)
	hdr, size := pageAt(t, out, off)
	id := out[off+hdr:]
	if !bytes.HasPrefix(id, []byte("\x01vorbis")) {
		t.Fatalf("no Vorbis identification header at %d", off)
	}
	binary.LittleEndian.PutUint32(id[12:], rate)
	clear(out[off+22 : off+26])
	binary.LittleEndian.PutUint32(out[off+22:], crc32(0, out[off:off+size]))
	return out
}

// TestALinkAtARateThisBuildDoesNotConvertEndsTheTrack: a link of the
// track's codec at a rate outside the ones a conversion runs between ends
// the track in front of it with a note, as a link of another codec does:
// the resampler keeps a filter bank for each pair of rates, and no producer
// picks such a rate.
func TestALinkAtARateThisBuildDoesNotConvertEndsTheTrack(t *testing.T) {
	raw := fixtureLocal(t, "ezstream-vorbis.ogg")
	parts := links(t, raw)
	odd := vorbisAtRate(t, raw, len(parts[0]), 48001)
	first, _ := alone(t, parts[0])
	for _, walked := range []bool{false, true} {
		d := open(t, odd, true)
		if walked {
			walk(t, d)
		}
		if _, end := readEvery(d); end != io.EOF {
			t.Fatalf("the read ended %v", end)
		}
		if tr := d.Tracks()[0]; tr.Samples != first.Samples || tr.Chained != 0 {
			t.Errorf("the track says %d samples, %d chained; want the first link's %d", tr.Samples, tr.Chained, first.Samples)
		}
		const note = "a chained stream of vorbis 48001Hz 1ch float32 follows, where the track is vorbis 44100Hz 2ch float32; the track ends in front of it"
		if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Note || ws[0].Msg != note || ws[0].Offset != int64(len(parts[0])) {
			t.Errorf("findings %v, want the note %q at %d", ws, note, len(parts[0]))
		}
	}
}

// TestEveryConversionALinkTakesBuilds: every pair of rates a link converts
// between builds the resampler a read converts it with, every pair of
// channel counts it converts between has the run-up a seek lands with, and
// the rules refuse what a conversion cannot keep.
func TestEveryConversionALinkTakesBuilds(t *testing.T) {
	format := func(rate, ch int, typ audio.SampleType, bits int) audio.Format {
		return audio.Format{Rate: rate, Channels: ch, Layout: audio.DefaultLayout(ch), Type: typ, BitDepth: bits}
	}
	for _, from := range conformRates {
		for _, to := range conformRates {
			if f, tr := format(from, 1, audio.Float, 32), format(to, 1, audio.Float, 32); !conforms(f, tr) {
				t.Fatalf("%v does not convert into %v", f, tr)
			}
			if from == to {
				continue
			}
			if _, err := resample.New(from, to, 1, resample.HQ); err != nil {
				t.Fatalf("%d Hz into %d Hz: %v", from, to, err)
			}
		}
	}
	for fch := 1; fch <= 8; fch++ {
		for tch := 1; tch <= 8; tch++ {
			f, tr := format(44100, fch, audio.Float, 32), format(48000, tch, audio.Float, 32)
			if !conforms(f, tr) {
				continue
			}
			if _, err := runUp(f, tr); err != nil {
				t.Fatalf("%v into %v: %v", f, tr, err)
			}
		}
	}
	for _, c := range []struct {
		name string
		f, t audio.Format
		ok   bool
	}{
		{"stereo into mono", format(44100, 2, audio.Float, 32), format(44100, 1, audio.Float, 32), true},
		{"48 kHz into 44.1 kHz", format(48000, 1, audio.Float, 32), format(44100, 2, audio.Float, 32), true},
		{"integers of another rate", format(48000, 2, audio.Int, 16), format(44100, 2, audio.Int, 16), false},
		{"integers of another channel count", format(44100, 1, audio.Int, 16), format(44100, 2, audio.Int, 16), false},
		{"a rate no producer picks", format(48001, 2, audio.Float, 32), format(44100, 2, audio.Float, 32), false},
		{"positions the track has no place for", format(48000, 8, audio.Float, 32), format(48000, 6, audio.Float, 32), false},
	} {
		if got := conforms(c.f, c.t); got != c.ok {
			t.Errorf("%s: conforms answers %v", c.name, got)
		}
	}
}

// TestAChainSaysWhenItsLinksDifferInWidth: a chain answers MixedWidth once a
// read or its walk has met a link of another channel count than its first,
// and not at its open, which meets none, and the track it settles says so
// (container.Track.LinkWidthsDiffer); a chain of one width, and a single
// stream, never do. A restored link table answers as the walk that saved it.
func TestAChainSaysWhenItsLinksDifferInWidth(t *testing.T) {
	for _, c := range []struct {
		name  string
		mixed bool
	}{
		{"ezstream-opus.opus", true},
		{"ezstream-vorbis.ogg", true},
		{"ezstream-mono-opus.opus", true},
		{"chained-opus.opus", false},
		{"golden-opus.opus", false},
	} {
		raw := fixtureLocal(t, c.name)
		d := open(t, raw, false)
		if d.MixedWidth() {
			t.Errorf("%s: the open says its links differ in width", c.name)
		}
		if d.Tracks()[0].LinkWidthsDiffer {
			t.Errorf("%s: the open's track says its links differ in width", c.name)
		}
		walk(t, d)
		if d.MixedWidth() != c.mixed || d.Tracks()[0].LinkWidthsDiffer != c.mixed {
			t.Errorf("%s: after the walk MixedWidth says %v and the track %v, want %v",
				c.name, d.MixedWidth(), d.Tracks()[0].LinkWidthsDiffer, c.mixed)
		}
		r := open(t, raw, false)
		if _, end := readEvery(r); end != io.EOF {
			t.Fatalf("%s: the read ended %v", c.name, end)
		}
		if r.MixedWidth() != c.mixed || r.Tracks()[0].LinkWidthsDiffer != c.mixed {
			t.Errorf("%s: after a read MixedWidth says %v and the track %v, want %v",
				c.name, r.MixedWidth(), r.Tracks()[0].LinkWidthsDiffer, c.mixed)
		}
		if blob := d.IndexSnapshot(); blob != nil {
			e := open(t, raw, false)
			if !e.RestoreIndex(blob) || e.MixedWidth() != c.mixed || e.Tracks()[0].LinkWidthsDiffer != c.mixed {
				t.Errorf("%s: a restored link table says %v and its track %v, want %v",
					c.name, e.MixedWidth(), e.Tracks()[0].LinkWidthsDiffer, c.mixed)
			}
		}
	}
}
