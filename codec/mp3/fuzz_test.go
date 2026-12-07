package mp3_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/mp3"
)

func fixture(f *testing.F, name string) []byte {
	f.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		f.Fatal(err)
	}
	return raw
}

// FuzzDecode asserts the packet decoder's invariants on arbitrary
// payloads behind a valid header: no panics, and every accepted packet
// emits exactly its header's frame count (silence when damaged), which
// is what position bookkeeping stands on.
func FuzzDecode(f *testing.F) {
	for _, name := range []string{"sine-untagged.mp3", "sine-8000-cbr16.mp3", "sine-22050-vbr.mp3"} {
		raw := fixture(f, name)
		if h, err := mp3.ParseHeader(raw); err == nil && h.Size() > 0 && h.Size() <= len(raw) {
			f.Add(raw[:h.Size()])
		}
		f.Add(raw[:min(600, len(raw))])
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		h, err := mp3.ParseHeader(data)
		if err != nil {
			return
		}
		d, err := mp3.NewDecoder(h.PCMFormat())
		if err != nil {
			t.Fatalf("header parsed but format rejected: %v", err)
		}
		emitted := 0
		err = d.Decode(data, func(b *audio.Buffer) error {
			emitted += b.N
			return nil
		})
		if err != nil {
			return // wiring-bug class errors are allowed to reject
		}
		if emitted != h.SamplesPerFrame() {
			t.Fatalf("emitted %d samples, header says %d", emitted, h.SamplesPerFrame())
		}
		// A second packet through the same decoder exercises the
		// reservoir roll.
		_ = d.Decode(data, func(*audio.Buffer) error { return nil })
	})
}

// FuzzFreeLength holds the free-format length search to what the bytes bear
// out, on any bytes: a length found is one of a frame that opens a stream,
// within the lengths tried, taken from a header of its stream one frame or,
// past a damaged one, two frames on; the search reads no more than FreeSpan
// bytes; and nothing found reports nothing.
func FuzzFreeLength(f *testing.F) {
	for _, name := range []string{"freeformat.mp3", "freeformat22.mp3", "freeformat-crc.mp3"} {
		raw := fixture(f, name)
		f.Add(raw, false)
		f.Add(raw, true)
		h, err := mp3.ParseHeader(raw)
		if err != nil {
			f.Fatal(err)
		}
		// The stream behind the Info frame, a header among it damaged.
		bare := raw[h.SizeWith(mp3.FreeLength(raw, true)):]
		f.Add(bare[:mp3.FreeSpan(h)], false)
		damaged := bytes.Clone(bare)
		damaged[653] = 0
		f.Add(damaged, true)
	}
	f.Add(freeRun(6, 100, 2), true)
	f.Add(freeRun(3, 400), false)
	f.Fuzz(func(t *testing.T, b []byte, ends bool) {
		got := mp3.FreeSearch(b, ends)
		if got.N == 0 {
			if got != (mp3.FreeFound{}) {
				t.Fatalf("no length found, but %+v", got)
			}
			return
		}
		h, err := mp3.ParseHeader(b)
		if err != nil || h.Bitrate != 0 || !mp3.OpensFree(b) {
			t.Fatalf("a length %d for a frame that opens no free-format stream", got.N)
		}
		span := mp3.FreeSpan(h)
		if got.N < mp3.MinFrameLen || got.N > (span-mp3.HeaderLen)/5-1 {
			t.Fatalf("a length %d outside the lengths tried", got.N)
		}
		if got.At+mp3.HeaderLen > len(b) {
			t.Fatalf("the length is taken from a header at %d, past the %d bytes", got.At, len(b))
		}
		g, err := mp3.ParseHeader(b[got.At:])
		if err != nil || g.Bitrate != 0 || !h.Kin(g) {
			t.Fatalf("the length %d is taken from bytes at %d that open no header of the stream", got.N, got.At)
		}
		from := 0
		if h.Padding {
			from = 1
		}
		if d := got.At - from; d != got.N && d != 2*got.N && d != 2*got.N+1 {
			t.Fatalf("the length %d is taken from a header %d bytes on", got.N, d)
		}
		if len(b) > span {
			if cut := mp3.FreeSearch(b[:span], false); cut != got {
				t.Fatalf("the search found %+v, and %+v in the first %d bytes alone", got, cut, span)
			}
		}
	})
}
