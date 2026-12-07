package mpa_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/container/mpa"
)

// TestAMetadataFrameIsToldFromAudio: a stream's Xing or Info frame is a
// metadata frame, sized or free-format, its tag past a CRC or where LAME
// writes it with no room left for one; the audio frame behind it, and the
// metadata frame cut short, are not.
func TestAMetadataFrameIsToldFromAudio(t *testing.T) {
	for _, name := range []string{"sine-cbr128.mp3", "freeformat.mp3", "freeformat22.mp3", "freeformat-crc.mp3"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		n, stream, ok := mpa.MetaFrame(raw)
		if !ok {
			t.Errorf("%s: no metadata frame at its start", name)
			continue
		}
		if stream != int64(len(raw)) {
			t.Errorf("%s: its metadata frame states a stream of %d bytes, the file is %d", name, stream, len(raw))
		}
		if _, _, ok := mpa.MetaFrame(raw[n:]); ok {
			t.Errorf("%s: its first audio frame is a metadata frame", name)
		}
		if _, _, ok := mpa.MetaFrame(raw[:n-1]); ok {
			t.Errorf("%s: its metadata frame cut short is one", name)
		}
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-untagged.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := mpa.MetaFrame(raw); ok {
		t.Error("sine-untagged.mp3 opens with a metadata frame")
	}
}
