package mp4

import (
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/container"
)

// flacEntry is the sample entry of a FLAC track laid out as l.
func flacEntry(t testing.TB, l audio.ChannelMask) []byte {
	t.Helper()
	f := audio.Format{Rate: 48000, Channels: l.Count(), Layout: l, Type: audio.Int, BitDepth: 16}
	enc, err := flac.NewEncoder(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := sampleEntryFor(container.Track{Codec: codec.FLAC, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: -1})
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

// TestFLACEntryNamesItsSpeakers: dfLa states a channel count, which stands for
// one layout, so any other goes in the entry's chnl box, and reads back from it.
func TestFLACEntryNamesItsSpeakers(t *testing.T) {
	const (
		front = audio.FrontLeft | audio.FrontRight
		five  = front | audio.FrontCenter | audio.LowFrequency
		backs = audio.BackLeft | audio.BackRight
		sides = audio.SideLeft | audio.SideRight
		wide  = audio.FrontLeftOfCenter | audio.FrontRightOfCenter
	)
	for _, tc := range []struct {
		name   string
		layout audio.ChannelMask
		boxed  bool
	}{
		{"4.0", front | audio.FrontCenter | audio.BackCenter, true},
		{"2.1", front | audio.LowFrequency, true},
		{"6.0(front)", front | wide | sides, true},
		{"7.0", front | audio.FrontCenter | backs | sides, true},
		{"5.1.2", five | sides | audio.TopFrontLeft | audio.TopFrontRight, true},
		{"7.1(wide)", five | backs | wide, true},
		{"7.1(wide-side)", five | wide | sides, true},
		{"every height", audio.TopCenter | audio.TopFrontLeft | audio.TopFrontCenter | audio.TopFrontRight |
			audio.TopBackLeft | audio.TopBackCenter | audio.TopBackRight, true},
		{"mono", audio.DefaultLayout(1), false},
		{"stereo", audio.DefaultLayout(2), false},
		{"3.0", audio.DefaultLayout(3), false},
		{"quad", audio.DefaultLayout(4), false},
		{"5.0", audio.DefaultLayout(5), false},
		{"5.1", audio.DefaultLayout(6), false},
		{"5.1(side)", five | sides, false},
		{"6.1", audio.DefaultLayout(7), false},
		{"7.1", audio.DefaultLayout(8), false},
	} {
		entry := flacEntry(t, tc.layout)
		if got := findChild(entry[8+28:], "chnl") != nil; got != tc.boxed {
			t.Errorf("%s: a chnl box %v, want %v", tc.name, got, tc.boxed)
		}
		d, err := NewDemuxer(container.BytesSource(buildMovie(entry, 1, 64, 0)), nil)
		if err != nil {
			t.Fatal(err)
		}
		want := tc.layout
		if !tc.boxed {
			want = audio.DefaultLayout(want.Count())
		}
		if got := d.Tracks()[0].Fmt.Layout; got != want {
			t.Errorf("%s reads back as %v, want %v", tc.name, got, want)
		}
	}
}
