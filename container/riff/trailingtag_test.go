package riff

import (
	"bytes"
	"io"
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

// TestATagMustLieBehindTheStatedRIFFChunk: only 128 bytes behind the RIFF
// chunk's stated end that hold together as an ID3v1 tag are read as one;
// bytes the chunk's size covers, or behind a size it does not state, or that
// are no tag, are walked as a chunk, as before.
func TestATagMustLieBehindTheStatedRIFFChunk(t *testing.T) {
	wav := readTestdata(t, "id3v1.wav")
	rf64 := readTestdata(t, "id3v1-rf64.wav")
	tag := len(wav) - 128
	for _, tc := range []struct {
		name string
		raw  []byte
		edit func(b []byte)
	}{
		{"a RIFF size covering it", wav, func(b []byte) { le.PutUint32(b[4:], le.Uint32(b[4:])+128) }},
		{"an unstated RIFF size", wav, func(b []byte) { le.PutUint32(b[4:], size32Unknown) }},
		{"a zero RIFF size", wav, func(b []byte) { le.PutUint32(b[4:], 0) }},
		{"a control byte in its title", wav, func(b []byte) { b[tag+4] = 1 }},
		{"a year of letters", wav, func(b []byte) { copy(b[tag+93:], "19x9") }},
		{"an unstated RF64 size", rf64, func(b []byte) { le.PutUint64(b[20:], 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := bytes.Clone(tc.raw)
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
	for _, name := range []string{"id3v1.wav", "id3v1-rf64.wav"} {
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

// sparseSource is a file of size bytes that holds head at its start, tail at
// its end and zeros between.
type sparseSource struct {
	head, tail []byte
	size       int64
}

func (s sparseSource) Size() int64 { return s.size }

func (s sparseSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= s.size {
		return 0, io.EOF
	}
	n := 0
	for ; n < len(p) && off+int64(n) < s.size; n++ {
		at := off + int64(n)
		switch {
		case at < int64(len(s.head)):
			p[n] = s.head[at]
		case at >= s.size-int64(len(s.tail)):
			p[n] = s.tail[at-(s.size-int64(len(s.tail)))]
		default:
			p[n] = 0
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// TestAStreamingRIFFSizeStatesNoEnd: the placeholder size states no end, so
// an ID3v1 tag behind 4 GiB of chunks, past where the placeholder would put
// the chunk's end, is still walked as a chunk. A smaller file cannot show it:
// there the placeholder's end lies past any tag.
func TestAStreamingRIFFSizeStatesNoEnd(t *testing.T) {
	head := []byte("RIFF\xff\xff\xff\xffWAVE")
	head = append(head, "fmt \x10\x00\x00\x00\x01\x00\x01\x00\x44\xac\x00\x00\x88\x58\x01\x00\x02\x00\x10\x00"...)
	head = append(head, "data\x04\x00\x00\x00\x00\x00\x00\x00"...)
	head = append(head, "JUNK\xf0\xff\xff\xff"...)
	tagAt := int64(len(head)) + 0xfffffff0
	wav := readTestdata(t, "id3v1.wav")
	src := sparseSource{head: head, tail: wav[len(wav)-128:], size: tagAt + 128}
	d, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.Tags() != nil {
		t.Errorf("tags = %v, want none", d.Tags())
	}
	if ws := d.Warnings(); len(ws) != 1 || !strings.Contains(ws[0].Msg, "chunk extends past end of file") {
		t.Errorf("warnings = %v, want the chunk running off the end", ws)
	}
	if got := d.Tracks()[0].Samples; got != 2 {
		t.Errorf("Samples = %d, want 2", got)
	}
}
