package format

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// readFrom reads raw from sample on to its end, and returns the channel read, what
// the read reports lost, and the error of the seek or the one that ended the read, nil
// at the end of the stream.
func readFrom(t *testing.T, raw []byte, sample int64, strict bool) (got []float64, info Info, err error) {
	t.Helper()
	med, err := Open(container.BytesSource(raw), "", &Options{Strict: strict})
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if sample > 0 {
		at, err := med.SeekSample(context.Background(), sample)
		if err != nil {
			return nil, *med.Info(), err
		}
		if at != sample {
			t.Fatalf("a seek to %d landed at %d", sample, at)
		}
	}
	dst := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
	defer audio.Put(dst)
	for {
		err := med.ReadChunk(dst)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return got, *med.Info(), err
		}
		for i := range dst.N {
			got = append(got, float64(dst.ChanF(0)[i]))
		}
	}
}

// aacUnits are the offsets of the frames of an ADTS stream, and its end.
func aacUnits(raw []byte) (at []int) {
	for off := 0; off+6 <= len(raw); off += int(raw[off+3]&3)<<11 | int(raw[off+4])<<3 | int(raw[off+5]>>5) {
		at = append(at, off)
	}
	return append(at, len(raw))
}

// TestAnAACStreamWithBytesMissingPlaysOn: a station's stream recorded over a dropped
// connection lacks a stretch of bytes, wherever that begins and ends, which leaves a
// frame with the head of one and the tail of another. The read goes on past it and is
// as long as a walk measures, and the audio behind it is the stream's own.
func TestAnAACStreamWithBytesMissingPlaysOn(t *testing.T) {
	for _, name := range []string{"fdk_he_v1.aac", "fdk_he_v2.aac", ""} {
		raw, spf := longADTS(t), 1024
		if name != "" {
			raw, spf = readFixture(t, "codec", "aac", "testdata", name), 2048
		}
		at := aacUnits(raw)
		whole, _, err := readFrom(t, raw, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		lost := 0
		for k := 10; k < 30; k++ {
			n := at[k+1] - at[k]
			from, to := at[k]+7+(k*37)%(n-7), at[k+2]+(k*53)%(at[k+3]-at[k+2])
			hole := slices.Concat(raw[:from], raw[to:])
			got, info, err := readFrom(t, hole, 0, false)
			if err != nil {
				t.Errorf("%q, bytes %d to %d missing: the read ends after %d samples: %v", name, from, to, len(got), err)
				continue
			}
			med, err := Open(container.BytesSource(hole), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := WalkMedia(context.Background(), med); err != nil {
				t.Fatal(err)
			}
			if want := med.Info().Default().Samples; int64(len(got)) != want || info.Damage == 0 {
				t.Errorf("%q, bytes %d to %d missing: %d samples, %d findings; want the %d a walk measures and a finding", name, from, to, len(got), info.Damage, want)
			}
			med.Close()
			if info.Lost > 0 {
				lost++
			}
			// The end of the file is the stream's own, some frames behind the hole. The
			// noise of HE-AAC is drawn by the frames decoded so far.
			tail := (len(at) - 1 - k - 8) * spf
			if name == "" && !slices.Equal(got[len(got)-tail:], whole[len(whole)-tail:]) {
				t.Errorf("%q, bytes %d to %d missing: the last %d samples are not the stream's", name, from, to, tail)
			}
		}
		if name == "" && lost == 0 {
			t.Errorf("%q: no hole left a frame that does not decode", name)
		}
	}
}

// loudest reads raw to its end and returns the highest sample of any channel, what the
// read reports lost, and the error that ended it.
func loudest(t *testing.T, raw []byte) (peak float64, lost int64, err error) {
	t.Helper()
	med, err := Open(container.BytesSource(raw), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	f := med.Info().Default().Fmt
	dst := audio.Get(f, audio.StandardChunk)
	defer audio.Put(dst)
	for {
		if err := med.ReadChunk(dst); err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return peak, med.Info().Lost, err
		}
		for c := range f.Channels {
			for _, v := range dst.ChanF(c)[:dst.N] {
				peak = max(peak, math.Abs(float64(v)))
			}
		}
	}
}

// TestAGapInAnAACStreamIsNotLoud: around a gap, units can decode to as much as 120,000
// times full scale, the good ones behind it too, whose SBR envelopes are coded against the
// ones that are gone. None of that plays, and the read goes on to the end.
func TestAGapInAnAACStreamIsNotLoud(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to int
		gone     string // and how many times full scale it can decode to
	}{
		{"fdk_he_v1.aac", 2460, 2745, "a whole unit, 56"},
		{"fdk_he_v2.aac", 5532, 6245, "five whole units, as a segment of a radio stream that failed to load, 203"},
		{"fdk_he_v2.aac", 2319, 2633, "parts of units, 103,700"},
		{"fdk_he_v2.aac", 2528, 2984, "parts of units, 406"},
		{"fdk_he_v1.aac", 7492, 7833, "parts of units, 120,900"},
		{"fdk_he_v1.aac", 3555, 3933, "parts of units, an SBR header among them, 6,856"},
		{"fdk_he_v2.aac", 4253, 4691, "parts of units, that end like a whole one by chance, 13,530"},
		{"fdk_he_v1.aac", 3531, 3986, "parts of units, 15"},
		{"fdk_he_v1.aac", 7616, 8101, "parts of units, 15 on the right and none on the left"},
	} {
		raw := readFixture(t, "codec", "aac", "testdata", tc.name)
		peak, lost, err := loudest(t, slices.Concat(raw[:tc.from], raw[tc.to:]))
		if err != nil || lost > 2048 || peak > 4 {
			t.Errorf("%s without its bytes %d to %d (%s): as loud as %.4g, %d lost (%v), want none past 4 and a frame lost at most", tc.name, tc.from, tc.to, tc.gone, peak, lost, err)
		}
	}
}

// TestASeekPlaysTheNoiseOfAWholeRead: bands an AAC stream codes as noise are drawn anew by
// every decoder, and a read that lands in the stream has to draw what one from its start
// does, one that has met a frame that does not decode too.
func TestASeekPlaysTheNoiseOfAWholeRead(t *testing.T) {
	good := readFixture(t, "codec", "aac", "testdata", "fdk_lc_pns.aac")
	units, damaged := aacUnits(good), slices.Clone(good)
	damage(damaged, units[10], units[11], couples)
	for _, tc := range []struct {
		what string
		raw  []byte
		lost int64
	}{
		{"undamaged", good, 0},
		{"with frame 10 damaged", damaged, 1024},
	} {
		whole, info, err := readFrom(t, tc.raw, 0, false)
		if err != nil || info.Lost != tc.lost {
			t.Fatalf("%s: %d lost (%v), want %d", tc.what, info.Lost, err, tc.lost)
		}
		for _, from := range []int64{1024, 20000, 50 * 1024} {
			if got, _, err := readFrom(t, tc.raw, from, false); err != nil || !slices.Equal(got, whole[from:]) {
				t.Errorf("%s, from sample %d: %d samples (%v), want the last %d of a whole read", tc.what, from, len(got), err, int64(len(whole))-from)
			}
		}
	}
}

// damage writes what over the frame of raw between from and to, behind its header.
func damage(raw []byte, from, to int, what byte) {
	for i := from + 7; i < to; i++ {
		raw[i] = what
	}
}

// Bytes an AAC decoder refuses at the head of a frame: a coupling channel, which is
// none this build reads, and a pair whose section data runs past its bands.
const (
	couples   = 0x40
	overflows = 0x2F
)

// TestAnAACFrameThatDoesNotDecodeIsSilence: a frame whose bytes are damaged behind its
// header plays as silence of its own length, and the read says how much it lost. What
// is ahead of it, and from the second frame behind it on, is the stream's own, from a
// seek as from the start.
func TestAnAACFrameThatDoesNotDecodeIsSilence(t *testing.T) {
	const spf, k = 1024, 20
	raw := longADTS(t)
	at := aacUnits(raw)
	whole, _, err := readFrom(t, raw, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, what := range []byte{couples, overflows} {
		damaged := slices.Clone(raw)
		damage(damaged, at[k], at[k+1], what)
		got, info, err := readFrom(t, damaged, 0, false)
		if err != nil || len(got) != len(whole) || info.Lost != spf {
			t.Errorf("%#x: %d samples, %d lost (%v), want %d with the frame's %d lost", what, len(got), info.Lost, err, len(whole), spf)
			continue
		}
		if !slices.Equal(got[:k*spf], whole[:k*spf]) || !slices.Equal(got[(k+2)*spf:], whole[(k+2)*spf:]) {
			t.Errorf("%#x: the frames around it are not the stream's own", what)
		}
		if i := slices.IndexFunc(got[k*spf:(k+1)*spf], func(v float64) bool { return v != 0 }); i >= 0 {
			t.Errorf("%#x: sample %d of it is %v, want silence", what, i, got[k*spf+i])
		}
		for _, from := range []int{(k-3)*spf + 100, k * spf, k*spf + 500, (k + 1) * spf, (k+1)*spf + 1, (k + 3) * spf, 60 * spf} {
			if tail, _, err := readFrom(t, damaged, int64(from), false); err != nil || !slices.Equal(tail, got[from:]) {
				t.Errorf("%#x: from %d: %d samples (%v), want the read's last %d", what, from, len(tail), err, len(got)-from)
			}
		}
	}
}

// TestARipWithManyGapsPlaysOn: a station recorded over connection after dropped connection
// has a damaged frame at each, one or a few in a row, and plays to its end whatever their
// number.
func TestARipWithManyGapsPlaysOn(t *testing.T) {
	raw := longADTS(t)
	at := aacUnits(raw)
	gaps := []int{10, 20, 21, 30, 40, 41, 42, 50, 60, 70, 80, 90, 100}
	for _, k := range gaps {
		damage(raw, at[k], at[k+1], overflows)
	}
	if got, info, err := readFrom(t, raw, 0, false); err != nil || len(got) != (len(at)-1)*1024 || info.Lost != int64(len(gaps))*1024 {
		t.Errorf("%d samples, %d lost (%v), want %d with %d lost", len(got), info.Lost, err, (len(at)-1)*1024, len(gaps)*1024)
	}
}

// TestAnAACStreamThatDoesNotDecodeIsRefused: a stream whose frames are encrypted behind
// their headers, as a saver of an encrypted HLS stream leaves it, is none this build
// reads, from the start or from a seek anywhere into it: no read makes silence of it.
// Some of its frames decode by chance, and the read ends soon behind them all the same.
func TestAnAACStreamThatDoesNotDecodeIsRefused(t *testing.T) {
	raw := longADTS(t)
	at := aacUnits(raw)
	none, some := slices.Clone(raw), slices.Clone(raw)
	for k := range len(at) - 1 {
		damage(none, at[k], at[k+1], overflows)
		if k%5 != 0 {
			damage(some, at[k], at[k+1], overflows)
		}
	}
	const spf = 1024
	for _, from := range []int64{0, 100, spf, 2 * spf, 30 * spf, 30*spf + 700, int64(len(at)-3) * spf} {
		if got, info, err := readFrom(t, none, from, false); !errors.Is(err, waxerr.ErrMalformedInput) || len(got) > 0 || info.Lost > 0 {
			t.Errorf("no frame decodes: from %d, %d samples, %d lost (%v), want the first one's error", from, len(got), info.Lost, err)
		}
	}
	for _, from := range []int64{0, 30 * spf, 31 * spf, 63*spf + 5} {
		if got, _, err := readFrom(t, some, from, false); !errors.Is(err, waxerr.ErrMalformedInput) || len(got) > 6*spf {
			t.Errorf("one frame of five decodes: from %d, %d samples (%v), want the read ended", from, len(got), err)
		}
	}
}

// TestAStrictReadRefusesADamagedAACFrame: strict takes no damage for a gap.
func TestAStrictReadRefusesADamagedAACFrame(t *testing.T) {
	raw := longADTS(t)
	at := aacUnits(raw)
	damage(raw, at[20], at[21], overflows)
	if got, _, err := readFrom(t, raw, 0, true); !errors.Is(err, waxerr.ErrMalformedInput) || len(got) > 20*1024 {
		t.Errorf("%d samples (%v), want it refused", len(got), err)
	}
}

// packets is a demuxer of one track that hands out what it is given.
type packets struct {
	track container.Track
	left  []container.Packet
}

func (p *packets) Tracks() []container.Track { return []container.Track{p.track} }

func (p *packets) ReadPacket(pkt *container.Packet) error {
	if len(p.left) == 0 {
		return io.EOF
	}
	*pkt, p.left = p.left[0], p.left[1:]
	return nil
}

// TestARefusedFrameIsAsLongAsItsCodecSays: what stands in for a frame that does not
// decode is as long as the codec's frames are, whatever length the container states
// for it, which could be a day in a crafted one, less what the container trims off it.
func TestARefusedFrameIsAsLongAsItsCodecSays(t *testing.T) {
	raw := longADTS(t)
	for _, tc := range []struct{ dur, skip, padding, lost int64 }{{1 << 31, 0, 0, 1024}, {0, 0, 0, 1024}, {1024, 24, 100, 900}, {1024, 0, 2000, 0}} {
		demux, _, err := OpenDemuxer(container.BytesSource(raw), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		src := &packets{track: demux.Tracks()[0]}
		src.track.Samples = -1
		var pkt container.Packet
		for k := range 6 {
			if err := demux.ReadPacket(&pkt); err != nil {
				t.Fatal(err)
			}
			pkt.Data = slices.Clone(pkt.Data)
			if k == 3 {
				pkt.Data, pkt.Dur, pkt.Skip, pkt.Padding = bytes.Repeat([]byte{couples}, 50), tc.dur, tc.skip, tc.padding
			}
			src.left = append(src.left, pkt)
			pkt = container.Packet{}
		}
		med, err := FromDemuxer("packets", src)
		if err != nil {
			t.Fatal(err)
		}
		dst := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
		n := int64(0)
		for err = nil; err == nil && n < 1<<20; {
			err = med.ReadChunk(dst)
			n += int64(dst.N)
		}
		if lost := med.Info().Lost; !errors.Is(err, io.EOF) || n != 5*1024+tc.lost || lost != tc.lost {
			t.Errorf("a frame of %d samples, %d and %d trimmed: %d samples, %d lost (%v), want %d and %d", tc.dur, tc.skip, tc.padding, n, lost, err, 5*1024+tc.lost, tc.lost)
		}
		audio.Put(dst)
		med.Close()
	}
}
