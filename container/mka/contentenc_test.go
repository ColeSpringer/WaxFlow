package mka

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// encoding builds one ContentEncoding. algo < 0 leaves ContentCompression
// out; scope < 0 leaves the scope to its default.
func encoding(scope, algo int, settings []byte, encrypted bool) []byte {
	var body []byte
	if scope >= 0 {
		body = appendUint(body, idContentEncodingScp, uint64(scope))
	}
	if encrypted {
		body = appendUint(body, idContentEncodingType, 1)
		body = appendElement(body, idContentEncryption, nil)
	}
	if algo >= 0 {
		comp := appendUint(nil, idContentCompAlgo, uint64(algo))
		comp = appendElement(comp, idContentCompSettings, settings)
		body = appendElement(body, idContentCompression, comp)
	}
	return appendElement(nil, idContentEncoding, body)
}

// TestContentEncodings: header removal puts its bytes back on the frames
// and CodecPrivate its scope names; every other encoding is refused by name.
func TestContentEncodings(t *testing.T) {
	cells := []struct {
		name        string
		encs        [][]byte
		frame, priv []byte
		refuse      string
	}{
		{name: "mkvmerge 5 MP3", encs: [][]byte{encoding(-1, 3, []byte{0xFF}, false)}, frame: []byte{0xFF}},
		{name: "private only", encs: [][]byte{encoding(2, 3, []byte{1, 2}, false)}, priv: []byte{1, 2}},
		{name: "both", encs: [][]byte{encoding(3, 3, []byte{9}, false)}, frame: []byte{9}, priv: []byte{9}},
		{name: "zlib", encs: [][]byte{encoding(1, 0, nil, false)}, refuse: "zlib"},
		{name: "bzlib", encs: [][]byte{encoding(1, 1, nil, false)}, refuse: "bzlib"},
		{name: "lzo", encs: [][]byte{encoding(1, 2, nil, false)}, refuse: "lzo"},
		{name: "unstated", encs: [][]byte{encoding(1, -1, nil, false)}, refuse: "unstated"},
		{name: "encrypted", encs: [][]byte{encoding(1, -1, nil, true)}, refuse: "encrypted"},
		{name: "long prefix", encs: [][]byte{encoding(1, 3, make([]byte, maxStrippedHeader+1), false)}, refuse: "more than"},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			frame, priv, err := parseContentEncodings(bytes.Join(c.encs, nil))
			if c.refuse != "" {
				if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), c.refuse) {
					t.Fatalf("err %v, want an unsupported-format refusal naming %q", err, c.refuse)
				}
				return
			}
			if err != nil || !bytes.Equal(frame, c.frame) || !bytes.Equal(priv, c.priv) {
				t.Fatalf("frame % x priv % x err %v, want % x and % x", frame, priv, err, c.frame, c.priv)
			}
		})
	}
}

// TestContentEncodingsCapped: a TrackEntry of a million empty ContentEncoding
// elements is refused at the second, allocating about what the file holds
// rather than anything per element.
func TestContentEncodingsCapped(t *testing.T) {
	const n = 1 << 20
	encs := bytes.Repeat([]byte{0x62, 0x40, 0x80}, n)
	entry := appendUint(nil, idTrackNumber, 1)
	entry = appendUint(entry, idTrackType, trackTypeAudio)
	entry = appendString(entry, idCodecID, "A_MPEG/L3")
	entry = appendElement(entry, idContentEncodings, encs)
	seg := appendElement(nil, idTracks, appendElement(nil, idTrackEntry, entry))
	seg = appendElement(seg, idCluster, appendUint(nil, idTimestamp, 0))
	file := appendElement(nil, idEBML, appendString(nil, idDocType, "matroska"))
	file = appendElement(file, idSegment, seg)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := NewDemuxer(container.BytesSource(file), nil)
	runtime.ReadMemStats(&after)
	if waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !strings.Contains(err.Error(), "more than one content encoding") {
		t.Errorf("open: %v, want the content-encoding cap's refusal", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 4*uint64(len(file)) {
		t.Errorf("the open of %d bytes allocated %d", len(file), got)
	}
}
