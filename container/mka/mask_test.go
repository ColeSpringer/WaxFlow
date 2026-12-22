package mka_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mka"
	"github.com/colespringer/waxflow/internal/testutil"
)

const (
	fourZero = audio.FrontLeft | audio.FrontRight | audio.FrontCenter | audio.BackCenter
	twoOne   = audio.FrontLeft | audio.FrontRight | audio.LowFrequency
)

func layoutOf(t *testing.T, raw []byte) audio.ChannelMask {
	t.Helper()
	d, err := mka.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	return d.Tracks()[0].Fmt.Layout
}

// TestFLACSpeakersAsTagged: CodecPrivate holds FLAC's metadata blocks behind
// STREAMINFO, and among them the comment that names a layout FLAC has no
// assignment for: `ffmpeg -i 21.wav -c:a flac ffmpeg-mask-21.mka`, and
// `mkvmerge -o mkvmerge-mask-40.mka ref-mask-40.flac` (container/flacn's).
func TestFLACSpeakersAsTagged(t *testing.T) {
	for name, want := range map[string]audio.ChannelMask{"ffmpeg-mask-21.mka": twoOne, "mkvmerge-mask-40.mka": fourZero} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := layoutOf(t, raw); got != want {
			t.Errorf("%s reads as %v, want %v", name, got, want)
		}
	}
}

// TestFLACMuxerNamesTheSpeakers: a layout FLAC has no assignment for is written
// as ffmpeg and mkvmerge write it, and any other as before.
func TestFLACMuxerNamesTheSpeakers(t *testing.T) {
	for _, l := range []audio.ChannelMask{fourZero, twoOne, audio.DefaultLayout(6)} {
		f := audio.Format{Rate: 8000, Channels: l.Count(), Layout: l, Type: audio.Int, BitDepth: 16}
		src := testutil.Sine(f, 4096, 440, 0.5)
		enc, err := flac.NewEncoder(f, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		mux := mka.NewMuxer(struct{ io.Writer }{&out}, nil)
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
		if got := layoutOf(t, out.Bytes()); got != l {
			t.Errorf("%v reads back as %v", l, got)
		}
		named := bytes.Contains(out.Bytes(), []byte("WAVEFORMATEXTENSIBLE_CHANNEL_MASK"))
		if want := l != audio.DefaultLayout(l.Count()); named != want {
			t.Errorf("%v: mask written %v, want %v", l, named, want)
		}
		// STREAMINFO is the last metadata block only where none follows it.
		if last := out.Bytes()[bytes.Index(out.Bytes(), []byte("fLaC"))+4]&0x80 != 0; last == named {
			t.Errorf("%v: STREAMINFO marked last %v beside a comment block %v", l, last, named)
		}
	}
}
