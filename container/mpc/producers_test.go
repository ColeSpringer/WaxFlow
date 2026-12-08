package mpc_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

// The SV8 producer shapes in testdata/producers (fixturegen_sv8_test.go in
// codec/musepack writes them): what mpccut and mpcenc write outside a plain
// file encode, and an encode cut short as an interrupted download leaves it.
// Each reads as libmpcdec plays it. They sit out of testdata's top level,
// whose every stream the ffprobe differentials take as whole.

func producer(t testing.TB, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(repoPath("container", "mpc", "testdata", "producers", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// behindSE is a piped stream up to its end marker: the corrected header
// mpcenc wrote behind it taken away, so only the placeholder states a length.
func behindSE(t testing.TB, raw []byte) []byte {
	t.Helper()
	i := bytes.LastIndex(raw, []byte("SE\x03SH"))
	if i < 0 {
		t.Fatal("no stream header behind the end marker")
	}
	return raw[:i+3]
}

// playThroughFormat decodes raw as a caller plays it, trims applied, and
// returns the samples interleaved.
func playThroughFormat(t testing.TB, raw []byte) []float32 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mpc", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	var out []float32
	for {
		buf := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
		err := med.ReadChunk(buf)
		out = append(out, testutil.InterleaveF(buf)...)
		audio.Put(buf)
		if err != nil {
			return out
		}
	}
}

type producerCase struct {
	name string
	raw  []byte
	// samples is what the probe states and the read plays, as libmpcdec
	// plays it; truncated the header's count past it.
	samples, truncated int64
	// damaged is a stream Strict refuses; note the Note a clean one carries.
	damaged bool
	note    string
}

func producerCases(t testing.TB) []producerCase {
	unknown := producer(t, "sv8-pipe-unknownlen.mpc")
	return []producerCase{
		// mpccut -e 30000 keeps its last block whole: 64 frames where the
		// count needs 27.
		{name: "sv8-mpccut-end.mpc", raw: producer(t, "sv8-mpccut-end.mpc"), samples: 30000},
		// A stray byte in front of the seek table.
		{name: "sv8-pipe-knownlen.mpc", raw: producer(t, "sv8-pipe-knownlen.mpc"), samples: 34860},
		// The placeholder in front, the encoder's count behind the end marker.
		{name: "sv8-pipe-unknownlen.mpc", raw: unknown, samples: 34860, note: "which is read"},
		// The placeholder alone: every frame less the delay, 31 frames.
		{name: "sv8-pipe-unknownlen.mpc up to SE", raw: behindSE(t, unknown), samples: 31*musepack.FrameLength - musepack.SynthDelay,
			note: "placeholder of 2757067776"},
		// Cut inside the first of two blocks, and inside the last: the frames
		// that parse whole, 37 and 64+10.
		{name: "sv8-trunc50.mpc", raw: producer(t, "sv8-trunc50.mpc"), samples: 37*musepack.FrameLength - musepack.SynthDelay,
			truncated: 88200 - (37*musepack.FrameLength - musepack.SynthDelay), damaged: true},
		{name: "sv8-trunc93.mpc", raw: producer(t, "sv8-trunc93.mpc"), samples: 74*musepack.FrameLength - musepack.SynthDelay,
			truncated: 88200 - (74*musepack.FrameLength - musepack.SynthDelay), damaged: true},
		// Cut where the last frame's last bits lie in the first byte the cut
		// takes: libmpcdec decodes it from zeros, 31 frames, every sample
		// counted; the frames whole in what is left are 30.
		{name: "sv8-cut-overrun.mpc", raw: producer(t, "sv8-cut-overrun.mpc"), samples: 34860, damaged: true},
	}
}

// TestProducerShapesReadAsTheReferencePlays pins each shape's length on every
// path: the probe in both modes, the read through format, and Strict's
// verdict, with a Note where a piped header's count is not read.
func TestProducerShapesReadAsTheReferencePlays(t *testing.T) {
	for _, c := range producerCases(t) {
		t.Run(c.name, func(t *testing.T) {
			_, err := mpc.NewDemuxer(container.BytesSource(c.raw), &container.DemuxerOptions{Strict: true})
			if c.damaged != (err != nil) {
				t.Errorf("strict open: %v", err)
			}
			d := open(t, c.raw, false)
			track := d.Tracks()[0]
			if track.Samples != c.samples || !track.SamplesExact {
				t.Errorf("probe states %d samples (exact %v), want %d", track.Samples, track.SamplesExact, c.samples)
			}
			if got := container.TruncatedOf(d, 0); got != c.truncated {
				t.Errorf("%d samples truncated, want %d", got, c.truncated)
			}
			var notes []string
			for _, w := range d.Warnings() {
				if w.Kind == container.Note {
					notes = append(notes, w.Msg)
				}
			}
			if damage := container.DamageOf(d); c.damaged != (damage > 0) {
				t.Errorf("%d damage warnings: %v", damage, d.Warnings())
			}
			if c.note == "" && len(notes) > 0 || c.note != "" && (len(notes) != 1 || !strings.Contains(notes[0], c.note)) {
				t.Errorf("notes %q, want one naming %q", notes, c.note)
			}
			if got := int64(len(playThroughFormat(t, c.raw)) / track.Fmt.Channels); got != c.samples {
				t.Errorf("the read plays %d samples, the probe states %d", got, c.samples)
			}
		})
	}
}

// TestACutBlockAddsToWhatTheWholeBlocksDeliver holds the cut stream to what
// the engine read of it before: the whole blocks, the cut one dropped. The
// frames of the cut block come behind those samples, unchanged.
func TestACutBlockAddsToWhatTheWholeBlocksDeliver(t *testing.T) {
	raw := producer(t, "sv8-trunc93.mpc")
	// Hop the whole packets to the cut one.
	d, at := open(t, raw, false), int64(4)
	for {
		blk, ok := d.SV8HeaderForTest(at)
		if !ok {
			break
		}
		at += int64(blk.HdrLen) + blk.Payload
	}
	if string(raw[at:at+2]) != "AP" {
		t.Fatalf("the packets end at %d short of an audio block: the fixture is not cut inside one", at)
	}
	whole := playThroughFormat(t, raw[:at])
	got := playThroughFormat(t, raw)
	if want := (64*musepack.FrameLength - musepack.SynthDelay) * 2; len(whole) != want || len(got) <= len(whole) {
		t.Fatalf("the whole blocks play %d samples (want %d), the cut stream %d", len(whole), want, len(got))
	}
	for i := range whole {
		if got[i] != whole[i] {
			t.Fatalf("sample %d differs from what the whole blocks deliver", i)
		}
	}
}

// TestProducerShapesSeek is the seek gate on the producer shapes: a decode
// resumed at any landing, the cut block's included, matches the linear decode
// past the warm-up.
func TestProducerShapesSeek(t *testing.T) {
	for _, c := range producerCases(t) {
		t.Run(c.name, func(t *testing.T) { seekGate(t, c.raw) })
	}
}

// seekGate resumes a decode of raw at landings across it and holds each to
// the linear decode past the warm-up.
func seekGate(t *testing.T, raw []byte) {
	t.Helper()
	d := open(t, raw, false)
	track := d.Tracks()[0]
	ch := track.Fmt.Channels
	linear := decodeAll(t, d)
	end := track.Delay + track.Samples
	if int64(len(linear)/ch) < end {
		t.Fatalf("the linear decode is %d samples, short of the %d the probe states", len(linear)/ch, end)
	}
	for _, target := range []int64{0, 1700, end / 2, end - 1500, end - 1, end + 5000} {
		landed, err := d.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatalf("seek to %d: %v", target, err)
		}
		got := decodeAll(t, d)
		ref := linear[int(landed)*ch:]
		if len(got) != len(ref) {
			t.Fatalf("seek to %d: resumed decode is %d samples, the linear tail %d", target, len(got), len(ref))
		}
		for i := min(mpc.SynthWarmupForTest*ch, len(got)); i < len(got); i++ {
			if got[i] != ref[i] {
				t.Fatalf("seek to %d (landed %d): sample %d differs", target, landed, i)
			}
		}
	}
}

// TestProducerShapesMatchLibmpcdec is the oracle: every shape plays
// bit-identical to libmpcdec's output. Where libmpcdec decodes a piped
// stream on to a frame that fails, the corrected count stops first, so the
// play is a prefix of the reference's.
func TestProducerShapesMatchLibmpcdec(t *testing.T) {
	if !testutil.HaveMPCTools(t) {
		t.Skip("needs the " + testutil.MPCToolsDescription())
	}
	dir := t.TempDir()
	for _, c := range producerCases(t) {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-"))
			if err := os.WriteFile(path, c.raw, 0o644); err != nil {
				t.Fatal(err)
			}
			matchesLibmpcdec(t, path, c.raw, c.samples, c.name == "sv8-pipe-unknownlen.mpc")
		})
	}
}

// matchesLibmpcdec compares a play of want samples with libmpcdec's, which
// runs on past it where prefix is set.
func matchesLibmpcdec(t *testing.T, path string, raw []byte, want int64, prefix bool) {
	t.Helper()
	ref, _ := testutil.MPCDecodeRawPartial(t, path)
	got := playThroughFormat(t, raw)
	ch := open(t, raw, false).Tracks()[0].Fmt.Channels
	if int64(len(got)/ch) != want {
		t.Fatalf("plays %d samples, want %d", len(got)/ch, want)
	}
	if prefix && len(got) < len(ref) {
		ref = ref[:len(got)]
	}
	if len(got) != len(ref) {
		t.Fatalf("plays %d samples, libmpcdec %d", len(got), len(ref))
	}
	for i := range got {
		if got[i] != ref[i] {
			t.Fatalf("sample %d is %v, libmpcdec's %v", i, got[i], ref[i])
		}
	}
}

// TestMPCCutEndsAndPipedEncodes runs the reference tools over the rest of
// each shape: mpccut ends that keep the last block whole at either block and
// with a cut start, and mpcenc writing an input of unknown length to a pipe at
// every rate, mono, in blocks of four frames, with a tag behind, and each of
// those up to its end marker.
func TestMPCCutEndsAndPipedEncodes(t *testing.T) {
	if !testutil.HaveMPCTools(t) {
		t.Skip("needs the " + testutil.MPCToolsDescription())
	}
	dir := t.TempDir()
	wav := func(name string, rate, channels, frames int, unknown bool) string {
		path := filepath.Join(dir, name+".wav")
		fm := audio.Format{Type: audio.Int, BitDepth: 16, Rate: rate, Channels: channels, Layout: audio.DefaultLayout(channels)}
		b := testutil.Sine(fm, frames, 440, 0.7)
		samps := make([]int32, frames*channels)
		for c := range channels {
			for i, v := range b.ChanI(c) {
				samps[i*channels+c] = v
			}
		}
		audio.Put(b)
		testutil.WriteWAV(t, path, fm, samps)
		if unknown {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			copy(raw[4:], "\xff\xff\xff\xff")
			copy(raw[40:], "\xff\xff\xff\xff")
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	check := func(t *testing.T, raw []byte, want int64, note string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "x.mpc")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		d := open(t, raw, true)
		if got := d.Tracks()[0].Samples; got != want {
			t.Errorf("probe states %d samples, want %d", got, want)
		}
		if ws := d.Warnings(); note != "" && (len(ws) != 1 || ws[0].Kind != container.Note || !strings.Contains(ws[0].Msg, note)) {
			t.Errorf("warnings %v, want one Note naming %q", ws, note)
		}
		matchesLibmpcdec(t, path, raw, want, note == "which is read")
	}

	long := filepath.Join(dir, "long.mpc")
	testutil.MPCEncodeFile(t, wav("long", 44100, 2, 88200, false), long)
	for _, cut := range [][2]int64{{0, 30000}, {0, 80000}, {10000, 60000}, {80000, 85000}} {
		t.Run(fmt.Sprintf("mpccut -s %d -e %d", cut[0], cut[1]), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "cut.mpc")
			testutil.MPCCutFile(t, long, out, cut[0], cut[1])
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			check(t, raw, cut[1]-cut[0], "")
		})
	}

	// The placeholder is (rate * 36000000) mod 2^32 (fact 7 of
	// docs/notes/musepack-encoder-output.md).
	for _, tc := range []struct {
		name             string
		rate, ch, frames int
		args             []string
		placeholder      int64
	}{
		{name: "32000", rate: 32000, ch: 2, frames: 30000, placeholder: 948764672},
		{name: "37800", rate: 37800, ch: 2, frames: 30000, placeholder: 3590334464},
		{name: "44100", rate: 44100, ch: 2, frames: 30000, placeholder: 2757067776},
		{name: "48000", rate: 48000, ch: 2, frames: 30000, placeholder: 1423147008},
		{name: "mono", rate: 44100, ch: 1, frames: 30000, placeholder: 2757067776},
		{name: "blocks of 4", rate: 44100, ch: 2, frames: 20000, args: []string{"--num_frames", "1"}, placeholder: 2757067776},
		{name: "tagged, 3 blocks", rate: 44100, ch: 2, frames: 150000, args: []string{"--tag", "Artist=Wax Test"}, placeholder: 2757067776},
	} {
		t.Run("pipe "+tc.name, func(t *testing.T) {
			raw := testutil.MPCEncodePipe(t, wav(tc.name, tc.rate, tc.ch, tc.frames, true), true, tc.args...)
			path := filepath.Join(t.TempDir(), "x.mpc")
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			if got := testutil.MPCInfo(t, path).Samples; got != tc.placeholder {
				t.Fatalf("the leading header states %d samples, want the placeholder %d", got, tc.placeholder)
			}
			check(t, raw, int64(tc.frames), "which is read")
			if tagged := bytes.Contains(raw, []byte("APETAGEX")); tagged {
				if got := open(t, raw, true).Tags()["ARTIST"]; len(got) != 1 || got[0] != "Wax Test" {
					t.Errorf("ARTIST = %v", got)
				}
			}
			// Up to the end marker the placeholder alone states the length,
			// and the stream plays every frame less the delay, as libmpcdec.
			frames := (int64(tc.frames) + musepack.SynthDelay + musepack.FrameLength - 1) / musepack.FrameLength
			check(t, behindSE(t, raw), frames*musepack.FrameLength-musepack.SynthDelay, "placeholder")
		})
	}
}

// TestCutStreamsMatchLibmpcdec cuts streams of one, four and 64 frames per
// block, with and without noise substitution, at points across their audio:
// every cut plays what libmpcdec plays of it, the whole frames of a block cut
// short included, bit for bit.
func TestCutStreamsMatchLibmpcdec(t *testing.T) {
	if !testutil.HaveMPCTools(t) {
		t.Skip("needs the " + testutil.MPCToolsDescription())
	}
	dir := t.TempDir()
	for _, file := range []struct{ name, path string }{
		{"seek.mpc", repoPath("container", "mpc", "testdata", "seek.mpc")},
		{"seek-pns.mpc", repoPath("container", "mpc", "testdata", "seek-pns.mpc")},
		{"sv8-frames0.mpc", repoPath("codec", "musepack", "testdata", "sv8-frames0.mpc")},
		{"sv8-q0-pns.mpc", repoPath("codec", "musepack", "testdata", "sv8-q0-pns.mpc")},
	} {
		full, err := os.ReadFile(file.path)
		if err != nil {
			t.Fatal(err)
		}
		first := bytes.Index(full, []byte("AP"))
		step := max((len(full)-first)/40, 1)
		for cut := first + 1; cut < len(full); cut += step {
			raw := full[:cut]
			path := filepath.Join(dir, fmt.Sprintf("%s-%d", file.name, cut))
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			ref, _ := testutil.MPCDecodeRawPartial(t, path)
			d, err := mpc.NewDemuxer(container.BytesSource(raw), nil)
			if err != nil {
				if len(ref) > 0 {
					t.Errorf("%s cut at %d: %v, where libmpcdec plays %d samples", file.name, cut, err, len(ref))
				}
				continue
			}
			track := d.Tracks()[0]
			got := playThroughFormat(t, raw)
			if int64(len(got)) != track.Samples*int64(track.Fmt.Channels) || len(got) != len(ref) {
				t.Errorf("%s cut at %d: the probe states %d samples, the read plays %d, libmpcdec %d",
					file.name, cut, track.Samples, len(got)/track.Fmt.Channels, len(ref)/track.Fmt.Channels)
				continue
			}
			for i := range got {
				if got[i] != ref[i] {
					t.Errorf("%s cut at %d: sample %d is %v, libmpcdec's %v", file.name, cut, i, got[i], ref[i])
					break
				}
			}
		}
	}
}

// TestProducerShapesOpenCost pins what the new reads cost at open on a
// stream of several windows: a block cut short parsed for the frames
// libmpcdec decodes of it, a block whose size swallows the rest of the
// stream parsed and dropped, a stray byte passed over, a stream header
// behind the end marker and the last block it is checked against. Each is
// read once, inside the walk's windows: no more bytes than the file holds and
// no more reads than the whole stream's open.
func TestProducerShapesOpenCost(t *testing.T) {
	const blocks = 1200
	sh := func(count uint64) []byte {
		return sv8Packet("SH", shPayload(sv8Header{count: count, maxBand: 20, channels: 2}))
	}
	audio := func() [][]byte {
		var p [][]byte
		for range blocks {
			p = append(p, sv8Packet("AP", apBlock(400)))
		}
		return p
	}
	so := sv8Packet("SO", make([]byte, 5))
	whole := buildSV8(append(append([][]byte{sh(blocks*1152 - 481)}, audio()...), sv8Packet("SE", nil))...)
	// A hand-built block's frame is its first four bits, so one byte of the
	// last is left: more would hold more than a block of one frame.
	cut := whole[:len(whole)-3-399]
	piped := buildSV8(append(append([][]byte{sh(2757067776), so}, audio()...),
		[]byte{0}, sv8Packet("ST", stPayload()), sv8Packet("SE", nil), sh(blocks*1152-1000))...)
	// Block 600's size raised to a mebibyte, past the stream's end.
	inflated := audio()
	inflated[600] = slices.Concat([]byte("AP"), varint(1<<20), apBlock(400))
	swallowed := buildSV8(append(append([][]byte{sh(blocks*1152 - 481)}, inflated...), sv8Packet("SE", nil))...)
	cost := func(raw []byte, strict bool) (*mpc.Demuxer, *testutil.CountingSource) {
		src := &testutil.CountingSource{Src: container.BytesSource(raw), Log: true}
		d, err := mpc.NewDemuxer(src, &container.DemuxerOptions{Strict: strict})
		if err != nil {
			t.Fatal(err)
		}
		return d, src
	}
	_, base := cost(whole, true)
	for _, s := range []struct {
		namedStream
		blocks int64
		want   string
	}{
		{namedStream{"cut inside its last block", cut}, blocks, "cut short"},
		{namedStream{"piped", piped}, blocks, "does not parse"},
		{namedStream{"a block swallowing the rest", swallowed}, 600, "trailing bytes are not a whole packet"},
	} {
		d, src := cost(s.raw, false)
		if src.Bytes > int64(len(s.raw))+128 || src.Reads > base.Reads {
			t.Errorf("%s: the open read %d bytes in %d reads, want at most %d in %d: %v",
				s.name, src.Bytes, src.Reads, len(s.raw)+128, base.Reads, src.Spans)
		}
		readsTheHeadOnce(t, s.name, src.Spans)
		// The reads were taken: the cut block counted; the swallowing block
		// parsed and dropped; the stray byte passed over, and the hand-built
		// blocks parse as no frames, so the piped stream falls back to
		// counting them, its last read as a full block.
		if d.TotalForTest() != s.blocks || !hasWarning(d.Warnings(), s.want) || s.blocks == blocks && hasWarning(d.Warnings(), "trailing bytes") {
			t.Errorf("%s: %d blocks delivered, warnings %v", s.name, d.TotalForTest(), d.Warnings())
		}
	}
}

// raisedSize is raw, an SV8 stream, with the first byte of audio block k's
// size field raised to 0xFF: the varint keeps its length, and the block's
// size runs past the stream's end.
func raisedSize(t testing.TB, raw []byte, k int) []byte {
	t.Helper()
	d, at := open(t, raw, false), int64(4)
	for {
		blk, ok := d.SV8HeaderForTest(at)
		if !ok {
			t.Fatalf("the stream holds %d audio blocks or fewer", k)
		}
		if string(raw[at:at+2]) == "AP" {
			if k == 0 {
				break
			}
			k--
		}
		at += int64(blk.HdrLen) + blk.Payload
	}
	if raw[at+2]&0x80 == 0 {
		t.Fatalf("the block's size field is one byte")
	}
	out := bytes.Clone(raw)
	out[at+2] = 0xFF
	if size, _, _ := musepack.ReadVarint(out[at+2:]); size <= uint64(int64(len(out))-at) {
		t.Fatalf("the raised size %d does not run past the stream's end", size)
	}
	return out
}

// TestABlockSwallowingTheRestIsDropped: an audio block whose size, raised,
// runs past the end of a real encode is no block cut short: the frames that
// parse in it fill the block and bytes remain behind them. It is dropped with
// the stream behind it, and the blocks in front play as before: the real
// audio, no other. libmpcdec plays all but the last of the dropped block's
// frames and then fails; this delivers only what nothing damaged reaches.
// The first block raised leaves no stream at all, as it did before.
func TestABlockSwallowingTheRestIsDropped(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-pns.mpc"} {
		full := fixture(t, name)
		raw := raisedSize(t, full, 3)
		d := open(t, raw, false)
		want := int64(3*4*musepack.FrameLength - musepack.SynthDelay)
		if tr := d.Tracks()[0]; tr.Samples != want || d.TotalForTest() != 3 || !hasWarning(d.Warnings(), "trailing bytes are not a whole packet") || hasWarning(d.Warnings(), "cut short") {
			t.Errorf("%s: %d samples in %d blocks, warnings %v; want %d in 3, the block dropped", name, tr.Samples, d.TotalForTest(), d.Warnings(), want)
		}
		if _, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil {
			t.Errorf("%s: Strict took it", name)
		}
		got, ref := playThroughFormat(t, raw), playThroughFormat(t, full)
		if int64(len(got)/2) != want || !slices.Equal(got, ref[:len(got)]) {
			t.Errorf("%s: plays %d samples, want the whole stream's first %d", name, len(got)/2, want)
		}
		seekGate(t, raw)
	}
	raw := raisedSize(t, fixture(t, "seek-pns.mpc"), 0)
	if _, err := mpc.NewDemuxer(container.BytesSource(raw), nil); err == nil || !strings.Contains(err.Error(), "no whole packet") {
		t.Errorf("the first block raised: the open returned %v, want it refused", err)
	}
}

// TestTheStrayByteRule: the zero byte in front of the seek table is passed
// over only behind an SO packet left at zero and in front of an ST packet,
// as mpcenc's pipe output has it (facts 7 and 7b of
// docs/notes/musepack-encoder-output.md); anywhere else it is damage.
func TestTheStrayByteRule(t *testing.T) {
	sh := sv8Packet("SH", shPayload(sv8Header{count: 3*1152 - 481, maxBand: 20, channels: 2}))
	ap := sv8Packet("AP", apBlock(1))
	build := func(so uint64, behind []byte) []byte {
		head := buildSV8(sh, sv8Packet("SO", append(varint(so), make([]byte, 5-len(varint(so)))...)), ap, ap, ap)
		return slices.Concat(head, []byte{0}, behind)
	}
	st, se := sv8Packet("ST", stPayload()), sv8Packet("SE", nil)
	soLen := len(sv8Packet("SO", make([]byte, 5)))
	for _, c := range []struct {
		name  string
		raw   []byte
		stray bool
	}{
		{"SO at zero, ST behind", build(0, slices.Concat(st, se)), true},
		{"SO pointing at the ST", build(uint64(soLen+3*len(ap)+1), slices.Concat(st, se)), false},
		{"SO at zero, SE behind", build(0, se), false},
	} {
		d := open(t, c.raw, false)
		if passed := len(d.Warnings()) == 0; passed != c.stray || !c.stray && !hasWarning(d.Warnings(), "trailing bytes are not a whole packet") {
			t.Errorf("%s: warnings %v, want the byte passed over %v", c.name, d.Warnings(), c.stray)
		}
		if _, err := mpc.NewDemuxer(container.BytesSource(c.raw), &container.DemuxerOptions{Strict: true}); (err == nil) != c.stray {
			t.Errorf("%s: Strict open: %v", c.name, err)
		}
	}
}

// TestAPlaceholderTheBlocksBearOutIsTheCount: a stream header count equal to
// mpcenc's WAV placeholder at 32 kHz is the count where the blocks hold
// exactly its frames: 51 blocks of 16384 frames, the last holding the 4381
// left, each a band count of zero (a key frame of four zero bits, then a
// single bit a frame).
func TestAPlaceholderTheBlocksBearOutIsTheCount(t *testing.T) {
	const count = 948764672 // (32000 * 36000000) mod 2^32
	const last = 823581 - 50*16384
	var w bitWriter
	w.write(0, 4)
	for range last - 1 {
		w.write(1, 1)
	}
	packets := [][]byte{sv8Packet("SH", shPayload(sv8Header{count: count, freq: 3, maxBand: 20, channels: 2, blockPwr: 14}))}
	for range 50 {
		packets = append(packets, sv8Packet("AP", apBlock(1)))
	}
	packets = append(packets, sv8Packet("AP", w.buf), sv8Packet("SE", nil))
	raw := buildSV8(packets...)
	d := open(t, raw, true)
	if tr := d.Tracks()[0]; tr.Samples != count || !tr.SamplesExact || len(d.Warnings()) != 0 {
		t.Errorf("%d samples (exact %v), warnings %v; want the header's %d and none", tr.Samples, tr.SamplesExact, d.Warnings(), int64(count))
	}
}

// TestACutBlockPastTheBlockBoundIsNone: a size past the largest block a
// stream can hold is no block cut short, whatever the bytes left hold.
func TestACutBlockPastTheBlockBoundIsNone(t *testing.T) {
	sh := sv8Packet("SH", shPayload(sv8Header{count: 3*1152 - 481, maxBand: 20, channels: 2}))
	ap := sv8Packet("AP", apBlock(1))
	for _, c := range []struct {
		size uint64
		cut  bool
	}{{64, true}, {mpc.MaxBlockBytesForTest + 6, true}, {mpc.MaxBlockBytesForTest + 100, false}} {
		raw := buildSV8(sh, ap, ap, slices.Concat([]byte("AP"), varint(c.size), apBlock(1)))
		d := open(t, raw, false)
		if hasWarning(d.Warnings(), "cut short") != c.cut || !c.cut && !hasWarning(d.Warnings(), "trailing bytes are not a whole packet") {
			t.Errorf("a block of size %d: warnings %v, want it cut short %v", c.size, d.Warnings(), c.cut)
		}
	}
}
