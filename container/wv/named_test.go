package wv_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/wv"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// A named stream's first channel holds each sample's own index plus one, so
// a decode says which samples arrived and silence (0) names none.
const (
	namedBlocks = 20
	namedBlock  = 1500
	namedTotal  = namedBlocks * namedBlock
)

// namedFormat is the shape of a named stream: stereo 16-bit, the second
// channel noise, which gives each block about 3 KiB.
var namedFormat = audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}

// namedFile is a named stream as this package's muxer writes it, its total
// stated or, with total false, the escape.
func namedFile(t testing.TB, total bool) []byte {
	t.Helper()
	enc, err := wavpack.NewEncoder(namedFormat, nil)
	if err != nil {
		t.Fatal(err)
	}
	var pkts []container.Packet
	emit := func(p codec.Packet) error {
		pkts = append(pkts, container.Packet{Packet: codec.Packet{Data: bytes.Clone(p.Data), PTS: p.PTS, Dur: p.Dur, Sync: true}})
		return nil
	}
	rng := rand.New(rand.NewPCG(1, 2))
	buf := audio.Get(namedFormat, namedBlock)
	defer audio.Put(buf)
	for k := range namedBlocks {
		buf.N = namedBlock
		l, r := buf.ChanI(0), buf.ChanI(1)
		for i := range namedBlock {
			l[i] = int32(k*namedBlock + i + 1)
			r[i] = int32(rng.IntN(1<<16) - 1<<15)
		}
		if err := enc.Encode(buf, emit); err != nil {
			t.Fatal(err)
		}
	}
	track := container.Track{Codec: codec.WavPack, CodecConfig: enc.CodecConfig(), Fmt: namedFormat, Samples: namedTotal, Default: true}
	var dst seekBuf
	writeAll(t, &dst, track, pkts, nil)
	raw := dst.Buf
	if !total {
		if err := wavpack.SetTotalSamples(raw[:blockStarts(t, raw)[1]], -1); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

// setSize is raw with the size field of the block at off stating n bytes.
func setSize(raw []byte, off, n int) []byte {
	out := bytes.Clone(raw)
	binary.LittleEndian.PutUint32(out[off+4:], uint32(n-8))
	return out
}

// marked is raw with the marker of the block at off overwritten.
func marked(raw []byte, off int) []byte {
	out := bytes.Clone(raw)
	copy(out[off:], "xxxx")
	return out
}

// flipped is raw with 60 bytes of the block at off inverted, 200 bytes in.
func flipped(raw []byte, off int) []byte {
	out := bytes.Clone(raw)
	for i := off + 200; i < off+260; i++ {
		out[i] ^= 0xff
	}
	return out
}

// namedShape is one damage done to a named stream, s being the clean
// stream's block starts.
type namedShape struct {
	name string
	// base is where the source sits behind a leading tag, 0 for none.
	base int64
	make func(raw []byte, s []int) []byte
}

// namedShapes are the damages the read is held to.
func namedShapes() []namedShape {
	const k, last = 5, namedBlocks - 1
	junk := func(n int) []byte { return bytes.Repeat([]byte{1}, n) }
	return []namedShape{
		{"clean", 0, func(raw []byte, s []int) []byte { return raw }},
		{"marker", 0, func(raw []byte, s []int) []byte { return marked(raw, s[k]) }},
		{"marker-size", 0, func(raw []byte, s []int) []byte { return setSize(marked(raw, s[k]), s[k], 0x7778) }},
		{"two-markers", 0, func(raw []byte, s []int) []byte { return marked(marked(raw, s[k]), s[k+1]) }},
		{"size-odd", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[k], s[k+1]-s[k]+1) }},
		{"size-long", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[k], s[k+3]+100-s[k]) }},
		{"size-long-exact", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[k], s[k+3]-s[k]) }},
		{"size-short", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[k], 100) }},
		{"size-past", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[k], 1<<21) }},
		{"header-zeroed", 0, func(raw []byte, s []int) []byte {
			out := bytes.Clone(raw)
			clear(out[s[k] : s[k]+wavpack.BlockHeaderLen])
			return out
		}},
		{"body-flipped", 0, func(raw []byte, s []int) []byte { return flipped(raw, s[k]) }},
		{"marker-flipped", 0, func(raw []byte, s []int) []byte { return flipped(marked(raw, s[k]), s[k]) }},
		{"size-short-flipped", 0, func(raw []byte, s []int) []byte { return flipped(setSize(raw, s[k], 100), s[k]) }},
		{"size-long-flipped", 0, func(raw []byte, s []int) []byte { return flipped(setSize(raw, s[k], s[k+3]+100-s[k]), s[k]) }},
		{"junk-10", 0, func(raw []byte, s []int) []byte { return spliced(raw, s[k+1], junk(10)) }},
		{"junk-32", 0, func(raw []byte, s []int) []byte { return spliced(raw, s[k+1], junk(32)) }},
		{"marker-junk-32", 0, func(raw []byte, s []int) []byte { return spliced(marked(raw, s[k]), s[k+1], junk(32)) }},
		{"last-marker", 0, func(raw []byte, s []int) []byte { return marked(raw, s[last]) }},
		{"last-size-short", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[last], 100) }},
		{"last-size-past", 0, func(raw []byte, s []int) []byte { return setSize(raw, s[last], 1<<16) }},
		{"last-marker-flipped", 0, func(raw []byte, s []int) []byte { return flipped(marked(raw, s[last]), s[last]) }},
		{"first-size", 0, func(raw []byte, s []int) []byte { return setSize(raw, 0, s[1]+1) }},
		{"first-marker", 0, func(raw []byte, s []int) []byte { return marked(raw, 0) }},
		{"first-marker-behind-a-tag", 10, func(raw []byte, s []int) []byte { return marked(raw, 0) }},
	}
}

// namedOf names the samples a buffer's first channel holds: runs of indexes,
// "silence n" for zeros, "?" for anything else.
type namedOf struct {
	runs              []string
	from, next, zeros int64
	open              bool
	real, silence     int64
}

func (n *namedOf) add(v int32) {
	if v == 0 {
		n.closeRun()
		n.zeros++
		n.silence++
		return
	}
	n.closeZeros()
	if v < 0 || v > namedTotal {
		n.closeRun()
		n.runs = append(n.runs, "?")
		return
	}
	n.real++
	if g := int64(v - 1); n.open && g == n.next {
		n.next++
	} else {
		n.closeRun()
		n.from, n.next, n.open = g, g+1, true
	}
}

func (n *namedOf) closeRun() {
	if n.open {
		n.runs = append(n.runs, fmt.Sprintf("%d-%d", n.from, n.next-1))
		n.open = false
	}
}

func (n *namedOf) closeZeros() {
	if n.zeros > 0 {
		n.runs = append(n.runs, fmt.Sprintf("silence %d", n.zeros))
		n.zeros = 0
	}
}

func (n *namedOf) flush() {
	n.closeRun()
	n.closeZeros()
}

func (n *namedOf) String() string {
	n.flush()
	return strings.Join(n.runs, " ")
}

// namedPacket names what a packet's block decodes to.
func namedPacket(t testing.TB, track container.Track, pkt *container.Packet) string {
	t.Helper()
	cfg, err := wavpack.ParseConfig(track.CodecConfig)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := wavpack.NewDecoder(cfg, track.Fmt)
	if err != nil {
		t.Fatal(err)
	}
	var n namedOf
	if err := dec.Decode(pkt.Data, func(b *audio.Buffer) error {
		for _, v := range b.ChanI(0)[:b.N] {
			n.add(v)
		}
		return nil
	}); err != nil {
		return "undecodable"
	}
	return n.String()
}

func namedPacketLine(t testing.TB, track container.Track, pkt *container.Packet) string {
	l := fmt.Sprintf("%d %d", pkt.PTS, pkt.Dur)
	if pkt.Lost != 0 {
		l += fmt.Sprintf(" lost=%d", pkt.Lost)
	}
	return l + " names " + namedPacket(t, track, pkt)
}

// namedTargets are the seeks each path makes: inside the damaged block, past
// it, into the last block and past the end.
var namedTargets = []int64{100, 5*namedBlock + 10, 7*namedBlock + 10, 19*namedBlock + 10, namedTotal + 5}

// namedLines is what each path delivers from raw: the open, a whole read
// packet by packet, a seek to each target and the packet behind it, a
// measure, and a decode through format, whole and from each target.
func namedLines(t testing.TB, raw []byte, base int64) []string {
	t.Helper()
	opts := &container.DemuxerOptions{Base: base}
	d, err := wv.NewDemuxer(container.BytesSource(raw), opts)
	if err != nil {
		return []string{fmt.Sprintf("open refused %s: %v", waxerr.CodeOf(err), err)}
	}
	tr := d.Tracks()[0]
	lines := []string{fmt.Sprintf("open samples=%d exact=%t truncated=%d", tr.Samples, tr.SamplesExact, container.TruncatedOf(d, 0))}
	var pkt container.Packet
	var end error
	for i := 0; ; i++ {
		if end = d.ReadPacket(&pkt); end != nil {
			break
		}
		lines = append(lines, fmt.Sprintf("read p%d %s", i, namedPacketLine(t, tr, &pkt)))
	}
	if end != io.EOF {
		lines = append(lines, fmt.Sprintf("read stopped: %v", end))
	}
	tr = d.Tracks()[0]
	lines = append(lines, fmt.Sprintf("after the read samples=%d exact=%t truncated=%d", tr.Samples, tr.SamplesExact, container.TruncatedOf(d, 0)))
	for i, w := range d.Warnings() {
		lines = append(lines, fmt.Sprintf("read w%d %s at %d: %s", i, kindOf(w), w.Offset, w.Msg))
	}
	for _, target := range namedTargets {
		s, err := wv.NewDemuxer(container.BytesSource(raw), opts)
		if err != nil {
			t.Fatal(err)
		}
		landed, err := s.SeekSample(context.Background(), 0, target)
		if err != nil {
			lines = append(lines, fmt.Sprintf("seek %d refused: %v", target, err))
			continue
		}
		then := "the end"
		if err := s.ReadPacket(&pkt); err == nil {
			then = namedPacketLine(t, tr, &pkt)
		} else if err != io.EOF {
			then = "stopped: " + err.Error()
		}
		lines = append(lines, fmt.Sprintf("seek %d landed %d, then %s", target, landed, then))
	}
	m, err := wv.NewDemuxer(container.BytesSource(raw), opts)
	if err != nil {
		t.Fatal(err)
	}
	n, err := m.MeasureSamples(context.Background(), 0)
	lines = append(lines, fmt.Sprintf("measure %d (%v)", n, err))
	return append(lines, namedMedia(t, raw, base)...)
}

// namedMedia is a decode of raw through format, whole and from each target.
func namedMedia(t testing.TB, raw []byte, base int64) []string {
	t.Helper()
	src := container.BytesSource(raw)
	if base > 0 {
		src = container.BytesSource(append(id3Tag(int(base)), raw...))
	}
	open := func() format.Media {
		med, err := format.Open(src, "wavpack", nil)
		if err != nil {
			return nil
		}
		return med
	}
	med := open()
	if med == nil {
		_, err := format.Open(src, "wavpack", nil)
		return []string{fmt.Sprintf("media refused: %v", err)}
	}
	defer med.Close()
	named, end := namedDecode(med, -1)
	info := med.Info()
	lines := []string{fmt.Sprintf("media samples=%d exact=%t delivers %s, lost %d, truncated %d, ending %v",
		info.Default().Samples, info.Default().SamplesExact, named, info.Lost, info.Truncated, end)}
	for _, target := range namedTargets {
		s := open()
		landed, err := s.SeekSample(context.Background(), target)
		if err != nil {
			lines = append(lines, fmt.Sprintf("media seek %d refused: %v", target, err))
			s.Close()
			continue
		}
		named, end := namedDecode(s, 2*namedBlock)
		lines = append(lines, fmt.Sprintf("media seek %d landed %d, then %s ending %v", target, landed, named, end))
		s.Close()
	}
	return lines
}

// namedDecode reads med to its end, or past most samples when most is not
// negative, and names what it delivered.
func namedDecode(med format.Media, most int64) (string, error) {
	f := med.Info().Default().Fmt
	var n namedOf
	var got int64
	for most < 0 || got < most {
		buf := audio.Get(f, audio.StandardChunk)
		err := med.ReadChunk(buf)
		for _, v := range buf.ChanI(0)[:buf.N] {
			n.add(v)
		}
		got += int64(buf.N)
		audio.Put(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return n.String(), err
		}
	}
	return n.String(), nil
}

// id3Tag is an empty ID3v2 tag n bytes long.
func id3Tag(n int) []byte {
	tag := make([]byte, n)
	copy(tag, "ID3\x03\x00\x00")
	size := n - 10
	tag[6], tag[7], tag[8], tag[9] = byte(size>>21&0x7f), byte(size>>14&0x7f), byte(size>>7&0x7f), byte(size&0x7f)
	return tag
}

func kindOf(w container.Warning) string {
	if w.Kind == container.Note {
		return "note"
	}
	return "damage"
}

// TestGoldenNamedDamage pins which samples every path delivers from named
// streams, with a total and without one, under each damage: a whole read, a
// seek, a measure and a decode through format. Regenerate with `make
// goldens` and review the diff.
func TestGoldenNamedDamage(t *testing.T) {
	for _, total := range []bool{true, false} {
		raw := namedFile(t, total)
		starts := blockStarts(t, raw)
		name := "named-total.txt"
		if !total {
			name = "named-no-total.txt"
		}
		var out strings.Builder
		for _, s := range namedShapes() {
			for _, l := range namedLines(t, s.make(raw, starts), s.base) {
				fmt.Fprintf(&out, "%s %s\n", s.name, l)
			}
		}
		testutil.GoldenText(t, filepath.Join("testdata", "damaged", name), []byte(out.String()), *update,
			"a damaged read moved: which samples a path delivers changed. Review the diff line by line.\n")
	}
}
