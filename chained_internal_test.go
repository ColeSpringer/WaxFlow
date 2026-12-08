package waxflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/waxerr"
)

// TestTheCopyRungsDeclineAChainedTrack: a chained Ogg file's later links
// open with their own codec configuration, which no muxer carries, so the
// copy and cut rungs decline the track for the transcode rung, and a copy
// handed one anyway refuses at the first packet that carries one. The first
// link alone is the control: every rung takes it.
func TestTheCopyRungsDeclineAChainedTrack(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("container", "ogg", "testdata", "chained-opus.opus"))
	if err != nil {
		t.Fatal(err)
	}
	// The first link is the 4348 bytes in front of the second's first page.
	for _, c := range []struct {
		name    string
		raw     []byte
		chained bool
	}{{"the first link alone", raw[:4348], false}, {"the chain", raw, true}} {
		demux, info, err := format.OpenDemuxer(container.BytesSource(c.raw), "opus", nil)
		if err != nil {
			t.Fatal(err)
		}
		track := info.Default()
		if (track.Chained > 0) != c.chained {
			t.Fatalf("%s: the track chains %d links", c.name, track.Chained)
		}
		e := New()
		for _, cont := range []string{"", "mka", "webm"} {
			plan, err := e.PlanRemux(track, TranscodeOptions{Format: "opus", Container: cont})
			if err != nil || (plan == nil) != c.chained {
				t.Errorf("%s: PlanRemux to %q planned %v (%v)", c.name, cont, plan != nil, err)
			}
		}
		asked := false
		seg, err := e.PlanRemuxSegments(track, TranscodeOptions{Format: "opus"}, 4, func() (int, error) {
			asked = true
			return 960, nil
		})
		if err != nil || (seg == nil) != c.chained || c.chained && asked {
			t.Errorf("%s: PlanRemuxSegments planned %v, grid asked %v (%v)", c.name, seg != nil, asked, err)
		}
		_, _, err = CutTrack(track, TranscodeOptions{Format: "opus"}, []Span{{From: 0, To: 4800}}, 960)
		if c.chained && waxerr.CodeOf(err) != waxerr.CodeUnsupportedFormat || !c.chained && err != nil {
			t.Errorf("%s: CutTrack answered %v", c.name, err)
		}
		_, err = copyPackets(t.Context(), demux, track.ID, true, holeFill{}, func(container.Packet) error { return nil })
		if c.chained && waxerr.CodeOf(err) != waxerr.CodeInternal || !c.chained && err != nil {
			t.Errorf("%s: the copy answered %v", c.name, err)
		}
	}
}

// chainIndexCache keeps one sidecar.
type chainIndexCache struct {
	blob         []byte
	loads, saves int
}

func (c *chainIndexCache) Load(container.Source) []byte { c.loads++; return c.blob }
func (c *chainIndexCache) Save(_ container.Source, blob []byte) {
	c.saves++
	c.blob = blob
}
func (c *chainIndexCache) Drop(container.Source) { c.blob = nil }

// TestAChainedOggKeepsItsLinkTable: a chained Ogg file's link table is the
// index a walk builds, which the engine keeps beside the file, so the next
// open states the walked length at once and seeks without a walk.
func TestAChainedOggKeepsItsLinkTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("container", "ogg", "testdata", "chained-opus.opus"))
	if err != nil {
		t.Fatal(err)
	}
	cache := &chainIndexCache{}
	e := New(WithIndexCache(cache))
	first, err := e.OpenStream(container.BytesSource(raw), "opus")
	if err != nil {
		t.Fatal(err)
	}
	want, err := MeasureLength(t.Context(), first)
	first.Close()
	if err != nil {
		t.Fatal(err)
	}
	if cache.saves != 1 {
		t.Fatalf("saves = %d, want the walked link table saved", cache.saves)
	}
	med, err := e.OpenStream(container.BytesSource(raw), "opus")
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if tr := med.Info().Default(); !format.MediaWalked(med) || !tr.SamplesExact || tr.Samples != want.Samples || tr.Chained != 1 {
		t.Errorf("a warm open reports %d (exact %v, walked %v, %d chained), the walk %d",
			tr.Samples, tr.SamplesExact, format.MediaWalked(med), tr.Chained, want.Samples)
	}
}
