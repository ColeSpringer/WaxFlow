package oracletest

// WaxFlow's MP3 muxer writes the LAME extension's music length as LAME and
// libav write it: the bytes of the stream, its Info or Xing frame among them,
// which is the byte count. waxlabel takes a music length unlike the byte
// count for counts a tool copied from another stream and measures such a
// file frame by frame; an output written this way it measures by its header,
// as the engine does, and a cut of it shows as one in both readers.

import (
	"context"
	"encoding/binary"
	"testing"

	waxlabel "github.com/colespringer/waxlabel"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

// lameFields reads the byte count and the music length of the Xing or Info
// frame raw opens with, and where the music length lies.
func lameFields(t *testing.T, raw []byte) (bytes, music uint32, at int) {
	t.Helper()
	h, err := mp3.ParseHeader(raw)
	if err != nil {
		t.Fatal(err)
	}
	off := mp3.HeaderLen + h.SideInfoLen()
	flags := binary.BigEndian.Uint32(raw[off+4:])
	if magic := string(raw[off : off+4]); magic != "Xing" && magic != "Info" || flags&3 != 3 {
		t.Fatalf("the output opens with no metadata frame stating both counts")
	}
	ext := off + 16
	if flags&4 != 0 {
		ext += 100
	}
	if flags&8 != 0 {
		ext += 4
	}
	if string(raw[ext:ext+4]) != "LAME" {
		t.Fatalf("the metadata frame carries no LAME extension, but %q", raw[ext:ext+9])
	}
	return binary.BigEndian.Uint32(raw[off+12:]), binary.BigEndian.Uint32(raw[ext+28:]), ext + 28
}

// waxlabelRead parses raw with waxlabel through a counting source, and
// reports its length, whether it warned truncated-audio, and the bytes it
// read.
func waxlabelRead(t *testing.T, raw []byte) (samples uint64, truncated bool, read int64) {
	t.Helper()
	src := &testutil.CountingSource{Src: container.BytesSource(raw)}
	doc, err := waxlabel.Parse(t.Context(), src)
	if err != nil {
		t.Fatalf("waxlabel.Parse: %v", err)
	}
	for _, w := range doc.Warnings() {
		truncated = truncated || w.Code == waxlabel.WarnTruncatedAudio
	}
	return doc.Properties().Tracks[0].TotalSamples, truncated, src.Bytes
}

// engineRead reads raw to its end through the engine, and reports the samples
// delivered and what the read found.
func engineRead(t *testing.T, raw []byte) (int64, *format.Info) {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	dst := audio.Get(med.Info().Default().Fmt, 4096)
	defer audio.Put(dst)
	var n int64
	for med.ReadChunk(dst) == nil {
		n += int64(dst.N)
	}
	return n, med.Info()
}

// TestWaxlabelVouchesForWaxFlowMP3: a fresh WaxFlow MP3, CBR and VBR,
// written to a file the muxer back-patches, states a music length equal to
// its byte count. waxlabel measures it by its header, reading a small part of
// it, where the same file with the music length WaxFlow wrote before (the
// byte count less the metadata frame) is one it reads whole; the engine
// takes both at their header's word, the earlier shape being in libraries
// already. Both readers agree on its length. Cut on a frame boundary short of
// its count, it warns truncated-audio in waxlabel, and the engine reports the
// shortfall and the samples it took.
func TestWaxlabelVouchesForWaxFlowMP3(t *testing.T) {
	stereo := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	const n = 44100 * 30
	for _, tc := range []struct {
		name string
		opts waxflow.TranscodeOptions
	}{
		{"cbr", waxflow.TranscodeOptions{Format: "mp3"}},
		{"vbr", waxflow.TranscodeOptions{Format: "mp3", VBR: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := transcodeToBytes(t, stereo, n, tc.opts)
			bytes, music, at := lameFields(t, raw)
			if int(bytes) != len(raw) || music != bytes {
				t.Fatalf("byte count %d, music length %d; want both the stream's %d", bytes, music, len(raw))
			}
			info, err := format.Probe(context.Background(), container.BytesSource(raw), "mp3", nil)
			if err != nil {
				t.Fatal(err)
			}
			tr := info.Default()
			if tr.Samples != n {
				t.Fatalf("the engine states %d samples; want %d", tr.Samples, n)
			}
			// The music length WaxFlow wrote before, the byte count less the
			// metadata frame: waxlabel walks every frame of it, and the engine
			// still takes the count.
			old := append([]byte(nil), raw...)
			binary.BigEndian.PutUint32(old[at:], music-uint32(mp3Frames(t, raw)[1]))
			got, warned, read := waxlabelRead(t, raw)
			oldGot, _, oldRead := waxlabelRead(t, old)
			if got != n || warned || read >= int64(len(raw)) {
				t.Errorf("waxlabel reads %d samples (truncated %v) from %d of %d bytes; want %d, whole, from its header",
					got, warned, read, len(raw), n)
			}
			if oldGot != n || oldRead < int64(len(raw)) {
				t.Errorf("the earlier shape: waxlabel reads %d samples from %d of %d bytes; want %d, every frame read",
					oldGot, oldRead, len(raw), n)
			}
			if info, err := format.Probe(context.Background(), container.BytesSource(old), "mp3", nil); err != nil || info.Default().Samples != n {
				t.Errorf("the earlier shape: the engine states %v, %v; want %d", info.Default().Samples, err, n)
			}

			// Cut on a frame boundary one and two frames short. The encoder's
			// end trim is longer than a frame, so the last frame is padding
			// alone: the first cut takes no audio, and a read, which stops at
			// the stated length, delivers all of it, while a walk to the end
			// reports the shortfall. The second cut takes some, which the
			// read reports as truncated.
			frames := mp3Frames(t, raw)
			for short := 1; short <= 2; short++ {
				cut := raw[:frames[len(frames)-short]]
				if _, warned, _ := waxlabelRead(t, cut); !warned {
					t.Errorf("%d frames short: waxlabel reads the cut as whole", short)
				}
				lost := max(int64(short)*1152-tr.Padding, 0)
				delivered, in := engineRead(t, cut)
				if in.Truncated != lost || delivered != n-lost || (lost > 0) != (len(in.Warnings) > 0) {
					t.Errorf("%d frames short: a read delivers %d samples, %d truncated, warnings %v; want %d, %d",
						short, delivered, in.Truncated, in.Warnings, n-lost, lost)
				}
				if short == 2 && lost == 0 {
					t.Error("two frames short took no audio, so nothing here shows Truncated")
				}
				walked, err := format.Probe(context.Background(), container.BytesSource(cut), "mp3", &format.Options{Strict: true})
				if err == nil {
					t.Errorf("%d frames short: a strict walk accepts the cut, %d samples", short, walked.Default().Samples)
				}
			}
		})
	}
}

// TestWaxFlowMP3WithNoWholeExtensionStatesItsLength: two metadata frames the
// muxer writes with no music length to vouch for a byte count, and the engine
// still opens each with its length. A copy of a stream that states no trim
// (an MP3 in a WAV, remuxed to MP3) has no extension, so that no reader trims
// it; the engine takes its counts because they hold at the stream's one bit
// rate, and waxlabel, which believes no frame without an extension, walks the
// frames to the same length. A 16 kbit/s 22.05 kHz mono encode has frames too
// small for more than the extension's first 24 bytes, so the frame states no
// byte count, and both readers take its count from the header.
func TestWaxFlowMP3WithNoWholeExtensionStatesItsLength(t *testing.T) {
	e := waxflow.New()
	t.Run("a copy stating no trim", func(t *testing.T) {
		raw := repoFile(t, "container", "riff", "testdata", "mp3.wav")
		out := &testutil.MemWriteSeeker{}
		if _, err := e.Remux(context.Background(), container.BytesSource(raw), "wav", out,
			waxflow.TranscodeOptions{Format: "mp3"}); err != nil {
			t.Fatal(err)
		}
		info, err := format.Probe(context.Background(), container.BytesSource(out.Buf), "mp3", nil)
		if err != nil {
			t.Fatal(err)
		}
		delivered, _ := engineRead(t, out.Buf)
		got, warned, _ := waxlabelRead(t, out.Buf)
		if n := info.Default().Samples; n <= 0 || n != delivered || int64(got) != delivered || warned {
			t.Errorf("the engine states %d and delivers %d; waxlabel reads %d (truncated %v); want one length",
				n, delivered, got, warned)
		}
	})
	t.Run("a frame of 16 kbit/s at 22.05 kHz", func(t *testing.T) {
		mono := audio.Format{Rate: 22050, Channels: 1, Layout: audio.DefaultLayout(1), Type: audio.Int, BitDepth: 16}
		const n = 22050 * 300 // long enough to outgrow the windows waxlabel reads a header through
		raw := transcodeToBytes(t, mono, n, waxflow.TranscodeOptions{Format: "mp3", Bitrate: 16000})
		if h, err := mp3.ParseHeader(raw); err != nil || h.Size() > 53 {
			t.Fatalf("the metadata frame is %d bytes (%v), want one too small for the whole extension", h.Size(), err)
		}
		info, err := format.Probe(context.Background(), container.BytesSource(raw), "mp3", nil)
		if err != nil {
			t.Fatal(err)
		}
		got, warned, read := waxlabelRead(t, raw)
		if info.Default().Samples != n || got != n || warned || read >= int64(len(raw)) {
			t.Errorf("the engine states %d; waxlabel reads %d (truncated %v) from %d of %d bytes; want %d from the header",
				info.Default().Samples, got, warned, read, len(raw), n)
		}
	})
}
