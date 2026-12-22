package mka

// The Vorbis fixture a seek is held against, and the demuxer's half of it.
// Reading it back needs a package that may import format, so that half is in
// vorbisseekread_test.go.

import (
	"bytes"
	"math"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/vorbis"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// vorbisPackets encodes n samples of a mono tone at rate with the real Vorbis
// encoder. The bursts in it make the encoder switch to short blocks.
func vorbisPackets(t *testing.T, rate, n int) (container.Track, []codec.Packet, codec.Trailer) {
	t.Helper()
	f := audio.Format{Rate: rate, Channels: 1, Layout: audio.DefaultLayout(1), Type: audio.Float, BitDepth: 32}
	enc, err := vorbis.NewEncoder(f, &vorbis.EncoderOptions{Quality: 3})
	if err != nil {
		t.Fatalf("vorbis.NewEncoder: %v", err)
	}
	var packets []codec.Packet
	emit := func(p codec.Packet) error {
		p.Data = append([]byte(nil), p.Data...)
		packets = append(packets, p)
		return nil
	}
	period, burst := rate*13/10, rate/100
	for off := 0; off < n; off += 2048 {
		buf := audio.Get(f, min(2048, n-off))
		buf.N = buf.Cap()
		ch := buf.ChanF(0)
		for i := range ch {
			x := float64(off+i) / float64(rate)
			ch[i] = float32(0.3*math.Sin(2*math.Pi*440*x) + 0.15*math.Sin(2*math.Pi*3000*x))
			if at := (off + i + period/2) % period; at < burst {
				ch[i] += float32(0.5 - float64(at%2))
			}
		}
		if err := enc.Encode(buf, emit); err != nil {
			t.Fatalf("encode: %v", err)
		}
		audio.Put(buf)
	}
	tr, err := enc.Finish(emit)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	return container.Track{Codec: codec.Vorbis, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: tr.Samples, Default: true}, packets, tr
}

// VorbisFile is one way to hold VorbisFiles' stream. Firsts are the packets
// its clusters begin on, placed as the linear read places them.
type VorbisFile struct {
	Name   string
	File   []byte
	Firsts []codec.Packet
}

// VorbisSeekSamples is how many samples each of VorbisFiles decodes to, and
// VorbisLongBlock the run-up a seek into one leaves before its target.
const (
	VorbisSeekSamples = 18 * 8000
	VorbisLongBlock   = 2048
)

// VorbisFiles muxes one Vorbis stream over five clusters, some beginning on a
// long block and some on a short one: with Cues, without them, and with a
// cluster that holds only another track's block, as a video's do where its
// audio pauses.
func VorbisFiles(t *testing.T) []VorbisFile {
	t.Helper()
	track, packets, tr := vorbisPackets(t, 8000, VorbisSeekSamples)
	cued := muxToSeekable(t, track, nil, packets, tr)

	var clusters []int
	var firsts []codec.Packet
	var long, short bool
	seg, dataOff, _ := segment(t, cued)
	for off, n := 0, 0; off < len(seg); {
		id, start, end := readElemAt(t, seg, off)
		if id == idCluster {
			_, blocks := clusterBlocks(t, seg[start:end])
			if n > 0 {
				isShort := packets[n].Data[0]&2 != 0 // the encoder's mode 1
				short, long = short || isShort, long || !isShort
			}
			clusters, firsts = append(clusters, dataOff+off), append(firsts, packets[n])
			n += len(blocks)
		}
		off = end
	}
	if len(clusters) != 5 || !long || !short {
		t.Fatalf("%d clusters, a long block first in one %v, a short one %v; want 5 and both", len(clusters), long, short)
	}
	other := appendUint(nil, idTimestamp, 8000)
	other = appendElement(other, idSimpleBlock, []byte{0x82, 0, 0, 0x80, 1, 2, 3}) // track 2
	return []VorbisFile{
		{"with Cues", cued, firsts},
		{"without Cues", muxToBytes(t, track, nil, packets, tr), firsts},
		{"a cluster without audio", insertJunk(t, cued, clusters[2], appendElement(nil, idCluster, other)), firsts},
	}
}

// TestVorbisSeekAfterACanceledOne: a walk canceled at any step leaves the next
// seek on the same demuxer a true landing, at or before its target and where
// the samples of the packet behind the first one read begin.
func TestVorbisSeekAfterACanceledOne(t *testing.T) {
	for _, f := range VorbisFiles(t) {
		t.Run(f.Name, func(t *testing.T) {
			target := f.Firsts[3].PTS + 2*VorbisLongBlock
			for checks := 1; ; checks++ {
				d, err := NewDemuxer(container.BytesSource(f.File), nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := d.SeekSample(testutil.CancelAfterChecks(t, checks), 0, target); err == nil {
					if checks < 100 {
						t.Fatalf("the seek checked its context %d times, want one a block", checks)
					}
					return
				} else if waxerr.CodeOf(err) != waxerr.CodeCanceled {
					t.Fatalf("canceled at check %d, the seek returned %v", checks, err)
				}
				landed, err := d.SeekSample(t.Context(), 0, target)
				if err != nil {
					t.Fatalf("the seek after one canceled at check %d: %v", checks, err)
				}
				var pkt container.Packet
				if err := d.ReadPacket(&pkt); err != nil {
					t.Fatal(err)
				}
				on := slices.IndexFunc(f.Firsts, func(p codec.Packet) bool { return bytes.Equal(p.Data, pkt.Data) })
				if on < 0 || landed > target || landed != f.Firsts[on].PTS+f.Firsts[on].Dur {
					t.Errorf("canceled at check %d, the next seek to %d landed at %d on the first packet of cluster %d", checks, target, landed, on)
				}
			}
		})
	}
}
