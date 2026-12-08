package musepack_test

import (
	"testing"

	"github.com/colespringer/waxflow/codec/musepack"
)

// fullBlock is the first block of a stream of four-frame blocks, a full one,
// with its config.
func fullBlock(t *testing.T) (musepack.Config, []byte) {
	t.Helper()
	cfg, _, pkts := demuxAll(t, readFile(t, codecFixture("sv8-blocks.mpc")))
	h, _, payload, err := musepack.ParsePacketHeader(pkts[0], cfg)
	if err != nil {
		t.Fatal(err)
	}
	if h.Frames != cfg.FramesPerBlock() || h.Frames < 3 {
		t.Fatalf("the first block decodes %d frames, not a full block's %d", h.Frames, cfg.FramesPerBlock())
	}
	return cfg, payload
}

// blockPacket lays a payload out as a packet of the given frame count.
func blockPacket(frames int, payload []byte) []byte {
	pkt := make([]byte, musepack.PacketHeaderLen, musepack.PacketHeaderLen+len(payload))
	musepack.PutPacketHeader(pkt, frames, 0, false)
	return append(pkt, payload...)
}

// TestAShortBlockStopsAtItsCount pins the reference's block end: a block
// decoded short of a full block's frames stops at its count whatever follows,
// as mpccut's last block, kept whole past a new end, reads; the decoder and
// the seek scanner agree on it.
func TestAShortBlockStopsAtItsCount(t *testing.T) {
	cfg, payload := fullBlock(t)
	full := decodePackets(t, cfg, [][]byte{blockPacket(cfg.FramesPerBlock(), payload)})
	for frames := 1; frames < cfg.FramesPerBlock(); frames++ {
		got := decodePackets(t, cfg, [][]byte{blockPacket(frames, payload)})
		want := full[:frames*musepack.FrameLength*cfg.Channels]
		if d := compare(got, want); len(got) != len(want) || d.max != 0 {
			t.Errorf("%d frames of a full block decode %d samples, differing by %v from the full decode's first", frames, len(got), d.max)
		}
		st := musepack.InitialState()
		if err := musepack.ScanSV8Block(payload, frames, cfg, &st); err != nil {
			t.Errorf("scanning %d frames of a full block: %v", frames, err)
		}
	}
	// A full block's padding rule stands in the scanner as in the decoder.
	st := musepack.InitialState()
	if err := musepack.ScanSV8Block(append(append([]byte(nil), payload...), 0), cfg.FramesPerBlock(), cfg, &st); err == nil {
		t.Error("the scanner took a full block with a spare byte")
	}
}

// TestSV8BlockHolds pins the exact-count check a corrected stream header is
// held to: a block holds its own frame count, no other.
func TestSV8BlockHolds(t *testing.T) {
	cfg, payload := fullBlock(t)
	for frames := 0; frames <= cfg.FramesPerBlock()+1; frames++ {
		if got := musepack.SV8BlockHolds(payload, frames, cfg); got != (frames == cfg.FramesPerBlock()) {
			t.Errorf("SV8BlockHolds(%d frames) = %v", frames, got)
		}
	}
	if musepack.SV8BlockHolds(append(append([]byte(nil), payload...), 0), cfg.FramesPerBlock(), cfg) {
		t.Error("a block with a spare byte holds its frames exactly")
	}
}

// TestWholeSV8Frames pins the count of a block cut short, libmpcdec's: the
// frames that parse in what is left, read with zeros past it, the last
// ending fewer than eight bits past it; never more as less is left; every
// frame of the whole block. The frames counted decode as the block does with
// its bits past the cut zeroed, which is the packet the demuxer builds: the
// bytes left, and a zero byte where the last frame ends past them.
func TestWholeSV8Frames(t *testing.T) {
	cfg, payload := fullBlock(t)
	full := decodePackets(t, cfg, [][]byte{blockPacket(cfg.FramesPerBlock(), payload)})
	if got, end := musepack.WholeSV8Frames(payload, cfg); got != cfg.FramesPerBlock() || end > len(payload)*8 || end+8 <= len(payload)*8 {
		t.Fatalf("the whole block holds %d whole frames ending at bit %d of %d, want %d ending in its last byte", got, end, len(payload)*8, cfg.FramesPerBlock())
	}
	prev, overruns := 0, 0
	for cut := 0; cut <= len(payload); cut++ {
		n, end := musepack.WholeSV8Frames(payload[:cut], cfg)
		if n < prev || end >= cut*8+8 {
			t.Fatalf("%d bytes hold %d frames ending at bit %d, %d bytes %d", cut, n, end, cut-1, prev)
		}
		prev = n
		if n == 0 {
			continue
		}
		left := payload[:cut:cut]
		if end > cut*8 {
			overruns++
			left = append(left, 0)
		}
		zeroed := append(append([]byte(nil), payload[:cut]...), make([]byte, len(payload)-cut)...)
		want := decodePackets(t, cfg, [][]byte{blockPacket(n, zeroed)})
		got := decodePackets(t, cfg, [][]byte{blockPacket(n, left)})
		if d := compare(got, want); len(got) != n*musepack.FrameLength*cfg.Channels || len(want) != len(got) || d.max != 0 {
			t.Fatalf("the %d frames of %d bytes decode other than the block with its bits past them zeroed", n, cut)
		}
		if d := compare(got, full); end <= cut*8 && d.max != 0 {
			t.Fatalf("the %d whole frames of %d bytes decode other than the whole block's", n, cut)
		}
	}
	// The fixture's block has frames whose end a cut puts in the byte past
	// it, so the rule is exercised.
	if overruns == 0 {
		t.Error("no cut ends a frame past the bytes left")
	}
	// A frame no bit of which is left reads as a short frame of zeros, which
	// is no frame of the stream.
	if n, _ := musepack.WholeSV8Frames(payload[:0], cfg); n != 0 {
		t.Errorf("no bytes hold %d frames", n)
	}
	if got, _ := musepack.WholeSV8Frames(payload, musepack.Config{StreamVersion: 7}); got != 0 {
		t.Errorf("an SV7 config counts %d frames", got)
	}
}
