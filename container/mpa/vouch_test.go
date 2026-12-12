package mpa_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/format"
)

func producer(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "producers", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// strictProbe is the strict probe's answer for raw.
func strictProbe(raw []byte) (int64, error) {
	info, err := format.Probe(context.Background(), container.BytesSource(raw), "mp3", &format.Options{Strict: true})
	if err != nil {
		return 0, err
	}
	return info.Default().Samples, nil
}

// TestAnMp3spltPieceIsWhole: mp3splt 2.4.2, as Ubuntu 14.04 ships it, writes
// a piece's Xing frame with counts two or three frames past the frames it
// holds and keeps its source's LAME extension, whose music length is the
// source's. The extension does not vouch for the counts, so the walk measures
// the piece: the delay comes off its head, and nothing off its tail, since a
// decoder never reaches the count that would trim it. That is 31151 samples,
// which mpg123 --gapless, ffmpeg and waxlabel count too, and nothing is
// damaged or truncated. The fixture is the second piece of `mp3splt -o @n
// src.mp3 0.00 0.01.37 0.02.11 EOF` (Ubuntu 14.04: mp3splt 2.4.2, LAME
// 3.99.5) of `lame -V2` of three seconds of a 440 Hz sine at half volume
// mixed with noise (ffmpeg's anoisesrc, amplitude 0.1).
func TestAnMp3spltPieceIsWhole(t *testing.T) {
	const want = 28*1152 - 1105
	raw := producer(t, "mp3splt242-piece2.mp3")
	d, err := mpaOpen(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	// The open states the delay and no end trim, which a copy states up
	// front with no length (mpa.RemuxFits) and takes from the packets.
	if tr := d.Tracks()[0]; tr.Samples != -1 || tr.Delay != 1105 || tr.Padding != 0 || !mpa.RemuxFits(tr) {
		t.Errorf("the open states %d samples, trims %d/%d, a copy fits %v; want no length, 1105/0, a copy",
			tr.Samples, tr.Delay, tr.Padding, mpa.RemuxFits(tr))
	}
	if err := d.Walk(context.Background()); err != nil || d.TruncatedSamples(0) != 0 || len(d.Warnings()) != 0 {
		t.Errorf("a walk = %v, %d samples truncated, findings %v; want none", err, d.TruncatedSamples(0), d.Warnings())
	}
	track, ws, err := walked(t, raw, true)
	if err != nil || track.Samples != want || !track.SamplesExact || len(ws) != 0 {
		t.Errorf("a strict walk = %v, %d samples (exact %v), findings %v; want %d and none", err, track.Samples, track.SamplesExact, ws, want)
	}
	if err := readToEnd(t, raw, true); err != nil {
		t.Errorf("a strict read = %v", err)
	}
	if n, err := strictProbe(raw); err != nil || n != want {
		t.Errorf("the strict probe = %d, %v; want %d", n, err, want)
	}
	got := decodeFrom(t, raw, 0)
	if len(got) != want {
		t.Fatalf("a read delivered %d samples, want %d", len(got), want)
	}
	for _, from := range []int64{5000, want - 700} {
		if !slices.Equal(decodeFrom(t, raw, from), got[from:]) {
			t.Errorf("a read behind a seek to %d differs from the read from the start", from)
		}
	}
}

// TestMp3spltPiecesJoinedPlayEachAlone: the first two pieces mp3splt 2.6.2
// cuts, joined with cat as chapters are. Each counts a frame past what it
// holds and keeps its source's LAME extension, so neither header vouches for
// its counts and the walk finds where each piece begins: each plays as it plays
// alone, its delay off its head and nothing off its tail, 59951 and 31151
// samples, which mpg123 --gapless and waxlabel count for each alone and
// waxlabel for the two joined. The fixture is `cat 1.mp3 2.mp3` of `mp3splt
// -o @n src.mp3 0.00 0.01.37 0.02.11 EOF` (mp3splt 2.6.2, LAME 3.101) of
// `lame -V2` of the source TestAnMp3spltPieceIsWhole names.
func TestMp3spltPiecesJoinedPlayEachAlone(t *testing.T) {
	const second, first, rest = 19348, 53*1152 - 1105, 28*1152 - 1105
	raw := producer(t, "mp3splt262-pieces12.mp3")
	// The open names the join the first piece's byte count ends on, so a copy
	// to a container stating one end trim declines up front rather than
	// refusing at the join.
	d, err := mpaOpen(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples != -1 || tr.MidPadding == 0 {
		t.Errorf("the open states %d samples, %d inside; want no length and the join", tr.Samples, tr.MidPadding)
	}
	track, ws, err := walked(t, raw, true)
	if err != nil || track.Samples != first+rest || !track.SamplesExact || len(ws) != 0 {
		t.Errorf("a strict walk = %v, %d samples (exact %v), findings %v; want %d and none",
			err, track.Samples, track.SamplesExact, ws, first+rest)
	}
	if n, err := strictProbe(raw); err != nil || n != first+rest {
		t.Errorf("the strict probe = %d, %v; want %d", n, err, first+rest)
	}
	got := decodeFrom(t, raw, 0)
	if len(got) != first+rest {
		t.Fatalf("a read delivered %d samples, want %d", len(got), first+rest)
	}
	alone := decodeFrom(t, raw[:second], 0)
	if len(alone) != first || !slices.Equal(got[:first], alone) {
		t.Errorf("the first piece's %d samples are not what it decodes to alone", len(alone))
	}
	// The second piece carries on from the first's decoder state, and its
	// first frames reach back into the first's bytes, so it matches its
	// decode alone once those have passed.
	const settle = 3 * 1152
	if next := decodeFrom(t, raw[second:], 0); len(next) != rest || !slices.Equal(got[first+settle:], next[settle:]) {
		t.Errorf("the second piece's %d samples are not what it decodes to alone", len(next))
	}
	for _, from := range []int64{first - 500, first, first + 3000} {
		if !slices.Equal(decodeFrom(t, raw, from), got[from:]) {
			t.Errorf("a read behind a seek to %d differs from the read from the start", from)
		}
	}
}

// TestACleanCutOneFrameShortIsTruncated: LAME's Info frame vouches for its
// count, so a download cut exactly on a frame boundary one frame short of it
// is a file cut short, as it is one byte later: the frame lost held 115
// samples past the 1037 of padding, which a read reports as truncated, and
// the strict reads refuse it. The fixture is `lame -b 128` (3.101) of half a
// second of a 440 Hz sine mixed with noise (ffmpeg's anoisesrc, amplitude
// 0.05); 21935 samples are what mpg123 --gapless and ffmpeg decode of the cut.
func TestACleanCutOneFrameShortIsTruncated(t *testing.T) {
	raw := producer(t, "lame-cbr128-noise.mp3")
	offs := frameOffsets(t, raw)
	last := offs[len(offs)-1]
	for _, n := range []int64{last, last + 1} {
		cut := raw[:n]
		d, err := mpaOpen(cut, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Walk(context.Background()); err != nil {
			t.Fatal(err)
		}
		tr := d.Tracks()[0]
		if tr.Samples != 21935 || d.TruncatedSamples(0) != 115 || len(findings(d.Warnings(), container.Damage)) == 0 {
			t.Errorf("cut at %d: a walk settled %d samples, %d truncated, findings %v; want 21935, 115 and the count",
				n, tr.Samples, d.TruncatedSamples(0), d.Warnings())
		}
		if got := decodeLength(t, cut); got != 21935 {
			t.Errorf("cut at %d: a read delivered %d samples, want 21935", n, got)
		}
		if _, err := strictProbe(cut); err == nil {
			t.Errorf("cut at %d: the strict probe accepted it", n)
		}
		if err := readToEnd(t, cut, true); err == nil {
			t.Errorf("cut at %d: a strict read accepted it", n)
		}
	}
}

// streamFrames is where each whole frame of raw's stream begins, past a
// leading ID3v2 tag.
func streamFrames(t *testing.T, raw []byte) []int {
	t.Helper()
	off := 0
	if len(raw) >= 10 && string(raw[:3]) == "ID3" {
		off = 10 + (int(raw[6])<<21 | int(raw[7])<<14 | int(raw[8])<<7 | int(raw[9]))
	}
	var offs []int
	for off+mp3.HeaderLen <= len(raw) {
		h, err := mp3.ParseHeader(raw[off:])
		if err != nil || h.Size() == 0 || off+h.Size() > len(raw) {
			break
		}
		offs = append(offs, off)
		off += h.Size()
	}
	if len(offs) < 4 {
		t.Fatalf("found %d frames", len(offs))
	}
	return offs
}

// TestACutShowsAgainstACountNotVouchedFor: a Xing or Info frame whose
// counts nothing vouches for states a byte count all the same, and a
// download cut short of it holds fewer bytes: the file was cut, and its count
// is the claim the cut falls short of, which a walk and a read report as
// damage, with the samples it says are gone, and a strict read refuses. Whole,
// the same file holds its byte count and nothing is reported; its count is no
// claim at open unless its counts hold at its one bit rate, as avconv's do.
// The fixtures are avconv (libav 9.20, Ubuntu 14.04) `-b:a 128k` of the source
// TestAnMp3spltPieceIsWhole names, whose Info frame's extension is zeros, and
// whose count is right; GStreamer 1.28's `lamemp3enc target=bitrate
// bitrate=128 cbr=true ! xingmux` of 1.3 s of a 440 Hz sine, whose Xing frame
// counts itself and has no extension; and the first piece of mp3splt 2.6.2's
// `-o @n src.mp3 0.00 0.01.37 0.02.11 EOF` of `lame -b 128` (3.101) of three
// seconds of the 440 Hz sine, which counts a frame past it and keeps its
// source's extension. Each is cut inside a frame and on the boundary of its
// last frame; the samples reported truncated are the ones the count claims
// past the run, as before the counts were held to their vouching, and the
// reads deliver what waxlabel counts.
func TestACutShowsAgainstACountNotVouchedFor(t *testing.T) {
	for _, tc := range []struct {
		file                      string
		opens, whole              int64 // opens: the length an open states, -1 for none
		mid                       int
		midRead, midTrunc         int64
		boundaryRead, boundaryTrc int64
	}{
		{"avconv9-cbr128.mp3", 133632, 133632, 30000, 80640, 52992, 132480, 1152},
		{"gst-xingmux-cbr128.mp3", -1, 58752, 15000, 40320, 19584, 57600, 2304},
		{"mp3splt262-cbr-piece1.mp3", -1, 59951, 14000, 35759, 25117, 58799, 2077},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw := producer(t, tc.file)
			d, err := mpaOpen(raw, false)
			if err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Samples != tc.opens {
				t.Errorf("whole: the open states %d samples, want %d", tr.Samples, tc.opens)
			}
			if n, err := strictProbe(raw); err != nil || n != tc.whole {
				t.Errorf("whole: the strict probe = %d, %v; want %d", n, err, tc.whole)
			}
			if err := d.Walk(context.Background()); err != nil || len(d.Warnings()) != 0 || d.TruncatedSamples(0) != 0 {
				t.Errorf("whole: a walk = %v, findings %v, %d truncated; want none", err, d.Warnings(), d.TruncatedSamples(0))
			}

			frames := streamFrames(t, raw)
			for _, cut := range []struct {
				name        string
				n           int
				read, trunc int64
			}{
				{"inside a frame", tc.mid, tc.midRead, tc.midTrunc},
				{"on its last frame", frames[len(frames)-1], tc.boundaryRead, tc.boundaryTrc},
			} {
				short := raw[:cut.n]
				d, err := mpaOpen(short, false)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.Walk(context.Background()); err != nil || d.TruncatedSamples(0) != cut.trunc ||
					len(findings(d.Warnings(), container.Damage)) == 0 || d.Tracks()[0].Samples != cut.read {
					t.Errorf("%s: a walk = %v, %d samples, %d truncated, findings %v; want %d, %d and the shortfall",
						cut.name, err, d.Tracks()[0].Samples, d.TruncatedSamples(0), d.Warnings(), cut.read, cut.trunc)
				}
				if got := decodeLength(t, short); got != cut.read {
					t.Errorf("%s: a read delivered %d samples, want %d", cut.name, got, cut.read)
				}
				if _, err := strictProbe(short); err == nil {
					t.Errorf("%s: the strict probe accepts the cut", cut.name)
				}
			}
		})
	}
}
