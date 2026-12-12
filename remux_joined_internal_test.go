package waxflow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/internal/testutil/mp3carrier"
	"github.com/colespringer/waxflow/waxerr"
)

// skipDemuxer yields packets of 1000 samples, the second trimmed at its head:
// the shape a join of two MP3 files puts on the joined stream's first frame.
type skipDemuxer struct{ i int }

func (d *skipDemuxer) Tracks() []container.Track {
	return []container.Track{{Codec: codec.Opus, Samples: -1, Default: true}}
}

func (d *skipDemuxer) ReadPacket(pkt *container.Packet) error {
	if d.i == 3 {
		return io.EOF
	}
	*pkt = container.Packet{Packet: codec.Packet{Data: []byte{byte(d.i)}, PTS: int64(d.i) * 1000, Dur: 1000, Sync: true}}
	if d.i == 1 {
		pkt.Skip = 600
	}
	d.i++
	return nil
}

// TestNoRungMovesAFrontTrim: no container states a trim at the head of a
// packet, so a copy stops at a packet carrying one before it moves, into
// Matroska as anywhere, and a cut's view refuses it the same way.
func TestNoRungMovesAFrontTrim(t *testing.T) {
	for _, perPacket := range []bool{false, true} {
		var moved int
		_, err := copyPackets(t.Context(), &skipDemuxer{}, 0, perPacket, holeFill{}, func(container.Packet) error {
			moved++
			return nil
		})
		if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "trims 600 samples in the middle") || moved != 1 {
			t.Errorf("per-packet %v: a copy moved %d packets and returned %v; want one and the front trim refused", perPacket, moved, err)
		}
	}
	view := &cutDemuxer{Demuxer: &skipDemuxer{}, windows: []cutWindow{{0, -1}}, lastEnd: -1}
	var pkt container.Packet
	if err := view.ReadPacket(&pkt); err != nil {
		t.Fatal(err)
	}
	if err := view.ReadPacket(&pkt); waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "trims 600 samples in the middle") {
		t.Errorf("a cut's view read %v past a front trim, want it refused", err)
	}
}

// TestAJoinedMP3IsNotCopied: MP3 files joined end to end are trimmed at each
// join, which an MP3 header cannot state, so the plan declines a copy where
// the head names the join, and where only a read finds one the copy refuses
// there. The transcode rung plays each stream as it plays alone.
func TestAJoinedMP3IsNotCopied(t *testing.T) {
	read := func(name string) []byte {
		raw, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	vbr, plain := read("sine-vbr.mp3"), read("sine-untagged.mp3")
	e := New()
	opts := TranscodeOptions{Format: "mp3"}

	joined := slices.Concat(vbr, vbr)
	info, err := e.Probe(t.Context(), container.BytesSource(joined), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	if track := info.Default(); track.MidPadding == 0 {
		t.Fatalf("the open states no trim at the join: %+v", track)
	} else if plan, err := e.PlanRemux(track, opts); err != nil || plan != nil {
		t.Errorf("PlanRemux = %v, %v; want a copy of a joined MP3 declined", plan, err)
	}
	res, err := e.Transcode(t.Context(), container.BytesSource(joined), "mp3", io.Discard, TranscodeOptions{Format: "wav"})
	if err != nil || res.Samples != 2*22050 {
		t.Errorf("a transcode = %v, %v; want both streams as they play alone, 44100 samples", res, err)
	}

	// Behind frames with no header the head names nothing: the plan copies,
	// and the copy stops at the join.
	lazy := slices.Concat(plain, vbr)
	info, err = e.Probe(t.Context(), container.BytesSource(lazy), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := e.PlanRemux(info.Default(), opts); err != nil || plan == nil {
		t.Fatalf("PlanRemux = %v, %v; want the copy planned, the join unread", plan, err)
	}
	var out bytes.Buffer
	if _, err := e.Remux(t.Context(), container.BytesSource(lazy), "mp3", &out, opts); waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat ||
		!strings.Contains(err.Error(), "in the middle of the stream") {
		t.Errorf("a copy across a join only a read finds = %v, want it refused there", err)
	}
}

// TestAFreeFormatMP3IsNotCopied: the MP3 muxer states a stream's count and
// trims in a metadata frame of a stated rate, which free-format frames do not
// give it, so the plan declines a copy of them and the transcode rung plays
// the file's length.
func TestAFreeFormatMP3IsNotCopied(t *testing.T) {
	raw, err := os.ReadFile("testdata/freeformat.mp3")
	if err != nil {
		t.Fatal(err)
	}
	e := New()
	info, err := e.Probe(t.Context(), container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	track := info.Default()
	if !track.FreeFormat {
		t.Fatalf("the track does not say it is of the free format: %+v", track)
	}
	if plan, err := e.PlanRemux(track, TranscodeOptions{Format: "mp3"}); err != nil || plan != nil {
		t.Errorf("PlanRemux = %v, %v; want a copy of free-format frames declined", plan, err)
	}
	res, err := e.Transcode(t.Context(), container.BytesSource(raw), "mp3", io.Discard, TranscodeOptions{Format: "wav"})
	if err != nil || res.Samples != 44100 {
		t.Errorf("a transcode = %v, %v; want the file's 44100 samples", res, err)
	}
}

// decodeMP3 reads raw through the format layer and returns its first channel.
func decodeMP3(t *testing.T, raw []byte) []float32 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	buf := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
	defer audio.Put(buf)
	var out []float32
	for {
		err := med.ReadChunk(buf)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, buf.ChanF(0)[:buf.N]...)
	}
}

// TestAnMP3CopyDecodesAsItsSource: a packet copy of an MP3 decodes exactly as
// its source does, on a destination the muxer can go back into and on one it
// cannot, or the plan declines it for the transcode rung. That covers every
// shape a stream with no stated length opens as: frames with no metadata
// frame, a metadata frame that states no count with an end trim and without
// one, and frames a file is joined behind, whose join only a read finds: the
// plan cannot see that one, and the copy refuses where it meets it (the
// backstop container.Track.MidPadding describes). A counted stream is the
// control.
func TestAnMP3CopyDecodesAsItsSource(t *testing.T) {
	read := func(name string) []byte {
		raw, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	vbr, plain := read("sine-vbr.mp3"), read("sine-untagged.mp3")
	// sine-vbr's Xing frame: the magic at 36, its frame count at 44, its
	// LAME padding in the three bytes 21 past the encoder string at 156.
	noCount := slices.Concat(vbr[:44], vbr[48:208], make([]byte, 4), vbr[208:])
	binary.BigEndian.PutUint32(noCount[40:], binary.BigEndian.Uint32(vbr[40:])&^1)
	noEndTrim := slices.Clone(noCount)
	at := bytes.Index(noEndTrim, []byte("Lavc")) + 21
	noEndTrim[at+1], noEndTrim[at+2] = noEndTrim[at+1]&0xF0, 100 // padding 100: no end trim past the decoder's 529
	e := New()
	for _, tc := range []struct {
		name    string
		raw     []byte
		outcome string // "copy", "declined" or "refused"
	}{
		{"a counted stream", vbr, "copy"},
		{"frames with no metadata frame", plain, "copy"},
		{"a metadata frame that states no count", noCount, "declined"},
		{"a metadata frame that states no count and no end trim", noEndTrim, "copy"},
		{"a file joined behind frames with no metadata frame", slices.Concat(plain, vbr), "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, err := e.Probe(t.Context(), container.BytesSource(tc.raw), "mp3", nil)
			if err != nil {
				t.Fatal(err)
			}
			opts := TranscodeOptions{Format: "mp3"}
			plan, err := e.PlanRemux(info.Default(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if (plan == nil) != (tc.outcome == "declined") {
				t.Fatalf("PlanRemux planned %v, want %s", plan != nil, tc.outcome)
			}
			if plan == nil {
				return
			}
			want := decodeMP3(t, tc.raw)
			for _, dst := range []struct {
				name string
				w    io.Writer
			}{
				{"a seekable destination", &testutil.MemWriteSeeker{}},
				{"a pipe", &bytes.Buffer{}},
			} {
				_, err := e.Remux(t.Context(), container.BytesSource(tc.raw), "mp3", dst.w, opts)
				if tc.outcome == "refused" {
					if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "in the middle of the stream") {
						t.Errorf("%s: a copy = %v, want it refused at the join", dst.name, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s: %v", dst.name, err)
				}
				var out []byte
				switch w := dst.w.(type) {
				case *testutil.MemWriteSeeker:
					out = w.Buf
				case *bytes.Buffer:
					out = w.Bytes()
				}
				if got := decodeMP3(t, out); !slices.Equal(got, want) {
					t.Errorf("%s: the copy decodes to %d samples, other than the source's %d", dst.name, len(got), len(want))
				}
			}
		})
	}
}

// TestAnMP3InMatroskaCopiesAsItsSource: ffmpeg carries an MP3's end trim into
// Matroska as the DiscardPadding of its last block, with no delay, which the
// open has not read. A plan from that unread track declines the copy, as the
// metadata frame an MP3 copy writes before the packets can state no end trim
// with no head trim. Measured, the plan decides by the trims: a stream with an
// end trim is declined, one with none copies, decoding exactly as its source
// on a destination the muxer can go back into and on one it cannot, from the
// caller's measurement or a walk of the copy's own. A copy run on a plan the
// measurement declines refuses rather than drop the trim.
func TestAnMP3InMatroskaCopiesAsItsSource(t *testing.T) {
	ffmpeg := testutil.FFmpeg(t)
	e := New()
	for _, tc := range []struct {
		name   string
		copies bool
	}{
		{"sine-vbr", false},
		{"sine-cbr128", false},
		{"sine-untagged", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mka := filepath.Join(t.TempDir(), tc.name+".mka")
			if out, err := exec.Command(ffmpeg, "-v", "error", "-i", "testdata/"+tc.name+".mp3", "-c", "copy", mka).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg: %v: %s", err, out)
			}
			raw, err := os.ReadFile(mka)
			if err != nil {
				t.Fatal(err)
			}
			opts := TranscodeOptions{Format: "mp3"}
			info, err := e.Probe(t.Context(), container.BytesSource(raw), "mka", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tr := info.Default(); !tr.TrimsUnread {
				t.Fatalf("the open read the trims (padding %d): the test pins nothing", tr.Padding)
			}
			if plan, err := e.PlanRemux(info.Default(), opts); err != nil || plan != nil {
				t.Errorf("a plan from the unread track = %v, %v; want it declined", plan != nil, err)
			}
			med, err := format.Open(container.BytesSource(raw), "mka", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := format.WalkMedia(t.Context(), med); err != nil {
				t.Fatal(err)
			}
			measured := med.Info().Default()
			med.Close()
			plan, err := e.PlanRemux(measured, opts)
			if err != nil || (plan != nil) != tc.copies {
				t.Fatalf("a plan from the measured track (padding %d) = %v, %v; want planned %v", measured.Padding, plan != nil, err, tc.copies)
			}
			want := decodeAny(t, raw, "mka")
			for _, run := range [][]RunOption{{WithMeasured(measured)}, nil} {
				for _, dst := range []io.Writer{&testutil.MemWriteSeeker{}, &bytes.Buffer{}} {
					_, err := e.Remux(t.Context(), container.BytesSource(raw), "mka", dst, opts, run...)
					if !tc.copies {
						if err == nil {
							t.Errorf("%T, measured %v: a copy ran on a plan the measurement declines", dst, run != nil)
						}
						continue
					}
					if err != nil {
						t.Fatalf("%T, measured %v: %v", dst, run != nil, err)
					}
					var out []byte
					switch w := dst.(type) {
					case *testutil.MemWriteSeeker:
						out = w.Buf
					case *bytes.Buffer:
						out = w.Bytes()
					}
					if got := decodeMP3(t, out); !slices.Equal(got, want) {
						t.Errorf("%T, measured %v: the copy decodes to %d samples, other than the source's %d", dst, run != nil, len(got), len(want))
					}
				}
			}
		})
	}
}

// decodeAny reads raw, hinted, through the whole stack and returns its first
// channel.
func decodeAny(t *testing.T, raw []byte, hint string) []float32 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), hint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	buf := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
	defer audio.Put(buf)
	var out []float32
	for {
		err := med.ReadChunk(buf)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, buf.ChanF(0)[:buf.N]...)
	}
}

// TestAnMP3InMatroskaWithADelayCopiesItsEndTrim: Matroska states an MP3's head
// trim as its codec delay, read at open, and its end trim as the last block's
// DiscardPadding, read only by a walk. The copy measures that before its
// metadata frame is written, so a destination the muxer cannot go back into
// gets the end trim too, and the copy decodes exactly as its source on both.
func TestAnMP3InMatroskaWithADelayCopiesItsEndTrim(t *testing.T) {
	frames, rate, channels := mp3carrier.MP3Frames(t, mustRead(t, "testdata/sine-cbr128.mp3"))
	const endTrim = 1037
	raw := mp3InMKATrimmed(frames, rate, channels, endTrim)
	e := New()
	info, err := e.Probe(t.Context(), container.BytesSource(raw), "mka", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr := info.Default(); !tr.TrimsUnread || tr.Delay != mp3carrier.MP3CarrierDelay {
		t.Fatalf("the open states delay %d, trims unread %v: the test pins nothing", tr.Delay, tr.TrimsUnread)
	}
	opts := TranscodeOptions{Format: "mp3"}
	if plan, err := e.PlanRemux(info.Default(), opts); err != nil || plan == nil {
		t.Fatalf("PlanRemux = %v, %v; want the copy planned", plan != nil, err)
	}
	want := decodeAny(t, raw, "mka")
	if n := len(frames)*1152 - mp3carrier.MP3CarrierDelay - endTrim; len(want) != n {
		t.Fatalf("the source decodes to %d samples, want %d", len(want), n)
	}
	for _, dst := range []io.Writer{&testutil.MemWriteSeeker{}, &bytes.Buffer{}} {
		if _, err := e.Remux(t.Context(), container.BytesSource(raw), "mka", dst, opts); err != nil {
			t.Fatalf("%T: %v", dst, err)
		}
		var out []byte
		switch w := dst.(type) {
		case *testutil.MemWriteSeeker:
			out = w.Buf
		case *bytes.Buffer:
			out = w.Bytes()
		}
		if got := decodeMP3(t, out); !slices.Equal(got, want) {
			t.Errorf("%T: the copy decodes to %d samples, other than the source's %d", dst, len(got), len(want))
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// mp3InMKATrimmed is mp3carrier.MP3InMKA with an end trim of endTrim samples
// on the last frame, as the DiscardPadding of the block group holding it.
func mp3InMKATrimmed(frames [][]byte, rate, channels, endTrim int) []byte {
	raw := mp3carrier.MP3InMKA(frames[:len(frames)-1], rate, channels)
	el := func(id uint32, body ...[]byte) []byte {
		var out []byte
		for s := 24; s >= 0; s -= 8 {
			if v := byte(id >> s); v != 0 || len(out) > 0 {
				out = append(out, v)
			}
		}
		n := 0
		for _, b := range body {
			n += len(b)
		}
		out = binary.BigEndian.AppendUint64(out, 0x01<<56|uint64(n))
		for _, b := range body {
			out = append(out, b...)
		}
		return out
	}
	ms := uint64(len(frames)-1) * 1152 * 1000 / uint64(rate)
	ns := (uint64(endTrim)*1_000_000_000 + uint64(rate)/2) / uint64(rate)
	block := append([]byte{0x81, 0, 0, 0x80}, frames[len(frames)-1]...)
	cluster := el(0x1F43B675, el(0xE7, binary.BigEndian.AppendUint64(nil, ms)),
		el(0xA0, el(0xA1, block), el(0x75A2, binary.BigEndian.AppendUint64(nil, ns))))
	// The segment's size is 8 bytes behind its ID, at 4 + the EBML header.
	seg := bytes.Index(raw, []byte{0x18, 0x53, 0x80, 0x67})
	n := binary.BigEndian.Uint64(raw[seg+4:]) & (1<<56 - 1)
	out := slices.Concat(raw, cluster)
	binary.BigEndian.PutUint64(out[seg+4:], 0x01<<56|(n+uint64(len(cluster))))
	return out
}

// walkFails is an MP3 demuxer whose trims ride on its packets and whose walk
// fails with err, or with its context's error where err is nil.
type walkFails struct {
	err  error
	read int
}

func (d *walkFails) Tracks() []container.Track {
	return []container.Track{{Codec: codec.MP3, Samples: -1, Default: true, TrimsUnread: true}}
}

func (d *walkFails) ReadPacket(*container.Packet) error {
	d.read++
	return io.EOF
}

func (d *walkFails) Walk(ctx context.Context) error {
	if d.err != nil {
		return d.err
	}
	return ctx.Err()
}

func (d *walkFails) Walked() bool { return false }

// TestACopyStopsWhereItsMeasuringWalkFails: an MP3 copy whose trims nothing
// has read walks its source first, and a walk that fails or is canceled is
// the copy's error, returned before a packet is read or a byte written.
func TestACopyStopsWhereItsMeasuringWalkFails(t *testing.T) {
	broken := errors.New("the walk read past the end")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		ctx  context.Context
		err  error
		want error
	}{{t.Context(), broken, broken}, {canceled, nil, context.Canceled}} {
		d := &walkFails{err: c.err}
		var out bytes.Buffer
		_, err := New().RemuxDemuxer(c.ctx, d, d.Tracks()[0], &out, TranscodeOptions{Format: "mp3"})
		if !errors.Is(err, c.want) || d.read != 0 || out.Len() != 0 {
			t.Errorf("a copy = %v after %d packets read and %d bytes written; want %v first", err, d.read, out.Len(), c.want)
		}
	}
}

// TestFreeFormatFramesJoinedOnAreNotCopied: free-format frames joined behind
// frames of stated rates are not the head's, so the plan of a source nothing
// walked copies, and the copy refuses at the first of them. A measured
// source's plan declines it, and so does a run handed the measurement, or one
// whose confirming walk finds them, before a byte goes out. The transcode
// rung plays every frame. Frames of stated rates, alone or joined, still copy.
func TestFreeFormatFramesJoinedOnAreNotCopied(t *testing.T) {
	cbr, free := mustRead(t, "testdata/sine-mono-cbr64.mp3"), mustRead(t, "testdata/freeformat.mp3")
	// Each without its metadata frame: 21 frames of 208 bytes, 40 of 653.
	raw := slices.Concat(cbr[208:], free[653:])
	e := New()
	opts := TranscodeOptions{Format: "mp3"}
	info, err := e.Probe(t.Context(), container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr := info.Default(); tr.FreeFormat {
		t.Fatalf("the open saw the free format: %+v", tr)
	} else if plan, err := e.PlanRemux(tr, opts); err != nil || plan == nil {
		t.Fatalf("PlanRemux = %v, %v; want the copy planned, the free format unseen", plan != nil, err)
	}
	var out bytes.Buffer
	if _, err := e.Remux(t.Context(), container.BytesSource(raw), "mp3", &out, opts); waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat ||
		!strings.Contains(err.Error(), "free format from sample 24192") {
		t.Errorf("a copy nothing walked = %v, want it refused at the first free-format frame", err)
	}

	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	measured, err := MeasureLength(t.Context(), med)
	med.Close()
	if err != nil || !measured.FreeFormat || measured.Samples != 61*1152 {
		t.Fatalf("MeasureLength = %v, %d samples, free format %v; want %d and true", err, measured.Samples, measured.FreeFormat, 61*1152)
	}
	if plan, err := e.PlanRemux(measured, opts); err != nil || plan != nil {
		t.Errorf("PlanRemux of the measured track = %v, %v; want it declined", plan != nil, err)
	}
	out.Reset()
	if _, err := e.Remux(t.Context(), container.BytesSource(raw), "mp3", &out, opts, WithMeasured(measured)); err == nil || out.Len() != 0 {
		t.Errorf("a copy handed the measurement = %v after %d bytes; want it refused first", err, out.Len())
	}
	// A metadata frame counting all 61 frames, its extension's music length
	// rewritten with its byte count so it vouches for them: a length the copy
	// confirms by walking on a destination it cannot go back into, and the
	// walk finds the free format.
	counted := slices.Concat(cbr, free[653:])
	binary.BigEndian.PutUint32(counted[29:], 61)
	binary.BigEndian.PutUint32(counted[33:], uint32(len(counted)))
	binary.BigEndian.PutUint32(counted[141+28:], uint32(len(counted))) // the music length
	out.Reset()
	if _, err := e.Remux(t.Context(), container.BytesSource(counted), "mp3", struct{ io.Writer }{&out}, opts); err == nil || out.Len() != 0 {
		t.Errorf("a copy that confirms its length = %v after %d bytes; want it refused first", err, out.Len())
	}

	res, err := e.Transcode(t.Context(), container.BytesSource(raw), "mp3", io.Discard, TranscodeOptions{Format: "wav"})
	if err != nil || res.Samples != 61*1152 {
		t.Errorf("a transcode = %v, %v; want every frame, %d samples", res, err, 61*1152)
	}
	for name, sized := range map[string][]byte{"alone": cbr[208:], "joined": slices.Concat(cbr[208:], cbr[208:])} {
		out.Reset()
		if _, err := e.Remux(t.Context(), container.BytesSource(sized), "mp3", &out, opts); err != nil {
			t.Errorf("frames of stated rates %s: a copy = %v", name, err)
		} else if got, want := decodeMP3(t, out.Bytes()), decodeMP3(t, sized); !slices.Equal(got, want) {
			t.Errorf("frames of stated rates %s: the copy decodes to %d samples, other than the source's %d", name, len(got), len(want))
		}
	}
}

// TestAnMP3CopySaysWhetherItWalked: a copy of an MP3 whose trims ride on its
// packets walks its source for them unless handed a measurement, and its
// start says which.
func TestAnMP3CopySaysWhetherItWalked(t *testing.T) {
	frames, rate, channels := mp3carrier.MP3Frames(t, mustRead(t, "testdata/sine-cbr128.mp3"))
	raw := mp3carrier.MP3InMKA(frames, rate, channels)
	med, err := format.Open(container.BytesSource(raw), "mka", nil)
	if err != nil {
		t.Fatal(err)
	}
	measured, err := MeasureLength(t.Context(), med)
	med.Close()
	if err != nil || measured.TrimsUnread {
		t.Fatalf("MeasureLength = %v, trims unread %v", err, measured.TrimsUnread)
	}
	for _, tc := range []struct {
		run    []RunOption
		walked string
	}{{nil, "walked=true"}, {[]RunOption{WithMeasured(measured)}, "walked=false"}} {
		var log bytes.Buffer
		e := New(WithLogger(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))))
		if _, err := e.Remux(t.Context(), container.BytesSource(raw), "mka", &testutil.MemWriteSeeker{}, TranscodeOptions{Format: "mp3"}, tc.run...); err != nil {
			t.Fatal(err)
		}
		var started string
		for line := range strings.Lines(log.String()) {
			if strings.Contains(line, `msg="remux started"`) {
				started = line
			}
		}
		if !strings.Contains(started, tc.walked) {
			t.Errorf("measured %v: the copy started as %q, want %s", tc.run != nil, started, tc.walked)
		}
	}
}
