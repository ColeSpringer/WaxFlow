package mka

import (
	"context"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// TestHeaderRemovalProbesAndCounts: on mkvmerge 5's header-stripped MP3 the
// open's first-frame probe sees a whole frame header, and the walk counts
// each frame's bytes with its stripped byte back, which is what mp3Backoff
// weighs main data by.
func TestHeaderRemovalProbesAndCounts(t *testing.T) {
	raw := fixture(t, "headerstrip-mp3.mka")
	d, err := NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	head, _, ok := d.firstFrameHead(d.sel)
	if !ok || head[0] != 0xFF || head[1]&0xE0 != 0xE0 {
		t.Errorf("first frame head % x (%v), want an MP3 frame sync", head, ok)
	}

	var delivered int64
	for {
		var pkt container.Packet
		if err := d.ReadPacket(&pkt); err != nil {
			break
		}
		delivered += int64(len(pkt.Data))
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.walkBytes != delivered {
		t.Errorf("the walk counted %d frame bytes, the packets hold %d", d.walkBytes, delivered)
	}
}
