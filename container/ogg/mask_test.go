package ogg

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

// TestFLACSpeakersAsTagged: `flac --ogg -o ref-mask-40.oga 40.wav` names 4.0,
// which FLAC has no assignment for, in the comment header.
func TestFLACSpeakersAsTagged(t *testing.T) {
	const fourZero = audio.FrontLeft | audio.FrontRight | audio.FrontCenter | audio.BackCenter
	raw, err := os.ReadFile(filepath.Join("testdata", "ref-mask-40.oga"))
	if err != nil {
		t.Fatal(err)
	}
	if got := open(t, raw, true).Tracks()[0].Fmt.Layout; got != fourZero {
		t.Errorf("reads as %v, want %v", got, fourZero)
	}
}

// TestFLACMuxerNamesTheSpeakers: a layout FLAC has no assignment for is written
// in the comment header, once, and any other as before.
func TestFLACMuxerNamesTheSpeakers(t *testing.T) {
	const (
		twoOne = audio.FrontLeft | audio.FrontRight | audio.LowFrequency
		tag    = "WAVEFORMATEXTENSIBLE_CHANNEL_MASK"
	)
	for _, tc := range []struct {
		name   string
		layout audio.ChannelMask
		tags   []container.Tag
		masks  int
	}{
		{"2.1", twoOne, nil, 1},
		{"2.1 off a tagged source", twoOne, []container.Tag{{Key: tag, Value: "0xb"}}, 1},
		{"5.1", audio.DefaultLayout(6), nil, 0},
	} {
		f := audio.Format{Rate: 8000, Channels: tc.layout.Count(), Layout: tc.layout, Type: audio.Int, BitDepth: 16}
		src := testutil.Sine(f, 4096, 440, 0.5)
		enc, err := flac.NewEncoder(f, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		mux := NewMuxer(struct{ io.Writer }{&out}, &MuxerOptions{Tags: tc.tags})
		if err := mux.Begin([]container.Track{{Codec: codec.FLAC, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: -1}}); err != nil {
			t.Fatal(err)
		}
		emit := func(p codec.Packet) error { return mux.WritePacket(container.Packet{Packet: p}) }
		if err := enc.Encode(src, emit); err != nil {
			t.Fatal(err)
		}
		audio.Put(src)
		tr, err := enc.Finish(emit)
		if err != nil {
			t.Fatal(err)
		}
		if err := mux.End(tr); err != nil {
			t.Fatal(err)
		}
		if got := open(t, out.Bytes(), true).Tracks()[0].Fmt.Layout; got != tc.layout {
			t.Errorf("%s reads back as %v, want %v", tc.name, got, tc.layout)
		}
		if n := strings.Count(out.String(), tag); n != tc.masks {
			t.Errorf("%s: %d mask tags, want %d", tc.name, n, tc.masks)
		}
	}
}
