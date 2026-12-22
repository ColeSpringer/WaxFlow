package label_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	waxlabel "github.com/colespringer/waxlabel"

	"github.com/colespringer/waxflow/cli/label"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/meta"
)

// spansRead is a source that keeps where it was read.
type spansRead struct {
	container.Source
	spans [][2]int64
}

func (s *spansRead) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.Source.ReadAt(p, off)
	s.spans = append(s.spans, [2]int64{off, off + int64(n)})
	return n, err
}

// clusters is where the data of each cluster of raw lies, a Matroska file with
// every size stated.
func clusters(t *testing.T, raw []byte) [][2]int64 {
	t.Helper()
	vint := func(at int) (v, n int) {
		for n = 1; raw[at]&(0x80>>(n-1)) == 0; n++ {
		}
		v = int(raw[at]) &^ (0x80 >> (n - 1))
		for _, b := range raw[at+1 : at+n] {
			v = v<<8 | int(b)
		}
		return v, n
	}
	at := 4
	size, n := vint(at)
	at += n + size + 4 // the EBML header, and the Segment's ID
	_, n = vint(at)
	var out [][2]int64
	for at += n; at < len(raw); {
		_, idn := vint(at)
		size, szn := vint(at + idn)
		data := at + idn + szn
		if bytes.HasPrefix(raw[at:], []byte("\x1F\x43\xB6\x75")) {
			out = append(out, [2]int64{int64(data), int64(data + size)})
		}
		at = data + size
	}
	return out
}

// packets is where the data packets of raw lie, a WMA file.
func packets(t *testing.T, raw []byte) [][2]int64 {
	t.Helper()
	at := bytes.Index(raw, []byte("\x36\x26\xB2\x75\x8E\x66\xCF\x11\xA6\xD9\x00\xAA\x00\x62\xCE\x6C"))
	if at < 0 {
		return nil
	}
	return [][2]int64{{int64(at) + 50, int64(at) + int64(binary.LittleEndian.Uint64(raw[at+16:]))}}
}

// TestReadLeavesTheAudioUnread: the library walks every block of a Matroska
// file and every packet of a WMA ffmpeg wrote to measure the audio, which a read
// of the tags has no use for and a movie or an hour's mix makes long.
func TestReadLeavesTheAudioUnread(t *testing.T) {
	real, asf := filepath.Join("..", "..", "oracletest", "testdata", "real"), filepath.Join("..", "..", "container", "asf", "testdata")
	for _, tc := range []struct {
		path string
		runs func(*testing.T, []byte) [][2]int64
	}{
		{filepath.Join(real, "mkv-video-h264-aac.mkv"), clusters},
		{filepath.Join(real, "mkv-append-split-opus.mkv"), clusters},
		{filepath.Join(real, "webm-video-ytdlp-vorbis.webm"), clusters},
		{filepath.Join(asf, "copy-pro-51.wma"), packets},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			src := &spansRead{Source: container.BytesSource(raw)}
			if _, err := label.New().Read(t.Context(), src, filepath.Ext(tc.path)[1:], meta.ReadOptions{Pictures: true}); err != nil {
				t.Fatal(err)
			}
			held := tc.runs(t, raw)
			if len(held) == 0 {
				t.Fatal("no audio found, so this covers nothing")
			}
			for _, c := range held {
				for _, s := range src.spans {
					if s[0] >= c[0] && s[0] < c[1] {
						t.Fatalf("bytes %d to %d were read, inside the audio at %d to %d", s[0], s[1], c[0], c[1])
					}
				}
			}
		})
	}
}

// TestAnUnmeasuredReadIsTheLibrarys: hiding the audio changes nothing a read
// takes, on every Matroska and WMA file of the tree.
func TestAnUnmeasuredReadIsTheLibrarys(t *testing.T) {
	said := func(src container.Source) (string, error) {
		doc, err := waxlabel.Parse(t.Context(), src)
		if err != nil {
			return "", err
		}
		var ws []string
		for _, w := range doc.Warnings() {
			ws = append(ws, w.String())
		}
		return fmt.Sprintf("tags %v\nfamilies %v\nchapters %v\npictures %v\nsynced %v\nlegacy %v %v\nwarnings %q",
			doc.Tags(), doc.Families(), doc.Chapters(), doc.Pictures(), doc.SyncedLyrics(), doc.LegacyContent(), doc.HasUncarriedLegacyContent(), ws), nil
	}
	n := map[string]int{}
	for _, dir := range []string{"../../container/mka/testdata", "../../container/asf/testdata", "../../codec", "../../oracletest/testdata/real"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			ext := filepath.Ext(path)
			if err != nil || !slices.Contains([]string{".mka", ".mkv", ".webm", ".wma"}, ext) {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			n[ext]++
			want, err1 := said(container.BytesSource(raw))
			got, err2 := said(label.Unmeasured(container.BytesSource(raw)))
			if got != want || fmt.Sprint(err1) != fmt.Sprint(err2) {
				t.Errorf("%s reads\n%s\n%v\nand unmeasured\n%s\n%v", path, want, err1, got, err2)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n[".mka"] < 10 || n[".wma"] < 30 {
		t.Errorf("%v files compared, want the tree's", n)
	}
}

// TestOnlyAClusterIsHidden holds the view to its own rule: a cluster's data and
// nothing beside it, whole reads and ones that run past it alike, and a cluster
// of no stated size, as a live muxer leaves it, not at all.
func TestOnlyAClusterIsHidden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "oracletest", "testdata", "real", "mkv-video-h264-aac.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	held := clusters(t, raw)
	first := held[0]
	header := first[0] - 1
	for !bytes.HasPrefix(raw[header:], []byte("\x1F\x43\xB6\x75")) {
		header--
	}
	const past = 20
	read := func(raw []byte) []byte {
		src := label.Unmeasured(container.BytesSource(raw))
		var magic, id [8]byte
		got := make([]byte, first[1]-first[0]+past)
		for _, r := range []struct {
			p   []byte
			off int64
		}{{magic[:], 0}, {id[:], header}, {got, first[0]}} {
			if n, err := src.ReadAt(r.p, r.off); n != len(r.p) || err != nil {
				t.Fatalf("%d bytes at %d: %d, %v", len(r.p), r.off, n, err)
			}
		}
		if !bytes.Equal(id[:], raw[header:header+8]) {
			t.Errorf("the cluster's header reads %x, want %x", id, raw[header:header+8])
		}
		return got
	}
	want := append(bytes.Repeat([]byte{0xFF}, int(first[1]-first[0])), raw[first[1]:first[1]+past]...)
	if !bytes.Equal(read(raw), want) {
		t.Error("a cluster and the bytes behind it do not read as hidden and themselves")
	}
	live := bytes.Clone(raw)
	size := live[header+4 : first[0]]
	for i := range size {
		size[i] = 0xFF
	}
	size[0] >>= len(size) - 1
	if !bytes.Equal(read(live), live[first[0]:first[1]+past]) {
		t.Error("a cluster of no stated size does not read as itself")
	}
}
