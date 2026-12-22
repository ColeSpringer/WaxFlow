package format

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// packed is raw written by the writer pack makes of a buffer.
func packed(t *testing.T, raw []byte, pack func(io.Writer) (io.Writer, io.Closer, error)) []byte {
	t.Helper()
	var b bytes.Buffer
	w, c, err := pack(&b)
	if err == nil {
		_, err = w.Write(raw)
	}
	if err == nil {
		err = c.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// tarred is raw in a tar archive of form f.
func tarred(t *testing.T, raw []byte, f tar.Format) []byte {
	return packed(t, raw, func(b io.Writer) (io.Writer, io.Closer, error) {
		w := tar.NewWriter(b)
		return w, w, w.WriteHeader(&tar.Header{Name: "01.mp3", Mode: 0o644, Size: int64(len(raw)), Format: f})
	})
}

// TestAnArchiveIsNotItsFirstMember: an album download's zip stores its MP3s as
// they are, since they do not compress, and so do the rar, 7z and tar an album
// is shared or backed up in. A search for a stream behind leading bytes finds
// the first member and plays it as the whole file, so an archive is refused, by
// name. The same streams behind bytes that open none read.
func TestAnArchiveIsNotItsFirstMember(t *testing.T) {
	behind := func(magic string, raw []byte) []byte {
		return slices.Concat([]byte(magic), make([]byte, 32), raw)
	}
	for _, s := range streams(t) {
		if s.name != "mp3" && s.name != "ogg" {
			continue // found behind no bytes but a tag's
		}
		for _, tc := range []struct {
			want string
			raw  []byte
		}{
			{"a ZIP archive", packed(t, s.raw, func(b io.Writer) (io.Writer, io.Closer, error) {
				w := zip.NewWriter(b)
				f, err := w.CreateHeader(&zip.FileHeader{Name: "01.mp3", Method: zip.Store})
				return f, w, err
			})},
			{"a tar archive", tarred(t, s.raw, tar.FormatUSTAR)},
			{"a tar archive", tarred(t, s.raw, tar.FormatGNU)},
			{"a RAR archive", behind("Rar!\x1A\x07\x01\x00", s.raw)},
			{"a 7z archive", behind("7z\xBC\xAF\x27\x1C\x00\x04", s.raw)},
		} {
			t.Run(s.name+" "+tc.want, func(t *testing.T) {
				for _, strict := range []bool{false, true} {
					_, err := Probe(t.Context(), container.BytesSource(tc.raw), s.name, &Options{Strict: strict})
					if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(fmt.Sprint(err), tc.want) {
						t.Errorf("strict %v: %v, want it refused as %s", strict, err, tc.want)
					}
				}
			})
		}
		if _, err := Probe(t.Context(), container.BytesSource(behind("no archive", s.raw)), "", nil); err != nil {
			t.Errorf("%s behind stray bytes: %v", s.name, err)
		}
	}
}
