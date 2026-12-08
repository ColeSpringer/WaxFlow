//go:build mpcfixtures

package musepack_test

// Offline generator for the SV8 producer shapes under
// container/mpc/testdata/producers, run by `go generate ./codec/musepack`
// (TestGenerateSV8Producers). They are what mpcenc and mpccut write outside
// a plain file encode, and what an interrupted download leaves of one:
//
//   - sv8-mpccut-end.mpc: mpccut -e 30000 of a 2 s encode. The cutter keeps
//     whole blocks, so the last one holds frames past the new count.
//   - sv8-pipe-knownlen.mpc: mpcenc writing a WAV file to a pipe: a zero
//     byte that belongs to no packet sits in front of the ST packet, and the
//     SO packet's offset is zero (docs/notes/musepack-encoder-output.md,
//     facts 7 and 7b).
//   - sv8-pipe-unknownlen.mpc: mpcenc reading a WAV whose sizes say
//     0xFFFFFFFF (a pipe's) from a pipe and writing to one. The leading SH
//     holds the placeholder count, and an SH stating the true count lands
//     behind SE (fact 7).
//   - sv8-trunc50.mpc, sv8-trunc93.mpc: the 2 s encode cut at 50% (inside its
//     first audio block, the only one left) and 93% (inside its last).
//   - sv8-cut-overrun.mpc: mpcenc --quality 5 --num_frames 2 of the pipe
//     cells' source, cut inside its last block so a frame's last bits lie in
//     the first byte the cut takes: the last such cut. libmpcdec decodes
//     that frame from the zeros it reads past the end.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/internal/testutil"
)

// sv8Producer sources: a 440 Hz sine at 44.1 kHz stereo, as the other sine
// cells are.
const (
	sv8ProducerFrames = 88200 // the 2 s encode mpccut and the cuts start from
	sv8PipeFrames     = 34860
)

func producerFixture(name string) string {
	return repoPath("container", "mpc", "testdata", "producers", name)
}

func TestGenerateSV8Producers(t *testing.T) {
	if !testutil.HaveMPCTools(t) {
		t.Fatal("the Musepack reference tools are required (run `make mpc-tools`)")
	}
	tmp := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(producerFixture("x")), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, raw []byte) {
		t.Helper()
		if err := os.WriteFile(producerFixture(name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d bytes)", name, len(raw))
	}
	wav := func(name string, frames int) string {
		t.Helper()
		path := filepath.Join(tmp, name)
		fm := intFormat(44100, 2)
		testutil.WriteWAV(t, path, fm, interleave(testutil.Sine(fm, frames, 440, 0.7)))
		return path
	}

	long := filepath.Join(tmp, "long.mpc")
	testutil.MPCEncodeFile(t, wav("long.wav", sv8ProducerFrames), long)
	cut := filepath.Join(tmp, "cut.mpc")
	testutil.MPCCutFile(t, long, cut, 0, 30000)
	raw, err := os.ReadFile(cut)
	if err != nil {
		t.Fatal(err)
	}
	write("sv8-mpccut-end.mpc", raw)

	if raw, err = os.ReadFile(long); err != nil {
		t.Fatal(err)
	}
	write("sv8-trunc50.mpc", raw[:len(raw)*50/100])
	write("sv8-trunc93.mpc", raw[:len(raw)*93/100])

	short := wav("short.wav", sv8PipeFrames)
	blocks := filepath.Join(tmp, "blocks.mpc")
	testutil.MPCEncodeFile(t, short, blocks, "--quality", "5", "--num_frames", "2")
	if raw, err = os.ReadFile(blocks); err != nil {
		t.Fatal(err)
	}
	write("sv8-cut-overrun.mpc", raw[:overrunCut(t, raw)])

	write("sv8-pipe-knownlen.mpc", testutil.MPCEncodePipe(t, short, false))
	pipeWAV(t, short)
	write("sv8-pipe-unknownlen.mpc", testutil.MPCEncodePipe(t, short, true))
}

// overrunCut is where to cut raw, an SV8 stream, inside its last audio block
// so the last frame left ends in the first byte the cut takes: the last such
// place.
func overrunCut(t *testing.T, raw []byte) int {
	t.Helper()
	cfg, _, _ := demuxAll(t, raw)
	from, to := -1, 0
	for pos := 4; pos+3 <= len(raw); {
		size, n, ok := musepack.ReadVarint(raw[pos+2:])
		if !ok || int(size) > len(raw)-pos {
			t.Fatalf("no whole packet at %d", pos)
		}
		if string(raw[pos:pos+2]) == "AP" {
			from, to = pos+2+n, pos+int(size)
		}
		if string(raw[pos:pos+2]) == "SE" {
			break
		}
		pos += int(size)
	}
	for c := to - from - 1; from >= 0 && c > 0; c-- {
		if frames, end := musepack.WholeSV8Frames(raw[from:from+c], cfg); frames > 0 && end > c*8 {
			return from + c
		}
	}
	t.Fatal("no cut in the last block ends a frame past it")
	return 0
}

// pipeWAV rewrites a 16-bit WAV's RIFF and data sizes to 0xFFFFFFFF, what
// ffmpeg writes to a pipe.
func pipeWAV(t *testing.T, wav string) {
	t.Helper()
	raw, err := os.ReadFile(wav)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(raw[4:], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(raw[40:], 0xFFFFFFFF)
	if err := os.WriteFile(wav, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
