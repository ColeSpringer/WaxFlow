//go:build mpcfixtures

package musepack_test

// Offline fixture generator. Run with:
//
//	go generate ./codec/musepack
//
// which is wired to `go test -tags mpcfixtures -run ^TestGenerateFixtures$`.
// It needs the reference tools from `make mpc-tools`: mpcenc and mppenc are
// the only Musepack encoders there are, mpc2sv8 the only repacker, mpccut the
// only writer of a beginning silence, mpcchap the only writer of chapters.
//
// The committed fixtures exist so the decoder has a gate on a machine with no
// tools at all: every one of them holds a signal internal/testutil can
// rebuild from its seed, and the tests compare the decode against that rather
// than against a stored decode. Regenerating them is therefore not a
// re-baselining: if a fixture changes, the same assertions hold or the file
// is wrong.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/internal/testutil"
)

func TestGenerateFixtures(t *testing.T) {
	if !testutil.HaveMPCTools(t) {
		t.Fatal("the Musepack reference tools are required (run `make mpc-tools`)")
	}
	tmp := t.TempDir()
	for _, f := range mpcFixtures {
		if f.chapters != "" {
			testutil.MPCChapTool(t) // resolved before anything is written
			break
		}
	}
	// Derived fixtures need their origin written first, which the table's
	// order provides: every origin precedes its repack, cut or copy.
	for _, f := range mpcFixtures {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			t.Fatal(err)
		}
		switch {
		case f.repackOf != "":
			testutil.MPC2SV8File(t, f.repackOf, f.path)
		case f.cutOf != "":
			testutil.MPCCutFile(t, f.cutOf, f.path, f.cutFrom, 0)
		case f.chaptersOf != "":
			raw, err := os.ReadFile(f.chaptersOf)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
		default:
			wav := filepath.Join(tmp, f.name()+".wav")
			testutil.WriteWAV(t, wav, intFormat(f.rate, f.channels), f.samples())
			args := append([]string(nil), f.args...)
			for _, tag := range f.tags {
				args = append(args, "--tag", tag)
			}
			switch {
			case f.stdoutDeclares > 0 || f.unsized:
				if f.unsized {
					declareUnsized(t, wav)
				} else {
					declare(t, wav, f.stdoutDeclares*f.channels*2)
				}
				if f.stdoutFile {
					testutil.MPPEncodeStdoutFile(t, wav, f.path, args...)
				} else if err := os.WriteFile(f.path, testutil.MPPEncodeStdout(t, wav, args...), 0o644); err != nil {
					t.Fatal(err)
				}
			case f.sv7:
				testutil.MPPEncodeFile(t, wav, f.path, args...)
			default:
				testutil.MPCEncodeFile(t, wav, f.path, args...)
			}
		}
		if f.chapters != "" {
			testutil.MPCChapFile(t, f.path, f.chapters)
		}
		if f.id3v1 {
			// mppenc writes no ID3v1, so the stacked-trailer shape real
			// taggers leave is appended here.
			raw, err := os.ReadFile(f.path)
			if err != nil {
				t.Fatal(err)
			}
			tag := make([]byte, 128)
			copy(tag, "TAG")
			copy(tag[3:], "Tagged")
			copy(tag[33:], "Wax Test")
			copy(tag[63:], "Fixtures")
			copy(tag[93:], "2026")
			if err := os.WriteFile(f.path, append(raw, tag...), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		fi, err := os.Stat(f.path)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d bytes)", f.path, fi.Size())
	}
	generateSV7Producers(t, tmp)
}

// generateSV7Producers writes the SV7 producer shapes no decode cell holds,
// each from a 440 Hz sine at 44.1 kHz stereo as the sine cells are:
//
//   - quiet-tail-sv7.mpc: half a second of sine and 1001152 frames of digital
//     silence from a WAV declaring no length, by mppenc --quality 0 --bw 2500
//     to a pipe. Three bands leave a silent frame 34 bits long, whose first
//     bits read as a whole last frame's count and a decay frame's length.
//   - tag-over-header-sv7.mpc: 12000 frames by mppenc --artist X to stdout
//     redirected to a file. The APEv2 tag lands at offset 22, over the
//     header's last two bytes, and the header's last-frame count reads 1284
//     (docs/notes/musepack-encoder-output.md, fact 5).
func generateSV7Producers(t *testing.T, tmp string) {
	fm := intFormat(44100, 2)
	quiet := filepath.Join(tmp, "quiet-tail.wav")
	samps := append(interleave(testutil.Sine(fm, 22050, 440, 0.7)), make([]int32, 2*1001152)...)
	testutil.WriteWAV(t, quiet, fm, samps)
	declareUnsized(t, quiet)
	out := containerFixture("quiet-tail-sv7.mpc")
	if err := os.WriteFile(out, testutil.MPPEncodeStdout(t, quiet, "--quality", "0", "--bw", "2500"), 0o644); err != nil {
		t.Fatal(err)
	}
	tagged := filepath.Join(tmp, "tag-over-header.wav")
	testutil.WriteWAV(t, tagged, fm, interleave(testutil.Sine(fm, 12000, 440, 0.7)))
	testutil.MPPEncodeStdoutFile(t, tagged, containerFixture("tag-over-header-sv7.mpc"), "--artist", "X")
	for _, name := range []string{"quiet-tail-sv7.mpc", "tag-over-header-sv7.mpc"} {
		fi, err := os.Stat(containerFixture(name))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d bytes)", name, fi.Size())
	}
}

// declareUnsized rewrites a WAV's RIFF and data sizes to 0xFFFFFFFF, as
// ffmpeg writes a WAV to a pipe.
func declareUnsized(t *testing.T, wav string) {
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

// declare rewrites a 16-bit WAV's RIFF and data sizes to declare size data
// bytes, whatever the file holds.
func declare(t *testing.T, wav string, size int) {
	t.Helper()
	raw, err := os.ReadFile(wav)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(raw[4:], uint32(36+size))
	binary.LittleEndian.PutUint32(raw[40:], uint32(size))
	if err := os.WriteFile(wav, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
