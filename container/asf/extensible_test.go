package asf_test

// Stream copies whose WAVEFORMATEX is a WAVEFORMATEXTENSIBLE. ffmpeg's muxer
// writes one for more than two channels or a rate over 48 kHz, so every
// `ffmpeg -c copy` of a 5.1, 7.1 or 96 kHz WMA Pro or Lossless file holds one,
// where Windows' encoders write the codec's own tag.

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// subFormatTail is what follows the format tag in a SubFormat GUID, spelled
// here too so the test does not borrow it from the package it exercises.
var subFormatTail = []byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xAA, 0, 0x38, 0x9B, 0x71}

// extensible is wfx as ffmpeg's muxer writes it for a stream copy: the same
// fields under the extensible tag, the codec named by the SubFormat GUID and
// its own bytes behind that.
func extensible(wfx []byte, mask uint32) []byte {
	out := bytes.Clone(wfx[:18])
	le.PutUint16(out, 0xFFFE)
	le.PutUint16(out[16:], uint16(22+len(wfx)-18))
	out = append(out, wfx[14], wfx[15]) // wValidBitsPerSample
	out = appendU32(out, mask)
	out = append(out, wfx[0], wfx[1])
	out = append(out, subFormatTail...)
	return append(out, wfx[18:]...)
}

// streamConfig is the WAVEFORMATEX raw's Stream Properties Object holds.
func streamConfig(t *testing.T, raw []byte) []byte {
	t.Helper()
	body := headerBody(t, raw, guidStreamProperties)
	return body[54 : 54+le.Uint32(body[40:])]
}

// codecCorpus is a file of codec's corpus, from Windows' own encoder.
func codecCorpus(t *testing.T, codec, name string) []byte {
	t.Helper()
	return fixture(t, filepath.Join("..", "..", "..", "codec", codec, "testdata", "corpus", name+".wma"))
}

// TestAnFFmpegCopyOfSurroundWMAReads: the copy is the track Windows' encoder
// wrote, packet for packet, under the same codec configuration.
func TestAnFFmpegCopyOfSurroundWMAReads(t *testing.T) {
	raw := fixture(t, "copy-pro-51.wma")
	if tag := le.Uint16(streamConfig(t, raw)); tag != 0xFFFE {
		t.Fatalf("the fixture's format tag is %#04x, not the extensible one it is here for", tag)
	}
	src := codecCorpus(t, "wmapro", "pro-44100-6ch-16-128k-long")
	got, want := open(t, raw).Tracks()[0], open(t, src).Tracks()[0]
	if got.Codec != want.Codec || got.Fmt != want.Fmt || !bytes.Equal(got.CodecConfig, want.CodecConfig) {
		t.Errorf("the copy is %s %+v, config %x\nits source is %s %+v, config %x",
			got.Codec, got.Fmt, got.CodecConfig, want.Codec, want.Fmt, want.CodecConfig)
	}
	data := func(a, b container.Packet) bool { return bytes.Equal(a.Data, b.Data) }
	if a, b := collect(t, raw), collect(t, src); !slices.EqualFunc(a, b, data) {
		t.Errorf("the copy's %d packets are not its source's %d", len(a), len(b))
	}
	// What the helper below writes is what ffmpeg wrote.
	if made := extensible(want.CodecConfig, uint32(want.Fmt.Layout)); !bytes.Equal(made, streamConfig(t, raw)) {
		t.Errorf("extensible writes %x\nffmpeg wrote %x", made, streamConfig(t, raw))
	}
}

// TestExtensibleNamesItsCodec: every shape ffmpeg writes the extensible form
// for opens as the track its plain form does.
func TestExtensibleNamesItsCodec(t *testing.T) {
	for _, tc := range []struct{ codec, name string }{
		{"wmapro", "pro-44100-6ch-16-128k"}, {"wmapro", "pro-48000-6ch-24-384k"}, {"wmapro", "pro-48000-8ch-16-128k"},
		{"wmapro", "pro-96000-2ch-24-384k"}, {"wmalossless", "ll-48000-6ch-24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := open(t, codecCorpus(t, tc.codec, tc.name)).Tracks()[0]
			b := newBuilder()
			b.playHNS = b.prerollMS*10_000 + 10_000_000
			b.wfx = extensible(want.CodecConfig, uint32(want.Fmt.Layout))
			b.packet(0, 1, 0, 4, uint32(b.prerollMS), []byte{1, 2, 3, 4})
			got := open(t, b.build()).Tracks()[0]
			if got.Codec != want.Codec || got.Fmt != want.Fmt || !bytes.Equal(got.CodecConfig, want.CodecConfig) {
				t.Errorf("extensible opens as %s %+v; want %s %+v", got.Codec, got.Fmt, want.Codec, want.Fmt)
			}
		})
	}
}
