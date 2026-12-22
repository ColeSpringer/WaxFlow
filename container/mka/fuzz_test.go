package mka

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// FuzzDemux exercises the EBML parser, the block/lacing splitter, the Cues
// parser, and the seek paths. EBML nesting is an attack surface, so the
// invariants are: no panic, no unbounded work, accepted tracks are well-formed,
// packet production is bounded by the input size, seeks never overshoot the
// target, and a walk's settled length is the run the packets reported (a
// tolerated hole in the payload shortens both sides, so they still agree).
// The packets are stamped on the trimmed timeline, so the run they report is
// what they deliver plus the trims that run unbroken to the end.
// seed-cues.mka and mp3.mka carry a Cues index; headerstrip-mp3.mka header
// removal, mkvmerge-he-v2.mka the implicit-PS probe, and gst-opus.webm
// NUL-terminated strings.
func FuzzDemux(f *testing.F) {
	for _, name := range []string{"seed-opus.webm", "seed-flac.mka", "seed-pcm.mka", "seed-cues.mka", "mp3.mka",
		"headerstrip-mp3.mka", "mkvmerge-he-v2.mka", "gst-opus.webm", "ffmpeg-mask-21.mka"} {
		full := fixture(f, name)
		f.Add(full)
		f.Add(full[:len(full)/2])
		f.Add(full[:min(len(full), 200)])
	}
	// A FLAC CodecPrivate in the marker form with other marker bytes, and
	// in the bare 34-byte form.
	flacFile := muxFLACFrom(f, 0)
	marker := bytes.Index(flacFile, []byte("fLaC"))
	f.Add(withFLACPrivate(f, flacFile, append([]byte("ABCD"), flacFile[marker+4:marker+42]...)))
	f.Add(withFLACPrivate(f, flacFile, flacFile[marker+8:marker+42]))
	// Junk ahead of the second cluster, which a resync steps over, and junk
	// holding a false Cluster ID whose size runs past the file.
	pcm := fixture(f, "seed-pcm.mka")
	clusterID := []byte{0x1F, 0x43, 0xB6, 0x75}
	if first := bytes.Index(pcm, clusterID); first > 0 {
		if second := bytes.Index(pcm[first+1:], clusterID); second > 0 {
			at := first + 1 + second
			for _, junk := range [][]byte{make([]byte, 100), append(append(make([]byte, 7), clusterID...), 0x08, 0xFF, 0, 0, 0, 0, 0, 0, 0)} {
				junked := append(append(append([]byte(nil), pcm[:at]...), junk...), pcm[at:]...)
				f.Add(junked)
				// The same with Clusters of unknown size, so the junk sits
				// inside the first one and a resync ends it.
				if unsized := unsizeClusters(junked); unsized != nil {
					f.Add(unsized)
				}
			}
			// Junk ahead of the last cluster of a file cut inside it, with
			// decoys or with a false ID planted in that cluster's blocks:
			// the cut-short cluster is the element a resync lands on.
			for _, junk := range [][]byte{junkDecoys(), make([]byte, 100)} {
				cut := append(append(append([]byte(nil), pcm[:at]...), junk...), pcm[at:]...)
				cut = cut[:at+len(junk)+(len(pcm)-at)/2]
				if len(junk) == 100 {
					copy(cut[at+len(junk)+200:], []byte{0x12, 0x54, 0xC3, 0x67, 0x80})
				}
				f.Add(cut)
			}
		}
	}
	for _, name := range []string{"seed-pcm.mka", "mp3.mka"} {
		if unsized := unsizeClusters(fixture(f, name)); unsized != nil {
			f.Add(unsized)
		}
	}
	// An end trim spread over three blocks, one left whole on its last
	// block, and trimmed blocks with audio after them.
	f.Add(muxEndTrim(f, foretold("padding", 1000), false, false, nil, 1000))
	f.Add(muxEndTrim(f, foretold("none", 1000), false, false, nil, 1000))
	f.Add(muxEndTrim(f, foretold("none", 96), false, false, map[int]int64{4: 100, 5: endTrimDur, 6: endTrimDur}, 96))
	// A bare EBML magic so the sniff accepts the input and the parser runs.
	f.Add([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x80})
	// EBML header then a Segment with an unknown (all-ones) size.
	f.Add([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x80, 0x18, 0x53, 0x80, 0x67, 0xFF})
	// A vint claiming an 8-byte width to probe the size guard.
	f.Add([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})

	f.Fuzz(func(t *testing.T, data []byte) {
		// rawDur is every frame's own length; kept is what the packets
		// deliver, which is the timeline they are stamped on; lastPad and
		// lastDur describe the final packet. tail is the trims that run
		// unbroken up to the newest packet, each with its place on the raw
		// timeline, and tailSum their samples: the end trim, which stays
		// inside the run, unless a packet plays after them. inner is the
		// trims one did, which is what a walk records.
		var rawDur, kept, lastPad, lastDur, tailSum int64
		var inner, tail []container.PacketTrim
		testutil.DemuxFuzz{
			Open: func(src container.Source, strict bool) (container.Demuxer, error) {
				return NewDemuxer(src, &container.DemuxerOptions{Strict: strict})
			},
			// Blocks do not overlap, and a laced one is at least 7 bytes and
			// laces at most maxLaceFrames frames, each a packet however few
			// bytes it holds, so the size bounds the count.
			MaxPackets: func(raw []byte) int64 { return int64(len(raw))/7*maxLaceFrames + 16 },
			// A block may hold a frame of no bytes, and a frame of no samples.
			EmptyData: true,
			ZeroDur:   true,
			// Seeks land at or before the target (or at the earliest sync point).
			Targets: []int64{0, 1, 1000, 1 << 20, 1 << 40},
			SeekPTS: true,
			Walk:    true,
			Opened: func(testing.TB, container.Demuxer, bool) {
				rawDur, kept, lastPad, lastDur, inner = 0, 0, 0, 0, nil
				tailSum, tail = 0, nil
			},
			Packet: func(t testing.TB, pkt *container.Packet) {
				if pkt.Padding < 0 {
					t.Fatalf("packet with negative padding %d", pkt.Padding)
				}
				c := min(pkt.Padding, pkt.Dur)
				if c < pkt.Dur {
					inner = append(inner, tail...)
					tailSum, tail = 0, nil
				}
				rawDur += pkt.Dur
				kept += pkt.Dur - c
				if c > 0 {
					tail = append(tail, container.PacketTrim{Pos: rawDur - c, Samples: c})
					tailSum += c
				}
				lastPad, lastDur = pkt.Padding, pkt.Dur
			},
			// A read that reached the end inside the bound saw the whole
			// payload, so a fresh demuxer's finished walk must settle on
			// exactly what those packets add up to: the walk and the read
			// convert each block's trim the same way, by construction.
			//
			// excess is a final trim past its own frame, which no frame can
			// absorb and only the settled length can remove.
			Read: func(t testing.TB, _ container.Demuxer, strict bool, end error) {
				if !errors.Is(end, io.EOF) || strict {
					return
				}
				w, err := NewDemuxer(container.BytesSource(data), nil)
				if err != nil || w.Walk(context.Background()) != nil || !w.Walked() {
					return
				}
				tr := w.Tracks()[0]
				rawTotal := kept + tailSum
				excess := lastPad - min(lastPad, lastDur)
				if want := max(kept-tr.Delay-excess, 0); tr.Samples != want {
					t.Fatalf("walk settled %d, the packets hold %d (kept %d, delay %d, final trim %d of %d)",
						tr.Samples, want, kept, tr.Delay, lastPad, lastDur)
				}
				// A trim can never exceed the run it trims, however much
				// the file's DiscardPaddings add up to, and a settled
				// length can never exceed the samples the walk counted.
				if want := min(tailSum+excess, rawTotal); tr.Padding != want {
					t.Fatalf("settled padding %d, want the end trim bounded by the run (%d)",
						tr.Padding, want)
				}
				if tr.Samples < 0 || tr.Samples > rawDur {
					t.Fatalf("settled length %d against a raw run of %d", tr.Samples, rawDur)
				}
				// The inner trims are real frames the packets held, so
				// their sum cannot exceed what the frames decode to, and
				// the walk places each one where the read met it.
				if tr.MidPadding < 0 || tr.MidPadding > rawDur {
					t.Fatalf("settled mid padding %d against a raw run of %d", tr.MidPadding, rawDur)
				}
				if len(inner) <= maxMidTrims {
					if !slices.Equal(tr.MidTrims, inner) {
						t.Fatalf("walk recorded trims %v, the packets carried %v", tr.MidTrims, inner)
					}
					if !tr.MidTrimsComplete() {
						t.Fatalf("walk recorded trims %v, which do not add up to MidPadding %d", tr.MidTrims, tr.MidPadding)
					}
				}
			},
		}.Run(t, data)
	})
}
