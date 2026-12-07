package wv_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/wv"
	"github.com/colespringer/waxflow/format"
)

// namedShape is the named damage called name.
func namedShapeOf(t *testing.T, name string) namedShape {
	t.Helper()
	i := slices.IndexFunc(namedShapes(), func(s namedShape) bool { return s.name == name })
	if i < 0 {
		t.Fatalf("no named damage %q", name)
	}
	return namedShapes()[i]
}

// decodeNamed decodes raw through format and returns the real samples, the
// silence, whether every real sample sat at its own index, and the end.
func decodeNamed(t *testing.T, raw []byte) (real, silence int64, placed bool, end error) {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "wavpack", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	placed = true
	var at int64
	for {
		buf := audio.Get(med.Info().Default().Fmt, audio.StandardChunk)
		err := med.ReadChunk(buf)
		for _, v := range buf.ChanI(0)[:buf.N] {
			switch {
			case v == 0:
				silence++
			case int64(v-1) != at:
				placed = false
				real++
			default:
				real++
			}
			at++
		}
		audio.Put(buf)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				end = err
			}
			return real, silence, placed, end
		}
	}
}

// TestAReadPastDamageDeliversWhatItHolds: a block whose marker or size is
// damaged is read where its header places it, every sample at its own index:
// a damaged marker, a size that runs into the blocks behind or falls short
// of the block behind, a last block's marker or size, a first block's size.
// One that does not decode is silence in its place, and the read goes on.
func TestAReadPastDamageDeliversWhatItHolds(t *testing.T) {
	for _, total := range []bool{true, false} {
		raw := namedFile(t, total)
		starts := blockStarts(t, raw)
		for _, tc := range []struct {
			shape         string
			real, silence int64
		}{
			{"marker", namedTotal, 0},
			{"marker-size", namedTotal, 0},
			{"two-markers", namedTotal, 0},
			{"size-odd", namedTotal, 0},
			{"size-long", namedTotal, 0},
			{"size-short", namedTotal, 0},
			{"size-past", namedTotal, 0},
			{"last-marker", namedTotal, 0},
			{"last-size-short", namedTotal, 0},
			{"last-size-past", namedTotal, 0},
			{"first-size", namedTotal, 0},
			{"size-short-flipped", namedTotal - namedBlock, namedBlock},
			{"size-long-flipped", namedTotal - namedBlock, namedBlock},
		} {
			damaged := namedShapeOf(t, tc.shape).make(raw, starts)
			real, silence, placed, end := decodeNamed(t, damaged)
			if real != tc.real || silence != tc.silence || !placed || end != nil {
				t.Errorf("total %v, %s: a decode delivered %d real samples and %d of silence, in place %v, ending %v; want %d and %d in place, ending cleanly",
					total, tc.shape, real, silence, placed, end, tc.real, tc.silence)
			}
		}
	}
}

// TestALeadingTagLetsADamagedFirstMarkerOpenTheStream: behind a tag, a first
// block whose marker is damaged and that leads into the block behind it opens
// the stream, its samples counted and delivered. With no tag in front no
// reader takes such bytes for WavPack, so the demuxer refuses them as before.
func TestALeadingTagLetsADamagedFirstMarkerOpenTheStream(t *testing.T) {
	raw := namedFile(t, true)
	damaged := marked(raw, 0)
	tagged := append(id3Tag(10), damaged...)
	if real, silence, placed, end := decodeNamed(t, tagged); real != namedTotal || silence != 0 || !placed || end != nil {
		t.Errorf("a decode delivered %d real samples and %d of silence, in place %v, ending %v; want all %d in place",
			real, silence, placed, end, namedTotal)
	}
	if at, ok := wv.FindStart(slices.Concat(bytes.Repeat([]byte{0xAA}, 100), damaged)); !ok || at != 100 {
		t.Errorf("FindStart = %d, %v; want the damaged first block at 100", at, ok)
	}
	// One that does not decode is not the stream's start.
	undecodable := flipped(damaged, 0)
	if at, ok := wv.FindStart(undecodable); !ok || at != blockStarts(t, raw)[1] {
		t.Errorf("FindStart = %d, %v; want the whole block behind the one that does not decode, at %d", at, ok, blockStarts(t, raw)[1])
	}
	if _, err := wv.NewDemuxer(container.BytesSource(damaged), nil); err == nil || !strings.Contains(err.Error(), "not a WavPack file") {
		t.Errorf("an open with no tag in front answered %v, want it refused as before", err)
	}
}

// TestBytesBehindABlockAreNotItsOwn: a block whose stated size is right and
// whose end bytes that are no block follow, the block behind carrying on
// from it, is read as it states itself; the bytes are named and dropped.
// Only where the stated block does not decode are they read as its own.
func TestBytesBehindABlockAreNotItsOwn(t *testing.T) {
	raw := namedFile(t, true)
	starts := blockStarts(t, raw)
	for _, n := range []int{32, 600} {
		junked := spliced(raw, starts[6], bytes.Repeat([]byte{1}, n))
		d := open(t, junked)
		var pkt container.Packet
		for k := range 6 {
			if err := d.ReadPacket(&pkt); err != nil {
				t.Fatal(err)
			}
			if k == 5 && !bytes.Equal(pkt.Data, raw[starts[5]:starts[6]]) {
				t.Errorf("%d bytes behind it: block 5 is read as %d bytes, want its own %d", n, len(pkt.Data), starts[6]-starts[5])
			}
		}
		oneDamage(t, d, starts[6], "unparsable bytes between blocks")
	}
}

// TestStrictRefusesABlockReadPastDamage: Strict refuses where the read steps
// onto a block it would read past damage, and again on the next call.
func TestStrictRefusesABlockReadPastDamage(t *testing.T) {
	raw := namedShapeOf(t, "marker").make(namedFile(t, true), blockStarts(t, namedFile(t, true)))
	d, err := wv.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	pkts, first := readAll(t, d)
	var pkt container.Packet
	second := d.ReadPacket(&pkt)
	if len(pkts) != 4 || first == nil || !strings.Contains(first.Error(), "damaged marker") || second == nil || second.Error() != first.Error() {
		t.Errorf("a Strict read gave %d packets and refused with %v, then %v; want 4 packets and the damaged marker refused twice", len(pkts), first, second)
	}
	// A seek lands on it and reads past it as a read does.
	d = open(t, raw)
	if landed, err := d.SeekSample(context.Background(), 0, 5*namedBlock+10); err != nil || landed != 5*namedBlock {
		t.Fatalf("a seek into the damaged block landed at %d (%v), want its own %d", landed, err, 5*namedBlock)
	}
	if err := d.ReadPacket(&pkt); err != nil || pkt.PTS != 5*namedBlock || pkt.Lost != 0 {
		t.Errorf("the packet behind the landing is at %d owing %d (%v), want the damaged block at %d", pkt.PTS, pkt.Lost, err, 5*namedBlock)
	}
}

// TestAStrictSeekRefusesTheDamageItWalksPast: a seek whose walk steps past
// bytes that are no block, a damaged block or a size read past damage tells
// it as a read does, in the same words at the same offset, and Strict
// refuses the seek. Damage no header shows, as a walk does not decode a
// whole block, is no finding.
func TestAStrictSeekRefusesTheDamageItWalksPast(t *testing.T) {
	raw := namedFile(t, true)
	starts := blockStarts(t, raw)
	for _, tc := range []struct{ shape, want string }{
		{"junk-10", "10 unparsable bytes between blocks"},
		{"junk-32", "32 unparsable bytes between blocks"},
		{"marker", "opens with a damaged marker or size"},
		{"marker-size", "opens with a damaged marker or size"},
		{"two-markers", "opens with a damaged marker or size"},
		{"size-odd", "opens with a damaged marker or size"},
		{"size-past", "opens with a damaged marker or size"},
		{"marker-flipped", "opens with a damaged marker or size"},
		{"marker-junk-32", "opens with a damaged marker or size"},
		{"size-long", "runs into the block behind it"},
		{"size-long-exact", "the blocks skip from sample 9000 to 12000"},
		{"size-short", "states 100 bytes and runs to the block behind it"},
		{"size-short-flipped", "states 100 bytes and does not decode"},
		{"size-long-flipped", "does not decode as stated"},
		{"header-zeroed", "5998 unparsable bytes between blocks"},
		{"body-flipped", ""},
	} {
		damaged := namedShapeOf(t, tc.shape).make(raw, starts)
		const target = 8*namedBlock + 10
		strict, err := wv.NewDemuxer(container.BytesSource(damaged), &container.DemuxerOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = strict.SeekSample(context.Background(), 0, target)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: a Strict seek answered %v, want it to land", tc.shape, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: a Strict seek past the damage answered %v, want it refused naming %q", tc.shape, err, tc.want)
		}
		sought := open(t, damaged)
		if _, err := sought.SeekSample(context.Background(), 0, target); err != nil {
			t.Fatal(err)
		}
		read := open(t, damaged)
		readAll(t, read)
		for _, w := range sought.Warnings() {
			if !slices.Contains(read.Warnings(), w) {
				t.Errorf("%s: the seek told %+v, which a read does not tell", tc.shape, w)
			}
		}
		if len(sought.Warnings()) == 0 {
			t.Errorf("%s: the seek told nothing", tc.shape)
		}
	}
}

// chainedDamage is a named stream's first block, n blocks of 40 bytes behind
// it, each with its marker destroyed, its own size stated and its index
// carrying on, and its second block numbered on behind them: a run no resync
// finds a block in.
func chainedDamage(t *testing.T, n int) []byte {
	t.Helper()
	raw := namedFile(t, false)
	starts := blockStarts(t, raw)
	out := bytes.Clone(raw[:starts[1]])
	hdr := bytes.Clone(raw[:wavpack.BlockHeaderLen])
	copy(hdr, "xxxx")
	binary.LittleEndian.PutUint32(hdr[4:], 40-8)
	binary.LittleEndian.PutUint32(hdr[20:], 1)
	for k := range n {
		binary.LittleEndian.PutUint32(hdr[16:], uint32(namedBlock+k))
		out = append(append(out, hdr...), make([]byte, 8)...)
	}
	last := bytes.Clone(raw[starts[1]:starts[2]])
	binary.LittleEndian.PutUint32(last[16:], uint32(namedBlock+n))
	return append(out, last...)
}

// TestAChainOfDamagedBlocksIsReadInLinearWork: a resync that found no block
// in a run of bytes does not look through it again, so a read across a run
// of damaged blocks looks through each byte about once, where it once looked
// a megabyte ahead at every block.
func TestAChainOfDamagedBlocksIsReadInLinearWork(t *testing.T) {
	const n = 2000
	raw := chainedDamage(t, n)
	d := open(t, raw)
	pkts, end := readAll(t, d)
	if samples, lost := inOrder(t, pkts); end != io.EOF || samples != 2*namedBlock || lost != n {
		t.Fatalf("the read held %d samples and %d lost, ending %v; want %d and the %d the run holds", samples, lost, end, 2*namedBlock, n)
	}
	if work := d.ScanWorkForTest(); work > 2*int64(len(raw)) {
		t.Errorf("the read looked through %d bytes of a %d-byte file, want each about once", work, len(raw))
	}
	m := open(t, raw)
	if _, err := m.MeasureSamples(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if work := m.ScanWorkForTest(); work > 2*int64(len(raw)) {
		t.Errorf("a measure looked through %d bytes of a %d-byte file, want each about once", work, len(raw))
	}
}

// TestAnOpenAndAReadAgreeAcrossAJunkRun: a resync confirms a block whose end
// lands on a damaged block carrying on from it, as the tail scan does, so
// the length an open calls exact is what a read behind junk delivers.
func TestAnOpenAndAReadAgreeAcrossAJunkRun(t *testing.T) {
	raw := namedFile(t, true)
	s := blockStarts(t, raw)
	last := namedBlocks - 1
	damaged := spliced(setSize(raw, s[last], 1<<16), s[last-1], bytes.Repeat([]byte{1}, 600))
	d := open(t, damaged)
	exactAs(t, d, namedTotal)
	pkts, end := readAll(t, d)
	if samples, lost := inOrder(t, pkts); end != io.EOF || samples != namedTotal || lost != 0 {
		t.Errorf("the read delivered %d samples owing %d, ending %v; want the %d the open called exact", samples, lost, end, namedTotal)
	}
	if got := container.TruncatedOf(d, 0); got != 0 {
		t.Errorf("the read counted %d truncated, want none", got)
	}
}

// TestASeekPastACutEndLandsOnTheLastWholeBlock: a seek past the end of a
// file cut inside a block lands on the last block a read delivers, not on
// the cut one, whose bytes no decode bears out.
func TestASeekPastACutEndLandsOnTheLastWholeBlock(t *testing.T) {
	raw := namedFile(t, false)
	s := blockStarts(t, raw)
	cut := raw[:s[11]+(s[12]-s[11])/2]
	for _, target := range []int64{11*namedBlock + 10, 1 << 40} {
		d := open(t, cut)
		landed, err := d.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatal(err)
		}
		var pkt container.Packet
		if err := d.ReadPacket(&pkt); err != nil || landed != 10*namedBlock || pkt.PTS != landed {
			t.Errorf("a seek to %d landed at %d and read a packet at %d (%v); want block 10's own %d", target, landed, pkt.PTS, err, 10*namedBlock)
		}
	}
}

// TestEveryPacketIsAWellFormedBlock: a block read past damage goes out with
// a size field a reader takes, even and stating the packet's length, also
// where an odd count of bytes that are no block lies behind it, so a copy
// of the packets is a stream of whole blocks. The longest span a damaged
// block may take is the longest such field states.
func TestEveryPacketIsAWellFormedBlock(t *testing.T) {
	raw := namedFile(t, true)
	starts := blockStarts(t, raw)
	shapes := namedShapes()
	for _, n := range []int{1, 3, 5, 33} {
		shapes = append(shapes, namedShape{fmt.Sprintf("marker-size-junk-%d", n), 0, func(raw []byte, s []int) []byte {
			return spliced(setSize(marked(raw, s[5]), s[5], 0x7777), s[6], bytes.Repeat([]byte{1}, n))
		}})
	}
	for _, s := range shapes {
		d, err := wv.NewDemuxer(container.BytesSource(s.make(raw, starts)), &container.DemuxerOptions{Base: s.base})
		if err != nil {
			continue
		}
		for i := 0; ; i++ {
			var pkt container.Packet
			if err := d.ReadPacket(&pkt); err != nil {
				break
			}
			if size := binary.LittleEndian.Uint32(pkt.Data[4:]); !wavpack.SyncOK(pkt.Data) || int(size)+8 != len(pkt.Data) {
				t.Errorf("%s: packet %d of %d bytes states %d, which no block or no reader takes", s.name, i, len(pkt.Data), size+8)
			}
		}
	}
	hdr := bytes.Clone(raw[:wavpack.BlockHeaderLen])
	for size, ok := range map[int]bool{wv.MaxSpanForTest - 8: true, wv.MaxSpanForTest - 8 + 2: false} {
		binary.LittleEndian.PutUint32(hdr[4:], uint32(size))
		if wavpack.SyncOK(hdr) != ok {
			t.Errorf("a size field of %d: SyncOK %v, want %v", size, !ok, ok)
		}
	}
}
