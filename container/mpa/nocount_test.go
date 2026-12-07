package mpa_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
)

// withoutCounts is raw with flags cleared from its metadata frame and the
// fields they flag taken out, the frame's length kept.
func withoutCounts(t *testing.T, raw []byte, flags uint32) []byte {
	t.Helper()
	at := bytes.Index(raw[:200], []byte("Xing"))
	if at < 0 {
		at = bytes.Index(raw[:200], []byte("Info"))
	}
	if at < 0 {
		t.Fatal("no metadata frame")
	}
	have := binary.BigEndian.Uint32(raw[at+4:])
	size := frameOffsets(t, raw)[1]
	frame := slices.Clone(raw[:size])
	binary.BigEndian.PutUint32(frame[at+4:], have&^flags)
	// The frame count comes first and the byte count behind it, each where
	// it is flagged.
	head, fields := frame[:at+8], frame[at+8:]
	var kept []byte
	for _, f := range []uint32{1, 2} {
		if have&f == 0 {
			continue
		}
		if flags&f == 0 {
			kept = append(kept, fields[:4]...)
		}
		fields = fields[4:]
	}
	cut := len(frame) - len(head) - len(kept) - len(fields)
	return slices.Concat(head, kept, fields, make([]byte, cut), raw[size:])
}

// TestAHeaderWithNoFrameCountKeepsItsTrims: a metadata frame that states no
// frame count, or neither count, still states the stream's trims, and a read
// takes them as it does from a whole header: the same samples, from the start
// and behind a seek near either end. Nothing states the length, so the open
// states none and a walk counts it, exact.
func TestAHeaderWithNoFrameCountKeepsItsTrims(t *testing.T) {
	raw := mp3Fixture(t, "sine-vbr.mp3")
	want := decodeFrom(t, raw, 0)
	const delay, padding = 1105, 1037
	for name, flags := range map[string]uint32{"no frame count": 1, "neither count": 3} {
		t.Run(name, func(t *testing.T) {
			bare := withoutCounts(t, raw, flags)
			if len(bare) != len(raw) {
				t.Fatalf("the edit moved the frames: %d bytes, want %d", len(bare), len(raw))
			}
			d, err := mpaOpen(bare, false)
			if err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Samples != -1 || tr.Delay != delay || tr.Padding != padding {
				t.Errorf("the open states %d samples, trims %d/%d; want no length and %d/%d", tr.Samples, tr.Delay, tr.Padding, delay, padding)
			}
			track, ws, err := walked(t, bare, true)
			if err != nil || track.Samples != int64(len(want)) || !track.SamplesExact || track.Padding != padding || len(ws) != 0 {
				t.Errorf("a strict walk = %v, %d samples (exact %v), padding %d, findings %v; want %d, %d and none",
					err, track.Samples, track.SamplesExact, track.Padding, ws, len(want), padding)
			}
			if got := decodeFrom(t, bare, 0); !slices.Equal(got, want) {
				t.Fatalf("a read delivered %d samples, not the %d the whole header gives", len(got), len(want))
			}
			for _, from := range []int64{100, int64(len(want)) - 1500, int64(len(want)) - 1} {
				if !slices.Equal(decodeFrom(t, bare, from), want[from:]) {
					t.Errorf("a read behind a seek to %d differs from the whole header's", from)
				}
			}
		})
	}
}
