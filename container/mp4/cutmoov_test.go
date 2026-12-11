package mp4_test

import (
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/waxerr"
)

// The cover fixtures are one second of 44.1 kHz stereo AAC written moov last,
// as both encoders do by default, then tagged by mutagen 1.47.0 with a title,
// an artist and a 1785-byte JPEG cover, which it puts in moov/udta behind the
// sample tables:
//
//	ffmpeg -i s.wav -c:a aac -b:a 32k cover-ffmpeg.m4a
//	fdkaac -p 2 -b 32000 -o cover-fdkaac.m4a s.wav
//	MP4(f)["\xa9nam"], ["\xa9ART"], ["covr"] = ...; save()
//
// ffmpeg 8.0.1 and fdkaac 1.0.0. fdkaac's gapless iTunSMPB sits in the item
// list ahead of the cover.

// TestMoovCutInItsTagsOpens: a download cut anywhere past the sound track's
// boxes, in the tags or the cover art behind them, plays every sample the
// whole file does, with the tags that are whole, and names the cut as damage,
// so a strict open refuses it. Cut anywhere inside the movie header or the
// sound track, it is refused as before. Every one of these used to be
// refused ("box moov runs past end"); ffmpeg plays them.
func TestMoovCutInItsTagsOpens(t *testing.T) {
	for _, name := range []string{"cover-ffmpeg.m4a", "cover-fdkaac.m4a"} {
		t.Run(name, func(t *testing.T) {
			whole := readFixture(t, name)
			d, err := mp4.NewDemuxer(container.BytesSource(whole), nil)
			if err != nil {
				t.Fatal(err)
			}
			want := d.Tracks()[0]
			moov := boxSpan(t, whole, "moov")
			trak := boxSpan(t, whole, "moov", "trak")
			title := boxSpan(t, whole, "moov", "udta", "meta", "ilst", "\xa9nam")
			covr := boxSpan(t, whole, "moov", "udta", "meta", "ilst", "covr")
			// Where the trims are read from: the edit list in the track, or
			// fdkaac's iTunSMPB item. Cut ahead of the item, the track plays
			// its whole table untrimmed, as ffmpeg plays every file here.
			trims := trak[1]
			if smpb, ok := findSpan(whole, "moov", "udta", "meta", "ilst", "----"); ok {
				trims = smpb[1]
			}
			untrimmed := want
			untrimmed.Samples, untrimmed.Delay, untrimmed.Padding = want.Delay+want.Samples+want.Padding, 0, 0

			for cut := moov[0]; cut < len(whole); cut++ {
				d, err := mp4.NewDemuxer(container.BytesSource(whole[:cut]), nil)
				if cut < trak[1] {
					if !errors.Is(err, waxerr.ErrMalformedInput) {
						t.Fatalf("cut at %d, inside the sound track: %v, want malformed", cut, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("cut at %d, past the sound track: %v", cut, err)
				}
				wantTrack := want
				if cut < trims {
					wantTrack = untrimmed
				}
				if got := d.Tracks()[0]; !reflect.DeepEqual(got, wantTrack) {
					t.Fatalf("cut at %d: track %+v, want %+v", cut, got, wantTrack)
				}
				if container.DamageOf(d) != 1 || !strings.Contains(d.Warnings()[0].Msg, "runs past the end") {
					t.Fatalf("cut at %d: warnings %v, want the cut named as damage", cut, d.Warnings())
				}
				if got, wantTitle := len(d.Tags()["TITLE"]) > 0, cut >= title[1]; got != wantTitle {
					t.Fatalf("cut at %d: a title read %v, want %v (the item ends at %d)", cut, got, wantTitle, title[1])
				}
			}

			cut := whole[:(covr[0]+covr[1])/2]
			got, _ := pcmOf(t, cut, false, 0)
			all, _ := pcmOf(t, whole, false, 0)
			if len(got) != len(all) || firstApart(got, all) >= 0 {
				t.Errorf("the file cut in its cover delivers %d samples, apart from the whole file's %d", len(got), len(all))
			}
			_, err = format.Probe(context.Background(), container.BytesSource(cut), "", &format.Options{Strict: true})
			if !errors.Is(err, waxerr.ErrMalformedInput) {
				t.Errorf("a strict probe of the cut file = %v, want malformed", err)
			}
		})
	}
}

// cover-faststart.m4a is the ffmpeg cover fixture's recipe with the moov
// first, which is where a store's purchases and any faststart file keep it,
// tagged the same way (a title and the cover); mutagen keeps it first:
//
//	ffmpeg -f lavfi -i sine=frequency=440:duration=1:sample_rate=44100 -ac 2 \
//	    -c:a aac -b:a 32k -movflags +faststart cover-faststart.m4a

// TestFaststartMoovCutInItsTagsIsRefused: a faststart file's samples follow
// its moov, so a download cut anywhere in the moov, its cover art included,
// holds none of its audio and is refused as it always was, rather than opened
// with no samples.
func TestFaststartMoovCutInItsTagsIsRefused(t *testing.T) {
	whole := readFixture(t, "cover-faststart.m4a")
	d, err := mp4.NewDemuxer(container.BytesSource(whole), nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples <= 0 {
		t.Fatalf("the whole file opened with %d samples", tr.Samples)
	}
	moov := boxSpan(t, whole, "moov")
	if mdat := boxSpan(t, whole, "mdat"); mdat[0] < moov[1] {
		t.Fatal("the fixture's mdat is not behind its moov")
	}
	for cut := moov[0]; cut < moov[1]; cut++ {
		_, err := mp4.NewDemuxer(container.BytesSource(whole[:cut]), nil)
		if !errors.Is(err, waxerr.ErrMalformedInput) || cut >= moov[0]+8 && !strings.Contains(err.Error(), `box "moov"`) {
			t.Fatalf("cut at %d, inside the moov: %v, want the moov refused", cut, err)
		}
	}
}

// boxSpan is where the box at a path of types begins and ends in raw: a path
// from the top level, a meta box read as the full box mutagen writes.
func boxSpan(t *testing.T, raw []byte, path ...string) [2]int {
	t.Helper()
	span, ok := findSpan(raw, path...)
	if !ok {
		t.Fatalf("no %s box", strings.Join(path, "/"))
	}
	return span
}

// findSpan is boxSpan with ok false where the path holds no box.
func findSpan(raw []byte, path ...string) (span [2]int, ok bool) {
	off, end := 0, len(raw)
	for depth, typ := range path {
		found := false
		for at := off; at+8 <= end; {
			size := int(binary.BigEndian.Uint32(raw[at:]))
			if size < 8 || at+size > end {
				break
			}
			if string(raw[at+4:at+8]) == typ {
				if depth == len(path)-1 {
					return [2]int{at, at + size}, true
				}
				off, end, found = at+8, at+size, true
				if typ == "meta" {
					off += 4
				}
				break
			}
			at += size
		}
		if !found {
			return span, false
		}
	}
	return span, false
}
