package aiff

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestATagMustLieBehindTheStatedFORMChunk: only 128 bytes behind the FORM
// chunk's stated end that hold together as an ID3v1 tag are read as one;
// bytes the chunk's size covers, or behind a size it does not state, or that
// are no tag, are walked as a chunk, as before.
func TestATagMustLieBehindTheStatedFORMChunk(t *testing.T) {
	aiff := readTestdata(t, "id3v1.aiff")
	tag := len(aiff) - 128
	for _, tc := range []struct {
		name string
		edit func(b []byte)
	}{
		{"a FORM size covering it", func(b []byte) { be.PutUint32(b[4:], be.Uint32(b[4:])+128) }},
		{"an unstated FORM size", func(b []byte) { be.PutUint32(b[4:], 0) }},
		{"a control byte in its title", func(b []byte) { b[tag+4] = 1 }},
		{"a year of letters", func(b []byte) { copy(b[tag+93:], "19x9") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := bytes.Clone(aiff)
			tc.edit(raw)
			d, err := NewDemuxer(container.BytesSource(raw), nil)
			if err != nil {
				t.Fatal(err)
			}
			if d.Tags() != nil {
				t.Errorf("tags = %v, want none", d.Tags())
			}
			if ws := d.Warnings(); len(ws) != 1 || !strings.Contains(ws[0].Msg, "chunk extends past end of file") {
				t.Errorf("warnings = %v, want the chunk running off the end", ws)
			}
			if got := d.Tracks()[0].Samples; got != 2205 {
				t.Errorf("Samples = %d, want 2205", got)
			}
			if _, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil {
				t.Error("Strict opened it")
			}
		})
	}
}

// TestOpenReadsATrailingTagOnce: the tag costs the open one read of its own
// 128 bytes over the file without it.
func TestOpenReadsATrailingTagOnce(t *testing.T) {
	for _, name := range []string{"id3v1.aiff", "id3v1.aifc"} {
		raw := readTestdata(t, name)
		reads, n := openCost(t, raw)
		bareReads, bare := openCost(t, raw[:len(raw)-128])
		if reads != bareReads+1 || n != bare+128 {
			t.Errorf("%s: the open read %d bytes in %d reads, want the %d in %d of the file without the tag and the tag",
				name, n, reads, bare, bareReads)
		}
		src := &testutil.CountingSource{Src: container.BytesSource(raw)}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Tags()["TITLE"]; len(got) != 1 || got[0] != "Title" {
			t.Errorf("%s: TITLE = %q", name, got)
		}
	}
}
