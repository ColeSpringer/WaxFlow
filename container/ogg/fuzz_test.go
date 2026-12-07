package ogg

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

// FuzzDemux asserts the hostile-input invariants on arbitrary bytes: no
// panics, errors instead of garbage tracks, bounded packet production,
// and sane seek landings.
func FuzzDemux(f *testing.F) {
	full := fixture(f, "sine-s16.oga")
	f.Add(full)
	f.Add(full[:100])
	f.Add([]byte("OggS\x00\x02" + "\x00\x00\x00\x00\x00\x00\x00\x00" + "\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x33"))
	f.Add(fixture(f, "noise-s24.oga"))
	// Opus starting 1 s in, with a first page short of its own packets, and
	// with a first page whose granule the next page disowns.
	opus, _, _ := buildSyntheticOpus(312, 3, 4, 0)
	f.Add(testutil.ShiftOggGranules(f, opus, 2, 48000))
	f.Add(testutil.ShiftOggGranules(f, opus, 2, -1000))
	f.Add(testutil.SetOggGranule(f, opus, 2, 0))
	// A lone first page, no end of stream after it, short of its packets.
	f.Add(testutil.SetOggGranule(f, testutil.TruncateOggAfter(f, opus, 2), 2, 0))
	// FLAC frames whose read ends short of the closing frame's length, runs
	// past it, and holds two out of order.
	short, _, _ := lostToAHole(f)
	f.Add(short)
	f.Add(oggFLACFrames(f, 4*4096, 0, 1, 2, 1, 2, 3))
	f.Add(oggFLACFrames(f, 7*4096, 0, 1, 2, 4, 3, 5, 6))
	// Bytes shaped as a page whose checksum fails, among the header pages,
	// with another stream's first page behind them, and in front of the
	// stream's own first page.
	bad := badPageBehindTheFirst(f, full)
	f.Add(bad)
	first := pageStarts(f, full)[1]
	behind := first + len(bad) - len(full) // where the bad page ends
	f.Add(slices.Concat(bad[:behind], buildPage(flagBOS, 0, 0xB0B, 0, muxOpusHead(312)), bad[behind:]))
	f.Add(slices.Concat(buildPage(flagBOS, 0, 0x5E1, 0, []byte("fishead\x00")), bad[first:behind], full))

	f.Fuzz(func(t *testing.T, data []byte) {
		// The packets read, the length the open stated, and the packet that
		// starts latest inside it: where it starts and ends.
		var packets, opened, inPTS, inEnd int64
		testutil.DemuxFuzz{
			Open: func(src container.Source, strict bool) (container.Demuxer, error) {
				return NewDemuxer(src, &container.DemuxerOptions{Strict: strict})
			},
			// Every packet consumes at least one lacing byte, so packet
			// production is bounded by the input length.
			MaxPackets: func(raw []byte) int64 { return int64(len(raw)) + 8 },
			Targets:    []int64{0, 1000, 1 << 40},
			SeekPTS:    true,
			// Landing past the target is only legitimate when the stream
			// itself starts after it.
			LateLanding: true,
			// A FLAC track's exact length holds; a read may outrun it only
			// where the packet starting latest inside it ends inside it, the
			// excess being frames overlapping or met again, and the rest start
			// past it, numbered past the closing frame the open saw.
			ExactLength: true,
			OpenLength:  true,
			LengthOn:    func(tr container.Track) bool { return tr.Codec == codec.FLAC },
			LongerWhen:  func(container.Demuxer) bool { return inEnd <= opened },
			Opened: func(_ testing.TB, d container.Demuxer, _ bool) {
				packets, inPTS, inEnd, opened = 0, -1, 0, d.Tracks()[0].Samples
			},
			Packet: func(t testing.TB, pkt *container.Packet) {
				if pkt.PTS < 0 {
					t.Fatalf("packet %d at %d: positions start at 0", packets, pkt.PTS)
				}
				switch end := pkt.PTS + pkt.Dur; {
				case pkt.PTS >= opened:
				case pkt.PTS > inPTS:
					inPTS, inEnd = pkt.PTS, end
				case pkt.PTS == inPTS:
					inEnd = max(inEnd, end)
				}
				packets++
			},
			Landed: func(t testing.TB, _ container.Demuxer, target, landed int64) {
				if landed < 0 {
					t.Fatalf("seek to %d landed at %d", target, landed)
				}
			},
		}.Run(t, data)
	})
}

// FuzzMuxerPages: any run of packet sizes, from one byte to several pages,
// muxes to pages that parse, flag their continuations, state the granule of
// the last packet they complete or -1, and read back as the packets written.
// Each two bytes of plan size a packet, and a set top bit makes it span pages.
func FuzzMuxerPages(f *testing.F) {
	f.Add([]byte{0x00, 0xF0})
	f.Add([]byte{0x80, 0x00, 0x00, 0x10, 0xFF, 0xFF})
	f.Add([]byte{0xFE, 0x00, 0x80, 0x01, 0x00, 0x05, 0x81, 0x00})
	f.Fuzz(func(t *testing.T, plan []byte) {
		if len(plan) < 2 || len(plan) > 64 {
			return
		}
		var out bytes.Buffer
		m := NewMuxer(&out, nil)
		if err := m.Begin([]container.Track{{Codec: codec.Opus, CodecConfig: muxOpusHead(0)}}); err != nil {
			t.Fatal(err)
		}
		var want [][]byte
		var durs []int64
		for i := 0; i+1 < len(plan); i += 2 {
			n := 1 + (int(plan[i]&0x7F)<<8 | int(plan[i+1]))
			if plan[i]&0x80 != 0 {
				n = 1 + (int(plan[i]&0x7F)<<11 | int(plan[i+1])<<3) // up to about 260000 bytes
			}
			data := make([]byte, n)
			data[0] = byte(31<<3 | 0x4) // TOC: CELT FB 20 ms, stereo, code 0
			for j := 1; j < n; j++ {
				data[j] = byte(i + j)
			}
			want, durs = append(want, data), append(durs, 960)
			if err := m.WritePacket(container.Packet{Packet: codec.Packet{Data: data, Dur: 960, Sync: true}}); err != nil {
				t.Fatal(err)
			}
		}
		total := int64(len(want)) * 960
		if err := m.End(codec.Trailer{Samples: total}); err != nil {
			t.Fatal(err)
		}
		requirePageFlow(t, readPages(t, out.Bytes()), durs)
		d, err := NewDemuxer(container.BytesSource(out.Bytes()), &container.DemuxerOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if tr := d.Tracks()[0]; tr.Samples != total {
			t.Fatalf("the track says %d samples, want %d", tr.Samples, total)
		}
		var pkt container.Packet
		for i := 0; ; i++ {
			err := d.ReadPacket(&pkt)
			if errors.Is(err, io.EOF) {
				if i != len(want) {
					t.Fatalf("read %d packets back, want %d", i, len(want))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if i >= len(want) || !bytes.Equal(pkt.Data, want[i]) {
				t.Fatalf("packet %d does not read back as written", i)
			}
		}
	})
}

// badPageBehindTheFirst is raw with a copy of its second page, its checksum
// failing, put in behind its first.
func badPageBehindTheFirst(t testing.TB, raw []byte) []byte {
	t.Helper()
	pageEnd := func(off int) int {
		end := off + headerLen + int(raw[off+26])
		for _, n := range raw[off+headerLen : off+headerLen+int(raw[off+26])] {
			end += int(n)
		}
		return end
	}
	first := pageEnd(0)
	bad := bytes.Clone(raw[first:pageEnd(first)])
	bad[22] ^= 0x33
	return append(append(append([]byte(nil), raw[:first]...), bad...), raw[first:]...)
}
