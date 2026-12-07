package mp4

import (
	"bytes"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// drefDinf is a dinf holding the given dref entries.
func drefDinf(entries ...[]byte) []byte {
	return makeBox("dinf", makeFullBox("dref", 0, 0, append([][]byte{u32(uint32(len(entries)))}, entries...)...))
}

// oneTrack is a movie of a single mono PCM track, its dinf as given.
func oneTrack(dinf []byte) []byte { return fxMovie{frames: 1000, dinf: dinf}.build() }

// twoTracks is a movie of a mono PCM track and a stereo one after it, each
// reading its samples from the same mdat, with the dinfs given.
func twoTracks(first, second []byte) []byte {
	m := fxMovie{frames: 1000, payload: make([]byte, 4000), dinf: first}
	stereo := func(off int64) [][]byte {
		return [][]byte{fxSoundTrakDinf(2, soundEntry("sowt", 2, 16, 8000), 4, 1000, off, 1000, nil, nil, second)}
	}
	m.trak = stereo(0)
	m.trak = stereo(int64(len(m.head(0))) + 8)
	return m.build()
}

// TestATrackWhoseDataIsInAnotherFileIsPassedOver: a track whose every sample
// entry names a dref entry that is a whole reference to another file keeps
// its samples out of this one, as the tag library reads it: the next audio
// track is chosen, and none left is refused by name.
func TestATrackWhoseDataIsInAnotherFileIsPassedOver(t *testing.T) {
	url := func(flags uint32, loc ...string) []byte {
		return makeFullBox("url ", 0, flags, []byte(strings.Join(loc, "")))
	}
	for _, tc := range []struct {
		name     string
		dinf     []byte
		external bool
	}{
		{"url", drefDinf(url(0, "other.m4a\x00")), true},
		{"urn", drefDinf(makeFullBox("urn ", 0, 0, []byte("name\x00loc\x00"))), true},
		{"urn with no location", drefDinf(makeFullBox("urn ", 0, 0, []byte("name\x00"))), true},
		{"alis", drefDinf(makeFullBox("alis", 0, 0, []byte{1, 2, 3, 4})), true},
		{"url flagged self-contained with a location", drefDinf(url(1, "other.m4a\x00")), false},
		{"url with an empty location", drefDinf(url(0, "\x00")), false},
		{"url with no location", drefDinf(url(0, "")), false},
		{"url with an unterminated location", drefDinf(url(0, "other.m4a")), false},
		{"urn with an unterminated location", drefDinf(makeFullBox("urn ", 0, 0, []byte("name\x00loc"))), false},
		{"alis with no alias", drefDinf(makeFullBox("alis", 0, 0)), false},
		{"alis flagged self-contained", drefDinf(makeFullBox("alis", 0, 1, []byte{1, 2})), false},
		{"an unknown kind", drefDinf(makeFullBox("abcd", 0, 0, []byte("other.m4a\x00"))), false},
		{"no dref", makeBox("dinf"), false},
		{"a dref holding fewer entries than it declares", makeBox("dinf", makeFullBox("dref", 0, 0, u32(2), url(0, "x\x00"))), false},
		{"a dref with bytes past its entries", makeBox("dinf", makeFullBox("dref", 0, 0, u32(1), url(0, "x\x00"), []byte{0, 0, 0})), false},
		{"a dref declaring no entries", makeBox("dinf", makeFullBox("dref", 0, 0, u32(0))), false},
		{"a second dref entry the description does not name", drefDinf(url(1), url(0, "x\x00")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := oneTrack(tc.dinf)
			d, err := NewDemuxer(container.BytesSource(file), nil)
			if !tc.external {
				if err != nil {
					t.Fatalf("a track whose data is in this file: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("opened a track whose data is in another file as %v", d.Tracks()[0].Codec)
			}
			if want := "no decodable audio track (found: "; !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), " in another file)") {
				t.Errorf("error = %q, want it to say the track's data is in another file", err)
			}
		})
	}

	t.Run("an entry naming the external dref entry", func(t *testing.T) {
		ext := drefDinf(url(1), url(0, "x\x00"))
		if _, err := NewDemuxer(container.BytesSource(oneTrackNaming(t, ext, 2)), nil); err == nil {
			t.Error("opened a track whose only entry names an external dref entry")
		}
	})
	t.Run("an entry naming a dref entry that is not there", func(t *testing.T) {
		if _, err := NewDemuxer(container.BytesSource(oneTrackNaming(t, drefDinf(url(0, "x\x00")), 2)), nil); err != nil {
			t.Errorf("a description naming an absent dref entry: %v", err)
		}
	})

	external := drefDinf(url(0, "other.m4a\x00"))
	channels := func(t *testing.T, file []byte) int {
		t.Helper()
		d, err := NewDemuxer(container.BytesSource(file), nil)
		if err != nil {
			t.Fatal(err)
		}
		return d.Tracks()[0].Fmt.Channels
	}
	if got := channels(t, twoTracks(nil, nil)); got != 1 {
		t.Fatalf("two tracks in this file select a %d channel track, want the first, mono", got)
	}
	if got := channels(t, twoTracks(external, nil)); got != 2 {
		t.Errorf("the first track in another file: selected a %d channel track, want the second, stereo", got)
	}
	if got := channels(t, twoTracks(nil, external)); got != 1 {
		t.Errorf("the second track in another file: selected a %d channel track, want the first, mono", got)
	}
	if _, err := NewDemuxer(container.BytesSource(twoTracks(external, external)), nil); err == nil {
		t.Error("opened a movie whose every track is in another file")
	}
}

// oneTrackNaming is oneTrack with its sample entry naming data reference ref.
func oneTrackNaming(t *testing.T, dinf []byte, ref uint16) []byte {
	t.Helper()
	entry := soundEntry("sowt", 1, 16, 8000)
	named := append([]byte(nil), entry...)
	named[14], named[15] = byte(ref>>8), byte(ref)
	m := fxMovie{frames: 1000, dinf: dinf, entry: named, unit: 2}
	file := m.build()
	if !bytes.Contains(file, named) {
		t.Fatal("the sample entry was not written")
	}
	return file
}

// laterMinf is a complete minf for a one-chunk mono PCM track, with the dinf
// given and one stbl per data reference index in refs.
func laterMinf(dinf []byte, refs ...uint16) []byte {
	parts := [][]byte{makeFullBox("smhd", 0, 0, u16(0), u16(0)), dinf}
	for _, ref := range refs {
		entry := soundEntry("sowt", 1, 16, 8000)
		entry[14], entry[15] = byte(ref>>8), byte(ref)
		parts = append(parts, makeBox("stbl",
			makeFullBox("stsd", 0, 0, u32(1), entry),
			makeFullBox("stts", 0, 0, u32(1), u32(1000), u32(1)),
			makeFullBox("stsc", 0, 0, u32(1), u32(1), u32(1000), u32(1)),
			makeFullBox("stsz", 0, 0, u32(2), u32(1000)),
			makeFullBox("stco", 0, 0, u32(1), u32(0))))
	}
	return makeBox("minf", parts...)
}

// TestTheTableThatIsReadSaysWhereTheDataIs: where a track holds more than one
// minf or stbl, the last that sets its codec and sample table is the one
// whose data reference says whether the samples are in another file.
func TestTheTableThatIsReadSaysWhereTheDataIs(t *testing.T) {
	external := drefDinf(makeFullBox("url ", 0, 0, []byte("other.m4a\x00")))
	mixed := drefDinf(makeFullBox("url ", 0, 0, []byte("other.m4a\x00")), makeFullBox("url ", 0, 1))
	for _, tc := range []struct {
		name     string
		first    []byte // the track's dinf
		later    []byte // a minf behind it
		external bool
	}{
		{"a later minf in another file", nil, laterMinf(external, 1), true},
		{"a later minf in this file", external, laterMinf(nil, 1), false},
		{"a later stbl naming the dref entry for this file", external, laterMinf(mixed, 1, 2), false},
		{"a later stbl naming the dref entry for another file", nil, laterMinf(mixed, 2, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := fxMovie{frames: 1000, dinf: tc.first, mdia: [][]byte{tc.later}}.build()
			_, err := NewDemuxer(container.BytesSource(file), nil)
			if (err != nil) != tc.external {
				t.Errorf("error = %v, want a refusal %v", err, tc.external)
			}
		})
	}
}
