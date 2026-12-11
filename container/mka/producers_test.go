package mka_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/container/mka"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// Fixtures in testdata, each a real producer's output:
//
//   - gst-opus.webm, gst-flac.mka: GStreamer 1.28, `gst-launch-1.0
//     audiotestsrc num-buffers=53 samplesperbuffer=1111 freq=440 !
//     audio/x-raw,rate=48000,channels=2 ! audioconvert ! opusenc ! webmmux !
//     filesink`, and at 44100 Hz with flacenc ! matroskamux. Every string ends
//     in a NUL (DocType "webm\0", CodecID "A_OPUS\0"). 58883 samples each.
//   - headerstrip-mp3.mka: mkvmerge 5.1.0 (Ubuntu 12.04) on a lame 3.101 MP3
//     of a 1.2345 s 44.1 kHz stereo sine, `mkvmerge -o x.mka src.mp3`, which
//     strips each frame's leading 0xFF by header removal. 57600 samples.
//   - mkvmerge-he-v2.mka: mkvmerge v97.0 on ../../codec/aac/testdata/fdk_he_v2.aac;
//     its config is a 24 kHz mono core with an SBR sync extension and no PS.
//   - ffmpeg-he-v1.mka: ffmpeg 8.0.1, `ffmpeg -i fdk_he_v1.aac -c copy x.mka`
//     from ../../codec/aac/testdata; its config is plain AAC-LC at 22050 Hz.
//   - opus-51.webm: ffmpeg 8.0.1 with libopus from a 5.1 sine, `-c:a libopus
//     -b:a 256k x.webm`: channel mapping family 1, four streams, 59256 samples.

func openFixture(t *testing.T, name string, strict bool) format.Media {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	med, err := format.Open(container.BytesSource(raw), "", &format.Options{Strict: strict})
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return med
}

// TestGStreamerStringsEndAtNUL: GStreamer's NUL-terminated DocType and CodecID
// read as the strings before the NUL, so its files open clean under Strict
// and decode the samples ffmpeg does.
func TestGStreamerStringsEndAtNUL(t *testing.T) {
	for _, c := range []struct {
		name string
		id   codec.ID
	}{{"gst-opus.webm", codec.Opus}, {"gst-flac.mka", codec.FLAC}} {
		t.Run(c.name, func(t *testing.T) {
			med := openFixture(t, c.name, true)
			defer med.Close()
			if tr := med.Info().Default(); tr.Codec != c.id {
				t.Errorf("codec %s, want %s", tr.Codec, c.id)
			}
			i32, f32 := readAll(t, med)
			ch := med.Info().Default().Fmt.Channels
			if n := (len(i32) + len(f32)) / ch; n != 58883 {
				t.Errorf("decoded %d samples, want 58883", n)
			}
			if w := med.Info().Warnings; len(w) != 0 {
				t.Errorf("warnings %v", w)
			}
		})
	}
}

// TestHeaderRemovalRestoresFrames: mkvmerge 5's header removal is undone on
// every lace of its laced blocks, so each packet, which the copy and remux
// rungs move as is, is a whole MP3 frame; the decode is ffmpeg's and a seek
// decodes what the linear read does.
func TestHeaderRemovalRestoresFrames(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "headerstrip-mp3.mka"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := mka.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		var pkt container.Packet
		if err := d.ReadPacket(&pkt); err != nil {
			break
		}
		if len(pkt.Data) < 2 || pkt.Data[0] != 0xFF || pkt.Data[1]&0xE0 != 0xE0 {
			t.Fatalf("packet %d opens % x, want an MP3 frame sync", n, pkt.Data[:min(4, len(pkt.Data))])
		}
		if pkt.Dur != 1152 || pkt.PTS != int64(n)*1152 {
			t.Fatalf("packet %d at %d lasts %d, want %d and 1152", n, pkt.PTS, pkt.Dur, n*1152)
		}
		n++
	}
	if n != 50 {
		t.Errorf("%d packets, want 50", n)
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples != 57600 || !tr.SamplesExact {
		t.Errorf("walked length %d (exact %v), want 57600", tr.Samples, tr.SamplesExact)
	}

	med := openFixture(t, "headerstrip-mp3.mka", true)
	_, linear := readAll(t, med)
	med.Close()
	if len(linear) != 2*57600 {
		t.Fatalf("decoded %d samples, want 57600", len(linear)/2)
	}
	for _, target := range []int64{1, 9001, 30000, 57000} {
		seeked := openFixture(t, "headerstrip-mp3.mka", true)
		landed, err := seeked.SeekSample(context.Background(), target)
		if err != nil || landed != target {
			seeked.Close()
			t.Fatalf("seek to %d landed at %d (%v)", target, landed, err)
		}
		_, got := readAll(t, seeked)
		seeked.Close()
		if d := testutil.CompareF32(got, linear[2*target:]); len(got) != len(linear)-2*int(target) || d.MaxAbs != 0 {
			t.Errorf("after a seek to %d the decode differs from the linear one: %v", target, d)
		}
	}

	testutil.FFmpeg(t)
	want := testutil.FFmpegDecodeF32(t, filepath.Join("testdata", "headerstrip-mp3.mka"))
	if len(want) != len(linear) {
		t.Fatalf("ffmpeg decoded %d values, we %d", len(want), len(linear))
	}
	if d := testutil.CompareF32(linear, want); d.RMS > 1e-4 || d.MaxAbs > 1e-3 {
		t.Errorf("decode differs from ffmpeg: %v", d)
	}
}

// TestHeaderRemovalRefusesOtherCompression: a track mkvmerge compressed with
// zlib (`--compression 0:zlib`) is refused by name rather than decoded as
// garbage. The fixture's ContentCompAlgo is restated from 3 to 0.
func TestHeaderRemovalRefusesOtherCompression(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "headerstrip-mp3.mka"))
	if err != nil {
		t.Fatal(err)
	}
	algo := []byte{0x42, 0x54, 0x81, 0x03}
	if bytes.Count(raw, algo) != 1 {
		t.Fatal("fixture's ContentCompAlgo not found once")
	}
	raw = bytes.Replace(raw, algo, []byte{0x42, 0x54, 0x81, 0x00}, 1)
	_, err = mka.NewDemuxer(container.BytesSource(raw), nil)
	if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "zlib") {
		t.Fatalf("open: %v, want an unsupported-format refusal naming zlib", err)
	}
}

// TestImplicitHEAACInMatroska: an HE-AAC track whose config leaves SBR or PS
// to the bitstream opens at its real rate and width, and decodes bit for bit
// what the engine decodes from the ADTS stream it was remuxed from.
func TestImplicitHEAACInMatroska(t *testing.T) {
	for _, c := range []struct {
		mka, adts string
		rate, ch  int
		ps        bool
	}{
		{"mkvmerge-he-v2.mka", "fdk_he_v2.aac", 48000, 2, true},
		{"ffmpeg-he-v1.mka", "fdk_he_v1.aac", 44100, 2, false},
	} {
		t.Run(c.mka, func(t *testing.T) {
			med := openFixture(t, c.mka, true)
			defer med.Close()
			tr := med.Info().Default()
			if tr.Codec != codec.HEAAC || tr.Fmt.Rate != c.rate || tr.Fmt.Channels != c.ch {
				t.Fatalf("track %s %d Hz %d ch, want he-aac %d Hz %d ch", tr.Codec, tr.Fmt.Rate, tr.Fmt.Channels, c.rate, c.ch)
			}
			if cfg, err := aac.ParseASC(tr.CodecConfig); err != nil || !cfg.SBR || cfg.PS != c.ps {
				t.Errorf("CodecConfig % x: %+v, %v; want SBR, PS %v", tr.CodecConfig, cfg, err, c.ps)
			}
			_, got := readAll(t, med)

			src, err := os.ReadFile(filepath.Join("..", "..", "codec", "aac", "testdata", c.adts))
			if err != nil {
				t.Fatal(err)
			}
			ref, err := format.Open(container.BytesSource(src), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ref.Close()
			_, want := readAll(t, ref)
			if d := testutil.CompareF32(got, want); len(got) != len(want) || d.MaxAbs != 0 {
				t.Errorf("decoded %d values, the ADTS source %d: %v", len(got), len(want), d)
			}
		})
	}
}

// TestMultistreamOpus: a 5.1 Opus track opens, and its decode is refused as
// unsupported since the decoder reads one elementary stream. The copy rung
// still delivers it: a remux to WebM keeps the six channels and the samples
// ffmpeg decodes.
func TestMultistreamOpus(t *testing.T) {
	path := filepath.Join("testdata", "opus-51.webm")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = format.Open(container.BytesSource(raw), "", nil)
	if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "multistream") {
		t.Fatalf("decode open: %v, want an unsupported-format refusal naming multistream", err)
	}

	var out bytes.Buffer
	opts := waxflow.TranscodeOptions{Format: "opus", Container: "webm"}
	if _, err := waxflow.New().Remux(context.Background(), container.BytesSource(raw), "", &out, opts); err != nil {
		t.Fatalf("remux: %v", err)
	}
	d, err := mka.NewDemuxer(container.BytesSource(out.Bytes()), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	tr := d.Tracks()[0]
	if tr.Fmt.Channels != 6 || tr.Samples != 59256 {
		t.Errorf("remuxed track: %d channels, %d samples, want 6 and 59256", tr.Fmt.Channels, tr.Samples)
	}

	testutil.FFmpeg(t)
	dst := filepath.Join(t.TempDir(), "remux.webm")
	if err := os.WriteFile(dst, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	src, got := testutil.FFmpegDecodeF32(t, path), testutil.FFmpegDecodeF32(t, dst)
	if len(src) != 6*59256 || len(got) != len(src) {
		t.Errorf("ffmpeg decodes %d values from the source and %d from the remux, want %d", len(src), len(got), 6*59256)
	}
}

// TestImplicitSBRProbeReadsTheHead: the probe that settles an implicit PS
// reads the first frames of the first cluster and nothing more, so the open
// costs the same whatever the stream's length. The files are the mkvmerge
// fixture's frames repeated under its own config.
func TestImplicitSBRProbeReadsTheHead(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "mkvmerge-he-v2.mka"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := mka.NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	var frames [][]byte
	for {
		var pkt container.Packet
		if err := src.ReadPacket(&pkt); err != nil {
			break
		}
		frames = append(frames, append([]byte(nil), pkt.Data...))
	}
	track := src.Tracks()[0]
	track.CodecConfig = []byte{0x13, 0x08, 0x56, 0xE5, 0x98} // mkvmerge's: mono core, SBR, no PS
	track.Samples = -1

	var costs [2]int64
	for i, reps := range []int{50, 200} {
		var buf bytes.Buffer
		m := mka.NewMuxer(&buf, nil)
		if err := m.Begin([]container.Track{track}); err != nil {
			t.Fatal(err)
		}
		for r := range reps {
			for j, f := range frames {
				pts := int64(r*len(frames)+j) * 2048
				if err := m.WritePacket(container.Packet{Packet: codec.Packet{Data: f, PTS: pts, Dur: 2048}}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := m.End(codec.Trailer{}); err != nil {
			t.Fatal(err)
		}
		d, cs := openCounted(t, buf.Bytes(), nil)
		if tr := d.Tracks()[0]; tr.Fmt.Channels != 2 {
			t.Fatalf("opened %d channels, want the probe's 2", tr.Fmt.Channels)
		}
		t.Logf("%d bytes: open read %d bytes in %d reads", buf.Len(), cs.Bytes, cs.Reads)
		if int64(buf.Len()) < 4*srcwin.Chunk || cs.Bytes > 2*srcwin.Chunk {
			t.Errorf("an open of %d bytes read %d, want a head read", buf.Len(), cs.Bytes)
		}
		costs[i] = cs.Bytes
	}
	if costs[0] != costs[1] {
		t.Errorf("open costs %v differ with the stream's length", costs)
	}
}
