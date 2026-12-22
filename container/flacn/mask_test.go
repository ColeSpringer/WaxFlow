package flacn_test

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
	"github.com/colespringer/waxflow/container/flacn"
	"github.com/colespringer/waxflow/internal/testutil"
)

const (
	fourZero = audio.FrontLeft | audio.FrontRight | audio.FrontCenter | audio.BackCenter
	twoOne   = audio.FrontLeft | audio.FrontRight | audio.LowFrequency
	maskTag  = "WAVEFORMATEXTENSIBLE_CHANNEL_MASK"
)

func layoutOf(t *testing.T, raw []byte) audio.ChannelMask {
	t.Helper()
	d, err := flacn.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	return d.Tracks()[0].Fmt.Layout
}

// TestSpeakersAsTagged: a channel count FLAC has another layout for names its
// speakers in a comment, which flac and ffmpeg both write: 40.wav through
// `flac -o ref-mask-40.flac`, and 21.wav through `ffmpeg -c:a flac
// ffmpeg-mask-21.flac`.
func TestSpeakersAsTagged(t *testing.T) {
	for name, want := range map[string]audio.ChannelMask{"ref-mask-40.flac": fourZero, "ffmpeg-mask-21.flac": twoOne} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := layoutOf(t, raw); got != want {
			t.Errorf("%s reads as %v, want %v", name, got, want)
		}
	}
}

// muxed is a short stream laid out as l, muxed with tags.
func muxed(t *testing.T, l audio.ChannelMask, tags []container.Tag) []byte {
	t.Helper()
	f := audio.Format{Rate: 8000, Channels: l.Count(), Layout: l, Type: audio.Int, BitDepth: 16}
	src := testutil.Sine(f, 4096, 440, 0.5)
	defer audio.Put(src)
	enc, err := flac.NewEncoder(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	mux := flacn.NewMuxer(struct{ io.Writer }{&out}, &flacn.MuxerOptions{Tags: tags})
	if err := mux.Begin([]container.Track{{Codec: codec.FLAC, CodecConfig: enc.CodecConfig(), Fmt: f, Samples: -1}}); err != nil {
		t.Fatal(err)
	}
	emit := func(p codec.Packet) error { return mux.WritePacket(container.Packet{Packet: p}) }
	if err := enc.Encode(src, emit); err != nil {
		t.Fatal(err)
	}
	tr, err := enc.Finish(emit)
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.End(tr); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestMuxerNamesTheSpeakers: a layout FLAC has no assignment for is written as
// the comment every reader looks for, once, and any other as before.
func TestMuxerNamesTheSpeakers(t *testing.T) {
	carried := []container.Tag{{Key: maskTag, Value: "0x0107"}}
	for _, tc := range []struct {
		name   string
		layout audio.ChannelMask
		tags   []container.Tag
		masks  int
	}{
		{"4.0", fourZero, nil, 1},
		{"2.1 beside a tag", twoOne, []container.Tag{{Key: "TITLE", Value: "x"}}, 1},
		{"4.0 off a tagged source", fourZero, carried, 1},
		{"5.1", audio.DefaultLayout(6), nil, 0},
		{"stereo off a tagged 4.0", audio.DefaultLayout(2), carried, 0},
	} {
		raw := muxed(t, tc.layout, tc.tags)
		if got := layoutOf(t, raw); got != tc.layout {
			t.Errorf("%s reads back as %v, want %v", tc.name, got, tc.layout)
		}
		if n := strings.Count(string(raw), maskTag); n != tc.masks {
			t.Errorf("%s: %d mask tags, want %d", tc.name, n, tc.masks)
		}
	}
}

// TestSpeakersFitBesideTheTags: TagsFit answers for the tags alone, so what
// they leave holds the speakers too.
func TestSpeakersFitBesideTheTags(t *testing.T) {
	tags := []container.Tag{{Key: "COMMENT", Value: ""}}
	n := 48 << 10
	for ; ; n-- {
		tags[0].Value = strings.Repeat("x", n)
		if flacn.TagsFit(tags) == nil {
			break
		}
	}
	if got := layoutOf(t, muxed(t, fourZero, tags)); got != fourZero {
		t.Errorf("behind %d bytes of tags the speakers read as %v", n, got)
	}
}
