package format

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/internal/testutil"
)

// FuzzProbe drives the sniff table, every driver, and the Media pipeline
// with arbitrary bytes: no panics, no invalid tracks, bounded reads.
func FuzzProbe(f *testing.F) {
	f.Add(buildFile(f, "wav", 64), "")
	f.Add(buildFile(f, "aiff", 64), "aiff")
	f.Add([]byte("RIFF\x24\x00\x00\x00WAVE"), "wav")
	f.Add([]byte("FORM\x00\x00\x00\x12AIFF"), "")
	f.Add([]byte("ID3\x04\x00\x00\x00\x00\x00\x0aRIFF"), "")
	f.Add([]byte{}, "wav")
	for _, name := range []string{"sine-s16.flac", "sine-s16.oga", "sine-s16.wv", "sine-s16.ape", "sine-s16.wma", "sine-s16.mpc", "noise-s16.mpc"} {
		raw, err := os.ReadFile(filepath.Join("..", "testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw, "")
		// Behind chained tags and stray bytes, and behind stray bytes alone.
		f.Add(slices.Concat(behind(nil, 60, 200), make([]byte, 100), raw), "")
		f.Add(slices.Concat(make([]byte, 100), raw), "mp3")
	}
	f.Add([]byte("fLaC\x80\x00\x00\x22"), "flac")
	f.Add([]byte("OggS\x00\x02"), "ogg")
	// Behind leading tags of a wrong size, and an Ogg stream behind a broken
	// copy of its first page.
	t3 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	for _, name := range []string{"sine-s16.flac", "sine-s16.wv", "sine-cbr128.mp3", "sine-s16.oga"} {
		raw, err := os.ReadFile(filepath.Join("..", "testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(slices.Concat(declaring(t3, len(raw)+1000), raw), "")
		f.Add(slices.Concat(declaring(t3, len(raw)/2), raw), "")
		f.Add(slices.Concat(declaring(v2Tag(3, v2Text(3, "TIT2", "t"), raw[:1000], make([]byte, 37)), 500), raw), "")
		f.Add(slices.Concat(declaring(runsOn(4), len(raw)/2), raw), "")
		broken := slices.Clone(raw[:64])
		broken[63] ^= 0x55
		f.Add(slices.Concat(broken, raw), "")
	}
	// An SV7 stream whose header counts no frames, behind a tag declaring the
	// start of a stream joined behind it, and a stale copy of its head.
	if raw, err := os.ReadFile(filepath.Join("..", "testdata", "noise-s16.mpc")); err != nil {
		f.Fatal(err)
	} else {
		zero := testutil.SV7Uncounted(raw)
		f.Add(slices.Concat(declaring(t3, len(zero)), zero, raw), "")
		f.Add(slices.Concat(declaring(v2Tag(3, v2Text(3, "TIT2", "t"), zero[:1000], make([]byte, 37)), 500), zero), "")
	}
	// Streams of formats no leading tag belongs ahead of, behind a tag of a
	// wrong size.
	for _, path := range [][]string{{"testdata", "sine-s16.wav"}, {"testdata", "sine-s16.aiff"}, {"container", "mp4", "testdata", "alac-mono-tail.m4a"},
		{"container", "mka", "testdata", "seed-pcm.mka"}, {"testdata", "sine-s16.wma"}} {
		raw, err := os.ReadFile(filepath.Join(append([]string{".."}, path...)...))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(slices.Concat(declaring(t3, 100), raw), "")
		f.Add(slices.Concat(declaring(t3, len(raw)+1000), raw), "")
	}
	// MP3: a sized stream and the free-format ones, alone, behind bytes no
	// stream holds and behind a leading tag, and a copy of a stream's
	// metadata frame ahead of its own inside a tag's size.
	for _, name := range []string{"sine-cbr128.mp3", "freeformat.mp3", "freeformat22.mp3", "freeformat-crc.mp3"} {
		raw, err := os.ReadFile(filepath.Join("..", "testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw, "")
		f.Add(slices.Concat([]byte("\x01\x02 bytes no stream holds \xfe"), raw), "")
		f.Add(slices.Concat(t3, raw), "")
		if n, _, ok := mpa.MetaFrame(raw); ok {
			f.Add(slices.Concat(declaring(v2Tag(3, v2Text(3, "TIT2", "t"), raw[:n]), 100), raw), "")
		}
	}
	// A size into the stream behind a padding the walk reads on, and two
	// streams joined behind a tag whose size runs to the second.
	for _, pair := range [][2]string{{"sine-s16.flac", "sine-s24.flac"}, {"sine-s16.oga", "sine-s16.oga"}, {"noise-s16.mpc", "sine-s16.mpc"}} {
		first, err := os.ReadFile(filepath.Join("..", "testdata", pair[0]))
		if err != nil {
			f.Fatal(err)
		}
		second, err := os.ReadFile(filepath.Join("..", "testdata", pair[1]))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(slices.Concat(declaring(v2Tag(3, v2Text(3, "TIT2", "t"), make([]byte, 9<<10)), len(first)/2), first), "")
		f.Add(slices.Concat(declaring(v2Tag(3, v2Text(3, "TIT2", "t")), len(first)), first, second), "")
	}
	// Frames named for a stream's magic and shaped as its units, the walk
	// asking at each whether a stream opens there.
	cbr, err := os.ReadFile(filepath.Join("..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		f.Fatal(err)
	}
	wv, err := os.ReadFile(filepath.Join("..", "testdata", "sine-s16.wv"))
	if err != nil {
		f.Fatal(err)
	}
	for _, magic := range []string{"wvpk", "OggS", "MPCK", "fLaC", "MAC "} {
		tag := v2Tag(3, magicFrames(magic, 64, wv))
		f.Add(slices.Concat(tag, declaring(tag, 1<<20), cbr), "")
	}
	// Streams of frames joined to themselves behind a size 100 bytes into the
	// first copy or past the end, one copy ending in an ID3v1 tag.
	adts, err := os.ReadFile(filepath.Join("..", "container", "adts", "testdata", "stereo.aac"))
	if err != nil {
		f.Fatal(err)
	}
	t1 := v2Tag(3, v2Text(3, "TIT2", "t"))
	for _, a := range [][]byte{cbr, adts, slices.Concat(cbr, []byte("TAG"), make([]byte, 125))} {
		f.Add(slices.Concat(declaring(t1, 100), a, a), "")
		f.Add(slices.Concat(declaring(t1, 2*len(a)+500), a, a), "")
		// A copy of all but the last frame, cut 5 bytes short, ahead of it,
		// in a tag of a true size; and the stream joined to itself, 0xFF behind.
		f.Add(slices.Concat(declaring(t1, len(a)-400), a[:len(a)-390], a), "")
		f.Add(slices.Concat(v2Tag(3, v2Text(3, "TIT2", "t"), a[:len(a)-390]), a), "")
		f.Add(slices.Concat(declaring(t1, 100), a, a, bytes.Repeat([]byte{0xFF}, 4<<10)), "")
	}

	f.Fuzz(func(t *testing.T, data []byte, hint string) {
		src := container.BytesSource(data)
		info, err := Probe(context.Background(), src, hint, nil)
		if err != nil {
			return
		}
		if len(info.Tracks) == 0 {
			t.Fatal("probe succeeded with no tracks")
		}
		if verr := info.Default().Fmt.Valid(); verr != nil {
			t.Fatalf("probe accepted invalid format: %v", verr)
		}

		med, err := Open(src, hint, nil)
		if err != nil {
			return
		}
		defer med.Close()
		fmt := med.Info().Default().Fmt
		dst := audio.Get(fmt, audio.StandardChunk)
		defer audio.Put(dst)
		// Compressed codecs expand: a minimal constant-subframe FLAC
		// frame of ~12 bytes carries up to 65535 samples, about 1.34
		// StandardChunk-sized output chunks per input byte. Doubled for
		// margin; still catches unbounded emission.
		maxChunks := 2*int64(len(data)) + 4
		var total int64
		for i := int64(0); ; i++ {
			if i > maxChunks {
				t.Fatalf("media produced more than %d chunks from %d bytes", maxChunks, len(data))
			}
			err := med.ReadChunk(dst)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				break
			}
			if dst.N == 0 {
				t.Fatal("empty chunk must be EOF or error")
			}
			if dst.Pos != total {
				t.Fatalf("linear read pos = %d, want %d", dst.Pos, total)
			}
			total += int64(dst.N)
		}

		samples := med.Info().Default().Samples
		if samples > 0 {
			// A seek to 0 lands on the stream's earliest sync point. For a
			// well-formed stream that is sample 0, but a fuzzed one may code
			// its frames past the origin (declared length and actual content
			// disagree), so the start can sit beyond a mid-stream target.
			// The demuxer then legitimately lands on that start rather than
			// before the target (ADR-0006, container.Seeker), and Media
			// reports it verbatim. This bounds the real seek by it, matching
			// the container-level fuzz tests.
			start, startErr := med.SeekSample(context.Background(), 0)
			target := samples / 2
			landed, err := med.SeekSample(context.Background(), target)
			if err == nil {
				// Media pre-rolls to the exact sample; landing past the target
				// is legal only up to the stream start, landing short only
				// when the stream really ends first.
				if startErr == nil && landed > max(target, start) {
					t.Fatalf("seek to %d landed past it at %d (stream starts at %d)", target, landed, start)
				}
				if err := med.ReadChunk(dst); err == nil {
					if dst.Pos != landed || !dst.Discont {
						t.Fatalf("post-seek chunk pos=%d discont=%v, want pos=%d", dst.Pos, dst.Discont, landed)
					}
				}
			}
		}
	})
}
