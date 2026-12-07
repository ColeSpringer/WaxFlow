package mpa_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/mpegframes"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/internal/testutil"
)

func fixture(f *testing.F, name string) []byte {
	f.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		f.Fatal(err)
	}
	return raw
}

// FuzzDemux asserts the hostile-input invariants on arbitrary bytes: no
// panics, errors instead of garbage tracks, bounded packet production,
// and seeks that never land past their target. A packet starts where the one
// before it ends less its trims, and a tolerant read to the end walks to the
// length a read of those packets delivers.
func FuzzDemux(f *testing.F) {
	full := fixture(f, "sine-untagged.mp3")
	f.Add(full)
	f.Add(full[:500])
	f.Add(fixture(f, "sine-vbr.mp3"))
	f.Add(fixture(f, "sine-8000-cbr16.mp3"))
	f.Add([]byte("ID3\x04\x00\x00\x00\x00\x00\x0a0123456789\xff\xfb\x90\x64"))
	// A frame run long enough for the walker to give an index snapshot.
	f.Add(testutil.ShortMP3Frames(mpegframes.IdxMinFrames + 16))
	// Two files joined, end to end and across a tag, and tags behind a last
	// frame cut short.
	tagged := fixture(f, "sine-8000-cbr16.mp3")
	f.Add(slices.Concat(tagged, tagged))
	f.Add(slices.Concat(tagged, []byte("ID3\x03\x00\x00\x00\x00\x00\x05tag!!"), tagged))
	f.Add(slices.Concat(tagged[:len(tagged)-20], []byte("TAG"), make([]byte, 125)))
	// Streams with LAME trims joined end to end, frames joined onto one with
	// no metadata frame of their own, a metadata frame that states no count,
	// and one met behind frames with no header.
	vbr := fixture(f, "sine-vbr.mp3")
	h, err := mp3.ParseHeader(vbr)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(slices.Concat(vbr, vbr))
	f.Add(slices.Concat(vbr, vbr[h.Size():]))
	// The Xing magic is at 36 and its frame count at 44.
	nocount := slices.Concat(vbr[:44], vbr[48:h.Size()], make([]byte, 4), vbr[h.Size():])
	binary.BigEndian.PutUint32(nocount[40:], binary.BigEndian.Uint32(vbr[40:])&^1)
	f.Add(slices.Concat(nocount, vbr))
	f.Add(slices.Concat(full[:2000], vbr))
	// A pair cut just behind the second file's metadata frame, and a byte
	// short of the end of its first audio frame, where its count still stands.
	f.Add(slices.Concat(vbr, vbr[:h.Size()]))
	if h2, err := mp3.ParseHeader(vbr[h.Size():]); err == nil {
		f.Add(slices.Concat(vbr, vbr[:h.Size()+h2.Size()-1]))
	}
	// Free-format files, joined to one another and to one of stated rates,
	// and one whose frames' CRC is part of the opening rule.
	free, mono := fixture(f, "freeformat22.mp3"), fixture(f, "sine-mono-cbr64.mp3")
	f.Add(free)
	f.Add(slices.Concat(free[:3000], free[:3000]))
	f.Add(slices.Concat(mono, fixture(f, "freeformat.mp3")[:4000]))
	f.Add(fixture(f, "freeformat-crc.mp3")[:3000])
	// Tags whose sizes claim frames behind their own: over the joined file's
	// metadata frame, over plain frames, and to the end of the file with
	// frames past theirs or inside a frame of one; and an ID3v1 tag between.
	tit := []byte("TIT2\x00\x00\x00\x08\x00\x00\x00between")
	sized := func(body []byte, more int) []byte {
		n := len(body) + more
		return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, body)
	}
	f.Add(slices.Concat(tagged, sized(tit, 500), tagged))
	f.Add(slices.Concat(full[:3000], sized(tit, 1000), full[:3000]))
	f.Add(slices.Concat(tagged, sized(slices.Concat(tit, full[:2000]), 0)))
	priv := slices.Concat([]byte("PRIV\x00\x00\x07\xd2\x00\x00x\x00"), full[:2000])
	f.Add(slices.Concat(full[:3000], sized(priv, 0)))
	v1 := slices.Concat([]byte("TAGtitle"), make([]byte, 120))
	f.Add(slices.Concat(tagged, v1, sized(tit, 0), tagged))
	// The sniff's free-format branches: a stream behind junk, a lone header
	// too short to show its length, and junk dense with free headers.
	f.Add(slices.Concat([]byte("junk ahead of the frames"), free[:4000]))
	f.Add(free[:300])
	f.Add(bytes.Repeat(append([]byte{0xFF, 0xFB, 0x00, 0xC4}, bytes.Repeat([]byte{0x7F}, 33)...), 400))

	f.Fuzz(func(t *testing.T, data []byte) {
		// The sniff reads the bytes as format does: no panic, and what it
		// finds lies inside them.
		mpa.Match(data)
		if off, ok := mpa.FindStart(data); ok && (off < 0 || off+mp3.HeaderLen > len(data)) {
			t.Fatalf("FindStart found a frame at %d of %d bytes", off, len(data))
		}
		if frames, n := mpa.Chain(data, 8); frames < 0 || frames > 8 || n < 0 || n > len(data) {
			t.Fatalf("Chain counted %d frames in %d of %d bytes", frames, n, len(data))
		}
		var next int64
		var read bool
		var opened container.Track
		testutil.DemuxFuzz{
			Open: func(src container.Source, strict bool) (container.Demuxer, error) {
				return mpa.NewDemuxer(src, &container.DemuxerOptions{Strict: strict})
			},
			// The smallest Layer III frame bounds packet production by the
			// input.
			MaxPackets: func(raw []byte) int64 { return int64(len(raw))/mp3.MinFrameLen + 4 },
			Targets:    []int64{0, 1000, 1 << 20, 1 << 40},
			SeekPTS:    true,
			Walk:       true,
			Restore:    true,
			Opened: func(_ testing.TB, d container.Demuxer, _ bool) {
				next, read, opened = 0, false, d.Tracks()[0]
			},
			Packet: func(t testing.TB, pkt *container.Packet) {
				if read && pkt.PTS != next {
					t.Fatalf("a packet at %d follows one that ended at %d", pkt.PTS, next)
				}
				read, next = true, pkt.PTS+pkt.Dur-pkt.Skip-pkt.Padding
			},
			Read: func(t testing.TB, d container.Demuxer, strict bool, end error) {
				if strict || end != io.EOF {
					return
				}
				if err := d.(container.Walker).Walk(context.Background()); err != nil {
					t.Fatalf("a walk after a read to the end: %v", err)
				}
				// What format.Media delivers from these packets: the Delay off
				// the front, and a decode stopped where the open's length caps it.
				want := max(next-opened.Delay, 0)
				if !opened.SamplesAdvisory && (opened.SamplesExact || opened.Delay > 0 || opened.Padding > 0) && opened.Samples >= 0 {
					want = min(want, opened.Samples)
				}
				if tr := d.Tracks()[0]; tr.Samples != want || !tr.SamplesExact {
					t.Fatalf("the walk settled %d samples (exact %v); a read delivers %d", tr.Samples, tr.SamplesExact, want)
				}
			},
		}.Run(t, data)
	})
}
