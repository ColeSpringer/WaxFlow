package oracletest

// The stream behind a leading ID3v2 tag whose declared size is wrong, as both
// readers find it. waxlabel reads such a tag to where its frames and padding
// end and finds the stream there or inside what the size claims; the engine's
// format detection resolves the tag by the same rules where they fit its
// bounded open (format/leading.go). Each cell builds a shape around a clean
// stream and requires both readers to name the stream's format and read the
// stream's own length: waxlabel's count and duration as it reads the clean
// stream, the samples the engine decodes from it. A cell where they cannot
// agree is a named entry, asserted to hold, so it fails when they come to.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	waxlabel "github.com/colespringer/waxlabel"

	"github.com/colespringer/waxflow"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

// syncsafe is n as a sync-safe integer.
func syncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}
}

// id3Frame is an ID3v2 frame of version v holding body whose size field
// states n, sync-safe in v2.4 unless plain.
func id3Frame(v byte, id string, body []byte, n int, plain bool) []byte {
	size := binary.BigEndian.AppendUint32(nil, uint32(n))
	if v == 4 && !plain {
		size = syncsafe(n)
	}
	return slices.Concat([]byte(id), size, []byte{0, 0}, body)
}

func id3Text(v byte, id, s string) []byte {
	body := append([]byte{0}, s...)
	return id3Frame(v, id, body, len(body), false)
}

// id3Tag is an ID3v2 tag of version v of a true size holding parts.
func id3Tag(v byte, parts ...[]byte) []byte {
	body := slices.Concat(parts...)
	return slices.Concat([]byte{'I', 'D', '3', v, 0, 0}, syncsafe(len(body)), body)
}

// overstating is tag whose header declares over bytes more than it holds.
func overstating(tag []byte, over int) []byte {
	return slices.Concat(tag[:6], syncsafe(len(tag)-10+over), tag[10:])
}

// mpegUnits returns where each of the first n frames of an MPEG or ADTS
// stream with nothing in front of its first frame ends.
func mpegUnits(t *testing.T, raw []byte, n int, adts bool) []int {
	t.Helper()
	var ends []int
	for at := 0; len(ends) < n; {
		h := raw[at:]
		if h[0] != 0xFF {
			t.Fatalf("no frame at %d", at)
		}
		if adts {
			at += int(h[3]&3)<<11 | int(h[4])<<3 | int(h[5]>>5)
		} else {
			br := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}[h[2]>>4]
			at += 144*br*1000/44100 + int(h[2]>>1&1)
		}
		ends = append(ends, at)
	}
	return ends
}

// leadStream is a clean stream the cells put a tag in front of.
type leadStream struct {
	name string
	raw  []byte
	// units is where each of its first frames ends, for a stream of frames.
	units []int
}

// leadCell is one shape: a stream behind a leading tag.
type leadCell struct {
	stream, shape string
	raw           []byte
}

func leadCells(t *testing.T) ([]leadStream, []leadCell) {
	cbr := repoFile(t, "testdata", "sine-cbr128.mp3")
	untagged := repoFile(t, "testdata", "sine-untagged.mp3")
	adts := repoFile(t, "container", "adts", "testdata", "stereo.aac")
	wv := repoFile(t, "testdata", "sine-s16.wv")
	wvBlocks, _ := wvBlocks(t, wv)
	streams := []leadStream{
		{"flac", repoFile(t, "testdata", "sine-s16.flac"), nil},
		{"wavpack", wv, append(wvBlocks[1:], len(wv))},
		{"ape", repoFile(t, "testdata", "sine-s16.ape"), nil},
		{"musepack SV8", repoFile(t, "testdata", "sine-s16.mpc"), nil},
		{"musepack SV7", repoFile(t, "testdata", "noise-s16.mpc"), nil},
		{"musepack SV7, uncounted", testutil.SV7Uncounted(repoFile(t, "testdata", "noise-s16.mpc")), nil},
		{"ogg vorbis", repoFile(t, "container", "ogg", "testdata", "golden-vorbis.ogg"), nil},
		{"ogg opus", repoFile(t, "container", "ogg", "testdata", "golden-opus.opus"), nil},
		{"ogg flac", repoFile(t, "testdata", "sine-s16.oga"), nil},
		{"adts", adts, mpegUnits(t, adts, 6, true)},
		{"mp3", cbr, mpegUnits(t, cbr, 16, false)},
		{"mp3 untagged", untagged, mpegUnits(t, untagged, 16, false)},
	}
	frames := slices.Concat(id3Text(3, "TIT2", "Tag Title"), id3Text(3, "TALB", "Tag Album"))
	t3 := id3Tag(3, frames)
	title := id3Text(3, "TIT2", "Tag Title")
	png := slices.Concat([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), make([]byte, 17))
	coverBody := slices.Concat([]byte("\x00image/png\x00\x03\x00"), png, bytes.Repeat([]byte{0xA5}, 70<<10))
	cover := id3Frame(3, "APIC", coverBody, len(coverBody), false)
	comm := func(fill byte, n int) []byte {
		return id3Frame(4, "COMM", slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte{fill}, n-5)), n, true)
	}
	twoWays := id3Tag(4, comm('d', 256), id3Text(4, "TIT2", "Two Title"))
	runsOn := func(v byte) []byte {
		album := []byte("\x00Tag Album")
		return id3Tag(v, id3Text(v, "TIT2", "Tag Title"), id3Frame(v, "TALB", album, len(album)+100, false))
	}
	nine := func(n int) []byte {
		var b []byte
		for i := range n {
			b = append(b, id3Tag(3, id3Text(3, "TIT2", "Tag "+string(rune('0'+i))))...)
		}
		return b
	}
	var cells []leadCell
	for _, s := range streams {
		past := len(s.raw) + 1000
		add := func(shape string, raw ...[]byte) {
			cells = append(cells, leadCell{s.name, shape, slices.Concat(append(raw, s.raw)...)})
		}
		add("a size past the end", overstating(t3, past))
		add("a size past the end, padded", overstating(id3Tag(3, frames, make([]byte, 300)), past))
		add("a size past the end, a 70 KiB cover", overstating(id3Tag(3, frames, cover), past))
		add("a header alone past the end", overstating(id3Tag(3), past))
		junk := []byte("\x01\x02 bytes no frame holds \xfe")
		add("a size past the end, a 70 KiB cover and bytes no frame holds", overstating(id3Tag(3, frames, cover), past), junk)
		add("a size into the stream, a 70 KiB cover and bytes no frame holds", overstating(id3Tag(3, frames, cover), len(junk)+len(s.raw)/2), junk)
		add("a size into the stream by half", overstating(t3, len(s.raw)/2))
		add("a size into the stream by 100", overstating(t3, 100))
		// The size lands inside the stream behind a padding read past the
		// walk's first window, and past its read budget.
		add("a size into the stream by half, 9 KiB padded", overstating(id3Tag(3, frames, make([]byte, 9<<10)), len(s.raw)/2))
		add("a size into the stream by 100, 100 KiB padded", overstating(id3Tag(3, frames, make([]byte, 100<<10)), 100))
		add("a size into the stream by 100, 2 MiB padded", overstating(id3Tag(3, frames, make([]byte, 2<<20)), 100))
		add("a copy of the head", id3Tag(3, title, s.raw[:1000], make([]byte, 37)))
		add("a copy of the head, the size 500 over", overstating(id3Tag(3, title, s.raw[:1000], make([]byte, 37)), 500))
		add("nine tags", nine(9))
		add("eight tags, a ninth past the end", nine(8), overstating(t3, past))
		add("a size byte of 0x80", id3Tag(4, comm('c', 200), id3Text(4, "TIT2", "Hi"), id3Text(4, "TALB", "Hi Album")))
		add("a size read two ways", twoWays)
		add("a size read two ways, past the end", overstating(twoWays, past))
		add("a v2.3 frame run on, past the end", overstating(runsOn(3), past))
		add("a v2.4 frame run on, past the end", overstating(runsOn(4), past))
		add("a v2.3 frame run on, into the stream", overstating(runsOn(3), len(s.raw)/2))
		add("a v2.4 frame run on, into the stream", overstating(runsOn(4), len(s.raw)/2))
		// A stream a whole window behind the tag's frames.
		add("70 KiB the frames do not hold, past the end", overstating(id3Tag(3, title), past+70<<10), bytes.Repeat([]byte{0xA5}, 70<<10))
		if s.units != nil {
			add("a size onto the fourth unit", overstating(t3, s.units[2]))
			add("a size onto the fourth unit, 100 KiB padded", overstating(id3Tag(3, frames, make([]byte, 100<<10)), s.units[2]))
			add("three units copied", id3Tag(3, title, s.raw[:s.units[2]]))
		}
		if len(s.units) > 15 {
			// Units the stream holds further in, as a tag grown in place
			// leaves them.
			add("five units from the tenth, 300 over", overstating(id3Tag(3, title, s.raw[s.units[9]:s.units[14]]), 300))
		}
	}
	// An Ogg page in a frame of a ninth tag, past the chain's bound.
	ogg := repoFile(t, "container", "ogg", "testdata", "golden-vorbis.ogg")
	page := ogg[:27+int(ogg[26])+int(ogg[27])]
	for _, s := range streams[:1] {
		priv := id3Tag(3, id3Frame(3, "PRIV", slices.Concat([]byte("owner\x00"), page), 6+len(page), false))
		cells = append(cells, leadCell{s.name, "eight tags, an Ogg page in a ninth", slices.Concat(nine(8), priv, s.raw)})
	}
	// A whole copy of the stream's metadata frame right ahead of its own,
	// as a tagger leaves one, inside the size.
	n, _, ok := mpa.MetaFrame(cbr)
	if !ok {
		t.Fatal("sine-cbr128.mp3 opens with no metadata frame")
	}
	two := slices.Concat(id3Text(3, "TIT2", "title"), id3Text(3, "TIT2", "title"))
	v22 := []byte("TT2\x00\x00\x06\x00title")
	for _, c := range []struct {
		shape string
		lead  []byte
	}{
		{"a copy of its metadata frame, the size into the stream", overstating(id3Tag(3, two, cbr[:n]), 711)},
		{"a copy of its metadata frame behind padding, the size into the stream", overstating(id3Tag(2, v22, make([]byte, 18<<10), cbr[:n]), 3)},
		{"a copy of its metadata frame, a size of the copy", id3Tag(3, two, cbr[:n])},
		{"a copy of its metadata frame, a size past the end", overstating(id3Tag(3, two, cbr[:n]), len(cbr)+1000)},
	} {
		cells = append(cells, leadCell{"mp3", c.shape, slices.Concat(c.lead, cbr)})
	}
	// Frames of another sample rate ahead of the stream, inside the size.
	at48k := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 3)
	cells = append(cells, leadCell{"mp3", "frames at 48 kHz ahead of it, 300 over", slices.Concat(overstating(id3Tag(3, frames, at48k), 300), cbr)})
	return streams, cells
}

// leadDeficits are the cells where the readers cannot agree, by stream and
// shape, each with what holds of it and why.
var leadDeficits = map[[2]string]struct {
	holds func(wl waxlabel.Format, native string, nativeOK bool) bool
	why   string
}{
	// The library's defect: the last frame runs on into the FLAC stream and
	// through its PADDING block's zeros to the declared end.
	{"flac", "a v2.3 frame run on, into the stream"}: {wlNamesMP3, "waxlabel reads a frame run on into FLAC padding as reaching the declared size, and names the file MP3"},
	{"flac", "a v2.4 frame run on, into the stream"}: {wlNamesMP3, "waxlabel reads a frame run on into FLAC padding as reaching the declared size, and names the file MP3"},
}

func wlNamesMP3(wl waxlabel.Format, _ string, _ bool) bool { return wl == waxlabel.FormatMP3 }

// beyondTheWindow are the shapes whose stream lies past what the engine's
// bounded open looks at: 64 KiB behind where the tag's frames end, or behind
// padding past the 1 MiB the walk of a tag reads. The bounds are design
// parameters, so these are entries, not deficits.
var beyondTheWindow = map[string]bool{
	"70 KiB the frames do not hold, past the end": true,
	"a size into the stream by 100, 2 MiB padded": true,
}

func TestWaxlabelAgreesStreamBehindALeadingTag(t *testing.T) {
	streams, cells := leadCells(t)
	clean := map[string]leadRead{}
	for _, s := range streams {
		r := readLead(t, s.raw)
		if r.err != nil || r.nativeErr != nil {
			t.Fatalf("%s: %v, %v", s.name, r.err, r.nativeErr)
		}
		clean[s.name] = r
	}
	for _, c := range cells {
		t.Run(c.stream+", "+c.shape, func(t *testing.T) {
			want, got := clean[c.stream], readLead(t, c.raw)
			wlAgrees := got.err == nil && got.format == want.format && got.total == want.total && got.dur == want.dur
			nativeAgrees := got.nativeErr == nil && got.container == want.container && got.samples == want.samples
			switch d, ok := leadDeficits[[2]string{c.stream, c.shape}]; {
			case ok:
				if !d.holds(got.format, got.container, got.nativeErr == nil) || !nativeAgrees {
					t.Errorf("the entry no longer holds (%s): waxlabel %v %d %v (%v), native %s %d (%v)",
						d.why, got.format, got.total, got.dur, got.err, got.container, got.samples, got.nativeErr)
				}
			case beyondTheWindow[c.shape]:
				if !wlAgrees || nativeAgrees {
					t.Errorf("the stream past the engine's bounded open: waxlabel %v %v (%v), native %s %d (%v); want waxlabel to read it and the engine not",
						got.format, got.dur, got.err, got.container, got.samples, got.nativeErr)
				}
			default:
				if !wlAgrees {
					t.Errorf("waxlabel reads %v, %d samples, %v (%v); the clean stream %v, %d, %v", got.format, got.total, got.dur, got.err, want.format, want.total, want.dur)
				}
				if !nativeAgrees {
					t.Errorf("the engine reads %s, %d samples (%v); the clean stream %s, %d", got.container, got.samples, got.nativeErr, want.container, want.samples)
				}
				if got.err == nil && got.nativeErr == nil && nativeFormat(got.container, got.codec) != got.format {
					t.Errorf("waxlabel names %v, the engine %s", got.format, got.container)
				}
			}
		})
	}
}

// TestWaxlabelAgreesStreamJoinedBehindALeadingTag: two streams joined behind
// a tag whose size runs to the second or past its start, and a stream of
// frames joined to itself behind one whose size runs to the second copy, into
// the first or past the end: both readers read from the first, as a whole
// stream is never passed over. Copies ending in an ID3v1 tag, the size
// running to the second, read the second alone. Named entry: Ogg links of two
// codecs, the size declaring the second, which the library counts alone and
// the engine reads as a chain.
func TestWaxlabelAgreesStreamJoinedBehindALeadingTag(t *testing.T) {
	entry := map[string]bool{"ogg, 0 over": true}
	for _, c := range []struct {
		name          string
		first, second []byte
	}{
		{"flac", repoFile(t, "testdata", "sine-s16.flac"), repoFile(t, "testdata", "sine-s24.flac")},
		{"ape", repoFile(t, "testdata", "sine-s16.ape"), repoFile(t, "container", "apen", "testdata", "seek.ape")},
		{"musepack SV8", repoFile(t, "testdata", "sine-s16.mpc"), repoFile(t, "container", "mpc", "testdata", "seek.mpc")},
		{"musepack SV7", repoFile(t, "testdata", "noise-s16.mpc"), repoFile(t, "container", "mpc", "testdata", "seek-sv7.mpc")},
		{"wavpack", repoFile(t, "testdata", "sine-s16.wv"), repoFile(t, "container", "wv", "testdata", "seek-mono.wv")},
		{"ogg", repoFile(t, "container", "ogg", "testdata", "golden-vorbis.ogg"), repoFile(t, "testdata", "sine-s16.oga")},
	} {
		joined := slices.Concat(c.first, c.second)
		want := readLead(t, joined)
		for _, over := range []int{0, 500} {
			name := fmt.Sprintf("%s, %d over", c.name, over)
			t.Run(name, func(t *testing.T) {
				got := readLead(t, slices.Concat(overstating(id3Tag(3, id3Text(3, "TIT2", "Tag Title")), len(c.first)+over), joined))
				if entry[name] {
					second := readLead(t, c.second)
					if got.format != second.format || got.total != second.total || got.nativeErr != nil || got.samples != want.samples {
						t.Errorf("the entry no longer holds: waxlabel reads %v, %d samples (the second link %v, %d); the engine %d (the joined file %d)",
							got.format, got.total, second.format, second.total, got.samples, want.samples)
					}
					return
				}
				if got.err != nil || got.format != want.format || got.total != want.total || got.dur != want.dur {
					t.Errorf("waxlabel reads %v, %d samples (%v); the joined file %v, %d", got.format, got.total, got.err, want.format, want.total)
				}
				if got.nativeErr != nil || got.container != want.container || got.samples != want.samples {
					t.Errorf("the engine reads %s, %d samples (%v); the joined file %s, %d (%v)", got.container, got.samples, got.nativeErr, want.container, want.samples, want.nativeErr)
				}
			})
		}
	}
	v1 := slices.Concat([]byte("TAG"), make([]byte, 125))
	cbr, vbr := repoFile(t, "testdata", "sine-cbr128.mp3"), repoFile(t, "testdata", "sine-vbr.mp3")
	untagged, adts := repoFile(t, "testdata", "sine-untagged.mp3"), repoFile(t, "container", "adts", "testdata", "stereo.aac")
	alike := untagged[:mp3Frames(t, untagged)[1]]
	for _, c := range []struct {
		name string
		a    []byte
		v1   bool
	}{
		{"mp3, an Info frame", cbr, false},
		{"mp3, a Xing frame", vbr, false},
		{"mp3, no metadata frame", untagged, false},
		{"adts", adts, false},
		{"mp3, an Info frame, an ID3v1 tag", slices.Concat(cbr, v1), true},
		{"mp3, no metadata frame, an ID3v1 tag", slices.Concat(untagged, v1), true},
		{"adts, an ID3v1 tag", slices.Concat(adts, v1), true},
		{"mp3, two frames alike, an ID3v1 tag", slices.Concat(alike, alike, v1), true},
	} {
		alone, both := readLead(t, c.a), readLead(t, slices.Concat(c.a, c.a))
		for _, size := range []struct {
			name string
			n    int
		}{{"exactly the first", len(c.a)}, {"100 in", 100}, {"past the end", 2*len(c.a) + 500}} {
			t.Run(fmt.Sprintf("%s, joined to itself, a size %s", c.name, size.name), func(t *testing.T) {
				want := both
				if c.v1 && size.n == len(c.a) {
					want = alone
				}
				got := readLead(t, slices.Concat(overstating(id3Tag(3, id3Text(3, "TIT2", "Tag Title")), size.n), c.a, c.a))
				if got.err != nil || got.format != want.format || got.total != want.total || got.dur != want.dur {
					t.Errorf("waxlabel reads %v, %d samples, %v (%v); want %v, %d, %v", got.format, got.total, got.dur, got.err, want.format, want.total, want.dur)
				}
				if got.nativeErr != nil || got.container != want.container || got.samples != want.samples {
					t.Errorf("the engine reads %s, %d samples (%v); want %s, %d", got.container, got.samples, got.nativeErr, want.container, want.samples)
				}
				if int64(got.total) != got.samples {
					t.Errorf("waxlabel counts %d samples, the engine reads %d", got.total, got.samples)
				}
			})
		}
	}
}

// TestWaxlabelAgreesSelfJoinBehindATrailer: a stream of frames joined to
// itself, then bytes that many a frame's first byte opens (noise, noise like
// a JPEG's, 0xFF throughout), behind a tag whose size lands 100 bytes into the
// first copy or past the end: both readers read the file as without the tag.
func TestWaxlabelAgreesSelfJoinBehindATrailer(t *testing.T) {
	noise := func(n, ff uint32) []byte {
		b, x := make([]byte, n), uint32(1)
		for i := range b {
			x = x*1664525 + 1013904223
			if b[i] = byte(x >> 24); ff > 0 && x>>8%ff == 0 {
				b[i] = 0xFF
			}
		}
		return b
	}
	t3 := id3Tag(3, id3Text(3, "TIT2", "Tag Title"))
	for _, path := range [][]string{{"testdata", "sine-cbr128.mp3"}, {"container", "adts", "testdata", "stereo.aac"}} {
		a := repoFile(t, path...)
		for _, tr := range []struct {
			name string
			b    []byte
		}{{"noise", noise(100<<10, 0)}, {"noise like a JPEG", noise(60<<10, 64)}, {"0xFF", bytes.Repeat([]byte{0xFF}, 100<<10)}} {
			file := slices.Concat(a, a, tr.b)
			want := readLead(t, file)
			for _, over := range []int{100, 2*len(a) + 500} {
				t.Run(fmt.Sprintf("%s, %s behind, %d over", path[len(path)-1], tr.name, over), func(t *testing.T) {
					got := readLead(t, slices.Concat(overstating(t3, over), file))
					if got.err != nil || got.format != want.format || got.total != want.total {
						t.Errorf("waxlabel reads %v, %d samples (%v); the file %v, %d", got.format, got.total, got.err, want.format, want.total)
					}
					if got.nativeErr != nil || got.samples != want.samples || int64(got.total) != got.samples {
						t.Errorf("the engine reads %d samples (%v); the file %d, waxlabel %d", got.samples, got.nativeErr, want.samples, got.total)
					}
				})
			}
		}
	}
}

// TestWaxlabelAgreesLongCutHeadCopyInATag: a tag of a true size holding a copy
// of the stream's head cut 5 bytes short of a unit's end, or 7 bytes into one,
// however long: both readers read the stream alone.
func TestWaxlabelAgreesLongCutHeadCopyInATag(t *testing.T) {
	stereo := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	long := transcodeToBytes(t, stereo, 3*44100, waxflow.TranscodeOptions{Format: "aac", Container: "adts"})
	untagged := repoFile(t, "testdata", "sine-untagged.mp3")
	frame := untagged[mp3Frames(t, untagged)[1]:mp3Frames(t, untagged)[2]]
	alike := bytes.Repeat(frame, 300)
	seek := repoFile(t, "container", "wv", "testdata", "seek-mono.wv")
	blocks, _ := wvBlocks(t, seek)
	for _, s := range []struct {
		name string
		raw  []byte
		ends []int
		ks   []int
	}{
		{"adts", long, mpegUnits(t, long, adtsFrameCount(long), true), []int{65, adtsFrameCount(long) - 1}},
		{"mp3, frames alike", alike, mpegUnits(t, alike, 300, false), []int{40, 150, 299}},
		{"wavpack", seek, append(blocks[1:], len(seek)), []int{10, 20}},
	} {
		alone := readLead(t, s.raw)
		for _, k := range s.ks {
			for _, cut := range []int{-5, 7} {
				t.Run(fmt.Sprintf("%s, %d units%+d bytes", s.name, k, cut), func(t *testing.T) {
					got := readLead(t, slices.Concat(id3Tag(3, id3Text(3, "TIT2", "Tag Title"), s.raw[:s.ends[k-1]+cut]), s.raw))
					if got.err != nil || got.format != alone.format || got.total != alone.total {
						t.Errorf("waxlabel reads %v, %d samples (%v); the stream alone %v, %d", got.format, got.total, got.err, alone.format, alone.total)
					}
					if got.nativeErr != nil || got.samples != alone.samples {
						t.Errorf("the engine reads %d samples (%v); the stream alone %d", got.samples, got.nativeErr, alone.samples)
					}
				})
			}
		}
	}
}

// adtsFrameCount counts the frames of an ADTS stream.
func adtsFrameCount(raw []byte) int {
	n := 0
	for at := 0; at+6 <= len(raw); n++ {
		size := int(raw[at+3]&3)<<11 | int(raw[at+4])<<3 | int(raw[at+5]>>5)
		if size == 0 {
			break
		}
		at += size
	}
	return n
}

// TestWaxlabelAgreesNearWholeHeadCopy: a copy of a stream's head holding all
// of it but its last unit or two, cut inside a unit or ending in a unit's
// first bytes, then the stream, behind a tag whose size lands a byte short of
// the stream, a byte past its start or past the end. The engine reads the
// stream alone, the copy being cut short, and so does the library where it
// agrees. The named entries are the cells where the library takes the copy
// for the stream joined to itself: its rule asks only confirmed unit starts,
// which the cut unit is not. It then counts an ADTS copy's frames up to the
// cut, fewer than the stream's, and an MP3 copy's frames with the stream's.
func TestWaxlabelAgreesNearWholeHeadCopy(t *testing.T) {
	const (
		short = "all but the last unit, cut 5 bytes short"
		two   = "all but the last two units and 7 bytes"
	)
	entries := map[[2]string][]int{ // the sizes, by index, of each entry
		{"adts", short}: {1, 2}, {"adts", two}: {0, 1, 2},
		{"adts, the engine's", short}: {0, 1, 2}, {"adts, the engine's", two}: {0, 1, 2},
		{"mp3, no metadata frame", short}: {0, 1, 2}, {"mp3, no metadata frame", "all but the last unit and 7 bytes of it"}: {0, 1, 2},
		{"mp3, no metadata frame", two}: {0, 1, 2},
	}
	stereo := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	untagged, cbr := repoFile(t, "testdata", "sine-untagged.mp3"), repoFile(t, "testdata", "sine-cbr128.mp3")
	aacs := repoFile(t, "container", "adts", "testdata", "stereo.aac")
	long := transcodeToBytes(t, stereo, 3*44100, waxflow.TranscodeOptions{Format: "aac", Container: "adts"})
	wv := repoFile(t, "testdata", "sine-s16.wv")
	blocks, _ := wvBlocks(t, wv)
	for _, s := range []struct {
		name string
		raw  []byte
		ends []int // where each unit ends
	}{
		{"adts", aacs, mpegUnits(t, aacs, 8, true)},
		{"adts, the engine's", long, mpegUnits(t, long, adtsFrameCount(long), true)},
		{"mp3, no metadata frame", untagged, mpegUnits(t, untagged, 21, false)},
		{"mp3, an Info frame", cbr, mpegUnits(t, cbr, 22, false)},
		{"wavpack", wv, append(blocks[1:], len(wv))},
	} {
		alone := readLead(t, s.raw)
		n := len(s.ends)
		for _, cp := range []struct {
			shape string
			b     []byte
		}{
			{short, s.raw[:s.ends[n-2]-5]},
			{"all but the last unit and 7 bytes of it", s.raw[:s.ends[n-2]+7]},
			{two, s.raw[:s.ends[n-3]+7]},
		} {
			l := len(cp.b)
			for i, size := range []struct {
				name string
				over int
			}{{"a byte short of the stream", l - 1}, {"a byte past its start", l + 1}, {"past the end", l + len(s.raw) + 500}} {
				t.Run(fmt.Sprintf("%s, a copy of %s, a size %s", s.name, cp.shape, size.name), func(t *testing.T) {
					got := readLead(t, slices.Concat(overstating(id3Tag(3, id3Text(3, "TIT2", "Tag Title")), size.over), cp.b, s.raw))
					if got.nativeErr != nil || got.samples != alone.samples {
						t.Errorf("the engine reads %d samples (%v); the stream alone %d", got.samples, got.nativeErr, alone.samples)
					}
					entry := slices.Contains(entries[[2]string{s.name, cp.shape}], i)
					switch agrees := got.err == nil && got.format == alone.format && got.total == alone.total; {
					case entry && (agrees || got.err != nil || got.format != alone.format):
						t.Errorf("the entry no longer holds: waxlabel reads %v, %d samples (%v); the stream alone %d", got.format, got.total, got.err, alone.total)
					case !entry && !agrees:
						t.Errorf("waxlabel reads %v, %d samples (%v); the stream alone %v, %d", got.format, got.total, got.err, alone.format, alone.total)
					}
				})
			}
		}
	}
}

// TestWaxlabelAgreesDamagedBlocksBehindALeadingTag: a WavPack stream whose
// first blocks' markers or sizes are damaged, behind a tag whose last frame
// runs on into it and whose declared size runs past the end of the file, onto
// the stream's closing block or into the stream. The engine reads the stream
// as it reads it behind a tag of a true size, the damaged blocks found ahead
// of the first whole one, and both readers name WavPack and count the
// stream's samples. Where the WavPack demuxer reads less of the damaged
// stream than the library counts, behind any tag, the cell is a named entry;
// so is the one where the library counts less than the engine reads. The
// library's duration is not compared: with the first block damaged it takes
// the rate from the stream's closing block.
func TestWaxlabelAgreesDamagedBlocksBehindALeadingTag(t *testing.T) {
	wv := repoFile(t, "testdata", "sine-s16.wv")
	clean := readLead(t, wv)
	blocks, _ := wvBlocks(t, wv)
	album := []byte("\x00Tag Album")
	runsOn := id3Tag(3, id3Text(3, "TIT2", "Tag Title"), id3Frame(3, "TALB", album, len(album)+30, false))
	for _, c := range []struct {
		name    string
		damaged []int // the blocks damaged
		bytes   int   // how many bytes of each, from its marker
		over    int   // how far the declared size runs past the tag's bytes
		why     string
		// short marks an entry where the library counts less than the
		// engine reads, the whole stream.
		short bool
	}{
		{"the first block's marker, past the end", []int{0}, 4, len(wv) + 1000, "", false},
		{"the first block's marker and size, past the end", []int{0}, 8, len(wv) + 1000, "", false},
		{"the second block's marker, onto the closing block", []int{1}, 4, blocks[2], "", false},
		{"the first two blocks' markers, past the end", []int{0, 1}, 4, len(wv) + 1000,
			"the WavPack demuxer opens no stream whose first two blocks are damaged; the library counts them", false},
		{"the first two blocks' markers and sizes, past the end", []int{0, 1}, 8, len(wv) + 1000,
			"the WavPack demuxer opens no stream whose first two blocks are damaged; the library counts them", false},
		{"the second block's marker and size, onto the closing block", []int{1}, 8, blocks[2],
			"the WavPack demuxer drops a block damaged in marker and size; the library counts it", false},
		{"the first block's marker, into the stream by half", []int{0}, 4, len(wv) / 2,
			"the library reads the stream from the block behind the damaged first one where the size lands inside it; behind a tag of a true size it counts that block", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			damaged := bytes.Clone(wv)
			for _, b := range c.damaged {
				copy(damaged[blocks[b]:blocks[b]+c.bytes], "xxxxxxxx")
			}
			trueSize := readLead(t, slices.Concat(id3Tag(3, id3Text(3, "TIT2", "Tag Title")), damaged))
			got := readLead(t, slices.Concat(overstating(runsOn, c.over), damaged))
			if (got.nativeErr == nil) != (trueSize.nativeErr == nil) || got.samples != trueSize.samples {
				t.Errorf("the engine reads %d samples (%v); behind a tag of a true size %d (%v)", got.samples, got.nativeErr, trueSize.samples, trueSize.nativeErr)
			}
			agree := got.err == nil && got.nativeErr == nil && got.format == nativeFormat(got.container, got.codec) && int64(got.total) == got.samples
			if c.why != "" {
				held := !agree && got.err == nil && got.format == waxlabel.FormatWavPack
				if c.short {
					held = held && got.total < clean.total && got.samples == int64(clean.total)
				} else {
					held = held && got.total == clean.total
				}
				if !held {
					t.Errorf("the entry no longer holds (%s): waxlabel %v %d (%v), the engine %s %d (%v)", c.why, got.format, got.total, got.err, got.container, got.samples, got.nativeErr)
				}
				return
			}
			if !agree {
				t.Errorf("waxlabel reads %v, %d samples (%v); the engine %s, %d (%v)", got.format, got.total, got.err, got.container, got.samples, got.nativeErr)
			}
		})
	}
}

// TestWaxlabelAgreesStreamOfAnUntaggedFormatBehindATag: a WAV, AIFF, MP4,
// Matroska or ASF stream behind a leading ID3v2 tag, of a true size or not.
// The library reads no stream of a format no leading tag belongs ahead of:
// behind a tag of a true size it calls the file unsupported, behind one of a
// wrong size an MP3 holding no audio, or a stray MPEG sync in the PCM. The
// engine reads the stream behind a tag of a true size, and does behind one
// of a wrong size too, so a tagger's size costs no audio. A named entry for
// every cell: the library names no stream the engine can.
func TestWaxlabelAgreesStreamOfAnUntaggedFormatBehindATag(t *testing.T) {
	t3 := id3Tag(3, id3Text(3, "TIT2", "Tag Title"), id3Text(3, "TALB", "Tag Album"))
	for _, path := range [][]string{{"testdata", "sine-s16.wav"}, {"testdata", "sine-s16.aiff"}, {"container", "mp4", "testdata", "alac-mono-tail.m4a"},
		{"container", "mka", "testdata", "seed-pcm.mka"}, {"testdata", "sine-s16.wma"}} {
		raw := repoFile(t, path...)
		want := readLead(t, raw)
		for _, over := range []int{0, 100, len(raw) / 2, len(raw) + 1000} {
			t.Run(fmt.Sprintf("%s, %d over", path[len(path)-1], over), func(t *testing.T) {
				got := readLead(t, slices.Concat(overstating(t3, over), raw))
				if got.err == nil && got.format == want.format || got.nativeErr != nil || got.container != want.container || got.samples != want.samples {
					t.Errorf("the entry no longer holds: waxlabel %v (%v), the clean stream %v; the engine %s %d (%v), the clean stream %d",
						got.format, got.err, want.format, got.container, got.samples, got.nativeErr, want.samples)
				}
			})
		}
	}
}

// leadRead is what both readers make of one file.
type leadRead struct {
	format    waxlabel.Format
	total     uint64
	dur       time.Duration
	err       error
	container string
	codec     codec.ID
	samples   int64
	nativeErr error
}

func readLead(t *testing.T, raw []byte) leadRead {
	t.Helper()
	var r leadRead
	doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
	switch {
	case err != nil:
		r.err = err
	case len(doc.Properties().Tracks) == 0:
		r.format, r.err = doc.Format(), errors.New("no tracks")
	default:
		tr := doc.Properties().Tracks[0]
		r.format, r.total, r.dur = doc.Format(), tr.TotalSamples, tr.Duration
	}
	med, err := format.Open(container.BytesSource(raw), "", nil)
	if err != nil {
		r.nativeErr = err
		return r
	}
	defer med.Close()
	info := med.Info()
	r.container, r.codec = info.Container, info.Default().Codec
	dst := audio.Get(info.Default().Fmt, audio.StandardChunk)
	defer audio.Put(dst)
	for {
		err := med.ReadChunk(dst)
		if errors.Is(err, io.EOF) {
			return r
		}
		if err != nil {
			r.nativeErr = err
			return r
		}
		r.samples += int64(dst.N)
	}
}

// nativeFormat is the library's name for what the engine opened.
func nativeFormat(name string, id codec.ID) waxlabel.Format {
	switch name {
	case "flac":
		return waxlabel.FormatFLAC
	case "wavpack":
		return waxlabel.FormatWavPack
	case "ape":
		return waxlabel.FormatMonkeysAudio
	case "musepack":
		return waxlabel.FormatMusepack
	case "adts":
		return waxlabel.FormatAAC
	case "mp3":
		return waxlabel.FormatMP3
	case "ogg":
		switch id {
		case codec.Vorbis:
			return waxlabel.FormatOggVorbis
		case codec.Opus:
			return waxlabel.FormatOggOpus
		case codec.FLAC:
			return waxlabel.FormatOggFLAC
		}
	}
	return waxlabel.FormatUnknown
}
