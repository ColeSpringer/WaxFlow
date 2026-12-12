//go:build !wmavoicetablesgen

package wmavoice_test

import (
	"math"
	"path/filepath"
	"runtime"
	"testing"
)

// TestALastPacketOfCountZeroFinishesTheCarry: Windows' encoder ends a file at
// 16 kHz 16 kbit/s and 22.05 kHz 20 kbit/s with a packet whose superframe
// count is 0. Its spillover bits finish the superframe the packet before
// carried and it starts none. ffmpeg and Windows decode both files to the
// source length; refused, the decode lost that superframe and ended in an
// error.
func TestALastPacketOfCountZeroFinishesTheCarry(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	for _, tc := range []struct {
		name string
		want int
	}{
		{"sine-16000-16k.wma", 48000},
		{"sine-22050-20k.wma", 66150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			track, pkts := demux(t, filepath.Join(filepath.Dir(file), "testdata", "countzero", tc.name))
			// The superframe count is the 6 bits after the sequence number
			// and the residual LSP flag.
			last := pkts[len(pkts)-1]
			if n := (int(last[0])<<8 | int(last[1])) >> 5 & 0x3f; n != 0 {
				t.Fatalf("the last packet's superframe count is %d; the fixture no longer has the shape", n)
			}
			got := decodeAll(t, track, pkts)
			if len(got) != tc.want {
				t.Fatalf("%d samples, want the source's %d", len(got), tc.want)
			}
			// The superframe the last packet finishes is the sine, not silence.
			var sum float64
			for _, v := range got[len(got)-480:] {
				sum += float64(v) * float64(v)
			}
			if rms := math.Sqrt(sum / 480); rms < 0.02 {
				t.Errorf("the last superframe has an RMS of %.3f; the sine is near 0.044", rms)
			}
		})
	}
}

// TestACountOfZero: a count of 0 decodes the carry it finishes and starts
// none, so the padding behind it is never read as a superframe. With no carry
// it decodes nothing.
func TestACountOfZero(t *testing.T) {
	s := newStream(t, 16000, 450, 0x0b1991a7, defaultClasses())
	for _, tc := range []struct {
		name string
		pkts [][]byte
		want int
	}{
		{"after a carry", [][]byte{s.packet(0, 1), s.packet(0, 0)}, 480},
		{"after a packet of several", [][]byte{s.packet(0, 3), s.packet(0, 0)}, 3 * 480},
		{"with no carry", [][]byte{s.packet(0, 0)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := s.decoder(t)
			defer dec.Release()
			got, err := decodeStream(t, dec, tc.pkts...)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Errorf("%d samples, want %d", len(got), tc.want)
			}
		})
	}
}
