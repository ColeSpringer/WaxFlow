package server_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/internal/testutil/mp3carrier"
)

// TestFreeFormatMP3IsNotDirectPlayed: frames that state no bit rate are no
// stream a general-purpose player decodes, bare or inside an MP4 or a
// Matroska file, so the transcode rung serves them as PCM. A sized MP3 in the
// same three wrappers is still shipped as it stands.
func TestFreeFormatMP3IsNotDirectPlayed(t *testing.T) {
	read := func(rel string) []byte {
		b, err := os.ReadFile(testutil.PkgFile(rel))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	free := read("../testdata/freeformat.mp3")
	frames, rate, channels := mp3carrier.MP3Frames(t, free)
	sized := read("../testdata/sine-cbr128.mp3")
	sizedFrames, sizedRate, sizedChannels := mp3carrier.MP3Frames(t, sized)

	for _, tc := range []struct {
		name   string
		file   []byte
		direct bool
	}{
		{"free.mp3", free, false},
		{"free.mp4", mp3carrier.MP3InMP4(frames, rate, channels), false},
		{"free.mka", mp3carrier.MP3InMKA(frames, rate, channels), false},
		{"sized.mp3", sized, true},
		{"sized.mp4", mp3carrier.MP3InMP4(sizedFrames, sizedRate, sizedChannels), true},
		{"sized.mka", mp3carrier.MP3InMKA(sizedFrames, sizedRate, sizedChannels), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, nil)
			if err := os.WriteFile(filepath.Join(env.root, tc.name), tc.file, 0o644); err != nil {
				t.Fatal(err)
			}
			resp := env.get(t, "/stream?src=lib/"+tc.name+"&format=auto", nil)
			body := readBody(t, resp)
			if resp.StatusCode != 200 {
				t.Fatalf("request = %d: %s", resp.StatusCode, body)
			}
			if got := bytes.Equal(body, tc.file); got != tc.direct {
				t.Fatalf("the source was served as its own bytes = %v, want %v", got, tc.direct)
			}
			if !tc.direct {
				if tag := wavFormatTag(t, body); tag != 0x0001 && tag != 0x0003 {
					t.Errorf("served WAV carries format tag %#04x, want an uncompressed one", tag)
				}
			}
		})
	}
}
