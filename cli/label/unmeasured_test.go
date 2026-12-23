package label_test

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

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

// middle is the frames of a bare stream but for the ends, which hold its tags.
func middle(_ *testing.T, raw []byte) [][2]int64 {
	return [][2]int64{{int64(len(raw)) / 4, int64(len(raw)) * 3 / 4}}
}

// TestReadLeavesTheAudioUnread: a read of the tags has no use for the audio's
// length, which takes a walk of a movie, an hour's mix or a radio rip to tell.
func TestReadLeavesTheAudioUnread(t *testing.T) {
	real, asf := filepath.Join("..", "..", "oracletest", "testdata", "real"), filepath.Join("..", "..", "container", "asf", "testdata")
	for _, tc := range []struct {
		path   string
		repeat int // how often the file is joined to itself
		runs   func(*testing.T, []byte) [][2]int64
	}{
		{filepath.Join(real, "mkv-video-h264-aac.mkv"), 1, clusters},
		{filepath.Join(real, "mkv-append-split-opus.mkv"), 1, clusters},
		{filepath.Join(real, "webm-video-ytdlp-vorbis.webm"), 1, clusters},
		{filepath.Join(asf, "copy-pro-51.wma"), 1, packets},
		{filepath.Join("..", "..", "container", "adts", "testdata", "stereo.aac"), 600, middle},
		{filepath.Join("..", "..", "testdata", "sine-untagged.mp3"), 300, middle},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			raw = bytes.Repeat(raw, tc.repeat)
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
