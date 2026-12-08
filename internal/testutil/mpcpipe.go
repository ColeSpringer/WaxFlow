package testutil

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// MPCEncodePipe encodes a WAV with mpcenc (SV8) to its stdout, a pipe, and
// returns the stream (docs/notes/musepack-encoder-output.md, fact 7). With fromStdin the WAV is fed
// through a pipe too ("mpcenc - -"), as a pipeline does.
func MPCEncodePipe(t testing.TB, wav string, fromStdin bool, args ...string) []byte {
	t.Helper()
	in := wav
	var stdin []byte
	if fromStdin {
		raw, err := os.ReadFile(wav)
		if err != nil {
			t.Fatal(err)
		}
		in, stdin = "-", raw
	}
	var out, errOut bytes.Buffer
	cmd := exec.Command(MPCEncTool(t), append(append([]string{"--silent"}, args...), in, "-")...)
	if stdin != nil {
		// A bytes.Reader is not an *os.File, so exec feeds it through a pipe.
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("mpcenc %v: %v\n%s", args, err, errOut.String())
	}
	return out.Bytes()
}

// MPCDecodeRawPartial decodes a .mpc with libmpcdec like MPCDecodeRaw, but a
// decode that ends in an error is an answer too: it returns what the library
// played before it, none where it refused the stream, and ok false.
func MPCDecodeRawPartial(t testing.TB, path string) (samples []float32, ok bool) {
	t.Helper()
	out := filepath.Join(t.TempDir(), filepath.Base(path)+".f32")
	var stdout, errOut bytes.Buffer
	cmd := exec.Command(MPCDecRawTool(t), path, out)
	cmd.Stdout, cmd.Stderr = &stdout, &errOut
	err := cmd.Run()
	if exit, isExit := err.(*exec.ExitError); err != nil && (!isExit || exit.ExitCode() != 1) {
		t.Fatalf("mpcdecraw %s: %v\n%s%s", path, err, errOut.String(), stdout.String())
	}
	raw, rerr := os.ReadFile(out)
	if errors.Is(rerr, fs.ErrNotExist) && err != nil {
		return nil, false
	}
	if rerr != nil {
		t.Fatal(rerr)
	}
	samples = make([]float32, len(raw)/4)
	for i := range samples {
		samples[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return samples, err == nil
}
