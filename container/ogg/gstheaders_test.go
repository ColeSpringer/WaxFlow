package ogg

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// GStreamer's oggmux states one header packet more than it writes: its
// identification packet counts 3 behind STREAMINFO where a VORBIS_COMMENT
// and a PADDING block follow, so the stream's first frame stands where the
// count says a header is due. flac -d and ffmpeg play that frame, all 22050
// samples of the fixture.
//
//   - gst-flac.oga: in waxflow-sweep:26.04 (GStreamer 1.28.2, sox 14.4)
//     sox -n -r 44100 -c 2 -b 16 src.wav synth 0.5 pinknoise vol 0.5
//     gst-launch-1.0 -q filesrc location=src.wav ! wavparse ! audioconvert !
//     flacenc ! oggmux ! filesink location=gst-flac.oga
const gstFLACSamples = 22050

// withHeaderCount is raw with its Ogg FLAC identification packet's header
// count set to n and the BOS page's CRC recomputed.
func withHeaderCount(t testing.TB, raw []byte, n uint16) []byte {
	t.Helper()
	out := append([]byte(nil), raw...)
	hdr, size := pageAt(t, out, 0)
	binary.BigEndian.PutUint16(out[hdr+7:], n)
	for i := 22; i < 26; i++ {
		out[i] = 0
	}
	binary.LittleEndian.PutUint32(out[22:26], crc32(0, out[:size]))
	return out
}

type heldPacket struct {
	pts, dur int64
	data     []byte
}

// heldPackets reads d to its end, copying each packet.
func heldPackets(t *testing.T, d *Demuxer) []heldPacket {
	t.Helper()
	var out []heldPacket
	var pkt container.Packet
	for {
		err := d.ReadPacket(&pkt)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("the read ended %v", err)
		}
		out = append(out, heldPacket{pkt.PTS, pkt.Dur, bytes.Clone(pkt.Data)})
	}
}

func samePackets(t *testing.T, what string, got, want []heldPacket) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d packets, want %d", what, len(got), len(want))
	}
	for i := range got {
		if got[i].pts != want[i].pts || got[i].dur != want[i].dur || !bytes.Equal(got[i].data, want[i].data) {
			t.Fatalf("%s: packet %d at %d+%d, want %d+%d (same bytes %v)", what, i,
				got[i].pts, got[i].dur, want[i].pts, want[i].dur, bytes.Equal(got[i].data, want[i].data))
		}
	}
}

// TestAGStreamerOggFLACPlaysItsFirstFrame: the frame where GStreamer's count
// says a header is due ends the header run, and the stream plays as it does
// with the count corrected, on the open, the read, a walk and seeks near the
// head, Strict or not, with nothing to warn of.
func TestAGStreamerOggFLACPlaysItsFirstFrame(t *testing.T) {
	raw := fixtureLocal(t, "gst-flac.oga")
	hdr, _ := pageAt(t, raw, 0)
	if got := binary.BigEndian.Uint16(raw[hdr+7:]); got != 3 {
		t.Fatalf("the fixture states %d header packets, want GStreamer's 3", got)
	}
	twin := withHeaderCount(t, raw, 2)
	for _, strict := range []bool{false, true} {
		d, tw := open(t, raw, strict), open(t, twin, strict)
		if tr := d.Tracks()[0]; tr.Samples != gstFLACSamples || !tr.SamplesExact {
			t.Errorf("strict %v: the open reads %d samples (exact %v), want %d", strict, tr.Samples, tr.SamplesExact, gstFLACSamples)
		}
		got, want := heldPackets(t, d), heldPackets(t, tw)
		samePackets(t, "the read", got, want)
		if got[0].pts != 0 || got[len(got)-1].pts+got[len(got)-1].dur != gstFLACSamples {
			t.Errorf("strict %v: the read runs %d..%d, want 0..%d", strict, got[0].pts, got[len(got)-1].pts+got[len(got)-1].dur, gstFLACSamples)
		}
		if ws := d.Warnings(); len(ws) != 0 {
			t.Errorf("strict %v: warnings %v", strict, ws)
		}
		walk(t, d)
		if tr := d.Tracks()[0]; tr.Samples != gstFLACSamples {
			t.Errorf("strict %v: the walk reads %d samples, want %d", strict, tr.Samples, gstFLACSamples)
		}
	}
	for _, target := range []int64{0, 1, 4607, 4608, 9216, gstFLACSamples - 1} {
		d, tw := open(t, raw, false), open(t, twin, false)
		at, err := d.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatalf("seek to %d: %v", target, err)
		}
		twAt, err := tw.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatalf("seek to %d in the twin: %v", target, err)
		}
		if at != twAt {
			t.Errorf("seek to %d lands at %d, the twin at %d", target, at, twAt)
		}
		samePackets(t, "a read from a seek", heldPackets(t, d), heldPackets(t, tw))
	}
}

// TestAChainedGStreamerOggFLACLinkPlaysItsFirstFrame: a link behind another
// is held to the same rule, as a stream relayed from a GStreamer source
// restarting per track is.
func TestAChainedGStreamerOggFLACLinkPlaysItsFirstFrame(t *testing.T) {
	raw := fixtureLocal(t, "gst-flac.oga")
	const ahead = 3 * 4096
	chain := slices.Concat(flacLink(t, 1, 3), raw)
	twin := slices.Concat(flacLink(t, 1, 3), withHeaderCount(t, raw, 2))
	d, tw := open(t, chain, false), open(t, twin, false)
	got, want := heldPackets(t, d), heldPackets(t, tw)
	samePackets(t, "the chain's read", got, want)
	if end := got[len(got)-1].pts + got[len(got)-1].dur; end != ahead+gstFLACSamples {
		t.Errorf("the chain's read ends at %d, want %d", end, ahead+gstFLACSamples)
	}
	d = open(t, chain, false)
	walk(t, d)
	if tr := d.Tracks()[0]; tr.Samples != ahead+gstFLACSamples || !tr.SamplesExact {
		t.Errorf("the walk reads %d samples (exact %v), want %d", tr.Samples, tr.SamplesExact, ahead+gstFLACSamples)
	}

	// A link table saved before the first frame played holds the link 4608
	// samples short; a restore declines it.
	blob := d.IndexSnapshot()
	if blob == nil {
		t.Fatal("the walked chain keeps no link table")
	}
	if !open(t, chain, false).RestoreIndex(blob) {
		t.Fatal("a fresh open declines its own link table")
	}
	old := slices.Concat([]byte("WXOGGLNK2"), blob[len(linkIdxMagic):len(blob)-4])
	old = binary.LittleEndian.AppendUint32(old, crc32(0, old))
	if open(t, chain, false).RestoreIndex(old) {
		t.Error("a restore adopts a link table saved under the earlier magic")
	}
}
