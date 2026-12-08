package riff_test

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
)

// The id3v1 fixtures are 0.05 s of a 440 Hz sine (2205 samples) that mutagen
// tagged the way its taggers do, a bare ID3 tag saved with v1=2: an ID3v2 tag
// in front of the RIFF chunk and an ID3v1 tag behind it. The two without
// "id3v2" in the name then lost the front tag to mid3v2:
//
//	ffmpeg -f lavfi -i sine=f=440:r=44100:d=0.05 -c:a pcm_s16le id3v1-id3v2.wav
//	ffmpeg -f lavfi -i sine=f=440:r=44100:d=0.05 -c:a pcm_s16le -rf64 always -f wav id3v1-id3v2-rf64.wav
//	uvx --from mutagen==1.47.0 python -I -c 'import sys; from mutagen.id3 import ID3, TIT2, TPE1; t = ID3(); t.add(TIT2(encoding=3, text="Title")); t.add(TPE1(encoding=3, text="Artist")); t.save(sys.argv[1], v1=2)' FILE
//	cp id3v1-id3v2.wav id3v1.wav && uvx --from mutagen==1.47.0 mid3v2 --delete-v2 id3v1.wav
//
// and the same for the RF64 pair.
var id3v1Fixtures = []string{"id3v1.wav", "id3v1-rf64.wav", "id3v1-id3v2.wav", "id3v1-id3v2-rf64.wav"}

const id3v1Samples = 2205

// TestAnID3v1BehindTheRIFFChunkIsATag: an ID3v1 tag past the RIFF chunk's
// stated size is no chunk, so Strict reads the file, the tag's fields are its
// tags, and the samples are the ones the file without the tag delivers.
func TestAnID3v1BehindTheRIFFChunkIsATag(t *testing.T) {
	want := map[string][]string{"TITLE": {"Title"}, "ARTIST": {"Artist"}}
	for _, name := range id3v1Fixtures {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			for _, strict := range []bool{true, false} {
				info, err := format.Probe(context.Background(), container.BytesSource(raw), "wav", &format.Options{Strict: strict})
				if err != nil {
					t.Fatalf("strict %v: %v", strict, err)
				}
				if len(info.Warnings) != 0 || len(info.Notes) != 0 {
					t.Errorf("strict %v: warnings %q notes %q, want none", strict, info.Warnings, info.Notes)
				}
				if got := info.Default().Samples; got != id3v1Samples {
					t.Errorf("strict %v: Samples = %d, want %d", strict, got, id3v1Samples)
				}
				if !maps.EqualFunc(info.Tags, want, slices.Equal) {
					t.Errorf("strict %v: tags = %v, want %v", strict, info.Tags, want)
				}
			}
			got, n := payload(t, raw)
			untagged, _ := payload(t, raw[:len(raw)-128])
			if !slices.Equal(got, untagged) {
				t.Error("the payload differs from the one the file without its ID3v1 tag delivers")
			}
			if n != id3v1Samples {
				t.Errorf("a decode delivers %d samples, want %d", n, id3v1Samples)
			}
		})
	}
}

// payload reads raw's packets end to end, and decodes it to count what a
// read delivers.
func payload(t *testing.T, raw []byte) ([]byte, int64) {
	t.Helper()
	d, _, err := format.OpenDemuxer(container.BytesSource(raw), "wav", nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for {
		var pkt container.Packet
		err := d.ReadPacket(&pkt)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pkt.Data...)
	}
	med, err := format.Open(container.BytesSource(raw), "wav", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	buf := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
	defer audio.Put(buf)
	var n int64
	for {
		err := med.ReadChunk(buf)
		n += int64(buf.N)
		if errors.Is(err, io.EOF) {
			return out, n
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}
