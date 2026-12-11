package mp4_test

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/format"
)

// The Opus fixtures encode one second (48000 samples) of a 48 kHz stereo
// WAV, s.wav:
//
//	gst-launch-1.0 filesrc location=s.wav ! wavparse ! audioconvert ! opusenc \
//	    ! mp4mux ! filesink location=gst-opus.mp4
//	gst-launch-1.0 filesrc location=s.wav ! wavparse ! audioconvert ! opusenc \
//	    ! mp4mux fragment-duration=250 ! filesink location=gst-opus-frag.mp4
//	ffmpeg -i s.wav -c:a libopus -f hls -hls_segment_type fmp4 \
//	    -hls_flags single_file -hls_time 0.25 out.m3u8   (ffmpeg-hls-opus.m4s)
//
// GStreamer 1.28 and ffmpeg 8.0.1. GStreamer times the first packet's 960
// samples as 648, leaving the 312 of pre-skip out of its timeline, and writes
// an edit list from media time 0 on the progressive file and none on the
// fragmented one. ffmpeg's HLS segment times the packet whole beside an edit
// list from media time 0.

// TestOpusHeadTrimsThePreSkip: each fixture plays the 48000 samples its source
// held, from the first, which is the decode with the pre-skip off its head:
// what ffmpeg plays, and what every walk, read and seek agree on. Before,
// GStreamer's fragmented file walked to 47688 (the pre-skip taken off a
// timeline that had already left it out), its progressive one played the
// warm-up and lost its last 312 samples, and ffmpeg's HLS one played the
// warm-up too (48312).
func TestOpusHeadTrimsThePreSkip(t *testing.T) {
	const want = 48000
	for _, name := range []string{"gst-opus.mp4", "gst-opus-frag.mp4", "ffmpeg-hls-opus.m4s"} {
		t.Run(name, func(t *testing.T) {
			raw := readFixture(t, name)
			decoded, ch := decodePackets(t, raw)
			info, err := format.Probe(context.Background(), container.BytesSource(raw), "", &format.Options{Strict: true})
			if err != nil {
				t.Fatalf("strict probe: %v", err)
			}
			tr := info.Default()
			if tr.Samples != want || tr.Delay != 312 {
				t.Errorf("strict probe: Samples %d Delay %d, want %d and 312", tr.Samples, tr.Delay, want)
			}
			if total := tr.Delay + tr.Samples + tr.Padding; total != int64(len(decoded)/ch) {
				t.Errorf("Delay+Samples+Padding = %d, the packets decode to %d", total, len(decoded)/ch)
			}
			head := decoded[312*ch : (312+want)*ch]
			for _, walk := range []bool{false, true} {
				got, _ := pcmOf(t, raw, walk, 0)
				if len(got) != want*ch {
					t.Fatalf("walked %v: the read delivered %d samples, want %d", walk, len(got)/ch, want)
				}
				if i := firstApart(got, head); i >= 0 {
					t.Errorf("walked %v: the read differs from the decode past the pre-skip at %d", walk, i)
				}
			}
			// A seek lands on the same timeline, to within what a decoder
			// started 80 ms early reconverges to (TestOpusSeekDecodesThePlainRead):
			// a landing 312 off reads another stretch of the signal entirely.
			for _, from := range []int64{5000, 30000} {
				got, _ := pcmOf(t, raw, false, from)
				if len(got) != (want-int(from))*ch {
					t.Fatalf("a read from %d delivered %d samples, want %d", from, len(got)/ch, want-int(from))
				}
				ref := head[int(from)*ch:]
				for i := range got {
					if math.Abs(float64(got[i]-ref[i])) > 0.02 {
						t.Errorf("a read from %d differs from the plain read at %d", from, int(from)+i/ch)
						break
					}
				}
			}
		})
	}
}

// TestOpusFirstSampleKeepsItsFrame: the packet GStreamer times short is
// delivered on the decoder's timeline, a whole frame long, and every packet
// behind it where its 960 samples put it.
func TestOpusFirstSampleKeepsItsFrame(t *testing.T) {
	for _, name := range []string{"gst-opus.mp4", "gst-opus-frag.mp4"} {
		d, err := mp4.NewDemuxer(container.BytesSource(readFixture(t, name)), nil)
		if err != nil {
			t.Fatal(err)
		}
		var pkt container.Packet
		for k := int64(0); ; k++ {
			if err := d.ReadPacket(&pkt); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if pkt.PTS != k*960 || pkt.Dur != 960 {
				t.Errorf("%s: packet %d at %d for %d, want at %d", name, k, pkt.PTS, pkt.Dur, k*960)
				break
			}
		}
	}
}

// decodePackets decodes every packet of raw's track from a cold start, with
// no trim, and returns the samples interleaved and the channel count.
func decodePackets(t *testing.T, raw []byte) ([]float32, int) {
	t.Helper()
	d, err := mp4.NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := d.Tracks()[0]
	cfg, err := opus.ParseOpusHead(tr.CodecConfig)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := opus.NewDecoder(cfg, tr.Fmt)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Release()
	var out []float32
	var pkt container.Packet
	for {
		if err := d.ReadPacket(&pkt); errors.Is(err, io.EOF) {
			return out, tr.Fmt.Channels
		} else if err != nil {
			t.Fatal(err)
		}
		if err := dec.Decode(pkt.Data, func(b *audio.Buffer) error {
			for i := range b.N {
				for c := range tr.Fmt.Channels {
					out = append(out, b.ChanF(c)[i])
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
