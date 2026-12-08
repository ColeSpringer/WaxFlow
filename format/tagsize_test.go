package format

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/adts"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// The shapes a tagger leaves when an ID3v2 tag's declared size is wrong,
// built as the tag library's own tests build them.

// syncsafe is n as a sync-safe integer.
func syncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}
}

// v2Frame is an ID3v2 frame of version v holding body whose size field
// states n, sync-safe in v2.4 unless plain.
func v2Frame(v byte, id string, body []byte, n int, plain bool) []byte {
	size := binary.BigEndian.AppendUint32(nil, uint32(n))
	if v == 4 && !plain {
		size = syncsafe(n)
	}
	return slices.Concat([]byte(id), size, []byte{0, 0}, body)
}

// v2Text is a text frame of version v.
func v2Text(v byte, id, s string) []byte {
	body := append([]byte{0}, s...)
	return v2Frame(v, id, body, len(body), false)
}

// v2Tag is an ID3v2 tag of version v of a true size holding parts.
func v2Tag(v byte, parts ...[]byte) []byte {
	body := slices.Concat(parts...)
	return slices.Concat([]byte{'I', 'D', '3', v, 0, 0}, syncsafe(len(body)), body)
}

// declaring is tag whose header declares over bytes more than it holds.
func declaring(tag []byte, over int) []byte {
	return slices.Concat(tag[:6], syncsafe(len(tag)-10+over), tag[10:])
}

// coverFrame is an APIC frame holding a PNG head and n bytes more.
func coverFrame(n int) []byte {
	png := slices.Concat([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), make([]byte, 17))
	body := slices.Concat([]byte("\x00image/png\x00\x03\x00"), png, bytes.Repeat([]byte{0xA5}, n))
	return v2Frame(3, "APIC", body, len(body), false)
}

// runsOn is a v2.3 or v2.4 tag whose last frame declares 100 bytes more than
// it holds, so its size runs on into what follows the tag.
func runsOn(v byte) []byte {
	album := []byte("\x00Tag Album")
	return v2Tag(v, v2Text(v, "TIT2", "Tag Title"), v2Frame(v, "TALB", album, len(album)+100, false))
}

// tagStream is a stream the shapes put a tag in front of.
type tagStream struct {
	name, container string
	raw             []byte
	// units is the length of the stream's first three units, 0 for a stream
	// that is no run of units.
	units int
	// further is five of an MP3 stream's frames from its tenth on.
	further []byte
}

func tagStreams(t *testing.T) []tagStream {
	t.Helper()
	mp3s := func(raw []byte) int { return len(mp3Frames(t, raw, 0, 3)) }
	adts := readFixture(t, "container", "adts", "testdata", "stereo.aac")
	wv := readFixture(t, "testdata", "sine-s16.wv")
	untagged := readFixture(t, "testdata", "sine-untagged.mp3")
	cbr := readFixture(t, "testdata", "sine-cbr128.mp3")
	// Eight frames alike, then the stream: a run no copy test may take apart.
	// No byte tells a copy of its first units from the units, so its units
	// copied into a tag are not a shape of it.
	alike := slices.Concat(bytes.Repeat(mp3Frames(t, untagged, 0, 1), 8), untagged)
	return []tagStream{
		{"flac", "flac", readFixture(t, "testdata", "sine-s16.flac"), 0, nil},
		{"wavpack", "wavpack", wv, blockLen(t, wv, 3), nil},
		{"ape", "ape", readFixture(t, "testdata", "sine-s16.ape"), 0, nil},
		{"musepack SV8", "musepack", readFixture(t, "testdata", "sine-s16.mpc"), 0, nil},
		{"musepack SV7", "musepack", readFixture(t, "testdata", "noise-s16.mpc"), 0, nil},
		{"vorbis", "ogg", readFixture(t, "container", "ogg", "testdata", "golden-vorbis.ogg"), 0, nil},
		{"opus", "ogg", readFixture(t, "container", "ogg", "testdata", "golden-opus.opus"), 0, nil},
		{"ogg flac", "ogg", readFixture(t, "testdata", "sine-s16.oga"), 0, nil},
		{"adts", "adts", adts, adtsLen(t, adts, 3), nil},
		{"mp3", "mp3", cbr, mp3s(cbr), mp3Frames(t, cbr, 9, 14)},
		{"mp3 untagged", "mp3", untagged, mp3s(untagged), mp3Frames(t, untagged, 9, 14)},
		{"mp3 frames alike", "mp3", alike, mp3s(alike), nil},
	}
}

// blockLen is the length of the first n blocks of a WavPack stream.
func blockLen(t *testing.T, raw []byte, n int) int {
	t.Helper()
	at := 0
	for range n {
		if string(raw[at:at+4]) != "wvpk" {
			t.Fatalf("no block at %d", at)
		}
		at += 8 + int(binary.LittleEndian.Uint32(raw[at+4:]))
	}
	return at
}

// adtsLen is the length of the first n frames of an ADTS stream.
func adtsLen(t *testing.T, raw []byte, n int) int {
	t.Helper()
	at := 0
	for range n {
		h := raw[at:]
		if h[0] != 0xFF {
			t.Fatalf("no frame at %d", at)
		}
		at += int(h[3]&3)<<11 | int(h[4])<<3 | int(h[5]>>5)
	}
	return at
}

// tagShape is a stream behind a leading tag: wrong where the tag's declared
// size is not the bytes it takes.
type tagShape struct {
	name  string
	raw   []byte
	wrong bool
}

// tagShapes are the shapes of s.
func tagShapes(s tagStream) []tagShape {
	frames := slices.Concat(v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	t3 := v2Tag(3, frames)
	title := v2Text(3, "TIT2", "Tag Title")
	past := len(s.raw) + 1000
	comm := func(fill byte, n int) []byte {
		body := slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte{fill}, n-5))
		return v2Frame(4, "COMM", body, n, true)
	}
	// 00 00 01 00: 128 bytes read sync-safe, 256 plain, and both fit.
	twoWays := v2Tag(4, comm('d', 256), v2Text(4, "TIT2", "Two Title"))
	junk := []byte("\x01\x02 bytes no frame holds \xfe")
	shapes := []tagShape{
		// The size runs past the end of the file.
		{"a size past the end", slices.Concat(declaring(t3, past), s.raw), true},
		{"a size past the end, padded", slices.Concat(declaring(v2Tag(3, frames, make([]byte, 300)), past), s.raw), true},
		{"a size past the end, a 70 KiB cover", slices.Concat(declaring(v2Tag(3, frames, coverFrame(70<<10)), past), s.raw), true},
		{"a header alone past the end", slices.Concat(declaring(v2Tag(3), past), s.raw), true},
		{"a size past the end, a 70 KiB cover and bytes no frame holds", slices.Concat(declaring(v2Tag(3, frames, coverFrame(70<<10)), past), junk, s.raw), true},
		{"a size into the stream, a 70 KiB cover and bytes no frame holds", slices.Concat(declaring(v2Tag(3, frames, coverFrame(70<<10)), len(junk)+len(s.raw)/2), junk, s.raw), true},
		// The size lands inside the stream.
		{"a size into the stream by half", slices.Concat(declaring(t3, len(s.raw)/2), s.raw), true},
		{"a size into the stream by 100", slices.Concat(declaring(t3, 100), s.raw), true},
		// The size lands inside the stream behind a padding the walk reads
		// past its first window, onto zeros of the stream's own or not.
		{"a size into the stream by half, 9 KiB padded", slices.Concat(declaring(v2Tag(3, frames, make([]byte, 9<<10)), len(s.raw)/2), s.raw), true},
		{"a size into the stream by 100, 100 KiB padded", slices.Concat(declaring(v2Tag(3, frames, make([]byte, 100<<10)), 100), s.raw), true},
		// A stale copy of the stream's head inside the tag.
		{"a copy of the head", slices.Concat(v2Tag(3, title, s.raw[:1000], make([]byte, 37)), s.raw), false},
		{"a copy of the head, the size 500 over", slices.Concat(declaring(v2Tag(3, title, s.raw[:1000], make([]byte, 37)), 500), s.raw), true},
		// v2.4 sizes read two ways.
		{"a size byte of 0x80", slices.Concat(v2Tag(4, comm('c', 200), v2Text(4, "TIT2", "Hi"), v2Text(4, "TALB", "Hi Album")), s.raw), false},
		{"a size read two ways", slices.Concat(twoWays, s.raw), false},
		{"a size read two ways, past the end", slices.Concat(declaring(twoWays, past), s.raw), true},
		// The last frame runs on into the stream.
		{"a v2.3 frame run on, past the end", slices.Concat(declaring(runsOn(3), past), s.raw), true},
		{"a v2.4 frame run on, past the end", slices.Concat(declaring(runsOn(4), past), s.raw), true},
		{"a v2.3 frame run on, into the stream", slices.Concat(declaring(runsOn(3), len(s.raw)/2), s.raw), true},
		{"a v2.4 frame run on, into the stream", slices.Concat(declaring(runsOn(4), len(s.raw)/2), s.raw), true},
	}
	if s.units > 0 {
		shapes = append(shapes, tagShape{"a size onto the fourth unit", slices.Concat(declaring(t3, s.units), s.raw), true},
			tagShape{"a size onto the fourth unit, 100 KiB padded", slices.Concat(declaring(v2Tag(3, frames, make([]byte, 100<<10)), s.units), s.raw), true})
		if s.name != "mp3 frames alike" {
			shapes = append(shapes, tagShape{"three units copied", slices.Concat(v2Tag(3, title, s.raw[:s.units]), s.raw), false})
		}
	}
	if s.further != nil {
		// Frames a tag grown in place left of the stream from further in,
		// and frames of another sample rate a tag holds ahead of it.
		at48k := bytes.Repeat(slices.Concat([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)), 3)
		shapes = append(shapes,
			tagShape{"five frames from the tenth, the size 300 over", slices.Concat(declaring(v2Tag(3, title, s.further), 300), s.raw), true},
			tagShape{"frames at 48 kHz, the size 300 over", slices.Concat(declaring(v2Tag(3, frames, at48k), 300), s.raw), true},
		)
	}
	return shapes
}

// TestATagOfAWrongSizeLeavesTheStreamWhole: a leading tag whose declared size
// runs past the end of the file or into the stream, or whose bytes hold a
// stale copy of the stream's head, leaves the stream as it is. The file is
// identified by its stream and reads its samples, from the start and behind
// a seek. A wrong size is one damage warning that names it, and Strict
// refuses it; a right one is no finding.
func TestATagOfAWrongSizeLeavesTheStreamWhole(t *testing.T) {
	ctx := context.Background()
	for _, s := range tagStreams(t) {
		clean, err := Probe(ctx, container.BytesSource(s.raw), "", &Options{Strict: true})
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		_, want := samplesOf(t, s.raw, "", 0)
		mid := int64(len(want) / 2)
		for _, sh := range tagShapes(s) {
			t.Run(s.name+", "+sh.name, func(t *testing.T) {
				info, got := samplesOf(t, sh.raw, "", 0)
				if info.Container != s.container {
					t.Fatalf("identified as %s", info.Container)
				}
				if !slices.Equal(got, want) {
					t.Errorf("a read delivered %d samples, other than the stream's own %d", len(got), len(want))
				}
				if _, tail := samplesOf(t, sh.raw, "", mid); !slices.Equal(tail, want[mid:]) {
					t.Errorf("a read behind a seek to %d differs from the stream's own", mid)
				}
				strict, err := Probe(ctx, container.BytesSource(sh.raw), "", &Options{Strict: true})
				if !sh.wrong {
					if len(info.Warnings) != 0 || info.Damage != 0 {
						t.Errorf("warnings %v, damage %d", info.Warnings, info.Damage)
					}
					if err != nil || strict.Default().Samples != clean.Default().Samples {
						t.Errorf("a strict probe = %v, want the stream's own %d samples", err, clean.Default().Samples)
					}
					return
				}
				declares := fmt.Sprintf("leading ID3v2 tag declares %d bytes", id3.Size(sh.raw))
				if len(info.Warnings) != 1 || !strings.HasPrefix(info.Warnings[0], declares) || info.Damage != 1 {
					t.Errorf("warnings %v, damage %d; want one that %s", info.Warnings, info.Damage, declares)
				}
				if !errors.Is(err, waxerr.ErrMalformedInput) || !strings.Contains(err.Error(), declares) {
					t.Errorf("a strict probe = %v, want the size refused", err)
				}
			})
		}
	}
}

// TestAStaleHeadCopyInATagIsNoStream: a copy of a stream's head a tagger
// left in a tag, cut anywhere and followed by zeros, in a tag of a true size
// or one 500 bytes over, is never the stream: the file reads the stream's
// own samples. A copy whose units' headers outrun the cut is told by its
// bytes, which part from the stream's in its last unit.
func TestAStaleHeadCopyInATagIsNoStream(t *testing.T) {
	title := v2Text(3, "TIT2", "Tag Title")
	for _, c := range []struct {
		name string
		raw  []byte
	}{
		{"stereo.aac", readFixture(t, "container", "adts", "testdata", "stereo.aac")},
		{"sine-cbr128.mp3", readFixture(t, "testdata", "sine-cbr128.mp3")},
		{"sine-untagged.mp3", readFixture(t, "testdata", "sine-untagged.mp3")},
		{"sine-s16.wv", readFixture(t, "testdata", "sine-s16.wv")},
		// Uncounted, the copy's frames chain to the end of its bytes, and the
		// zeros behind them read as no trailer.
		{"noise-s16.mpc, uncounted", testutil.SV7Uncounted(readFixture(t, "testdata", "noise-s16.mpc"))},
		{"gapless-sv7.mpc, uncounted", testutil.SV7Uncounted(readFixture(t, "container", "mpc", "testdata", "gapless-sv7.mpc"))},
	} {
		raw := c.raw
		_, want := samplesOf(t, raw, "", 0)
		// The cuts of a grid, and the ones that once read wrong.
		cuts := []int{507, 840, 1210, 1247, 2912, 7241}
		for cut := 100; cut < min(len(raw), 12000); cut += 111 {
			cuts = append(cuts, cut)
		}
		for _, cut := range cuts {
			if cut >= len(raw) {
				continue
			}
			for _, zeros := range []int{13, 47} {
				for _, over := range []int{0, 500} {
					file := slices.Concat(declaring(v2Tag(3, title, raw[:cut], make([]byte, zeros)), over), raw)
					if got, err := samplesOrError(file); err != nil || !slices.Equal(got, want) {
						t.Errorf("%s, a copy of %d bytes, %d zeros, %d over: %d samples (%v), other than the stream's own %d", c.name, cut, zeros, over, len(got), err, len(want))
					}
				}
			}
		}
	}
}

// samplesOrError opens raw and reads it to the end, channel 0, or to the
// error that ends the read.
func samplesOrError(raw []byte) ([]float64, error) {
	med, err := Open(container.BytesSource(raw), "", nil)
	if err != nil {
		return nil, err
	}
	defer med.Close()
	f := med.Info().Default().Fmt
	dst := audio.Get(f, audio.StandardChunk)
	defer audio.Put(dst)
	var out []float64
	for {
		if err := med.ReadChunk(dst); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return out, err
		}
		for i := range dst.N {
			if f.Type == audio.Float {
				out = append(out, float64(dst.ChanF(0)[i]))
			} else {
				out = append(out, float64(dst.ChanI(0)[i]))
			}
		}
	}
}

// TestARunBrokenShortOfTheStreamIsNoStream: frames of a stream's own
// format in a tag of a true size, no copy of its head, that bytes no frame
// holds follow short of the stream are no stream of their own, near the end
// of a short file as anywhere: a run that stops over bytes that are no frame
// breaks there, and only one whose next frame runs past what is read ran out.
func TestARunBrokenShortOfTheStreamIsNoStream(t *testing.T) {
	title := v2Text(3, "TIT2", "Tag Title")
	for _, c := range []struct {
		name string
		raw  []byte
	}{
		{"adts", readFixture(t, "container", "adts", "testdata", "stereo.aac")},
		{"mp3", readFixture(t, "testdata", "sine-untagged.mp3")},
	} {
		raw := c.raw
		var from, to int
		if c.name == "adts" {
			from, to = adtsLen(t, raw, 3), adtsLen(t, raw, 5)
		} else {
			from, to = len(mp3Frames(t, raw, 0, 3)), len(mp3Frames(t, raw, 0, 5))
		}
		_, want := samplesOf(t, raw, "", 0)
		file := slices.Concat(v2Tag(3, title, raw[from:to], make([]byte, 47)), raw)
		if got, err := samplesOrError(file); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %d samples (%v), other than the stream's own %d", c.name, len(got), err, len(want))
		}
	}
}

// TestTheRIFFHeaderAWavPackBlockCarriesIsNoStream: a WavPack block carries
// the RIFF header of the file it was encoded from. A tag whose declared size
// ends on it is no WAV file behind the tag: only formats a leading tag sits
// ahead of count where a size ends, and the stream is the WavPack one.
func TestTheRIFFHeaderAWavPackBlockCarriesIsNoStream(t *testing.T) {
	wv := readFixture(t, "testdata", "sine-s16.wv")
	riff := bytes.Index(wv, []byte("RIFF"))
	if riff < 0 {
		t.Fatal("the fixture's first block carries no RIFF header")
	}
	_, want := samplesOf(t, wv, "", 0)
	t3 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	info, got := samplesOf(t, slices.Concat(declaring(t3, riff), wv), "", 0)
	if info.Container != "wavpack" || !slices.Equal(got, want) {
		t.Errorf("identified as %s, %d samples; want the WavPack stream's own %d", info.Container, len(got), len(want))
	}
}

// TestASizeOfTheWholeFileIsWordedSo: a declared size that takes the whole
// rest of the file is no size past its end, and the warning says which.
func TestASizeOfTheWholeFileIsWordedSo(t *testing.T) {
	mp3 := readFixture(t, "testdata", "sine-cbr128.mp3")
	t3 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	info, _ := samplesOf(t, slices.Concat(declaring(t3, len(mp3)), mp3), "", 0)
	want := fmt.Sprintf("leading ID3v2 tag declares %d bytes, all the file holds; its frames and padding take 50, and the stream starts 50 bytes in (offset 0)", len(t3)+len(mp3))
	if !slices.Equal(info.Warnings, []string{want}) {
		t.Errorf("warnings %v, want %q", info.Warnings, want)
	}
	junk := bytes.Repeat([]byte{0x11}, 100)
	r, err := resolveTag(container.BytesSource(slices.Concat(declaring(v2Tag(3), len(junk)), junk)), 0)
	if want := "leading ID3v2 tag declares 110 bytes, all the file holds, and no stream starts in them, so the tag is its header"; err != nil || r.warn == nil || r.warn.Msg != want {
		t.Errorf("resolveTag = %+v, %v; want %q", r, err, want)
	}
}

// TestAWholeStreamAheadIsNoCopy: a stream whole up to where the next of its
// format opens is never passed over as a copy of the next one's head, inside
// a tag's size or not, though the declared end holds a stream: two streams
// joined behind a tag whose size runs to the second, or past its start, read
// as the joined file does. A head copy too short to say anything of the
// stream's end is passed over where the bytes behind the tag hold the stream.
func TestAWholeStreamAheadIsNoCopy(t *testing.T) {
	t1 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"))
	for _, c := range []struct {
		name          string
		first, second []byte
	}{
		{"flac", readFixture(t, "testdata", "sine-s16.flac"), readFixture(t, "testdata", "sine-s24.flac")},
		{"ape", readFixture(t, "testdata", "sine-s16.ape"), readFixture(t, "container", "apen", "testdata", "seek.ape")},
		{"musepack SV8", readFixture(t, "testdata", "sine-s16.mpc"), readFixture(t, "container", "mpc", "testdata", "seek.mpc")},
		{"musepack SV7", readFixture(t, "testdata", "noise-s16.mpc"), readFixture(t, "container", "mpc", "testdata", "seek-sv7.mpc")},
		{"wavpack", readFixture(t, "testdata", "sine-s16.wv"), readFixture(t, "container", "wv", "testdata", "seek-mono.wv")},
		{"ogg", readFixture(t, "container", "ogg", "testdata", "golden-vorbis.ogg"), readFixture(t, "testdata", "sine-s16.oga")},
	} {
		joined := slices.Concat(c.first, c.second)
		_, want := samplesOf(t, joined, "", 0)
		for _, over := range []int{0, 500} {
			if _, got := samplesOf(t, slices.Concat(declaring(t1, len(c.first)+over), joined), "", 0); !slices.Equal(got, want) {
				t.Errorf("%s, %d over: %d samples, other than the joined file's %d", c.name, over, len(got), len(want))
			}
		}
	}
	// A stream of frames joined to itself: the first copy is no copy of the
	// second's head but the stream whole, read with the second, wherever the
	// size lands. Where the copies end in an ID3v1 tag, a size declaring the
	// second's start holds a run that breaks short of it, and the file reads
	// the second alone.
	v1 := slices.Concat([]byte("TAG"), make([]byte, 125))
	cbr, vbr := readFixture(t, "testdata", "sine-cbr128.mp3"), readFixture(t, "testdata", "sine-vbr.mp3")
	untagged, adts := readFixture(t, "testdata", "sine-untagged.mp3"), readFixture(t, "container", "adts", "testdata", "stereo.aac")
	alike := mp3Frames(t, untagged, 0, 1)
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
		{"mp3, a Xing frame, an ID3v1 tag", slices.Concat(vbr, v1), true},
		{"mp3, no metadata frame, an ID3v1 tag", slices.Concat(untagged, v1), true},
		{"adts, an ID3v1 tag", slices.Concat(adts, v1), true},
		{"mp3, two frames alike, an ID3v1 tag", slices.Concat(alike, alike, v1), true},
	} {
		_, alone := samplesOf(t, c.a, "", 0)
		_, both := samplesOf(t, slices.Concat(c.a, c.a), "", 0)
		for _, size := range []struct {
			name string
			n    int
		}{{"exactly the first", len(c.a)}, {"100 in", 100}, {"past the end", 2*len(c.a) + 500}} {
			want := both
			if c.v1 && size.n == len(c.a) {
				want = alone
			}
			if _, got := samplesOf(t, slices.Concat(declaring(t1, size.n), c.a, c.a), "", 0); !slices.Equal(got, want) {
				t.Errorf("%s, joined to itself, a size %s: %d samples, want %d", c.name, size.name, len(got), len(want))
			}
		}
	}
	// 57 bytes of a Musepack head and 9 bytes no stream holds in a tag of a
	// true size, the stream behind them.
	mpc := readFixture(t, "testdata", "sine-s16.mpc")
	_, want := samplesOf(t, mpc, "", 0)
	file := slices.Concat(v2Tag(3, v2Text(3, "TIT2", "Tag Title"), mpc[:57]), bytes.Repeat([]byte{0x11}, 9), mpc)
	if info, got := samplesOf(t, file, "", 0); info.Container != "musepack" || !slices.Equal(got, want) {
		t.Errorf("a 57-byte head copy: identified as %s, %d samples; want the stream's own %d", info.Container, len(got), len(want))
	}
}

// longADTS is three seconds of tones and noise the AAC encoder writes as an
// ADTS stream: about 130 frames, longer than a copy of a head may be.
func longADTS(t *testing.T) []byte {
	t.Helper()
	f := audio.Format{Rate: 44100, Channels: 2, Type: audio.Float, BitDepth: 32}
	enc, err := aac.NewEncoder(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	mux := adts.NewMuxer(&out)
	if err := mux.Begin([]container.Track{{Codec: codec.AACLC, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: 3 * 44100}}); err != nil {
		t.Fatal(err)
	}
	write := func(p codec.Packet) error { return mux.WritePacket(container.Packet{Packet: p}) }
	state := uint32(7)
	for off := 0; off < 3*44100; off += 1024 {
		buf := audio.Get(f, 1024)
		buf.N = 1024
		for i := range 1024 {
			state = state*1664525 + 1013904223
			v := 0.3*math.Sin(2*math.Pi*440*float64(off+i)/44100) + 0.05*float64(int32(state))/(1<<31)
			buf.ChanF(0)[i], buf.ChanF(1)[i] = float32(v), float32(-v)
		}
		if err := enc.Encode(buf, write); err != nil {
			t.Fatal(err)
		}
		audio.Put(buf)
	}
	tr, err := enc.Finish(write)
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.End(tr); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// adtsFrames counts the frames of an ADTS stream.
func adtsFrames(raw []byte) int {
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

// TestANearWholeHeadCopyIsNoStreamJoinedToItself: a copy of a stream's head
// holding all of it but its last unit or two, cut inside a unit or ending in
// a unit's first bytes, then the stream, behind a tag whose size lands a byte
// short of the stream, a byte past its start or past the end, is a stale copy
// cut short, no stream joined to itself: the file reads the stream's own
// samples.
func TestANearWholeHeadCopyIsNoStreamJoinedToItself(t *testing.T) {
	t3 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	untagged, cbr := readFixture(t, "testdata", "sine-untagged.mp3"), readFixture(t, "testdata", "sine-cbr128.mp3")
	aacs, long := readFixture(t, "container", "adts", "testdata", "stereo.aac"), longADTS(t)
	wv := readFixture(t, "testdata", "sine-s16.wv")
	for _, c := range []struct {
		name string
		raw  []byte
		// unit is the length of the first n units.
		unit func(n int) int
		n    int
	}{
		{"adts", aacs, func(n int) int { return adtsLen(t, aacs, n) }, 8},
		{"adts, 130 frames", long, func(n int) int { return adtsLen(t, long, n) }, adtsFrames(long)},
		{"mp3, no metadata frame", untagged, func(n int) int { return len(mp3Frames(t, untagged, 0, n)) }, 21},
		{"mp3, an Info frame", cbr, func(n int) int { return len(mp3Frames(t, cbr, 0, n)) }, 22},
		{"wavpack", wv, func(n int) int { return blockLen(t, wv, n) }, 3},
	} {
		n := c.n
		_, want := samplesOf(t, c.raw, "", 0)
		for _, cp := range []struct {
			name string
			b    []byte
		}{
			{"all but the last unit, cut 5 bytes short", c.raw[:c.unit(n-1)-5]},
			{"all but the last unit and 7 bytes of it", c.raw[:c.unit(n-1)+7]},
			{"all but the last two units and 7 bytes", c.raw[:c.unit(n-2)+7]},
		} {
			l := len(cp.b)
			for _, over := range []int{l - 1, l + 1, l + len(c.raw) + 500} {
				if got, err := samplesOrError(slices.Concat(declaring(t3, over), cp.b, c.raw)); err != nil || !slices.Equal(got, want) {
					t.Errorf("%s, a copy of %s, %d over: %d samples (%v), want the stream's own %d", c.name, cp.name, over, len(got), err, len(want))
				}
			}
		}
	}
}

// trailers are bytes a file may end in behind its stream, as a cover art tag
// appended there: noise, noise one byte in 64 of which is 0xFF as a JPEG's
// markers are, and 0xFF throughout.
func trailers() map[string][]byte {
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
	return map[string][]byte{"100 KiB of noise": noise(100<<10, 0), "60 KiB like a JPEG": noise(60<<10, 64), "100 KiB of 0xFF": bytes.Repeat([]byte{0xFF}, 100<<10)}
}

// TestASelfJoinBehindATrailerIsWhole: a stream joined to itself, then bytes
// that many a frame's first byte opens (trailers), behind a tag whose size
// lands 100 bytes into the first copy or past the end, reads as the file
// does without the tag: those bytes cost the look behind the repeat no more
// than the headers among them.
func TestASelfJoinBehindATrailerIsWhole(t *testing.T) {
	t3 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	for _, path := range [][]string{{"testdata", "sine-cbr128.mp3"}, {"container", "adts", "testdata", "stereo.aac"}} {
		a := readFixture(t, path...)
		for name, trailer := range trailers() {
			file := slices.Concat(a, a, trailer)
			_, want := samplesOf(t, file, "", 0)
			for _, over := range []int{100, 2*len(a) + 500} {
				if got, err := samplesOrError(slices.Concat(declaring(t3, over), file)); err != nil || !slices.Equal(got, want) {
					t.Errorf("%s joined to itself, %s behind, %d over: %d samples (%v), want the file's %d", path[len(path)-1], name, over, len(got), err, len(want))
				}
			}
		}
	}
}

// TestALongCutHeadCopyInATagIsStale: a tag of a true size holding a copy of
// the stream's head cut short, however long, ahead of the stream, as a tag
// writer that moved the stream leaves it: the copy's bytes are the stream's
// own up to where it breaks, so the file reads the stream's own samples.
func TestALongCutHeadCopyInATagIsStale(t *testing.T) {
	title := v2Text(3, "TIT2", "Tag Title")
	long := longADTS(t)
	alike := bytes.Repeat(mp3Frames(t, readFixture(t, "testdata", "sine-untagged.mp3"), 1, 2), 300)
	seek := readFixture(t, "container", "wv", "testdata", "seek-mono.wv")
	for _, c := range []struct {
		name string
		raw  []byte
		unit func(n int) int
		ks   []int
	}{
		{"adts", long, func(n int) int { return adtsLen(t, long, n) }, []int{65, adtsFrames(long) - 1}},
		{"mp3, frames alike", alike, func(n int) int { return n * len(alike) / 300 }, []int{40, 150, 299}},
		{"wavpack", seek, func(n int) int { return blockLen(t, seek, n) }, []int{10, 20}},
	} {
		_, want := samplesOf(t, c.raw, "", 0)
		for _, k := range c.ks {
			for _, cut := range []int{-5, 7} {
				file := slices.Concat(v2Tag(3, title, c.raw[:c.unit(k)+cut]), c.raw)
				if got, err := samplesOrError(file); err != nil || !slices.Equal(got, want) {
					t.Errorf("%s, a copy of %d units%+d bytes: %d samples (%v), want the stream's own %d", c.name, k, cut, len(got), err, len(want))
				}
			}
		}
	}
}

// TestASelfJoinAsksNoSearch: telling a stream joined to itself from a copy
// reads one unit at a position (opens, units), never a search: a WavPack
// stream of 200 blocks, its run broken after the first, joined to itself,
// costs no search and no more than maxUnits positions.
func TestASelfJoinAsksNoSearch(t *testing.T) {
	var d *driver
	for i := range drivers {
		if drivers[i].name == "wavpack" {
			d = &drivers[i]
		}
	}
	head := readFixture(t, "testdata", "sine-s16.wv")[:32]
	block := func(index int) []byte {
		b := slices.Clone(head)
		binary.LittleEndian.PutUint32(b[4:], 24)
		binary.LittleEndian.PutUint32(b[16:], uint32(index*10))
		binary.LittleEndian.PutUint32(b[20:], 10)
		return b
	}
	a := slices.Concat(block(0), []byte{0})
	for i := 1; i < 200; i++ {
		a = append(a, block(i)...)
	}
	b := slices.Concat(a, a)
	var searched, asked int
	start, opens := d.start, d.opens
	d.start = func(w []byte) (int, bool) { searched += len(w); return start(w) }
	d.opens = func(w []byte) bool { asked++; return opens(w) }
	t.Cleanup(func() { d.start, d.opens = start, opens })
	if !joinedToItself(d, b, unitEnds(d, b, maxUnits), int64(len(a)), true) {
		t.Errorf("a stream of %d blocks joined to itself is taken for a copy", 200)
	}
	if searched > 0 || asked > maxUnits {
		t.Errorf("the self-join searched %d bytes and asked %d positions", searched, asked)
	}
}

// TestAStreamOfAnUntaggedFormatBehindATagOfAWrongSize: a stream of a format
// no leading ID3v2 tag belongs ahead of, behind one, reads as it does behind
// a tag of a true size, whatever the tag declares: the stream where the
// tag's frames end, found when nothing of a tagged format is. A wrong size is
// one damage warning that names it, and Strict refuses it.
func TestAStreamOfAnUntaggedFormatBehindATagOfAWrongSize(t *testing.T) {
	ctx := context.Background()
	t3 := v2Tag(3, v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	for _, c := range []struct {
		name string
		raw  []byte
	}{
		{"wav", readFixture(t, "testdata", "sine-s16.wav")},
		{"aiff", readFixture(t, "testdata", "sine-s16.aiff")},
		{"mp4", readFixture(t, "container", "mp4", "testdata", "alac-mono-tail.m4a")},
		{"mka", readFixture(t, "container", "mka", "testdata", "seed-pcm.mka")},
		{"wma", readFixture(t, "testdata", "sine-s16.wma")},
	} {
		_, want := samplesOf(t, c.raw, "", 0)
		mid := int64(len(want) / 2)
		for _, over := range []int{0, 100, len(c.raw) / 2, len(c.raw) + 1000} {
			t.Run(fmt.Sprintf("%s, %d over", c.name, over), func(t *testing.T) {
				raw := slices.Concat(declaring(t3, over), c.raw)
				info, got := samplesOf(t, raw, "", 0)
				if info.Container != c.name || !slices.Equal(got, want) {
					t.Fatalf("identified as %s, %d samples; want the stream's own %d", info.Container, len(got), len(want))
				}
				if _, tail := samplesOf(t, raw, "", mid); !slices.Equal(tail, want[mid:]) {
					t.Errorf("a read behind a seek to %d differs from the stream's own", mid)
				}
				_, err := Probe(ctx, container.BytesSource(raw), "", &Options{Strict: true})
				if over == 0 {
					if len(info.Warnings) != 0 || err != nil {
						t.Errorf("warnings %v, a strict probe %v", info.Warnings, err)
					}
					return
				}
				declares := fmt.Sprintf("leading ID3v2 tag declares %d bytes", id3.Size(raw))
				if len(info.Warnings) != 1 || !strings.HasPrefix(info.Warnings[0], declares) || info.Damage != 1 {
					t.Errorf("warnings %v, damage %d; want one that %s", info.Warnings, info.Damage, declares)
				}
				if !errors.Is(err, waxerr.ErrMalformedInput) || !strings.Contains(err.Error(), declares) {
					t.Errorf("a strict probe = %v, want the size refused", err)
				}
			})
		}
	}
}

// TestATagOfATrueSizeCostsLittleToRead: resolving leading tags of a true
// size reads one window at the first tag's start and one at each tag's
// declared end, from the last bytes of its padding, or of a footer there, on
// to what opens there for the next tag or the sniff, and a small one past a
// cover the walk steps over, whatever the padding holds: never a read of the
// padding or the cover. Where a tag's padding is read on, as where a byte
// that is no zero lies ahead of its declared end, the tags of a chain read
// paddingRead of it together, however many they are.
func TestATagOfATrueSizeCostsLittleToRead(t *testing.T) {
	frames := slices.Concat(v2Text(3, "TIT2", "Tag Title"), v2Text(3, "TALB", "Tag Album"))
	frames4 := slices.Concat(v2Text(4, "TIT2", "Tag Title"), v2Text(4, "TALB", "Tag Album"))
	// A byte that is no zero 100 bytes short of the tag's end.
	dirty := v2Tag(3, frames, make([]byte, 1536<<10))
	dirty[len(dirty)-100] = 1
	for _, name := range [][]string{{"testdata", "sine-cbr128.mp3"}, {"testdata", "sine-s16.flac"}} {
		raw := readFixture(t, name...)
		cost := func(file []byte) (int, int64) {
			src := &testutil.CountingSource{Src: container.BytesSource(file)}
			if _, _, err := OpenDemuxer(src, "", nil); err != nil {
				t.Fatal(err)
			}
			return src.Reads, src.Bytes
		}
		reads, bytes := cost(raw)
		for _, c := range []struct {
			name         string
			tags, covers int
			tag          []byte
			// padded marks a tag whose padding is read on.
			padded bool
		}{
			{"2 KiB of padding", 1, 0, v2Tag(3, frames, make([]byte, 2<<10)), false},
			{"1 MiB of padding", 1, 0, v2Tag(3, frames, make([]byte, 1<<20)), false},
			{"3 MiB of padding", 1, 0, v2Tag(3, frames, make([]byte, 3<<20)), false},
			{"a 4 MiB cover", 1, 1, v2Tag(3, frames, coverFrame(4<<20), make([]byte, 1<<10)), false},
			{"eight tags of 1.2 MiB of padding", 8, 0, v2Tag(3, frames, make([]byte, 1200<<10)), false},
			{"1 MiB of padding and a v2.4 footer", 1, 0, v2FooterTag(frames4, make([]byte, 1<<20)), false},
			{"eight tags of 1.5 MiB of padding, a byte 100 short of each end", 8, 0, dirty, true},
		} {
			var lead []byte
			for range c.tags {
				lead = append(lead, c.tag...)
			}
			r, b := cost(slices.Concat(lead, raw))
			maxReads, maxBytes := reads+1+c.tags+c.covers, bytes+int64(1+c.tags)*openWindow+int64(c.tags+c.covers)*(id3.StopLen+10)
			if c.padded {
				// The walk reads padding on in windows of 64 KiB, and the last
				// tag, its size in doubt, has a window of what it holds asked
				// for a stream.
				maxReads, maxBytes = maxReads+paddingRead/(64<<10)+2, maxBytes+paddingRead+startScan+startConfirm
			}
			if r > maxReads || b > maxBytes {
				t.Errorf("%s, %s: %d reads of %d bytes, the stream alone %d of %d", name[1], c.name, r, b, reads, bytes)
			}
		}
	}
}

// magicFrames is n ID3v2.3 frames named for a stream's magic, each shaped as
// that format's head and holding 22 bytes, so the walk steps from one to the
// next: every one a header it asks whether a stream opens at. The 22 bytes
// hold the start of a stream of the format, or one that only a search through
// them confirms or refutes. wv is a WavPack stream the blocks are made from.
func magicFrames(magic string, n int, wv []byte) []byte {
	var b []byte
	for i := range n {
		f := slices.Concat([]byte(magic), []byte{0, 0, 0, 22, 0, 0}, make([]byte, 22))
		switch magic {
		case "wvpk":
			// A block header, its size field the frame's, leading into the
			// whole block the last frame holds: a damaged lead each.
			copy(f[8:], wv[8:30])
			binary.LittleEndian.PutUint32(f[16:], 0)
			binary.LittleEndian.PutUint32(f[20:], 4410)
			if i == n-1 {
				whole := slices.Clone(wv[:32])
				binary.LittleEndian.PutUint32(whole[4:], 24)
				binary.LittleEndian.PutUint32(whole[16:], 4410)
				binary.LittleEndian.PutUint32(whole[20:], 4410)
				f = v2Frame(3, "PRIV", whole, len(whole), false)
			}
		case "OggS":
			// A page header whose lacing runs on over the frames behind it.
			f[26] = 60
		case "MPCK":
			// An SV8 stream header packet in the body, its size running on
			// over the frames behind it.
			copy(f[10:], "MPCKSH\xa0\x00")
		case "fLaC", "MAC ":
			copy(f[10:], magic)
		}
		b = append(b, f...)
	}
	return b
}

// TestAFrameHeaderCostsOneUnit: the ID3v2 walk asks at every frame header
// whether a stream opens there, which reads the one unit there (opens), never
// a search for one. Eight tags of thousands of frames named for a format's
// magic, shaped as its units, cost the drivers' searches (start) no more
// bytes than a constant per tag, and the stream behind them opens.
func TestAFrameHeaderCostsOneUnit(t *testing.T) {
	var searched, asked int
	for i := range drivers {
		if start, opens := drivers[i].start, drivers[i].opens; start != nil {
			drivers[i].start = func(window []byte) (int, bool) {
				searched += len(window)
				return start(window)
			}
			drivers[i].opens = func(b []byte) bool {
				asked++
				return opens(b)
			}
			t.Cleanup(func() { drivers[i].start, drivers[i].opens = start, opens })
		}
	}
	mp3, wv := readFixture(t, "testdata", "sine-cbr128.mp3"), readFixture(t, "testdata", "sine-s16.wv")
	for _, magic := range []string{"wvpk", "OggS", "MPCK", "fLaC", "MAC "} {
		tag := v2Tag(3, magicFrames(magic, 4096, wv))
		for _, over := range []int{0, 1 << 20} {
			var lead []byte
			for range maxLeadingTags {
				lead = append(lead, declaring(tag, over)...)
			}
			searched, asked = 0, 0
			info, err := Probe(context.Background(), container.BytesSource(slices.Concat(lead, mp3)), "", nil)
			if err != nil || info.Container != "mp3" {
				t.Errorf("%q frames, %d over: %v, %v; want the MP3 stream behind them", magic, over, info, err)
			}
			if asked < 4096 {
				t.Errorf("%q frames, %d over: %d frame headers asked about, want every one of a tag's", magic, over, asked)
			}
			if bound := maxLeadingTags * (startScan + startConfirm); searched > bound {
				t.Errorf("%q frames, %d over: the searches read %d bytes, more than %d", magic, over, searched, bound)
			}
		}
	}
}

// v2FooterTag is a v2.4 tag of a true size holding parts, a footer behind
// them.
func v2FooterTag(parts ...[]byte) []byte {
	body := slices.Concat(parts...)
	return slices.Concat([]byte{'I', 'D', '3', 4, 0, 0x10}, syncsafe(len(body)), body, []byte{'3', 'D', 'I', 4, 0, 0x10}, syncsafe(len(body)))
}

// TestAFewFramesAnotherStreamSpellsAreNoStream: an MP3 frame pair that the
// bytes of a stale Musepack head copy spell, in a tag whose size runs into
// the stream behind it, is no MP3 stream: frames that chain on for fewer
// than chainFrames ahead of a start of another format are passed over, and
// the file is the Musepack stream.
func TestAFewFramesAnotherStreamSpellsAreNoStream(t *testing.T) {
	sv7 := readFixture(t, "testdata", "noise-s16.mpc")
	_, want := samplesOf(t, sv7, "", 0)
	tag := v2Tag(3, v2Text(3, "TIT2", "title"), make([]byte, 134), sv7[:1410], make([]byte, 31))
	file := slices.Concat(declaring(tag, 289), sv7)
	if at, ok := mpa.FindStart(file[160:]); !ok || at > 1410 {
		t.Fatal("the head copy spells no MP3 frame pair")
	}
	info, got := samplesOf(t, file, "", 0)
	if info.Container != "musepack" || !slices.Equal(got, want) {
		t.Errorf("identified as %s, %d samples; want the Musepack stream's own %d", info.Container, len(got), len(want))
	}
}

// TestACopyOfTheMetadataFrameIsNoStream: a whole copy of an MP3 stream's
// head that opens with its metadata frame (its Info or Xing tag), the frame
// alone or with the stream's first frames behind it, once or twice in a row,
// that a tagger left right ahead of the stream's own is no stream's start,
// inside a tag whose size runs into the stream, past a padding or not, or
// one whose size is true: the file reads the stream's own samples, its own
// metadata frame read as metadata, not as audio. A stream holds that frame
// only at its start, so the copy's frame count cuts no stream short. A size
// that ends inside the copy, mid-frame or where one of its frames starts,
// keeps the declared end: the copy's frames past it may lead, and the
// stream's own samples all follow.
func TestACopyOfTheMetadataFrameIsNoStream(t *testing.T) {
	two := slices.Concat(v2Text(3, "TIT2", "title"), v2Text(3, "TIT2", "title"))
	copies := []string{"", "its metadata frame", "its metadata frame and first frame", "its metadata frame and first two frames"}
	for _, name := range []string{"sine-cbr128.mp3", "sine-vbr.mp3"} {
		mp3 := readFixture(t, "testdata", name)
		if _, _, ok := mpa.MetaFrame(mp3); !ok {
			t.Fatalf("%s opens with no metadata frame", name)
		}
		_, want := samplesOf(t, mp3, "", 0)
		for k := 1; k < len(copies); k++ {
			cp := mp3Frames(t, mp3, 0, k)
			for _, c := range []struct {
				name  string
				tag   []byte
				wrong bool
			}{
				{"the size into the stream", declaring(v2Tag(3, two, cp), 711), true},
				{"the size into the stream behind 18 KiB of padding", declaring(v2Tag(2, []byte("TT2\x00\x00\x06\x00title"), make([]byte, 18<<10), cp), 3), true},
				{"a size of the copy and its frames", v2Tag(3, two, cp), false},
				{"a size past the end", declaring(v2Tag(3, two, cp), len(mp3)+1000), true},
				{"two of them, the size into the stream", declaring(v2Tag(3, two, cp, cp), 711), true},
				{"two of them, a size of the copies and its frames", v2Tag(3, two, cp, cp), false},
			} {
				raw := slices.Concat(c.tag, mp3)
				info, got := samplesOf(t, raw, "", 0)
				if info.Container != "mp3" || !slices.Equal(got, want) {
					t.Errorf("%s, a copy of %s, %s: identified as %s, %d samples; want the stream's own %d", name, copies[k], c.name, info.Container, len(got), len(want))
				}
				declares := fmt.Sprintf("leading ID3v2 tag declares %d bytes", id3.Size(raw))
				if c.wrong && (len(info.Warnings) != 1 || !strings.HasPrefix(info.Warnings[0], declares)) || !c.wrong && len(info.Warnings) != 0 {
					t.Errorf("%s, a copy of %s, %s: warnings %v", name, copies[k], c.name, info.Warnings)
				}
			}
			into := []int{100}
			for j := 1; j < k; j++ {
				into = append(into, len(mp3Frames(t, mp3, 0, j)))
			}
			for _, over := range into {
				_, got := samplesOf(t, slices.Concat(declaring(v2Tag(3, two), over), cp, mp3), "", 0)
				if len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
					t.Errorf("%s, a copy of %s, the size %d bytes into it: %d samples, not ending in the stream's own %d", name, copies[k], over, len(got), len(want))
				}
			}
		}
		// A copy of every frame but the last the library calls the stream
		// joined to itself; the file reads the stream's own samples.
		all := 1
		for len(mp3Frames(t, mp3, 0, all)) < len(mp3) {
			all++
		}
		_, got := samplesOf(t, slices.Concat(declaring(v2Tag(3, two), 100), mp3Frames(t, mp3, 0, all-1), mp3), "", 0)
		if !slices.Equal(got, want) {
			t.Errorf("%s, a copy of all but its last frame, the size 100 bytes into it: %d samples; want the stream's own %d", name, len(got), len(want))
		}
	}
}

// TestAStreamWhoseMetadataFrameRecursIsWhole: a stream's metadata frame met
// again behind it marks no stale copy where the stream runs whole up to
// there or parts from the bytes there: the stream followed by a copy of its
// head, joined to itself three times, joined to another stream whose
// metadata frame reads the same, or holding a stray copy of its metadata
// frame, behind a tag whose size runs past the end or ends at the next
// stream, plays every stream, the first first and whole up to the stray
// frame.
func TestAStreamWhoseMetadataFrameRecursIsWhole(t *testing.T) {
	mp3 := readFixture(t, "testdata", "sine-cbr128.mp3")
	_, want := samplesOf(t, mp3, "", 0)
	meta, ten := len(mp3Frames(t, mp3, 0, 1)), len(mp3Frames(t, mp3, 0, 10))
	early, late := bytes.Clone(mp3), bytes.Clone(mp3)
	early[meta+100] ^= 0xFF    // its first audio frame
	late[len(late)-10] ^= 0xFF // its last
	tag := v2Tag(3, v2Text(3, "TIT2", "title"))
	for _, c := range []struct {
		name   string
		behind []byte
		over   int // the declared size past the tag's own, -1 past the end
		first  int // the stream's first samples that must lead
		n      int // the samples it plays, -1 for any number past those
	}{
		{"its metadata frame and first frame copied behind it", slices.Concat(mp3, mp3Frames(t, mp3, 0, 2)), -1, len(want), -1},
		{"its first 5000 bytes copied behind it", slices.Concat(mp3, mp3[:5000]), -1, len(want), -1},
		{"joined to itself three times", slices.Concat(mp3, mp3, mp3), -1, len(want), 3 * len(want)},
		{"joined to itself three times, the size ending at the second", slices.Concat(mp3, mp3, mp3), len(mp3), len(want), 3 * len(want)},
		{"joined to another whose metadata frame reads the same, parting in its first frame", slices.Concat(mp3, early), -1, len(want), 2 * len(want)},
		{"joined to another whose metadata frame reads the same, parting in its last frame", slices.Concat(mp3, late), -1, len(want), 2 * len(want)},
		{"a copy of its metadata frame after its first ten frames", slices.Concat(mp3[:ten], mp3[:meta], mp3[ten:]), -1, 8000, -1},
		{"its first 5000 bytes copied behind it, the size ending at the copy", slices.Concat(mp3, mp3[:5000]), len(mp3), len(want), -1},
		{"joined to another whose metadata frame reads the same, parting in its last frame, the size ending at the second", slices.Concat(mp3, late), len(mp3), len(want), 2 * len(want)},
	} {
		over := c.over
		if over < 0 {
			over = len(c.behind) + 1000
		}
		_, got := samplesOf(t, slices.Concat(declaring(tag, over), c.behind), "", 0)
		if len(got) < c.first || !slices.Equal(got[:c.first], want[:c.first]) || c.n >= 0 && len(got) != c.n {
			t.Errorf("%s: %d samples, not the stream's own first %d leading and all that follows", c.name, len(got), c.first)
		}
	}
}

// TestAFrameRunOnIntoPaddingIsNoTag: a tag whose last frame's size runs on
// into a FLAC stream behind it, through the zeros of that stream's PADDING
// block to where the tag declares it ends, reads as though the tag were that
// long. The frame's body holds the stream's start, and nothing opens where
// the tag says it ends, so the size is not believed and the stream is FLAC.
func TestAFrameRunOnIntoPaddingIsNoTag(t *testing.T) {
	flac := readFixture(t, "testdata", "sine-s16.flac")
	_, want := samplesOf(t, flac, "", 0)
	for _, v := range []byte{3, 4} {
		raw := slices.Concat(declaring(runsOn(v), len(flac)/2), flac)
		info, got := samplesOf(t, raw, "", 0)
		if info.Container != "flac" || !slices.Equal(got, want) || len(info.Warnings) != 1 {
			t.Errorf("v2.%d: identified as %s, %d samples, warnings %v; want the FLAC stream's own %d", v, info.Container, len(got), info.Warnings, len(want))
		}
	}
	// Where the stream that opens there is behind the declared end, the size
	// is believed whatever the last frame's body holds.
	mp3 := readFixture(t, "testdata", "sine-cbr128.mp3")
	held := v2Tag(3, v2Frame(3, "GEOB", slices.Concat([]byte("\x00\x00\x00\x00"), flac[:200]), 204, false), make([]byte, 64))
	info, got := samplesOf(t, slices.Concat(held, mp3), "", 0)
	if _, plain := samplesOf(t, mp3, "", 0); info.Container != "mp3" || !slices.Equal(got, plain) || len(info.Warnings) != 0 {
		t.Errorf("a FLAC head in a frame: identified as %s, %d samples, warnings %v; want the MP3 stream's own %d", info.Container, len(got), info.Warnings, len(plain))
	}
}

// TestAWrongSizeFallsBackOnTheDeclaredEnd: where the stream found inside a
// size not believed does not open, the file opens as the declared sizes
// alone would have opened it, so a start found in the wrong place costs
// nothing a tagger's size bought.
func TestAWrongSizeFallsBackOnTheDeclaredEnd(t *testing.T) {
	mp3 := readFixture(t, "testdata", "sine-cbr128.mp3")
	flac := readFixture(t, "testdata", "sine-s16.flac")
	// A FLAC head with no stream behind it right behind the frames, and the
	// declared end in the bytes in front of the MP3 stream.
	tag := declaring(v2Tag(3, v2Text(3, "TIT2", "t")), 46+100)
	raw := slices.Concat(tag, flac[:46], bytes.Repeat([]byte{0x11}, 200), mp3)
	info, got := samplesOf(t, raw, "", 0)
	if _, want := samplesOf(t, mp3, "", 0); info.Container != "mp3" || !slices.Equal(got, want) {
		t.Errorf("identified as %s, %d samples; want the MP3 stream's own %d", info.Container, len(got), len(want))
	}
}

// TestAStreamBehindABrokenCopyOfItsFirstPageIsTheFile: an Ogg stream behind
// bytes the sniff takes for its first page, a copy of that page whose
// checksum fails or a page header whose lacing runs on past where the stream
// starts, opens behind them, the bytes reported as damage. A first page
// whose checksum fails with the next page continuing its stream is the
// stream's own, and refused whatever else the file holds.
func TestAStreamBehindABrokenCopyOfItsFirstPageIsTheFile(t *testing.T) {
	ctx := context.Background()
	for _, name := range [][]string{
		{"container", "ogg", "testdata", "golden-vorbis.ogg"},
		{"container", "ogg", "testdata", "golden-opus.opus"},
		{"testdata", "sine-s16.oga"},
	} {
		clean := readFixture(t, name...)
		_, want := samplesOf(t, clean, "", 0)
		first := oggPageOffsets(t, clean)[1]
		broken := bytes.Clone(clean[:first])
		broken[len(broken)-1] ^= 0x55
		otherSerial := bytes.Clone(broken)
		otherSerial[14] ^= 1
		// A header stating 510 bytes of body, 20 of them there.
		cut := slices.Concat(clean[:26], []byte{2, 255, 255}, clean[27+int(clean[26]):][:20])
		cut[14] ^= 0x34
		for _, c := range []struct {
			name string
			lead []byte
		}{
			{"a broken copy of the first page", broken},
			{"a broken copy of another stream's", otherSerial},
			{"a page header that runs on into it", cut},
		} {
			t.Run(name[len(name)-1]+", "+c.name, func(t *testing.T) {
				raw := slices.Concat(c.lead, clean)
				info, got := samplesOf(t, raw, "", 0)
				msg := fmt.Sprintf("%d bytes in front of the stream belong to no tag (offset 0)", len(c.lead))
				if info.Container != "ogg" || !slices.Equal(got, want) || !slices.Equal(info.Warnings, []string{msg}) {
					t.Errorf("identified as %s, %d samples, warnings %v; want the stream's own %d and %q", info.Container, len(got), info.Warnings, len(want), msg)
				}
				if _, err := Probe(ctx, container.BytesSource(raw), "", &Options{Strict: true}); !errors.Is(err, waxerr.ErrMalformedInput) {
					t.Errorf("a strict probe = %v, want the bytes refused", err)
				}
			})
		}
		// The stream's own first page broken, with another stream chained
		// behind it: the other stream is not the file.
		own := slices.Concat(broken, clean[first:], readFixture(t, "testdata", "sine-s16.oga"))
		if _, err := Probe(ctx, container.BytesSource(own), "", nil); err == nil {
			t.Errorf("%s: a broken first page of the stream's own opened", name[len(name)-1])
		}
	}
}

// TestACopyAWindowLongIsPassed: copies of a marked stream's head are passed
// up to a next head as far as startScan bytes on, the tag library's
// ResyncWindow, that distance included.
func TestACopyAWindowLongIsPassed(t *testing.T) {
	flac := readFixture(t, "testdata", "noise-s16.flac")
	var d *driver
	for i := range drivers {
		if drivers[i].name == "flac" {
			d = &drivers[i]
		}
	}
	for _, gap := range []int{startScan - 1, startScan} {
		cp := slices.Concat(flac[:len(flac)/2], make([]byte, gap-len(flac)/2))
		k, err := pastCopies(container.BytesSource(slices.Concat(cp, flac)), d, 0)
		if err != nil || k != int64(gap) {
			t.Errorf("a copy %d bytes long: the stream starts at %d (%v), want %d", gap, k, err, gap)
		}
	}
}
