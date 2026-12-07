package mp3_test

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
)

// freeRun is n free-format frames of unpadded length size: MPEG-1 Layer III,
// 44.1 kHz, mono, with silent side information, the frames listed in pads
// padded a byte.
func freeRun(n, size int, pads ...int) []byte {
	var b []byte
	for i := range n {
		f := make([]byte, size)
		copy(f, []byte{0xFF, 0xFB, 0x00, 0xC4})
		for _, p := range pads {
			if p == i {
				f[2] |= 2
				f = append(f, 0)
			}
		}
		b = append(b, f...)
	}
	return b
}

// setBits writes v into the n bits of b from bit at on, most significant
// first.
func setBits(b []byte, at, n int, v uint) {
	for i := range n {
		bit := byte(v>>(n-1-i)) & 1
		p := at + i
		b[p/8] = b[p/8]&^(0x80>>(p%8)) | bit<<(7-p%8)
	}
}

// crc16 is the frame CRC (polynomial 0x8005, from 0xFFFF) over the header's
// last two bytes and the side information behind the CRC.
func crc16(b []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, x := range b {
		crc ^= uint16(x) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// TestFreeLengthOfLAMEsFreeFormat: the length LAME 3.100's free-format files
// are written at, 653 and 326 bytes unpadded, is found from the head of each,
// the CRC of the protected one checking, whether or not the bytes run to the
// file's end; a frame in the middle of another is no stream's start.
func TestFreeLengthOfLAMEsFreeFormat(t *testing.T) {
	for name, want := range map[string]int{"freeformat.mp3": 653, "freeformat22.mp3": 326, "freeformat-crc.mp3": 653} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := mp3.FreeLength(raw, true); got != want {
			t.Errorf("%s: FreeLength = %d, want %d", name, got, want)
		}
		if got := mp3.FreeLength(raw[:4000], false); got != want {
			t.Errorf("%s: FreeLength of the first 4000 bytes = %d, want %d", name, got, want)
		}
		if got := mp3.FreeLength(raw[want/2:], true); got != 0 {
			t.Errorf("%s: FreeLength inside the first frame = %d, want none", name, got)
		}
	}
}

// TestFreeLengthIsTheShortestTheHeadersBearOut: the length is the distance to
// the next header of the stream where the headers behind keep it, the
// padding slot apart; a header a body spells halfway into a frame does not
// halve it, and one damaged header among the first five is read past.
func TestFreeLengthIsTheShortestTheHeadersBearOut(t *testing.T) {
	damaged := func(b []byte, at int) []byte {
		b = bytes.Clone(b)
		b[at] = 0
		return b
	}
	spelled := freeRun(6, 400)
	copy(spelled[200:], spelled[:4])
	for _, tc := range []struct {
		name string
		data []byte
		ends bool
		want int
	}{
		{"a run", freeRun(6, 400), false, 400},
		{"padded frames", freeRun(6, 400, 0, 1, 3), false, 400},
		{"a header a body spells", spelled, false, 400},
		{"a damaged second header", damaged(freeRun(6, 400), 400), false, 400},
		{"a damaged third header", damaged(freeRun(6, 400), 800), false, 400},
		{"a damaged fourth header", damaged(freeRun(6, 400), 1200), false, 400},
		{"two frames to the end", freeRun(2, 400), true, 400},
		{"two frames, the end past them", freeRun(2, 400), false, 0},
		{"the longest frame tried", freeRun(4, 2089), false, 2089},
		{"longer than 640 kbit/s", freeRun(4, 2090), false, 0},
	} {
		if got := mp3.FreeLength(tc.data, tc.ends); got != tc.want {
			t.Errorf("%s: FreeLength = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestFreeLengthRefusesWhatOpensNoStream: a frame opens a free-format stream
// only where its CRC checks, its side information keeps the standard's
// limits, it and the frames behind it hold the main data they state, and
// its frames are no shorter than the smallest compliant frame.
func TestFreeLengthRefusesWhatOpensNoStream(t *testing.T) {
	// MPEG-1 mono: the header, then main_data_begin (9 bits), private bits
	// (5) and scfsi (4) ahead of granule 0's part2_3_length and big_values.
	const granule = 32 + 9 + 5 + 4
	protected := freeRun(4, 400)
	for off := 0; off < len(protected); off += 400 {
		protected[off+1] = 0xFA
		binary.BigEndian.PutUint16(protected[off+4:], crc16(append(bytes.Clone(protected[off+2:off+4]), protected[off+6:off+6+17]...)))
	}
	badCRC := bytes.Clone(protected)
	badCRC[5] ^= 1
	bigValues := freeRun(4, 400)
	setBits(bigValues, granule+12, 9, 289)
	overflow := freeRun(4, 400)
	setBits(overflow, granule, 12, 8*(400-21)+1)
	short := bytes.Repeat(append([]byte{0xFF, 0xF3, 0x00, 0xC4}, make([]byte, 16)...), 6) // MPEG-2, 20 bytes
	sized := bytes.Repeat(append([]byte{0xFF, 0xFB, 0x90, 0xC4}, make([]byte, 413)...), 4)
	for _, tc := range []struct {
		name string
		data []byte
		want int
	}{
		{"a CRC that checks", protected, 400},
		{"a CRC that does not", badCRC, 0},
		{"big_values past 288", bigValues, 0},
		{"main data past the frame", overflow, 0},
		{"frames under 24 bytes", short, 0},
		{"a header that states its rate", sized, 0},
	} {
		if got := mp3.FreeLength(tc.data, false); got != tc.want {
			t.Errorf("%s: FreeLength = %d, want %d", tc.name, got, tc.want)
		}
	}
	if !mp3.OpensFree(protected) || mp3.OpensFree(badCRC) || mp3.OpensFree(sized) {
		t.Error("OpensFree does not hold the CRC and the free format")
	}
}
