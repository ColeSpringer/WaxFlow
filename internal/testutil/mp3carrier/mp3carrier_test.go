package mp3carrier

import (
	"bytes"
	"testing"
)

// TestMP3FramesDropsEachKindOfMetadataFrame: a leading Info, Xing or VBRI
// frame is not an audio frame, and a plain one is.
func TestMP3FramesDropsEachKindOfMetadataFrame(t *testing.T) {
	frame := func(tag string, at int) []byte {
		f := make([]byte, 417)
		copy(f, []byte{0xFF, 0xFB, 0x90, 0x00})
		copy(f[at:], tag)
		return f
	}
	audio := frame("", 0)
	for _, tc := range []struct {
		name string
		head []byte
		want int
	}{
		{"Info", frame("Info", 36), 2},
		{"Xing", frame("Xing", 36), 2},
		{"VBRI", frame("VBRI", 36), 2},
		{"none", audio, 3},
	} {
		raw := bytes.Join([][]byte{tc.head, audio, audio}, nil)
		if got, _, _ := MP3Frames(t, raw); len(got) != tc.want {
			t.Errorf("%s: %d frames, want %d", tc.name, len(got), tc.want)
		}
	}
}
