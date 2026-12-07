package ogg

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// readsAs is what every path makes of raw: the open's length, each packet a
// read delivers, where seeks land and what they read next, and the measure.
func readsAs(t *testing.T, raw []byte) string {
	t.Helper()
	d, err := NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		return "refused: " + err.Error()
	}
	var b strings.Builder
	samples := d.Tracks()[0].Samples
	fmt.Fprintf(&b, "samples %d\n", samples)
	pkts, end := readEvery(d)
	for _, p := range pkts {
		fmt.Fprintf(&b, "packet %d+%d lost %d %08x\n", p.PTS, p.Dur, p.Lost, crc32(0, p.Data))
	}
	fmt.Fprintf(&b, "end %v\n", end)
	for _, target := range []int64{0, samples / 2, max(samples-1, 0)} {
		d, _ := NewDemuxer(container.BytesSource(raw), nil)
		landed, err := d.SeekSample(context.Background(), 0, target)
		var p container.Packet
		if err == nil {
			err = d.ReadPacket(&p)
		}
		fmt.Fprintf(&b, "seek %d landed %d, then %d+%d %v\n", target, landed, p.PTS, p.Dur, err)
	}
	n, err := d.MeasureSamples(context.Background(), 0)
	fmt.Fprintf(&b, "measure %d %v\n", n, err)
	return b.String()
}

// TestDamageAmongTheFirstPagesReadsAsWithout: the first pages of the streams
// that begin together lie in front of every other page (RFC 3533 section 4).
// Bytes shaped as a page whose checksum fails, among them, leave every path
// reading as it does without them, with a warning Strict refuses on: a first
// page behind them begins a stream beside the one read, a copy of the read
// stream's own included, wherever among the first pages they lie, even in
// front of the read stream's own. A first page met behind any other page
// begins a chained stream and ends the read, as it does there without the
// damage.
func TestDamageAmongTheFirstPagesReadsAsWithout(t *testing.T) {
	skeleton := buildPage(flagBOS, 0, 0x5E1, 0, append([]byte("fishead\x00"), make([]byte, 56)...))
	theora := buildPage(flagBOS, 0, 0x7E0, 0, append([]byte("\x80theora"), make([]byte, 34)...))
	beside := buildPage(flagBOS, 0, 0xB0B, 0, muxOpusHead(312))
	besideData := buildPage(0, 0, 0xB0B, 1, []byte("not ours"))
	other := buildPage(flagBOS, 0, 0xC0C, 0, flacBOSPacket())
	for _, name := range []string{"golden-flac.oga", "golden-vorbis.ogg", "golden-opus.opus"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		at := pageStarts(t, raw)
		first, header, rest, audio := raw[:at[1]], raw[at[1]:at[2]], raw[at[1]:], raw[at[2]:]
		// A copy of the page behind the first, its checksum failing.
		bad := bytes.Clone(header)
		bad[22] ^= 0x33
		whole := readsAs(t, raw)
		for _, l := range []struct {
			name  string
			pages [][]byte
			at    int  // where the bad page goes
			chain bool // the read ends at a chained stream's first page
		}{
			{"another stream's first page behind", [][]byte{first, beside, rest}, 1, false},
			{"between two other streams' first pages", [][]byte{first, beside, other, rest}, 2, false},
			{"two other streams' first pages behind", [][]byte{first, beside, other, rest}, 1, false},
			{"another stream's first page and its next behind", [][]byte{first, beside, besideData, rest}, 1, false},
			{"a copy of the stream's own first page behind", [][]byte{first, first, rest}, 1, false},
			{"behind a first page of a stream not read", [][]byte{skeleton, first, beside, rest}, 2, false},
			{"in front of the read stream's first page", [][]byte{skeleton, theora, first, beside, rest}, 1, false},
			{"in front of a header page and a chained stream", [][]byte{first, header, beside, audio}, 1, true},
			{"in front of another stream's pages and a chained stream", [][]byte{first, beside, besideData, other, rest}, 1, true},
		} {
			name := fmt.Sprintf("%s, %s", name, l.name)
			clean := slices.Concat(l.pages...)
			damaged := slices.Concat(slices.Concat(l.pages[:l.at]...), bad, slices.Concat(l.pages[l.at:]...))
			want, got := readsAs(t, clean), readsAs(t, damaged)
			if got != want {
				t.Errorf("%s: damaged, every path read\n%s\nwithout the damage\n%s", name, got, want)
			}
			if !l.chain && want != whole {
				t.Errorf("%s: without the damage, every path read\n%s\nthe file alone\n%s", name, want, whole)
			}
			d, err := NewDemuxer(container.BytesSource(damaged), nil)
			if err != nil {
				continue // refused as it is without the damage
			}
			pkts, _ := readEvery(d)
			ws := d.Warnings()
			if l.chain && (len(pkts) != 0 || !slices.ContainsFunc(ws, func(w container.Warning) bool {
				return w.Kind == container.Note && w.Msg == "chained stream ignored"
			})) {
				t.Errorf("%s: %d packets with %v, want none, ended at a chained stream", name, len(pkts), ws)
			}
			badAt := int64(len(slices.Concat(l.pages[:l.at]...)))
			if !slices.ContainsFunc(ws, func(w container.Warning) bool {
				return w.Kind == container.Damage && w.Offset == badAt && w.Msg == "damaged page, resyncing"
			}) {
				t.Errorf("%s: warnings %v, want the damaged page named at %d", name, ws, badAt)
			}
			if _, err := NewDemuxer(container.BytesSource(damaged), &container.DemuxerOptions{Strict: true}); err == nil {
				t.Errorf("%s: Strict opened it", name)
			}
		}
	}
}
