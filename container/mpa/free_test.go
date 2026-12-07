package mpa_test

import (
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/mpegframes"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/format"
)

// The free-format fixtures are WaxLabel's: a second of a 440 Hz sine, encoded
// free-format, at a bit rate no header states, by LAME 3.100 in Ubuntu 24.04.
// freeformat.mp3 is mono at 200 kbit/s and 44.1 kHz, frames of 653 bytes and
// a padding slot; freeformat22.mp3 mono at 100 kbit/s and 22.05 kHz, MPEG-2,
// frames of 326; freeformat-crc.mp3 the first in joint stereo, each frame
// protected by a CRC:
//
//	ffmpeg -f lavfi -i "sine=frequency=440:sample_rate=44100:duration=1" -ac 1 -c:a pcm_s16le s44.wav
//	ffmpeg -f lavfi -i "sine=frequency=440:sample_rate=22050:duration=1" -ac 1 -c:a pcm_s16le s22.wav
//	ffmpeg -f lavfi -i "sine=frequency=440:sample_rate=44100:duration=1" -ac 2 -c:a pcm_s16le s44s.wav
//	lame --quiet --freeformat -m m -b 200 s44.wav freeformat.mp3
//	lame --quiet --freeformat -m m -b 100 s22.wav freeformat22.mp3
//	lame --quiet -p --freeformat -m j -b 200 s44s.wav freeformat-crc.mp3
//
// ffmpeg decodes none of them ("Header missing"). mpg123 1.32.5 is the witness
// of their length: the sample frames "mpg123 -q -s FILE" writes, which are the
// frames each Info header counts less the delay and padding it states,
// 40 x 1152 - 576 - 1404 and 41 x 576 - 576 - 990.
var freeFormat = []struct {
	name             string
	mpg123           int // the witness's sample frames
	frame, perFrame  int // unpadded frame bytes, samples a frame decodes to
	frames           int // audio frames behind the Info frame
	padding, channel int64
}{
	{"freeformat.mp3", 44100, 653, 1152, 40, 1404 - 529, 1},
	{"freeformat22.mp3", 22050, 326, 576, 41, 990 - 529, 1},
	{"freeformat-crc.mp3", 44100, 653, 1152, 40, 1404 - 529, 2},
}

// sineSNR is the ratio in dB of the analytic sine ffmpeg's lavfi source
// writes, 440 Hz at phase 0 on the first sample, to what got differs from it
// by, over the middle half, away from the ends of the cut tone. The phase is
// the source's, so a delivery a sample early or late fails; the level is
// fitted, as LAME leaves the tone 0.3 to 0.5 dB down and ffmpeg's upmix to
// stereo puts each channel 3 dB down.
func sineSNR(got []float32, rate float64) float64 {
	lo, hi := len(got)/4, 3*len(got)/4
	sine := func(i int) float64 { return math.Sin(2 * math.Pi * 440 * float64(i) / rate) }
	var ss, sg float64
	for i := lo; i < hi; i++ {
		ss += sine(i) * sine(i)
		sg += sine(i) * float64(got[i])
	}
	gain := sg / ss
	var sig, noise float64
	for i := lo; i < hi; i++ {
		ref := gain * sine(i)
		sig += ref * ref
		d := float64(got[i]) - ref
		noise += d * d
	}
	return 10 * math.Log10(sig/noise)
}

// TestFreeFormatFilesPlayTheirLength: a free-format file opens with its Info
// frame's length, the witness's count, as a probe with no extension finds it
// too; a strict walk confirms it, and a read delivers that many samples of
// the sine, from the start and behind a seek. The track says its frames are
// of the free format. Without the Info frame its frames are counted whole.
func TestFreeFormatFilesPlayTheirLength(t *testing.T) {
	for _, c := range freeFormat {
		t.Run(c.name, func(t *testing.T) {
			raw := mp3Fixture(t, c.name)
			d, err := mpaOpen(raw, false)
			if err != nil {
				t.Fatal(err)
			}
			tr := d.Tracks()[0]
			if tr.Samples != int64(c.mpg123) || tr.Delay != 1105 || tr.Padding != c.padding || !tr.FreeFormat || int64(tr.Fmt.Channels) != c.channel {
				t.Errorf("the open states %d samples, trims %d/%d, %d channels, free format %v; want %d, 1105/%d, %d, true",
					tr.Samples, tr.Delay, tr.Padding, tr.Fmt.Channels, tr.FreeFormat, c.mpg123, c.padding, c.channel)
			}
			info, err := format.Probe(t.Context(), container.BytesSource(raw), "", nil)
			if err != nil || info.Container != "mp3" || info.Default().Samples != int64(c.mpg123) {
				t.Errorf("a probe with no extension = %v; want mp3 of %d samples", err, c.mpg123)
			}
			track, ws, err := walked(t, raw, true)
			if err != nil || track.Samples != int64(c.mpg123) || !track.SamplesExact || len(ws) != 0 {
				t.Errorf("a strict walk = %v, %d samples (exact %v), findings %v; want %d and none", err, track.Samples, track.SamplesExact, ws, c.mpg123)
			}
			got := decodeFrom(t, raw, 0)
			if len(got) != c.mpg123 {
				t.Fatalf("a read delivered %d samples, want %d", len(got), c.mpg123)
			}
			for ch := range c.channel {
				if snr := sineSNR(decodeChannel(t, raw, int(ch)), float64(tr.Fmt.Rate)); snr < 60 {
					t.Errorf("channel %d is %.1f dB from the sine, want 60 or more", ch, snr)
				}
			}
			for _, from := range []int64{1000, int64(c.mpg123) / 2, int64(c.mpg123) - 100} {
				if !slices.Equal(decodeFrom(t, raw, from), got[from:]) {
					t.Errorf("a read behind a seek to %d differs from the read from the start", from)
				}
			}
			bare := raw[c.frame:]
			if track, _, err := walked(t, bare, true); err != nil || track.Samples != int64(c.frames*c.perFrame) {
				t.Errorf("without its Info frame a strict walk = %v, %d samples; want the %d of its frames", err, track.Samples, c.frames*c.perFrame)
			}
		})
	}
}

// TestFreeFormatStreamsJoin: a free-format file joined behind another, or
// behind a file of stated rates, or ahead of one, takes the length its own
// headers bear out at the join, and each plays as it plays alone.
func TestFreeFormatStreamsJoin(t *testing.T) {
	free, cbr := mp3Fixture(t, "freeformat.mp3"), mp3Fixture(t, "sine-mono-cbr64.mp3")
	aloneFree, aloneCBR := decodeFrom(t, free, 0), decodeFrom(t, cbr, 0)
	for _, tc := range []struct {
		name string
		raw  []byte
		want []float32
	}{
		{"to itself", slices.Concat(free, free), slices.Concat(aloneFree, aloneFree)},
		{"behind a file of stated rates", slices.Concat(cbr, free), slices.Concat(aloneCBR, aloneFree)},
		{"ahead of one", slices.Concat(free, cbr), slices.Concat(aloneFree, aloneCBR)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			track, ws, err := walked(t, tc.raw, true)
			if err != nil || track.Samples != int64(len(tc.want)) || len(ws) != 0 {
				t.Errorf("a strict walk = %v, %d samples, findings %v; want %d and none", err, track.Samples, ws, len(tc.want))
			}
			if got := decodeFrom(t, tc.raw, 0); !slices.Equal(got, tc.want) {
				t.Errorf("a read delivered %d samples, not the %d of each file as it plays alone", len(got), len(tc.want))
			}
		})
	}
}

// TestFreeFormatFramesJoinedOnMarkTheWalkedTrack: a file of stated rates with
// a free-format file joined behind it, neither with its metadata frame, opens
// as the head's frames say, of stated rates, and the walk finds the free
// format behind them: the walked track says so, and the copy no longer fits.
// What a read delivers is every frame, as before. A free-format head, and
// files of stated rates alone or joined, read as they did.
func TestFreeFormatFramesJoinedOnMarkTheWalkedTrack(t *testing.T) {
	cbr, free := mp3Fixture(t, "sine-mono-cbr64.mp3"), mp3Fixture(t, "freeformat.mp3")
	// Each without its metadata frame: 21 frames of 208 bytes, 40 of 653.
	cbr, free = cbr[208:], free[653:]
	for _, tc := range []struct {
		name         string
		raw          []byte
		frames       int64
		atOpen, want bool
	}{
		{"free-format frames behind frames of stated rates", slices.Concat(cbr, free), 61, false, true},
		{"a free-format head", slices.Concat(free, cbr), 61, true, true},
		{"frames of stated rates", cbr, 21, false, false},
		{"frames of stated rates joined on", slices.Concat(cbr, cbr), 42, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := mpaOpen(tc.raw, false)
			if err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.FreeFormat != tc.atOpen || mpa.RemuxFits(tr) == tc.atOpen {
				t.Errorf("the open says free format %v, RemuxFits %v; want %v, %v", tr.FreeFormat, mpa.RemuxFits(tr), tc.atOpen, !tc.atOpen)
			}
			for _, strict := range []bool{false, true} {
				tr, ws, err := walked(t, tc.raw, strict)
				if err != nil || len(ws) != 0 || tr.Samples != tc.frames*1152 {
					t.Errorf("strict %v: a walk = %v, %d samples, findings %v; want %d and none", strict, err, tr.Samples, ws, tc.frames*1152)
				}
				if tr.FreeFormat != tc.want || mpa.RemuxFits(tr) == tc.want {
					t.Errorf("strict %v: the walked track says free format %v, RemuxFits %v; want %v, %v", strict, tr.FreeFormat, mpa.RemuxFits(tr), tc.want, !tc.want)
				}
			}
			if got := decodeFrom(t, tc.raw, 0); int64(len(got)) != tc.frames*1152 {
				t.Errorf("a read delivered %d samples, want every frame's %d", len(got), tc.frames*1152)
			}
		})
	}
}

// decodeChannel reads raw through the whole stack and returns channel ch.
func decodeChannel(t *testing.T, raw []byte, ch int) []float32 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	dst := audio.Get(med.Info().Default().Fmt, 4096)
	defer audio.Put(dst)
	var out []float32
	for {
		err := med.ReadChunk(dst)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
		out = append(out, dst.ChanF(ch)[:dst.N]...)
	}
}

// TestADamagedFreeFormatStreamReadsAsItsSizedOne: a free-format stream with
// a damaged header, or two side by side, anywhere in it reads as the same
// stream with its bit rates stated: the same frames, the same findings, and
// Strict refuses both. A frame whose header is damaged is no frame, and the
// frames around it keep their stream's length: none swallows its neighbour,
// and none is merged with the next.
func TestADamagedFreeFormatStreamReadsAsItsSizedOne(t *testing.T) {
	for _, name := range []string{"sine-cbr128.mp3", "sine-mono-cbr64.mp3", "sine-untagged.mp3"} {
		raw := mp3Fixture(t, name)
		offs := frameOffsets(t, raw)
		if h, _ := mp3.ParseHeader(raw); h.Size() > 0 {
			if _, ok := mpegframes.ParseVBRTag(h, raw[:h.Size()]); ok {
				offs = offs[1:] // the stream's frames, behind its Info frame
			}
		}
		sized := raw[offs[0]:]
		free := slices.Clone(sized)
		for _, o := range offs {
			free[o-offs[0]+2] &= 0x0F
		}
		for k := range offs {
			for _, width := range []int{1, 2} {
				if k+width > len(offs) {
					continue
				}
				s, f := slices.Clone(sized), slices.Clone(free)
				for _, o := range offs[k : k+width] {
					s[o-offs[0]], f[o-offs[0]] = 0, 0
				}
				want, wantWs := framesOf(t, s)
				got, gotWs := framesOf(t, f)
				if !slices.Equal(got, want) || !slices.Equal(gotWs, wantWs) {
					t.Errorf("%s, %d damaged from frame %d: frames %v with %v, want %v with %v", name, width, k, got, gotWs, want, wantWs)
				}
				if _, _, err := walked(t, f, true); err == nil {
					t.Errorf("%s, %d damaged from frame %d: a strict walk passed", name, width, k)
				}
			}
		}
	}
}

// framesOf is the lengths of the frames a read of raw delivers and what it
// reports.
func framesOf(t *testing.T, raw []byte) ([]int, []string) {
	t.Helper()
	d, err := mpaOpen(raw, false)
	if err != nil {
		return nil, []string{err.Error()}
	}
	var lens []int
	var pkt container.Packet
	for {
		err := d.ReadPacket(&pkt)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		lens = append(lens, len(pkt.Data))
	}
	var ws []string
	for _, w := range d.Warnings() {
		ws = append(ws, fmt.Sprintf("%s at %d", w.Msg, w.Offset))
	}
	return lens, ws
}
