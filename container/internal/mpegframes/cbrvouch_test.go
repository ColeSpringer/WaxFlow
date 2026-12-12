package mpegframes

import (
	"encoding/binary"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
)

// noTrimCopy is a 128 kbit/s 44.1 kHz stream of n audio frames, padded as an
// encoder holds its bit rate, behind a metadata frame with no extension that
// counts them and states the whole stream's bytes, its own among them: the
// frame mpa's muxer writes for a copy whose source states no trim. counted is
// the frame count it states.
func noTrimCopy(n int, counted uint32) []byte {
	data := xingFrame(counted, false, 0, 0)
	for i := range n {
		f := oneFrame()
		if k := int64(i); (k+1)*144*128000/44100-k*144*128000/44100 == frameLen+1 {
			f[2] |= 0x02
			f = append(f, 0)
		}
		data = append(data, f...)
	}
	binary.BigEndian.PutUint32(data[4+sideInfo+4:], 3) // frames and bytes
	binary.BigEndian.PutUint32(data[4+sideInfo+12:], uint32(len(data)))
	return data
}

// TestCountsThatHoldAtTheBitRateStand: a metadata frame with no extension
// states counts nothing vouches for, except where they hold at the stream's
// one bit rate: its byte count is that many frames and its own. A copy of a
// stream that states no trim carries such a frame, its counts right, and opens
// with its length; a cut is then a shortfall against them. The same frame
// counting itself, as GStreamer's xingmux does, misses by a whole frame and
// stays no claim.
func TestCountsThatHoldAtTheBitRateStand(t *testing.T) {
	const n = 2000
	t.Run("a copy's counts", func(t *testing.T) {
		var o walkOpts
		w, _ := beginBare(t, noTrimCopy(n, n), &o)
		if st := w.Stated(); st.Samples != n*frameSPF {
			t.Errorf("the open states %d samples, want %d", st.Samples, n*frameSPF)
		}
		if tr := settled(t, w); tr.Samples != n*frameSPF || len(o.msgs) != 0 || w.Truncated() != 0 {
			t.Errorf("a walk settled %d samples, warnings %v, %d truncated; want %d and nothing",
				tr.Samples, o.msgs, w.Truncated(), n*frameSPF)
		}
	})
	t.Run("counting its own frame", func(t *testing.T) {
		var o walkOpts
		w, _ := beginBare(t, noTrimCopy(n, n+1), &o)
		if st := w.Stated(); st.Samples >= 0 {
			t.Errorf("the open states %d samples, want no length", st.Samples)
		}
		if tr := settled(t, w); tr.Samples != n*frameSPF || len(o.msgs) != 0 {
			t.Errorf("a walk settled %d samples, warnings %v; want %d and nothing", tr.Samples, o.msgs, n*frameSPF)
		}
	})
	t.Run("a copy cut on a frame", func(t *testing.T) {
		data := noTrimCopy(n, n)
		var o walkOpts
		w, _ := beginBare(t, data[:len(data)-frameLen], &o)
		if tr := settled(t, w); tr.Samples != (n-1)*frameSPF || len(o.msgs) == 0 || w.Truncated() != frameSPF {
			t.Errorf("a walk settled %d samples, warnings %v, %d truncated; want %d, the shortfall and %d",
				tr.Samples, o.msgs, w.Truncated(), (n-1)*frameSPF, frameSPF)
		}
	})
}

// TestCountsHoldWithinThePaddingSlots pins the tolerance: a stream of one bit
// rate states a byte count within two bytes of its frames' share at that rate,
// and a whole frame off is no stream of that rate.
func TestCountsHoldWithinThePaddingSlots(t *testing.T) {
	h, err := mp3.ParseHeader(frameHeader)
	if err != nil {
		t.Fatal(err)
	}
	const frames = 100
	// 101 frames at 144*128000/44100 bytes each is 42213.88.
	for _, tc := range []struct {
		name  string
		tag   VBRInfo
		holds bool
	}{
		{"at the rate", VBRInfo{Frames: frames, Bytes: 42214, Delay: -1}, true},
		{"two bytes over", VBRInfo{Frames: frames, Bytes: 42215, Delay: -1}, true},
		{"two bytes under", VBRInfo{Frames: frames, Bytes: 42212, Delay: -1}, true},
		{"three bytes under", VBRInfo{Frames: frames, Bytes: 42210, Delay: -1}, false},
		{"its own frame counted", VBRInfo{Frames: frames + 1, Bytes: 42214, Delay: -1}, false},
		{"no byte count", VBRInfo{Frames: frames, Delay: -1}, false},
		{"an extension", VBRInfo{Frames: frames, Bytes: 42214, Delay: 576}, false},
	} {
		if got := countsHold(h, tc.tag); got != tc.holds {
			t.Errorf("%s: holds %v, want %v", tc.name, got, tc.holds)
		}
	}
	free := h
	free.Bitrate = 0
	if countsHold(free, VBRInfo{Frames: frames, Bytes: 42214, Delay: -1}) {
		t.Error("a free-format frame's counts hold, with no bit rate to hold them to")
	}
}
