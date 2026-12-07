package ogg

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// sniffPage builds one Ogg page of serial and flags holding body, its checksum
// right.
func sniffPage(serial uint32, flags byte, seq uint32, body []byte) []byte {
	var lacing []byte
	for n := len(body); ; n -= 255 {
		if n < 255 {
			lacing = append(lacing, byte(n))
			break
		}
		lacing = append(lacing, 255)
	}
	p := slices.Concat([]byte("OggS\x00"), []byte{flags}, make([]byte, 8),
		binary.LittleEndian.AppendUint32(nil, serial), binary.LittleEndian.AppendUint32(nil, seq),
		make([]byte, 4), []byte{byte(len(lacing))}, lacing, body)
	binary.LittleEndian.PutUint32(p[22:], crc32(0, p))
	return p
}

// TestAStartBeginsAStreamOfANamedCodec: a page with a stream's beginning
// flag and a good checksum is a start only where its body begins a stream a
// codec this package names, so a page some other format carries, or one a
// tool wrote for its own data, does not stand in for the stream behind it.
func TestAStartBeginsAStreamOfANamedCodec(t *testing.T) {
	vorbis, err := os.ReadFile(filepath.Join("testdata", "golden-vorbis.ogg"))
	if err != nil {
		t.Fatal(err)
	}
	unknown := sniffPage(7, flagBOS, 0, []byte("\x01not a codec any stream names"))
	if at, ok := FindStart(slices.Concat(unknown, vorbis)); !ok || at != len(unknown) {
		t.Errorf("FindStart = %d, %v; want the Vorbis stream at %d", at, ok, len(unknown))
	}
	skeleton := sniffPage(7, flagBOS, 0, []byte("fishead\x00 and the rest of it"))
	if at, ok := FindStart(slices.Concat(skeleton, vorbis)); !ok || at != 0 {
		t.Errorf("FindStart = %d, %v; want the Skeleton stream a multiplexed file opens with", at, ok)
	}
}

// TestAStartBehindABrokenFirstPage: the start behind a first page that does
// not open is the next stream's, where that page is no page of its own
// stream: one the next good page does not continue.
func TestAStartBehindABrokenFirstPage(t *testing.T) {
	vorbis, err := os.ReadFile(filepath.Join("testdata", "golden-vorbis.ogg"))
	if err != nil {
		t.Fatal(err)
	}
	first := headerLen + int(vorbis[26])
	for _, lace := range vorbis[headerLen:first] {
		first += int(lace)
	}
	broken := bytes.Clone(vorbis[:first])
	broken[len(broken)-1] ^= 0x55
	if at, ok := StartBehind(slices.Concat(broken, vorbis)); !ok || at != first {
		t.Errorf("behind a broken copy: StartBehind = %d, %v; want %d", at, ok, first)
	}
	// The stream's own first page broken, another stream behind it.
	other := sniffPage(9, flagBOS, 0, append([]byte("OpusHead\x01\x02"), make([]byte, 9)...))
	if at, ok := StartBehind(slices.Concat(broken, vorbis[first:], other)); ok {
		t.Errorf("behind the stream's own first page: StartBehind = %d, want none", at)
	}
	if _, ok := StartBehind(broken); ok {
		t.Error("StartBehind found a start in a lone page")
	}
}

// TestAStreamEndsAtItsLastPage: a stream ends inside a window that holds a
// page of its own flagged as its last whose checksum holds, whatever lies
// ahead of that page, a damaged page among it. Its last page cut short, or a
// last page of another stream, ends it not.
func TestAStreamEndsAtItsLastPage(t *testing.T) {
	vorbis, err := os.ReadFile(filepath.Join("testdata", "golden-vorbis.ogg"))
	if err != nil {
		t.Fatal(err)
	}
	last := bytes.LastIndex(vorbis, []byte("OggS"))
	damaged := bytes.Clone(vorbis)
	damaged[last/2] ^= 0x55
	if !Ends(vorbis) || !Ends(damaged) {
		t.Errorf("Ends = %v, and with a page damaged ahead of the last %v; want both", Ends(vorbis), Ends(damaged))
	}
	other := sniffPage(9, flagEOS, 1, []byte("the last page of another stream"))
	if Ends(vorbis[:len(vorbis)-1]) || Ends(slices.Concat(vorbis[:last], other)) {
		t.Error("a stream whose own last page is cut, or not there, ends")
	}
}
