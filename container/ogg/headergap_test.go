package ogg

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

// readEvery reads every packet d delivers, its data copied, and the end.
func readEvery(d *Demuxer) ([]container.Packet, error) {
	var pkts []container.Packet
	for {
		var pkt container.Packet
		if err := d.ReadPacket(&pkt); err != nil {
			return pkts, err
		}
		pkt.Data = bytes.Clone(pkt.Data)
		pkts = append(pkts, pkt)
	}
}

// TestBytesShapedAsAPageAmongTheHeaderPagesAreResynced: behind the stream's
// first page, bytes shaped as a page whose checksum fails, of the stream's
// serial, another's, or flagged as a beginning, are passed over as a packet
// read passes over a damaged page: the stream reads as it does without them,
// with a warning Strict refuses on.
func TestBytesShapedAsAPageAmongTheHeaderPagesAreResynced(t *testing.T) {
	for _, name := range []string{"golden-vorbis.ogg", "golden-opus.opus", "golden-flac.oga"} {
		clean, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		first := headerLen + int(clean[26])
		for _, n := range clean[headerLen:first] {
			first += int(n)
		}
		second := clean[first:]
		end := headerLen + int(second[26])
		for _, n := range second[headerLen:end] {
			end += int(n)
		}
		page := second[:end]
		want, err := NewDemuxer(container.BytesSource(clean), nil)
		if err != nil {
			t.Fatal(err)
		}
		wantPkts, wantEnd := readEvery(want)
		for _, shape := range []struct {
			name string
			bad  func([]byte) []byte
		}{
			{"its own serial", func(p []byte) []byte { return p }},
			{"another serial", func(p []byte) []byte { p[14] ^= 1; return p }},
			{"a beginning", func(p []byte) []byte { p[5] |= flagBOS; return p }},
		} {
			bad := shape.bad(bytes.Clone(page))
			binary.LittleEndian.PutUint32(bad[22:], binary.LittleEndian.Uint32(bad[22:])^0x33)
			raw := slices.Concat(clean[:first], bad, clean[first:])
			d, err := NewDemuxer(container.BytesSource(raw), nil)
			if err != nil {
				t.Errorf("%s, %s: the open refused: %v", name, shape.name, err)
				continue
			}
			pkts, end := readEvery(d)
			same := len(pkts) == len(wantPkts) && end == wantEnd && end == io.EOF
			for i := 0; same && i < len(pkts); i++ {
				a, b := pkts[i], wantPkts[i]
				same = a.PTS == b.PTS && a.Dur == b.Dur && a.Lost == b.Lost && bytes.Equal(a.Data, b.Data)
			}
			if !same || d.Tracks()[0].Samples != want.Tracks()[0].Samples {
				t.Errorf("%s, %s: the read gave %d packets ending %v over %d samples, the clean file %d ending %v over %d",
					name, shape.name, len(pkts), end, d.Tracks()[0].Samples, len(wantPkts), wantEnd, want.Tracks()[0].Samples)
			}
			if ws := d.Warnings(); !slices.ContainsFunc(ws, func(w container.Warning) bool {
				return w.Offset == int64(first) && strings.Contains(w.Msg, "damaged page, resyncing")
			}) {
				t.Errorf("%s, %s: warnings %v, want the damaged page named at %d", name, shape.name, ws, first)
			}
			if _, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil {
				t.Errorf("%s, %s: Strict opened it", name, shape.name)
			}
		}
	}
}

// withPaddingPage is a FLAC stream whose one header page behind the first is
// followed by a page holding a PADDING block, the first page's header count
// raised to match and the pages behind renumbered.
func withPaddingPage(t *testing.T, clean []byte) []byte {
	t.Helper()
	at := pageStarts(t, clean)
	bos, comment := bytes.Clone(clean[:at[1]]), bytes.Clone(clean[at[1]:at[2]])
	id := headerLen + int(bos[26]) // 0x7F "FLAC", the version, the header count
	binary.BigEndian.PutUint16(bos[id+7:], binary.BigEndian.Uint16(bos[id+7:])+1)
	comment[headerLen+int(comment[26])] &^= 0x80 // no longer the last block
	serial, seq := binary.LittleEndian.Uint32(comment[14:]), binary.LittleEndian.Uint32(comment[18:])
	out := slices.Concat(resealed(bos), resealed(comment),
		buildPage(0, 0, serial, seq+1, append([]byte{0x81, 0, 0, 16}, make([]byte, 16)...)))
	for i := 2; i+1 < len(at); i++ {
		page := bytes.Clone(clean[at[i]:at[i+1]])
		binary.LittleEndian.PutUint32(page[18:], seq+uint32(i))
		out = append(out, resealed(page)...)
	}
	return out
}

// resealed is page p with its checksum set.
func resealed(p []byte) []byte {
	clear(p[22:26])
	binary.LittleEndian.PutUint32(p[22:], crc32(0, p))
	return p
}

// headerPage is a header page's lacing and body.
type headerPage struct{ lacing, body []byte }

// relaid is a FLAC stream with its header pages replaced by heads, a page
// whose last lacing value is 255 continued on the next, its first page
// counting count headers and the pages behind renumbered.
func relaid(t *testing.T, clean []byte, count uint16, heads ...headerPage) []byte {
	t.Helper()
	at := pageStarts(t, clean)
	bos := bytes.Clone(clean[:at[1]])
	binary.BigEndian.PutUint16(bos[headerLen+int(bos[26])+7:], count)
	serial, seq := binary.LittleEndian.Uint32(bos[14:]), binary.LittleEndian.Uint32(bos[18:])
	out, flags := resealed(bos), byte(0)
	for _, h := range heads {
		seq++
		out = append(out, buildPageRaw(flags, 0, serial, seq, h.lacing, h.body)...)
		flags = 0
		if h.lacing[len(h.lacing)-1] == 255 {
			flags = flagContinued
		}
	}
	for i := 2; i+1 < len(at); i++ {
		seq++
		page := bytes.Clone(clean[at[i]:at[i+1]])
		binary.LittleEndian.PutUint32(page[18:], seq)
		out = append(out, resealed(page)...)
	}
	return out
}

// headerLayouts are clean relaid as two headers sharing a page, and as one
// header spread over two pages behind the comment page.
func headerLayouts(t *testing.T, clean []byte) (shared, spread []byte) {
	t.Helper()
	comment := commentPacket()
	comment[0] &^= 0x80 // no longer the last block
	padding := func(n int) []byte {
		return append([]byte{0x81, byte(n >> 16), byte(n >> 8), byte(n)}, make([]byte, n)...)
	}
	small, big := padding(16), padding(600)
	shared = relaid(t, clean, 2, headerPage{[]byte{byte(len(comment)), byte(len(small))}, slices.Concat(comment, small)})
	spread = relaid(t, clean, 2, headerPage{[]byte{byte(len(comment))}, comment},
		headerPage{[]byte{255, 255}, big[:510]}, headerPage{[]byte{byte(len(big) - 510)}, big[510:]})
	return shared, spread
}

// TestAHeaderPageDamagedInPlaceIsPassedOver: a header page whose checksum
// fails, its own bytes damaged, is passed over. In FLAC the first frame
// behind it ends the headers, whichever header page it was, and the read
// gives every packet the clean file holds; Opus and Vorbis, which require
// the header the page held, are refused, naming it.
func TestAHeaderPageDamagedInPlaceIsPassedOver(t *testing.T) {
	type file struct {
		name    string
		raw     []byte
		headers int    // the header pages behind the first
		refused string // what a refusal names, "" for none
	}
	var files []file
	for _, tc := range []struct{ name, refused string }{
		{"golden-flac.oga", ""},
		{"ref-flac.oga", ""},
		{"golden-opus.opus", "not OpusTags"},
		{"golden-vorbis.ogg", "comment header"},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", tc.name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file{tc.name, raw, 1, tc.refused})
		if tc.refused == "" {
			files = append(files, file{tc.name + " with a padding page", withPaddingPage(t, raw), 2, ""})
		}
	}
	for _, f := range files {
		want, err := NewDemuxer(container.BytesSource(f.raw), nil)
		if err != nil {
			t.Fatal(err)
		}
		wantPkts, _ := readEvery(want)
		if ws := want.Warnings(); len(ws) != 0 {
			t.Fatalf("%s: the clean file warns %v", f.name, ws)
		}
		at := pageStarts(t, f.raw)
		for p := 1; p <= f.headers; p++ {
			for _, damage := range []struct {
				name string
				at   int
			}{
				{"checksum", at[p] + 22},
				{"body", at[p] + headerLen + int(f.raw[at[p]+26]) + 3},
			} {
				raw := bytes.Clone(f.raw)
				raw[damage.at] ^= 0x33
				name := fmt.Sprintf("%s, header page %d's %s damaged", f.name, p, damage.name)
				d, err := NewDemuxer(container.BytesSource(raw), nil)
				if f.refused != "" {
					if err == nil || !strings.Contains(err.Error(), f.refused) {
						t.Errorf("%s: the open answered %v, want it refused naming %q", name, err, f.refused)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: the open refused: %v", name, err)
					continue
				}
				pkts, end := readEvery(d)
				same := len(pkts) == len(wantPkts) && end == io.EOF
				for i := 0; same && i < len(pkts); i++ {
					a, b := pkts[i], wantPkts[i]
					same = a.PTS == b.PTS && a.Dur == b.Dur && a.Lost == b.Lost && bytes.Equal(a.Data, b.Data)
				}
				if !same || d.Tracks()[0].Samples != want.Tracks()[0].Samples {
					t.Errorf("%s: the read gave %d packets ending %v over %d samples, the clean file %d over %d",
						name, len(pkts), end, d.Tracks()[0].Samples, len(wantPkts), want.Tracks()[0].Samples)
				}
				if ws := d.Warnings(); len(ws) != 1 || ws[0].Offset != int64(at[p]) || !strings.Contains(ws[0].Msg, "damaged page, resyncing") {
					t.Errorf("%s: warnings %v, want the damaged page alone named at %d", name, ws, at[p])
				}
			}
		}
	}
}

// TestADamagedHeaderPageLeavesALateStartWhereItIs: a FLAC stream whose frames
// are numbered past 0 and whose header page is damaged in place reads as it
// does whole, from the same first position with the same samples and no
// hole from 0, whether its pages count from 0 or from the frames, whichever
// header page the damage took and however the headers lie on pages. Where
// the damage takes the first
// audio page too, whichever header page it took with it, the loss reads as a
// hole from 0: in a stream that starts at 0, its timeline whole.
func TestADamagedHeaderPageLeavesALateStartWhereItIs(t *testing.T) {
	const bs = 4096
	late := synthOggFLACFrom(t, 8, 3)
	shared, spread := headerLayouts(t, late)
	for _, f := range []struct {
		name    string
		raw     []byte
		headers int // the header pages behind the first
	}{
		{"pages from 0", late, 1},
		{"pages from the frames", testutil.ShiftOggGranules(t, late, 2, 3*bs), 1},
		{"a padding page", withPaddingPage(t, late), 2},
		{"two headers on one page", shared, 1},
		{"a header over two pages", spread, 3},
	} {
		want, err := NewDemuxer(container.BytesSource(f.raw), nil)
		if err != nil {
			t.Fatal(err)
		}
		wantPkts, _ := readEvery(want)
		if len(wantPkts) != 8 || wantPkts[0].PTS != 0 || want.DamageCount() != 0 {
			t.Fatalf("%s: whole, %d packets with %v", f.name, len(wantPkts), want.Warnings())
		}
		at := pageStarts(t, f.raw)
		for p := 1; p <= f.headers; p++ {
			for _, damage := range []struct {
				name string
				at   int
			}{
				{"checksum", at[p] + 22},
				{"body", at[p] + headerLen + int(f.raw[at[p]+26]) + 3},
			} {
				raw := bytes.Clone(f.raw)
				raw[damage.at] ^= 0x33
				name := fmt.Sprintf("%s, header page %d's %s damaged", f.name, p, damage.name)
				d, err := NewDemuxer(container.BytesSource(raw), nil)
				if err != nil {
					t.Fatalf("%s: the open refused: %v", name, err)
				}
				pkts, end := readEvery(d)
				same := len(pkts) == len(wantPkts) && end == io.EOF
				for i := 0; same && i < len(pkts); i++ {
					a, b := pkts[i], wantPkts[i]
					same = a.PTS == b.PTS && a.Dur == b.Dur && a.Lost == b.Lost && bytes.Equal(a.Data, b.Data)
				}
				if !same || d.Tracks()[0].Samples != want.Tracks()[0].Samples {
					first := "none"
					if len(pkts) > 0 {
						first = fmt.Sprintf("at %d owing %d", pkts[0].PTS, pkts[0].Lost)
					}
					t.Errorf("%s: %d packets, the first %s, over %d samples; whole, %d packets from 0 over %d",
						name, len(pkts), first, d.Tracks()[0].Samples, len(wantPkts), want.Tracks()[0].Samples)
				}
			}
		}
	}
	for _, first := range []uint64{0, 3} {
		plain := synthOggFLACFrom(t, 8, first)
		shared, spread := headerLayouts(t, plain)
		for _, f := range []struct {
			name    string
			raw     []byte
			damaged []int // the pages damaged
		}{
			{"the header page and the first audio page", plain, []int{1, 2}},
			{"the comment page and the first audio page", withPaddingPage(t, plain), []int{1, 3}},
			{"the padding page and the first audio page", withPaddingPage(t, plain), []int{2, 3}},
			{"the page two headers share and the first audio page", shared, []int{1, 2}},
			{"half a header and the first audio page", spread, []int{3, 4}},
			{"the other half of a header and the first audio page", spread, []int{2, 4}},
		} {
			at := pageStarts(t, f.raw)
			raw := bytes.Clone(f.raw)
			for _, p := range f.damaged {
				raw[at[p]+22] ^= 0x33
			}
			d, err := NewDemuxer(container.BytesSource(raw), nil)
			if err != nil {
				t.Fatal(err)
			}
			// Frame first+1 is the first left, at its own number: a hole from 0.
			hole := int64(first+1) * bs
			if pkts, _ := readEvery(d); len(pkts) != 7 || pkts[0].PTS != hole || pkts[0].Lost != hole {
				t.Errorf("frames from %d, %s damaged: %d packets, %v; want 7, the first at %d owing %d",
					first, f.name, len(pkts), pkts[:min(1, len(pkts))], hole, hole)
			}
		}
	}
	t.Run("a header and the first frame on one page", func(t *testing.T) {
		clean := synthOggFLAC(t, 8)
		at := pageStarts(t, clean)
		comment, frame := commentPacket(), clean[at[2]+headerLen+int(clean[at[2]+26]):at[3]]
		shared := slices.Concat(clean[:at[1]], buildPageRaw(0, bs, binary.LittleEndian.Uint32(clean[14:]), 1,
			[]byte{byte(len(comment)), byte(len(frame))}, slices.Concat(comment, frame)))
		for i := 3; i+1 < len(at); i++ {
			page := bytes.Clone(clean[at[i]:at[i+1]])
			binary.LittleEndian.PutUint32(page[18:], uint32(i-1))
			shared = append(shared, resealed(page)...)
		}
		whole, err := NewDemuxer(container.BytesSource(shared), nil)
		if err != nil {
			t.Fatal(err)
		}
		if pkts, _ := readEvery(whole); len(pkts) != 8 || pkts[0].PTS != 0 || whole.DamageCount() != 0 {
			t.Fatalf("whole, %d packets with %v", len(pkts), whole.Warnings())
		}
		raw := bytes.Clone(shared)
		raw[at[1]+22] ^= 0x33
		d, err := NewDemuxer(container.BytesSource(raw), nil)
		if err != nil {
			t.Fatal(err)
		}
		// The known ambiguity: one missing page with a header due is read as
		// headers alone, so frame 1 starts the stream and frame 0 is no hole.
		if pkts, _ := readEvery(d); len(pkts) != 7 || pkts[0].PTS != 0 || pkts[0].Lost != 0 || d.Tracks()[0].Samples != 7*bs {
			t.Errorf("damaged: %d packets, %v, over %d samples; want 7 from 0 owing nothing over %d",
				len(pkts), pkts[:min(1, len(pkts))], d.Tracks()[0].Samples, 7*bs)
		}
	})
}
