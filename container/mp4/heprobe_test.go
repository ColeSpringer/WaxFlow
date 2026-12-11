package mp4

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// TestImplicitHEIsReadFromConfigs: which configs leave HE-AAC to the access
// units. One that states SBR or PS absent in its sync extension is taken at
// its word, as ffmpeg takes it.
func TestImplicitHEIsReadFromConfigs(t *testing.T) {
	for _, tc := range []struct {
		name, asc string
		want      bool
	}{
		{"AAC-LC 24 kHz mono", "1308", true},
		{"AAC-LC 22.05 kHz stereo", "1390", true},
		{"AAC-LC 44.1 kHz stereo", "1210", false},
		{"AAC-LC 22.05 kHz, 960-sample frames", "1394", false},
		{"SBR stated absent", "130856e500", false},
		{"SBR stated absent, as MP4Box -add :ps writes it", "130856e55488", false},
		{"SBR stated, PS not", "130856e598", true},
		{"SBR stated, PS stated absent", "130856e59d4800", false},
		{"SBR and PS stated", "130856e59d4880", false},
		{"hierarchical SBR over a mono core", "2b098800", true},
	} {
		asc, err := hex.DecodeString(tc.asc)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := aac.ParseASC(asc)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := implicitHE(cfg); got != tc.want {
			t.Errorf("%s: implicitHE = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestImplicitHEProbeIsBounded: what the probe of a config that leaves HE-AAC
// implicit costs the open. A plain AAC-LC stream is settled by its first unit
// and an HE one by the first units, read in at most two reads; a table of
// units larger than any AAC unit reads no more than the cap, and one unit past
// the cap reads nothing.
func TestImplicitHEProbeIsBounded(t *testing.T) {
	asc := []byte{0x13, 0x90} // AAC-LC, 22050 Hz stereo
	cfg, err := aac.ParseASC(asc)
	if err != nil {
		t.Fatal(err)
	}
	f, err := cfg.Format()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := aacSampleEntry(container.Track{Codec: codec.AACLC, CodecConfig: asc, Fmt: f})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		unit, frames int
		most         int64
	}{
		{"one unit past the cap", heProbeBytes + 1, 3, 0},
		{"units under the cap", 4000, 64, heProbeBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := movie{entry: entry, unitBytes: tc.unit, frames: tc.frames, timescale: 22050, sttsDelta: 1024}.build()
			payloadAt := int64(len(raw) - tc.unit*tc.frames)
			src := &testutil.CountingSource{Src: container.BytesSource(raw), Log: true}
			d, err := NewDemuxer(src, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Codec != codec.AACLC || tr.Fmt.Rate != 22050 {
				t.Errorf("opened as %s at %d Hz, want aac-lc at 22050", tr.Codec, tr.Fmt.Rate)
			}
			if read := readPast(src, payloadAt); read > tc.most {
				t.Errorf("the open read %d bytes of payload, want at most %d", read, tc.most)
			}
		})
	}
	t.Run("an HE stream", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "he2-mp4box.m4a"))
		if err != nil {
			t.Fatal(err)
		}
		d, err := NewDemuxer(container.BytesSource(raw), nil)
		if err != nil {
			t.Fatal(err)
		}
		st := d.sel.st
		src := &testutil.CountingSource{Src: container.BytesSource(raw), Log: true}
		if _, err := NewDemuxer(src, nil); err != nil {
			t.Fatal(err)
		}
		var reads int
		for _, s := range src.Spans {
			if s[1] > st.offsets[0] {
				reads++
			}
		}
		last := min(st.total, heProbeUnits) - 1
		if read := readPast(src, st.offsets[0]); read > st.offsets[last]+int64(st.sizes[last])-st.offsets[0] || reads > 2 {
			t.Errorf("the open read %d bytes of payload in %d reads, want the first %d units in two", read, reads, last+1)
		}
	})
}

// readPast is how many bytes src served at or past off.
func readPast(src *testutil.CountingSource, off int64) int64 {
	var n int64
	for _, s := range src.Spans {
		n += max(s[1]-max(s[0], off), 0)
	}
	return n
}

// TestCutMoovReadsWhatIsThere: a moov the source ends inside is read for the
// bytes that are there and no more, however large it says it is, and one
// past the moov cap is refused unread.
func TestCutMoovReadsWhatIsThere(t *testing.T) {
	whole := fxMovie{frames: 1000}.build()
	moovAt := bytes.Index(whole, []byte("moov")) - 4
	for _, tc := range []struct {
		name string
		size uint32
	}{
		{"a little past the end", uint32(len(whole)) + 100},
		{"past the cap", maxMoovBytes + 16},
		{"the largest a size states", 0xFFFFFFFF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append([]byte(nil), whole...)
			copy(raw[moovAt:], u32(tc.size))
			src := &testutil.CountingSource{Src: container.BytesSource(raw)}
			_, err := NewDemuxer(src, nil)
			if !errors.Is(err, waxerr.ErrMalformedInput) && err != nil {
				t.Fatalf("open: %v", err)
			}
			if src.Bytes > 2*int64(len(raw)) {
				t.Errorf("the open read %d bytes of a %d-byte file", src.Bytes, len(raw))
			}
		})
	}
}

// TestWholeBoxesKeepsOnlyWholeBoxes: a moov cut at any byte comes back as
// boxes that each lie whole in what is returned, so the parse that follows
// never meets a box that runs past its parent.
func TestWholeBoxesKeepsOnlyWholeBoxes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "cover-fdkaac.m4a"))
	if err != nil {
		t.Fatal(err)
	}
	moov := findBoxForTest(t, raw, "moov")
	var check func(body []byte, depth int)
	check = func(body []byte, depth int) {
		if err := walkBoxes(body, func(typ string, p []byte) error {
			switch typ {
			case "trak", "udta", "ilst":
				check(p, depth+1)
			case "meta":
				if len(p) >= 4 {
					check(p[4:], depth+1)
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("depth %d: %v", depth, err)
		}
	}
	for cut := range len(moov) {
		b := append([]byte(nil), moov[:cut]...)
		check(b[:wholeBoxes(b, 0)], 0)
	}

	// A chain of udta boxes nested past the depth cap, cut at its end, is
	// trimmed where it lies, with nothing allocated or copied per level.
	var chain []byte
	for range 2 * maxDepth {
		chain = makeBox("udta", chain)
	}
	chain = chain[:len(chain)-1]
	if allocs := testing.AllocsPerRun(10, func() { wholeBoxes(chain, 0) }); allocs != 0 {
		t.Errorf("trimming a nested chain allocated %v times, want none", allocs)
	}
}
