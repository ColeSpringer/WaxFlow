package ogg

// Chained files (RFC 3533 section 4). Each fixture is two bitexact ffmpeg
// encodes cut end to end, the second with another serial and tags:
//
//	B="-v error -y -fflags +bitexact"
//	ffmpeg $B -f lavfi -i sine=f=440:r=22050:d=0.4 -fflags +bitexact -c:a libvorbis -metadata TITLE=First va.ogg
//	ffmpeg $B -f lavfi -i sine=f=660:r=22050:d=0.3 -fflags +bitexact -c:a libvorbis -metadata TITLE=Second -serial_offset 1 vb.ogg
//	cat va.ogg vb.ogg > chained-vorbis.ogg
//	ffmpeg $B -f lavfi -i sine=f=440:r=48000:d=0.4 -fflags +bitexact -c:a libopus -metadata TITLE=First oa.opus
//	ffmpeg $B -f lavfi -i sine=f=660:r=48000:d=0.3 -fflags +bitexact -c:a libopus -application lowdelay -metadata TITLE=Second -serial_offset 1 ob.opus
//	cat oa.opus ob.opus > chained-opus.opus
//	ffmpeg $B -f lavfi -i sine=f=440:r=8000:d=0.5 -fflags +bitexact -c:a flac -metadata TITLE=First -f ogg fa.oga
//	ffmpeg $B -f lavfi -i sine=f=660:r=8000:d=0.3 -fflags +bitexact -c:a flac -metadata TITLE=Second -serial_offset 1 -f ogg fb.oga
//	cat fa.oga fb.oga > chained-flac.oga
//
// The second Opus link is a low-delay encode, so the two pre-skips differ.

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

var chainedFixtures = []string{"chained-vorbis.ogg", "chained-opus.opus", "chained-flac.oga"}

// links cuts raw at its links' first pages: its first, and each first page
// met behind another page.
func links(t testing.TB, raw []byte) [][]byte {
	t.Helper()
	at := pageStarts(t, raw)
	var starts []int
	run := false
	for _, off := range at[:len(at)-1] {
		bos := raw[off+5]&flagBOS != 0
		if bos && !run {
			starts = append(starts, off)
		}
		run = bos
	}
	var out [][]byte
	for i, s := range starts {
		end := len(raw)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		out = append(out, raw[s:end])
	}
	return out
}

// alone opens raw as a file of its own and reads it.
func alone(t testing.TB, raw []byte) (container.Track, []container.Packet) {
	t.Helper()
	d, err := NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	pkts, err := readEvery(d)
	if err != io.EOF {
		t.Fatalf("a link alone read to %v", err)
	}
	return d.Tracks()[0], pkts
}

// tinyOpusLink is a link of one 20 ms packet behind a 312-sample pre-skip.
func tinyOpusLink(serial uint32) []byte {
	pkt := []byte{31<<3 | 0x4, 0, 0}
	return slices.Concat(
		buildPage(flagBOS, 0, serial, 0, muxOpusHead(312)),
		buildPage(0, 0, serial, 1, append([]byte("OpusTags"), make([]byte, 8)...)),
		buildPage(flagEOS, 960, serial, 2, pkt))
}

// longOpusLink is an Opus link of pages of packets numbered from first, each
// packet of 960 samples and padTo bytes, its last page's granule trim
// samples short of them.
func longOpusLink(serial uint32, preSkip, perPage, pages, padTo int, first, trim int64) []byte {
	stream := slices.Concat(buildPage(flagBOS, 0, serial, 0, muxOpusHead(preSkip)),
		buildPage(0, 0, serial, 1, append([]byte("OpusTags"), make([]byte, 8)...)))
	var granule int64
	n := first
	for p := range pages {
		pkts := make([][]byte, perPage)
		for i := range pkts {
			pkt := make([]byte, padTo)
			pkt[0] = 31<<3 | 0x4
			binary.LittleEndian.PutUint64(pkt[1:], uint64(n))
			pkts[i], n, granule = pkt, n+1, granule+960
		}
		flags := byte(0)
		if p == pages-1 {
			flags, granule = flagEOS, granule-trim
		}
		stream = append(stream, buildPage(flags, granule, serial, uint32(p+2), pkts...)...)
	}
	return stream
}

// flacLink is an Ogg FLAC link of n one-frame pages of 4096 samples each,
// its frames numbered from 0.
func flacLink(t testing.TB, serial uint32, n int) []byte {
	t.Helper()
	stream := slices.Concat(buildPage(flagBOS, 0, serial, 0, flacBOSPacket()), buildPage(0, 0, serial, 1, commentPacket()))
	for i := range n {
		flags := byte(0)
		if i == n-1 {
			flags = flagEOS
		}
		stream = append(stream, buildPage(flags, int64(i+1)*4096, serial, uint32(i+2), buildFrameBytes(t, uint64(i), 4096))...)
	}
	return stream
}

// walk walks d and fails the test on an error.
func walk(t testing.TB, d *Demuxer) {
	t.Helper()
	if err := d.Walk(context.Background()); err != nil {
		t.Fatalf("the walk ended %v", err)
	}
	if !d.Walked() {
		t.Fatal("a walk that returned nil left the demuxer unwalked")
	}
}

// open opens raw, Strict or not, and fails the test where it refuses.
func open(t testing.TB, raw []byte, strict bool) *Demuxer {
	t.Helper()
	d, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: strict})
	if err != nil {
		t.Fatalf("the open refused: %v", err)
	}
	return d
}

// notes is the text of every note d lists.
func notes(d *Demuxer) []string {
	var out []string
	for _, w := range d.Warnings() {
		if w.Kind == container.Note {
			out = append(out, w.Msg)
		}
	}
	return out
}

// TestAChainPlaysEveryLinkAsItPlaysAlone: a file whose tail shows a stream
// beginning behind its first link opens as a chain, which Strict opens with
// nothing to say and whose length waits for the walk. The read delivers
// each link's packets as that link alone does, one after another on one
// timeline: a later link's first packet carries its own configuration, its
// front trim comes off its first packets and each link's end trim off the
// packets on its last page, so each delivers its own length. A read to the
// end counts them, as the walk of a fresh open does, and the length is then
// exact.
func TestAChainPlaysEveryLinkAsItPlaysAlone(t *testing.T) {
	for _, name := range chainedFixtures {
		raw := fixtureLocal(t, name)
		parts := links(t, raw)
		var (
			tracks []container.Track
			each   [][]container.Packet
			sum    int64
		)
		for _, p := range parts {
			tr, pkts := alone(t, p)
			tracks, each = append(tracks, tr), append(each, pkts)
			sum += tr.Samples
		}
		d := open(t, raw, true)
		if ws := d.Warnings(); len(ws) > 0 {
			t.Errorf("%s: findings %v, want none", name, ws)
		}
		if tr := d.Tracks()[0]; tr.Samples != -1 || tr.SamplesExact || !tr.TrimsUnread || tr.Chained != 1 || tr.Delay != tracks[0].Delay || d.Walked() {
			t.Errorf("%s: the open says %d samples (exact %v, trims unread %v), %d chained, delay %d, walked %v; want -1, a chain, the first link's delay",
				name, tr.Samples, tr.SamplesExact, tr.TrimsUnread, tr.Chained, tr.Delay, d.Walked())
		}
		got, end := readEvery(d)
		if end != io.EOF {
			t.Fatalf("%s: the read ended %v", name, end)
		}
		if n := len(each[0]) + len(each[1]); len(got) != n {
			t.Fatalf("%s: read %d packets, the links alone %d", name, len(got), n)
		}
		var delivered [2]int64
		var mid, tail int64
		for i, p := range got {
			k, j := 0, i
			if i >= len(each[0]) {
				k, j = 1, i-len(each[0])
			}
			if own := each[k][j]; !bytes.Equal(p.Data, own.Data) || p.Dur != own.Dur {
				t.Fatalf("%s: packet %d is not link %d's packet %d", name, i, k+1, j)
			}
			if wantConfig := i == len(each[0]); wantConfig != (p.Config != nil) || wantConfig && !bytes.Equal(p.Config, tracks[1].CodecConfig) {
				t.Errorf("%s: packet %d carries config %x", name, i, p.Config)
			}
			if i > 0 {
				prev := got[i-1]
				if want := prev.PTS + prev.Dur - prev.Skip - prev.Padding; p.PTS-p.Lost != want {
					t.Errorf("%s: packet %d at %d owing %d, want it where packet %d ends, %d", name, i, p.PTS, p.Lost, i-1, want)
				}
			}
			delivered[k] += p.Lost + p.Dur - p.Skip - p.Padding
			if k == 0 {
				mid += p.Padding
			} else {
				mid, tail = mid+p.Skip, tail+p.Padding
			}
		}
		if delivered[0] != tracks[0].Delay+tracks[0].Samples || delivered[1] != tracks[1].Samples {
			t.Errorf("%s: the links deliver %v, want %d and %d", name, delivered, tracks[0].Delay+tracks[0].Samples, tracks[1].Samples)
		}
		read := d.Tracks()[0]
		if !d.Walked() || read.Samples != sum || !read.SamplesExact || read.TrimsUnread || read.Chained != 1 ||
			read.MidPadding != mid || read.Padding != tail {
			t.Errorf("%s: after the read, walked %v, %d samples (exact %v), %d chained, mid padding %d, padding %d; want %d, 1, %d, %d",
				name, d.Walked(), read.Samples, read.SamplesExact, read.Chained, read.MidPadding, read.Padding, sum, mid, tail)
		}
		walked := open(t, raw, true)
		walk(t, walked)
		if tr := walked.Tracks()[0]; tr.Samples != read.Samples || tr.MidPadding != read.MidPadding || tr.Padding != read.Padding || tr.Chained != 1 {
			t.Errorf("%s: the walk says %d samples, %d and %d of trims, %d chained; the read %d, %d and %d",
				name, tr.Samples, tr.MidPadding, tr.Padding, tr.Chained, read.Samples, read.MidPadding, read.Padding)
		}
	}
}

// TestASeekLandsInTheLinkThatHoldsItsTarget: a seek walks the chain first,
// then lands where the read delivers the packet it lands on, from that
// link's own headers: the first packet behind a landing in another link than
// the packet before it carries that link's configuration.
func TestASeekLandsInTheLinkThatHoldsItsTarget(t *testing.T) {
	for _, name := range chainedFixtures {
		raw := fixtureLocal(t, name)
		parts := links(t, raw)
		first, _ := alone(t, parts[0])
		second, _ := alone(t, parts[1])
		read, _ := readEvery(open(t, raw, false))
		seam := first.Delay + first.Samples
		end := seam + second.Samples
		for _, target := range []int64{0, 1, seam / 2, seam - 1, seam, seam + 1, seam + second.Samples/2, end - 1, end + 1000} {
			d := open(t, raw, false)
			// Into the other link first, and back, so the config moves.
			other := int64(0)
			if target < seam {
				other = end - 1
			}
			for _, to := range []int64{other, target} {
				landed, err := d.SeekSample(context.Background(), 0, to)
				if err != nil {
					t.Fatal(err)
				}
				if !d.chain.holds(min(to, end-1)) {
					t.Fatalf("%s: a seek to %d left its link uncounted", name, to)
				}
				var p container.Packet
				if err := d.ReadPacket(&p); err != nil {
					t.Fatalf("%s: after a seek to %d: %v", name, to, err)
				}
				if p.PTS-p.Lost != landed || landed > min(to, end-1) {
					t.Errorf("%s: a seek to %d landed at %d, then read a packet at %d owing %d", name, to, landed, p.PTS, p.Lost)
				}
				if !slices.ContainsFunc(read, func(q container.Packet) bool { return q.PTS == p.PTS && bytes.Equal(q.Data, p.Data) }) {
					t.Errorf("%s: a seek to %d read a packet at %d the read does not deliver there", name, to, p.PTS)
				}
				config := first.CodecConfig
				if min(to, end-1) >= seam {
					config = second.CodecConfig
				}
				if to == other && other == 0 {
					config = nil // the read starts in the first link
				}
				if !bytes.Equal(p.Config, config) {
					t.Errorf("%s: a seek to %d (from %d) read config %x, want %x", name, to, other, p.Config, config)
				}
			}
		}
	}
}

// TestALinkOfAnotherFormatEndsTheTrack: a link of another codec than the
// first link's, or of a format that does not convert to the first link's
// (an Ogg FLAC link of another rate), is a stream of its own, which ends the
// track in front of it with a note naming it, where a pass first reaches
// it. The file is not damaged, so Strict reads and walks it.
func TestALinkOfAnotherFormatEndsTheTrack(t *testing.T) {
	vorbis := links(t, fixtureLocal(t, "chained-vorbis.ogg"))
	opus := links(t, fixtureLocal(t, "chained-opus.opus"))
	flac := links(t, fixtureLocal(t, "chained-flac.oga"))
	for _, c := range []struct {
		name        string
		first, next []byte
		note        string
	}{
		{"another codec", vorbis[0], opus[1],
			"a chained stream of opus 48000Hz 1ch float32 follows, where the track is vorbis 22050Hz 1ch float32; the track ends in front of it"},
		{"flac of another rate", flac[0], fixtureLocal(t, "golden-flac.oga"),
			"a chained stream of flac 44100Hz 2ch int16 follows, where the track is flac 8000Hz 1ch int16; the track ends in front of it"},
		{"a codec this build does not decode", opus[0], buildPage(flagBOS, 0, 9, 0, append([]byte("Speex   "), make([]byte, 72)...)),
			"a chained stream this build does not play follows (ogg: no supported stream (found: speex)); the track ends in front of it"},
	} {
		raw := slices.Concat(c.first, c.next)
		want, wantPkts := alone(t, c.first)
		for _, walked := range []bool{false, true} {
			d := open(t, raw, true)
			if walked {
				walk(t, d)
			}
			pkts, end := readEvery(d)
			if end != io.EOF || len(pkts) != len(wantPkts) {
				t.Errorf("%s: read %d packets to %v, the first link alone %d", c.name, len(pkts), end, len(wantPkts))
			}
			if tr := d.Tracks()[0]; tr.Samples != want.Samples || tr.Chained != 0 {
				t.Errorf("%s: the track says %d samples, %d chained; want the first link's %d", c.name, tr.Samples, tr.Chained, want.Samples)
			}
			if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Note || ws[0].Msg != c.note || ws[0].Offset != int64(len(c.first)) {
				t.Errorf("%s: findings %v, want the note %q at %d once", c.name, ws, c.note, len(c.first))
			}
			if got := d.UnplayedBytes(); got != int64(len(c.next)) {
				t.Errorf("%s: %d bytes behind the track, want %d", c.name, got, len(c.next))
			}
		}
	}
}

// TestBytesBetweenLinksAreDamage: bytes between one link's end and the next
// link's first page that are no pages are passed over with a warning, and
// the chain plays on; Strict refuses where a read or a walk reaches them.
func TestBytesBetweenLinksAreDamage(t *testing.T) {
	parts := links(t, fixtureLocal(t, "chained-opus.opus"))
	junk := bytes.Repeat([]byte("junk"), 25)
	raw := slices.Concat(parts[0], junk, parts[1])
	clean, cleanPkts := alone(t, slices.Concat(parts[0], parts[1]))
	d := open(t, raw, false)
	if pkts, _ := readEvery(d); len(pkts) != len(cleanPkts) {
		t.Errorf("read %d packets, without the bytes %d", len(pkts), len(cleanPkts))
	}
	if tr := d.Tracks()[0]; tr.Samples != clean.Samples || tr.Chained != 1 {
		t.Errorf("the track says %d samples, %d chained; want %d, 1", tr.Samples, tr.Chained, clean.Samples)
	}
	at := int64(len(parts[0]) + len(junk))
	if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Damage || ws[0].Offset != at ||
		ws[0].Msg != "100 bytes in front of this chained stream are not pages, skipped" {
		t.Errorf("findings %v, want the 100 bytes named at %d", ws, at)
	}
	strict := open(t, raw, true)
	if err := strict.Walk(context.Background()); err == nil {
		t.Error("a strict walk passed over bytes between the links")
	}
	if _, err := readEvery(open(t, raw, true)); err == io.EOF {
		t.Error("a strict read passed over bytes between the links")
	}
}

// TestALinkThatDoesNotOpenEndsTheTrack: a later link whose headers are
// damaged ends the track in front of it with a warning, which Strict
// refuses on.
func TestALinkThatDoesNotOpenEndsTheTrack(t *testing.T) {
	parts := links(t, fixtureLocal(t, "chained-opus.opus"))
	head := muxOpusHead(312)
	head[9] = 0 // no channels
	raw := slices.Concat(parts[0], buildPage(flagBOS, 0, 9, 0, head), parts[1][47:])
	first, _ := alone(t, parts[0])
	d := open(t, raw, false)
	walk(t, d)
	if tr := d.Tracks()[0]; tr.Samples != first.Samples || tr.Chained != 0 {
		t.Errorf("the track says %d samples, %d chained; want the first link's %d", tr.Samples, tr.Chained, first.Samples)
	}
	if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Damage || !strings.Contains(ws[0].Msg, "a chained stream that does not open follows") {
		t.Errorf("findings %v, want the link that does not open named", ws)
	}
	if err := open(t, raw, true).Walk(context.Background()); err == nil {
		t.Error("a strict walk passed over a link that does not open")
	}
}

// TestAnEmptyLinkIsANote: a link of a chain that holds no audio packets, as
// a stream rip can, is noted, saying what it plays and no more, and the
// chain plays on behind it into the links of its format, a first link that
// holds none too; Strict walks it. A file of no audio at all is damage, as
// it was.
func TestAnEmptyLinkIsANote(t *testing.T) {
	empty := func(serial uint32) []byte {
		return slices.Concat(buildPage(flagBOS, 0, serial, 0, muxOpusHead(312)),
			buildPage(flagEOS, 0, serial, 1, append([]byte("OpusTags"), make([]byte, 8)...)))
	}
	flac := links(t, fixtureLocal(t, "chained-flac.oga"))[0]
	const note = "a chained stream holds no audio packets and plays none"
	for _, c := range []struct {
		name    string
		raw     []byte
		samples int64
		chained int
		notes   []string
	}{
		{"in the middle", slices.Concat(tinyOpusLink(1), empty(2), tinyOpusLink(3)), 2 * 648, 2, []string{note}},
		{"first", slices.Concat(empty(2), tinyOpusLink(3)), 648, 1, []string{note}},
		{"last", slices.Concat(tinyOpusLink(1), empty(2)), 648, 1, []string{note}},
		{"in front of another format", slices.Concat(tinyOpusLink(1), empty(2), flac), 648, 1,
			[]string{note, "a chained stream of flac"}},
		{"first and last", slices.Concat(empty(2), tinyOpusLink(3), tinyOpusLink(4), empty(5)), 2 * 648, 3, []string{note, note}},
	} {
		name := c.name
		d := open(t, c.raw, true)
		if tr := d.Tracks()[0]; tr.SamplesExact && tr.Samples < c.samples {
			t.Errorf("%s: the open states %d samples, which a decode is held to; want %d played", name, tr.Samples, c.samples)
		}
		walk(t, d)
		if tr := d.Tracks()[0]; tr.Samples != c.samples || tr.Chained != c.chained {
			t.Errorf("%s: the track says %d samples, %d chained; want %d, %d", name, tr.Samples, tr.Chained, c.samples, c.chained)
		}
		n := notes(d)
		if len(n) != len(c.notes) {
			t.Errorf("%s: notes %v, want %v", name, n, c.notes)
			continue
		}
		for i, w := range c.notes {
			if !strings.HasPrefix(n[i], w) {
				t.Errorf("%s: notes %v, want %v", name, n, c.notes)
			}
		}
		if pkts, end := readEvery(open(t, c.raw, false)); end != io.EOF || int64(len(pkts))*648 != c.samples {
			t.Errorf("%s: read %d packets to %v, want %d samples", name, len(pkts), end, c.samples)
		}
	}
	if _, err := NewDemuxer(container.BytesSource(empty(2)), &container.DemuxerOptions{Strict: true}); err == nil {
		t.Error("Strict opened a file of no audio")
	}
}

// TestTheOpenOfAChainReadsItsHeadOnly: an open reads a chained file's head
// and its tail as it reads a file of one stream, and no link behind the
// first: the walk reads them, once over, Ogg FLAC links frame by frame as a
// read does. Every link here is longer than the tail the open reads.
func TestTheOpenOfAChainReadsItsHeadOnly(t *testing.T) {
	for _, c := range []struct {
		name       string
		one, chain []byte
		samples    int64
	}{
		{"opus", longOpusLink(1, 312, 3, 300, 1000, 0, 0),
			slices.Concat(longOpusLink(1, 312, 3, 100, 1000, 0, 0), longOpusLink(2, 312, 3, 100, 1000, 300, 0), longOpusLink(3, 312, 3, 100, 1000, 600, 0)),
			3 * (300*960 - 312)},
		{"flac", flacLink(t, 1, 12000), slices.Concat(flacLink(t, 1, 4000), flacLink(t, 2, 4000), flacLink(t, 3, 4000)), 12000 * 4096},
	} {
		alone := &testutil.CountingSource{Src: container.BytesSource(c.one)}
		if _, err := NewDemuxer(alone, nil); err != nil {
			t.Fatal(err)
		}
		src := &testutil.CountingSource{Src: container.BytesSource(c.chain)}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: the open of one stream of %d bytes read %d in %d reads, of the chain of %d bytes %d in %d",
			c.name, len(c.one), alone.Bytes, alone.Reads, len(c.chain), src.Bytes, src.Reads)
		if src.Bytes > alone.Bytes+2048 || src.Reads > alone.Reads+1 {
			t.Errorf("%s: the open of the chain read %d bytes in %d reads, one stream's %d in %d", c.name, src.Bytes, src.Reads, alone.Bytes, alone.Reads)
		}
		if tr := d.Tracks()[0]; tr.Chained == 0 || tr.Samples != -1 {
			t.Fatalf("%s: the open says %d samples, %d chained; want a chain to walk", c.name, tr.Samples, tr.Chained)
		}
		src.Reset()
		walk(t, d)
		t.Logf("%s: the walk read %d bytes in %d reads", c.name, src.Bytes, src.Reads)
		if most := int64(len(c.chain)) + 3*scanStep; src.Bytes > most {
			t.Errorf("%s: the walk of %d bytes read %d, want at most %d", c.name, len(c.chain), src.Bytes, most)
		}
		if tr := d.Tracks()[0]; tr.Samples != c.samples || tr.Chained != 2 {
			t.Errorf("%s: the walk says %d samples, %d chained; want %d, 2", c.name, tr.Samples, tr.Chained, c.samples)
		}
	}
}

// TestAChainOfManyTinyLinksStaysBounded: a chain of links far shorter than
// a read's window opens on its head, and the walk and the read each read it
// about once over in reads that do not grow with the links; a seek opens
// the one link that holds its target.
func TestAChainOfManyTinyLinksStaysBounded(t *testing.T) {
	const n = 3000
	var raw []byte
	for i := range n {
		raw = append(raw, tinyOpusLink(uint32(i))...)
	}
	src := &testutil.CountingSource{Src: container.BytesSource(raw)}
	d, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the open of %d bytes read %d bytes in %d reads", len(raw), src.Bytes, src.Reads)
	if src.Bytes > maxPageSize+64<<10+8<<10 || src.Reads > 8 {
		t.Errorf("the open of %d bytes read %d bytes in %d reads", len(raw), src.Bytes, src.Reads)
	}
	for _, pass := range []string{"walk", "read"} {
		src.Reset()
		if pass == "walk" {
			walk(t, d)
		} else if pkts, end := readEvery(d); end != io.EOF || len(pkts) != n {
			t.Fatalf("read %d packets to %v, want %d", len(pkts), end, n)
		}
		t.Logf("the %s read %d bytes in %d reads", pass, src.Bytes, src.Reads)
		if most := int64(len(raw)) + 2*scanStep; src.Bytes > most || src.Reads > len(raw)/scanStep*4+16 {
			t.Errorf("the %s of %d bytes read %d bytes in %d reads, want at most %d bytes", pass, len(raw), src.Bytes, src.Reads, most)
		}
	}
	if tr := d.Tracks()[0]; tr.Samples != n*648 || tr.Chained != n-1 {
		t.Fatalf("the track says %d samples, %d chained; want %d, %d", tr.Samples, tr.Chained, n*648, n-1)
	}
	for _, target := range []int64{312 + n/2*648 + 100, 312 + 7*648, 0} {
		src.Reset()
		landed, err := d.SeekSample(context.Background(), 0, target)
		if err != nil || landed > target {
			t.Fatalf("a seek to %d landed at %d (%v)", target, landed, err)
		}
		if src.Bytes > 2*scanStep || src.Reads > 4 {
			t.Errorf("a seek to %d read %d bytes in %d reads", target, src.Bytes, src.Reads)
		}
	}
}

// TestTheLinkCapEndsTheTrack: past maxLinks links the rest are not played,
// with a note.
func TestTheLinkCapEndsTheTrack(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a chain of 65537 links")
	}
	var raw []byte
	for i := range maxLinks + 1 {
		raw = append(raw, tinyOpusLink(uint32(i))...)
	}
	d := open(t, raw, false)
	walk(t, d)
	if tr := d.Tracks()[0]; tr.Chained != maxLinks-1 {
		t.Errorf("the track chains %d links, want %d", tr.Chained, maxLinks-1)
	}
	if n := notes(d); len(n) != 1 || !strings.Contains(n[0], "chained streams; the rest are not played") {
		t.Errorf("notes %v, want the cap noted", n)
	}
}

// TestAShortFLACLinkIsCountedTruncated: a link whose STREAMINFO declares
// more than its frames hold is cut short, which the walk warns of and counts
// truncated, as a lone stream's open does; the chain plays on behind it.
func TestAShortFLACLinkIsCountedTruncated(t *testing.T) {
	short := patchOggFLACTotalB(t, flacLink(t, 2, 100), 100*4096)
	at := pageStarts(t, short)
	short = short[:at[2+60]] // 60 of its 100 frames, no last page
	first := flacLink(t, 1, 100)
	raw := slices.Concat(first, short, flacLink(t, 3, 100))
	d := open(t, raw, false)
	walk(t, d)
	if tr := d.Tracks()[0]; tr.Samples != 260*4096 || tr.Chained != 2 {
		t.Errorf("the walk says %d samples, %d chained; want %d, 2", tr.Samples, tr.Chained, 260*4096)
	}
	if got := container.TruncatedOf(d, 0); got != 40*4096 {
		t.Errorf("the chain counts %d samples truncated, want the short link's %d", got, 40*4096)
	}
	want := "the chained stream here holds less than it declares: STREAMINFO declares 409600 samples but the frames end at 245760"
	if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Damage || ws[0].Offset != int64(len(first)) || ws[0].Msg != want {
		t.Errorf("findings %v, want %q at %d", ws, want, len(first))
	}
	if err := open(t, raw, true).Walk(context.Background()); err == nil {
		t.Error("a strict walk passed over a link cut short")
	}
	if pkts, _ := readEvery(open(t, raw, false)); len(pkts) != 260 {
		t.Errorf("read %d frames, want every link's 260", len(pkts))
	}
}

// TestASeekBisectsInsideItsLink: links longer than a bisection window are
// bisected each inside its own bytes, so a seek lands where a seek in that
// link alone lands, on the packet the read delivers there, and reads only
// around it once the chain is walked.
func TestASeekBisectsInsideItsLink(t *testing.T) {
	one := longOpusLink(1, 312, 3, 70, 1000, 0, 500)
	two := longOpusLink(2, 120, 4, 50, 900, 1000, 0)
	raw := slices.Concat(one, two)
	first, second := int64(210*960-500-312), int64(200*960-120)
	read, _ := readEvery(open(t, raw, true))
	tr := open(t, raw, true)
	walk(t, tr)
	if got := tr.Tracks()[0]; got.Samples != first+second || got.Chained != 1 {
		t.Fatalf("the track says %d samples, %d chained; want %d, 1", got.Samples, got.Chained, first+second)
	}
	end := int64(312) + first + second
	for _, target := range []int64{0, 5000, 312 + first/2, 312 + first - 1, 312 + first, 312 + first + 4000, end - 2000, end - 1} {
		src := &testutil.CountingSource{Src: container.BytesSource(raw)}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		walk(t, d)
		src.Reset()
		landed, err := d.SeekSample(context.Background(), 0, target)
		if err != nil {
			t.Fatal(err)
		}
		var p container.Packet
		if err := d.ReadPacket(&p); err != nil {
			t.Fatal(err)
		}
		// Where the link that holds the target lands it alone.
		link, own, at := one, target, int64(0)
		if target >= 312+first {
			link, own, at = two, target-312-first+120, 312+first-120
		}
		alone, err := NewDemuxer(container.BytesSource(link), nil)
		if err != nil {
			t.Fatal(err)
		}
		want, err := alone.SeekSample(context.Background(), 0, own)
		if err != nil {
			t.Fatal(err)
		}
		if want = at + want; at > 0 {
			want = max(want, 312+first)
		}
		if p.PTS-p.Lost != landed || landed != want {
			t.Errorf("a seek to %d landed at %d, then read a packet at %d; the link alone lands it at %d", target, landed, p.PTS, want)
		}
		if !slices.ContainsFunc(read, func(q container.Packet) bool { return q.PTS == p.PTS && bytes.Equal(q.Data, p.Data) }) {
			t.Errorf("a seek to %d read a packet at %d the read does not deliver there", target, p.PTS)
		}
		if src.Bytes > 4*seekWindow {
			t.Errorf("a seek to %d read %d bytes of %d", target, src.Bytes, len(raw))
		}
	}
}

// TestAFrontTrimLongerThanAPacketSpreads: a later link's front trim longer
// than its first packet trims that packet whole, as Padding, and the rest
// off the next, so no packet trims more than it holds and each starts where
// the link's first sample plays.
func TestAFrontTrimLongerThanAPacketSpreads(t *testing.T) {
	one := longOpusLink(1, 312, 3, 4, 50, 0, 0)
	raw := slices.Concat(one, longOpusLink(2, 2000, 3, 4, 50, 100, 0))
	d := open(t, raw, true)
	const at = 12 * 960 // the first link's front trim and its length
	pkts, _ := readEvery(d)
	if tr := d.Tracks()[0]; tr.Samples != 12*960-312+12*960-2000 || tr.MidPadding != 2000 {
		t.Errorf("the track says %d samples, %d of trims at the seam", tr.Samples, tr.MidPadding)
	}
	want := []container.Packet{
		{Padding: 960, Packet: codec.Packet{PTS: at, Dur: 960}},
		{Padding: 960, Packet: codec.Packet{PTS: at, Dur: 960}},
		{Skip: 80, Packet: codec.Packet{PTS: at, Dur: 960}},
	}
	for i, w := range want {
		if p := pkts[12+i]; p.PTS != w.PTS || p.Dur != w.Dur || p.Skip != w.Skip || p.Padding != w.Padding {
			t.Errorf("the second link's packet %d is at %d, %d long, trims %d and %d; want %d, %d, %d and %d",
				i, p.PTS, p.Dur, p.Skip, p.Padding, w.PTS, w.Dur, w.Skip, w.Padding)
		}
	}
	if next := pkts[15]; next.PTS != at+880 {
		t.Errorf("the packet behind the trim is at %d, want %d", next.PTS, at+880)
	}
}

// reflag is raw with the flags of the page at off set to flags, its
// checksum made again.
func reflag(t testing.TB, raw []byte, off int, flags byte) []byte {
	t.Helper()
	out := slices.Clone(raw)
	_, size := pageAt(t, out, off)
	out[off+5] = flags
	binary.LittleEndian.PutUint32(out[off+22:], 0)
	binary.LittleEndian.PutUint32(out[off+22:], crc32(0, out[off:off+size]))
	return out
}

// failingLink is an Opus link whose packets after its first page's run on
// past maxPacket, continued page after page.
func failingLink(serial uint32) []byte {
	raw := slices.Concat(buildPage(flagBOS, 0, serial, 0, muxOpusHead(312)),
		buildPage(0, 0, serial, 1, append([]byte("OpusTags"), make([]byte, 8)...)),
		buildPage(0, 2880, serial, 2, []byte{31<<3 | 0x4, 0, 0}, []byte{31<<3 | 0x4, 0, 0}, []byte{31<<3 | 0x4, 0, 0}))
	lacing, body := bytes.Repeat([]byte{255}, 255), make([]byte, 255*255)
	for i := range maxPacket/len(body) + 2 {
		flags := byte(flagContinued)
		if i == 0 {
			flags = 0
		}
		raw = append(raw, buildPageRaw(flags, -1, serial, uint32(3+i), lacing, body)...)
	}
	return raw
}

// TestALaterLinkThatFailsEndsTheTrack: a link whose read fails on malformed
// bytes ends the track where it fails, warned of: a read delivers what it
// holds in front of the failure and ends, and the walk counts that much and
// settles. A seek into a link in front of it walks only that far, under
// Strict too, where the walk that reaches the failure refuses it.
func TestALaterLinkThatFailsEndsTheTrack(t *testing.T) {
	a := longOpusLink(1, 312, 3, 20, 200, 0, 0)
	raw := slices.Concat(a, failingLink(2), tinyOpusLink(3))
	const samples = 60*960 - 312 + 3*960 - 312
	d := open(t, raw, false)
	pkts, end := readEvery(d)
	if end != io.EOF || len(pkts) != 63 {
		t.Errorf("read %d packets to %v, want the 63 in front of the failure", len(pkts), end)
	}
	if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Damage || !strings.Contains(ws[0].Msg, "packet exceeds") {
		t.Errorf("findings %v, want the failure warned of", ws)
	}
	for _, strict := range []bool{false, true} {
		src := &testutil.CountingSource{Src: container.BytesSource(raw)}
		d, err := NewDemuxer(src, &container.DemuxerOptions{Strict: strict})
		if err != nil {
			t.Fatal(err)
		}
		src.Reset()
		landed, err := d.SeekSample(context.Background(), 0, 5000)
		if err != nil || landed > 5000 {
			t.Errorf("strict %v: a seek into the first link landed at %d (%v)", strict, landed, err)
		}
		t.Logf("strict %v: a seek into the first link of a fresh open read %d bytes", strict, src.Bytes)
		if src.Bytes > int64(len(a))+scanStep {
			t.Errorf("strict %v: a seek into the first link read %d bytes", strict, src.Bytes)
		}
		werr := d.Walk(context.Background())
		if strict != (werr != nil) {
			t.Errorf("strict %v: the walk answered %v", strict, werr)
		}
		if landed, err := d.SeekSample(context.Background(), 0, 1000); err != nil || landed > 1000 {
			t.Errorf("strict %v: a seek into the first link behind the walk landed at %d (%v)", strict, landed, err)
		}
		if strict {
			if _, err := d.SeekSample(context.Background(), 0, 1<<40); err == nil {
				t.Error("a strict seek past the failure landed")
			}
			continue
		}
		if tr := d.Tracks()[0]; tr.Samples != samples || !tr.SamplesExact || tr.Chained != 1 {
			t.Errorf("the walk says %d samples (exact %v), %d chained; want %d, 1", tr.Samples, tr.SamplesExact, tr.Chained, samples)
		}
		if landed, err := d.SeekSample(context.Background(), 0, 1<<40); err != nil || landed > 312+samples {
			t.Errorf("a seek past the end landed at %d (%v)", landed, err)
		}
	}
}

// TestASeekWalksOnlyToItsLink: a seek on a chain not yet walked walks the
// links as far as the one that holds its target, no further, and the next
// seek goes on from there. Past the links it walks, a seek reads what a
// read's window reads ahead.
func TestASeekWalksOnlyToItsLink(t *testing.T) {
	var parts [][]byte
	for i := range 8 {
		parts = append(parts, longOpusLink(uint32(i+1), 312, 3, 20, 1000, int64(60*i), 0))
	}
	raw := slices.Concat(parts...)
	const per = 60*960 - 312
	upTo := func(k int) int64 { return int64(len(slices.Concat(parts[:k+1]...))) }
	for _, k := range []int{0, 3, 7} {
		src := &testutil.CountingSource{Src: container.BytesSource(raw)}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		src.Reset()
		target := int64(312 + k*per + per/2)
		if landed, err := d.SeekSample(context.Background(), 0, target); err != nil || landed > target {
			t.Fatalf("a seek to %d landed at %d (%v)", target, landed, err)
		}
		t.Logf("a seek into link %d read %d bytes, the links up to it %d", k, src.Bytes, upTo(k))
		if src.Bytes > upTo(k)+2*scanStep {
			t.Errorf("a seek into link %d read %d bytes, the links up to it %d", k, src.Bytes, upTo(k))
		}
		if d.Walked() != (k == 7) {
			t.Errorf("a seek into link %d left the chain walked %v", k, d.Walked())
		}
		if k != 3 {
			continue
		}
		src.Reset()
		target = int64(312 + 6*per + 100)
		if landed, err := d.SeekSample(context.Background(), 0, target); err != nil || landed > target {
			t.Fatalf("a seek to %d landed at %d (%v)", target, landed, err)
		}
		t.Logf("a seek on into link 6 read %d bytes, links 4 to 6 %d", src.Bytes, upTo(6)-upTo(3))
		if most := upTo(6) - upTo(3) + 2*scanStep; src.Bytes > most {
			t.Errorf("a seek on into link 6 read %d bytes, want at most %d", src.Bytes, most)
		}
	}
}

// TestARestoredLinkTableSeeksWithoutAWalk: a walked chain's link table
// restores into a fresh open, which then states the walked track and seeks
// without a walk, landing where the walked open lands. A table that no
// longer matches the file, a damaged blob, a chain with findings, and an
// open that has read are each declined or not snapshotted.
func TestARestoredLinkTableSeeksWithoutAWalk(t *testing.T) {
	var raw []byte
	for i := range 6 {
		raw = append(raw, longOpusLink(uint32(i+1), 312, 3, 20, 1000, int64(60*i), 0)...)
	}
	walked := open(t, raw, false)
	if !walked.KeepsIndex() || walked.IndexSnapshot() != nil {
		t.Fatal("an unwalked chain keeps no index or snapshots one")
	}
	walk(t, walked)
	blob := walked.IndexSnapshot()
	if blob == nil {
		t.Fatal("a walked chain snapshots nothing")
	}
	src := &testutil.CountingSource{Src: container.BytesSource(raw)}
	d, err := NewDemuxer(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	src.Reset()
	if !d.RestoreIndex(blob) {
		t.Fatal("a fresh open declined its own file's link table")
	}
	t.Logf("the restore read %d bytes of %d", src.Bytes, len(raw))
	if got, want := d.Tracks()[0], walked.Tracks()[0]; !d.Walked() || !reflect.DeepEqual(got, want) {
		t.Errorf("the restored open says %+v, the walked one %+v", got, want)
	}
	if d.IndexSnapshot() != nil {
		t.Error("a restored table snapshots again")
	}
	for _, target := range []int64{0, 100000, 250000, 1 << 40} {
		src.Reset()
		got, err := d.SeekSample(context.Background(), 0, target)
		want, werr := walked.SeekSample(context.Background(), 0, target)
		if err != nil || werr != nil || got != want {
			t.Errorf("a seek to %d landed at %d (%v), the walked open at %d (%v)", target, got, err, want, werr)
		}
		t.Logf("a seek to %d of the restored open read %d bytes", target, src.Bytes)
		if src.Bytes > 2*scanStep {
			t.Errorf("a seek to %d of the restored open read %d bytes", target, src.Bytes)
		}
	}
	testutil.DeclinesARestoreOnceRead(t, func() (container.Demuxer, error) { return NewDemuxer(container.BytesSource(raw), nil) })
	parts := links(t, raw)
	third := len(slices.Concat(parts[:2]...))
	other := slices.Concat(slices.Concat(parts[:2]...), longOpusLink(9, 312, 3, 20, 1000, 120, 0), slices.Concat(parts[3:]...))
	flipped := slices.Clone(blob)
	flipped[20] ^= 1
	for _, c := range []struct {
		name string
		raw  []byte
		blob []byte
	}{
		{"a link's first page changed", reflag(t, raw, third, flagBOS|flagContinued), blob},
		{"a link of another serial", other, blob},
		{"a byte flipped", raw, flipped},
		{"cut short", raw, blob[:len(blob)-6]},
		{"a longer file", slices.Concat(raw, tinyOpusLink(9)), blob},
	} {
		e := open(t, c.raw, false)
		if e.RestoreIndex(c.blob) {
			t.Errorf("%s: the restore took the table", c.name)
		}
	}
	junk := slices.Concat(longOpusLink(1, 312, 3, 20, 1000, 0, 0), []byte("not a page"), longOpusLink(2, 312, 3, 20, 1000, 60, 0))
	r := open(t, junk, false)
	walk(t, r)
	if len(r.Warnings()) == 0 || r.IndexSnapshot() != nil {
		t.Errorf("a chain whose walk found %v snapshots its table", r.Warnings())
	}
	if one := open(t, longOpusLink(1, 312, 3, 20, 1000, 0, 0), false); one.KeepsIndex() {
		t.Error("one stream keeps an index")
	}
}

// TestALinkWithoutItsFirstPageIsDamage: the pages of a stream whose first
// page is missing, between two links or behind the last, are passed over as
// damage, which Strict refuses; the links around them play.
func TestALinkWithoutItsFirstPageIsDamage(t *testing.T) {
	one, two, three := longOpusLink(1, 312, 3, 4, 100, 0, 0), longOpusLink(2, 312, 3, 4, 100, 50, 0), longOpusLink(3, 312, 3, 4, 100, 100, 0)
	_, size := pageAt(t, two, 0)
	for _, c := range []struct {
		name    string
		raw     []byte
		samples int64
	}{
		{"between", slices.Concat(one, two[size:], three), 2 * (12*960 - 312)},
		{"behind the last", slices.Concat(one, two[size:]), 12*960 - 312},
	} {
		d := open(t, c.raw, false)
		walk(t, d)
		if tr := d.Tracks()[0]; tr.Samples != c.samples {
			t.Errorf("%s: the walk says %d samples, want %d", c.name, tr.Samples, c.samples)
		}
		want := fmt.Sprintf("%d bytes of pages of a stream whose first page is missing, passed over", len(two)-size)
		if ws := d.Warnings(); len(ws) != 1 || ws[0].Kind != container.Damage || ws[0].Msg != want || ws[0].Offset != int64(len(one)) {
			t.Errorf("%s: findings %v, want %q at %d", c.name, ws, want, len(one))
		}
		if err := open(t, c.raw, true).Walk(context.Background()); err == nil {
			t.Errorf("%s: a strict walk passed over the pages", c.name)
		}
		if pkts, _ := readEvery(open(t, c.raw, false)); int64(len(pkts)) != c.samples/(12*960-312)*12 {
			t.Errorf("%s: read %d packets", c.name, len(pkts))
		}
	}
}

// TestAStreamThatEndsFirstInItsGroupReadsToItsEnd: an audio stream grouped
// with another, as in a video file, that ends long before the other reads
// to its own last page and no further: the pages behind it are the group's
// and begin no link.
func TestAStreamThatEndsFirstInItsGroupReadsToItsEnd(t *testing.T) {
	const video = 0x7E0
	raw := slices.Concat(buildPage(flagBOS, 0, video, 0, append([]byte("\x80theora"), make([]byte, 34)...)),
		buildPage(flagBOS, 0, 1, 0, muxOpusHead(312)),
		buildPage(0, 0, 1, 1, append([]byte("OpusTags"), make([]byte, 8)...)))
	frame := make([]byte, 4000)
	seq := uint32(1)
	for i := range 40 {
		flags := byte(0)
		if i == 39 {
			flags = flagEOS
		}
		pkt := make([]byte, 200)
		pkt[0] = 31<<3 | 0x4
		raw = append(raw, buildPage(flags, int64(i+1)*960, 1, uint32(i+2), pkt)...)
		raw = append(raw, buildPage(0, int64(i), video, seq, frame)...)
		seq++
	}
	audioEnd := int64(len(raw))
	for len(raw) < 2<<20 {
		raw = append(raw, buildPage(0, int64(seq), video, seq, frame)...)
		seq++
	}
	src := &testutil.CountingSource{Src: container.BytesSource(raw)}
	d, err := NewDemuxer(src, &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	opened := src.Bytes
	src.Reset()
	if pkts, end := readEvery(d); end != io.EOF || len(pkts) != 40 {
		t.Fatalf("read %d packets to %v, want the stream's 40", len(pkts), end)
	}
	t.Logf("the open read %d bytes, the read %d; the audio ends at %d of %d", opened, src.Bytes, audioEnd, len(raw))
	if most := audioEnd + scanStep; src.Bytes > most {
		t.Errorf("the read read %d bytes, want at most %d: the audio ends at %d of %d", src.Bytes, most, audioEnd, len(raw))
	}
	if tr := d.Tracks()[0]; tr.Chained != 0 || tr.Samples != 40*960-312 || !d.Walked() {
		t.Errorf("the track says %d samples, %d chained, walked %v", tr.Samples, tr.Chained, d.Walked())
	}
}

// songLink is an Opus link with comments, of one packet of 960 samples behind a
// pre-skip of 312, or of its headers alone.
func songLink(serial uint32, audio bool, comments ...string) []byte {
	tags := binary.LittleEndian.AppendUint32([]byte("OpusTags\x02\x00\x00\x00me"), uint32(len(comments)))
	for _, c := range comments {
		tags = append(binary.LittleEndian.AppendUint32(tags, uint32(len(c))), c...)
	}
	out := slices.Concat(buildPage(flagBOS, 0, serial, 0, muxOpusHead(312)), buildPage(0, 0, serial, 1, tags))
	if !audio {
		return append(out, buildPage(flagEOS, 1, serial, 2)...)
	}
	return append(out, buildPage(flagEOS, 960, serial, 2, []byte{31<<3 | 0x4, 0, 0})...)
}

// TestAChainListsTheLinksThatPlay: each by its first sample, its length and its
// bytes, as far as a read or the walk has met it; a link of headers alone plays
// nothing and is not listed. A restored link table lists what the walk did.
func TestAChainListsTheLinksThatPlay(t *testing.T) {
	const plays = 960 - 312
	one, two, three, none := songLink(1, true, "TITLE=a"), songLink(2, true), songLink(3, true, "TITLE=c"), songLink(4, false, "TITLE=d")
	for _, tc := range []struct {
		name  string
		links [][]byte
		list  []int // the links listed, by index
		tags  []bool
		saves bool // the walk notes nothing past the open, so its table is kept
	}{
		{"three songs, the second untagged", [][]byte{one, two, three}, []int{0, 1, 2}, []bool{false, false, true}, true},
		{"headers alone in front", [][]byte{none, one, three}, []int{1, 2}, []bool{false, true}, true},
		{"headers alone between", [][]byte{one, none, three}, []int{0, 2}, []bool{false, true}, false},
		{"headers alone behind", [][]byte{one, three, none}, []int{0, 1}, []bool{false, true}, false},
		{"one song and headers alone", [][]byte{one, none}, nil, nil, false},
	} {
		raw := slices.Concat(tc.links...)
		d, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Base: 7})
		if err != nil {
			t.Fatal(err)
		}
		if got := d.JoinedStreams(); got != nil {
			t.Errorf("%s: the open lists %+v", tc.name, got)
		}
		walk(t, d)
		var want []container.JoinedStream
		for n, i := range tc.list {
			at := len(slices.Concat(tc.links[:i]...))
			s := container.JoinedStream{Start: int64(n) * plays, Samples: plays, Offset: int64(7 + at), End: int64(7 + at + len(tc.links[i])), Unread: tc.tags[n]}
			if i == 0 {
				s.Offset = 0
			}
			want = append(want, s)
		}
		got := d.JoinedStreams()
		if !slices.Equal(got, want) {
			t.Errorf("%s: the walk lists %+v, want %+v", tc.name, got, want)
		}
		if allocs := testing.AllocsPerRun(10, func() { d.JoinedStreams() }); allocs != 0 {
			t.Errorf("%s: a second look at the list allocates %v times", tc.name, allocs)
		}
		if !tc.saves {
			continue
		}
		restored, err := NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Base: 7})
		if err != nil {
			t.Fatal(err)
		}
		if !restored.RestoreIndex(d.IndexSnapshot()) {
			t.Fatalf("%s: the link table did not restore", tc.name)
		}
		if got := restored.JoinedStreams(); !slices.Equal(got, want) {
			t.Errorf("%s: a restored link table lists %+v, want %+v", tc.name, got, want)
		}
	}

	// A read into the second link knows where it starts and no more.
	d := open(t, slices.Concat(one, two, three), false)
	var pkt container.Packet
	for d.JoinedStreams() == nil {
		if err := d.ReadPacket(&pkt); err != nil {
			t.Fatal(err)
		}
	}
	met := d.JoinedStreams()
	want := []container.JoinedStream{{Samples: plays, End: int64(len(one))}, {Start: plays, Samples: -1, Offset: int64(len(one)), End: -1}}
	if !slices.Equal(met, want) {
		t.Errorf("a read into the second link lists %+v, want %+v", met, want)
	}
	walk(t, d)
	if !slices.Equal(met, want) {
		t.Errorf("the walk changed the list handed out in front of it to %+v", met)
	}
}

// TestAChainCountsTheLinksWhoseTagsAreUnread: a reader of a chained file's tags
// reads the first link that plays, so those of each link behind it that plays
// are unread, where it holds any: an Icecast source names each song in a link of
// its own, liquidsoap names none and opens a file with headers alone, and an
// encoder given nothing to name leaves its stamp.
func TestAChainCountsTheLinksWhoseTagsAreUnread(t *testing.T) {
	link := songLink
	for _, tc := range []struct {
		name string
		raw  []byte
		want int
	}{
		{"an ezstream rip of three songs", fixtureLocal(t, "ezstream-opus.opus"), 2},
		{"the same in Vorbis", fixtureLocal(t, "ezstream-vorbis.ogg"), 2},
		{"a liquidsoap file, its links untagged", fixtureLocal(t, "liquidsoap-chain.opus"), 0},
		{"FLAC", slices.Concat(flacLink(t, 1, 2), flacLink(t, 2, 2)), 0},
		{"headers alone, then two songs", slices.Concat(link(1, false, "TITLE=a"), link(2, true, "TITLE=b"), link(3, true, "TITLE=c")), 1},
		{"a song, then headers alone", slices.Concat(link(1, true, "TITLE=a"), link(2, false, "TITLE=b")), 0},
		{"three songs, the second untagged", slices.Concat(link(1, true, "TITLE=a"), link(2, true), link(3, true, "TITLE=c")), 1},
		{"one song", link(1, true, "TITLE=a"), 0},
		{"three songs stamped alone", slices.Concat(link(1, true, "encoder=Lavc62 libopus"), link(2, true, "encoder=Lavc62 libopus"),
			link(3, true, "ENCODER=opusenc", "ENCODER_OPTIONS=--bitrate 96")), 0},
		{"three songs with a level alone", slices.Concat(link(1, true, "R128_TRACK_GAIN=-512"), link(2, true, "R128_TRACK_GAIN=100"),
			link(3, true, "replaygain_track_gain=-3.00 dB")), 0},
		{"a stamp in front of a title, and an empty title", slices.Concat(link(1, true), link(2, true, "encoder=Lavc62 libopus", "title=b"),
			link(3, true, "TITLE=")), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walked := open(t, tc.raw, false)
			walk(t, walked)
			restored := open(t, tc.raw, false)
			if blob := walked.IndexSnapshot(); blob != nil {
				if !restored.RestoreIndex(blob) {
					t.Fatal("the link table did not restore")
				}
				// A split's pieces each restore it and read a part.
				if got := container.UnreadJoined(restored.JoinedStreams()); got != tc.want {
					t.Errorf("a restored link table counts %d, want %d", got, tc.want)
				}
			}
			for how, d := range map[string]*Demuxer{"a read": open(t, tc.raw, false), "a read behind a walk": walked, "a read of a restored chain": restored} {
				if _, err := readEvery(d); err != io.EOF {
					t.Fatal(err)
				}
				if got := container.UnreadJoined(d.JoinedStreams()); got != tc.want {
					t.Errorf("%s counts %d, want %d", how, got, tc.want)
				}
			}
		})
	}
}
