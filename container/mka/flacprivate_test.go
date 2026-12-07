package mka

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// withFLACPrivate is file with its FLAC CodecPrivate replaced by priv and a
// Void filling what is left, the muxed one being the 42-byte marker form.
func withFLACPrivate(t testing.TB, file, priv []byte) []byte {
	t.Helper()
	head := []byte{0x63, 0xA2, 0x80 | 42, 'f', 'L', 'a', 'C'}
	at := bytes.Index(file, head)
	if at < 0 {
		t.Fatal("no FLAC CodecPrivate in the file")
	}
	el := append([]byte{0x63, 0xA2, 0x80 | byte(len(priv))}, priv...)
	left := 3 + 42 - len(el)
	if left != 0 && left < 2 {
		t.Fatalf("a CodecPrivate of %d bytes leaves %d, which no Void fills", len(priv), left)
	}
	if left > 0 {
		el = append(el, byte(idVoid), 0x80|byte(left-2))
		el = append(el, make([]byte, left-2)...)
	}
	out := append([]byte(nil), file...)
	copy(out[at:], el)
	return out
}

// TestFLACTrackReadsItsSTREAMINFO: a FLAC track takes its geometry from the
// STREAMINFO in its CodecPrivate over its Audio element, in the marker form
// whatever the marker's four bytes are and in the bare 34-byte form, as the
// tag library reads it, and in the forms it passes over that read before.
func TestFLACTrackReadsItsSTREAMINFO(t *testing.T) {
	file := muxFLACFrom(t, 0)
	canon := file[bytes.Index(file, []byte("fLaC")):][:42]
	notMarker := append([]byte("ABCD"), canon[4:]...)
	bare := canon[8:]
	// A STREAMINFO block header, no marker, the block (not last) and an empty
	// padding block behind it: the byte after the header is the minimum block
	// size's high byte, zero for a size under 256.
	blockNoMarker := func(minBlock uint16) []byte {
		body := append([]byte(nil), bare...)
		binary.BigEndian.PutUint16(body, minBlock)
		return append(append([]byte{0, 0, 0, 34}, body...), 0x81, 0, 0, 0)
	}
	disagree := func(b []byte) []byte {
		b = restated(t, b, idSamplingFreq, binary.BigEndian.AppendUint64(nil, math.Float64bits(96000)))
		return restated(t, b, idChannels, []byte{1})
	}
	for _, tc := range []struct {
		name string
		file []byte
	}{
		{"as muxed", file},
		{"marker bytes not fLaC", withFLACPrivate(t, file, notMarker)},
		{"bare", withFLACPrivate(t, file, bare)},
		{"bare, Audio element disagrees", disagree(withFLACPrivate(t, file, bare))},
		{"marker not fLaC, Audio element disagrees", disagree(withFLACPrivate(t, file, notMarker))},
		{"block with no marker, minimum block size 192", withFLACPrivate(t, file, blockNoMarker(192))},
		{"block with no marker, minimum block size 4096", withFLACPrivate(t, file, blockNoMarker(4096))},
		{"marker with a bare body", withFLACPrivate(t, file, append([]byte("fLaC"), bare...))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewDemuxer(container.BytesSource(tc.file), nil)
			if err != nil {
				t.Fatal(err)
			}
			if f := d.Tracks()[0].Fmt; f.Rate != 44100 || f.Channels != 2 || f.BitDepth != 16 {
				t.Errorf("track reads %d Hz %d ch %d bit, want 44100 2 16 from the STREAMINFO", f.Rate, f.Channels, f.BitDepth)
			}
		})
	}
	// Thirty-four bytes opening with the marker are a cut-short second form.
	if _, err := NewDemuxer(container.BytesSource(withFLACPrivate(t, file, canon[:34])), nil); err == nil {
		t.Error("a marker cut short opened")
	}
}
