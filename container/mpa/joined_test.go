package mpa_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/apev2"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/waxerr"
)

// decodeFrom reads raw through the whole stack from sample to the end and
// returns the first channel.
func decodeFrom(t *testing.T, raw []byte, sample int64) []float32 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if sample > 0 {
		if landed, err := med.SeekSample(context.Background(), sample); err != nil || landed != sample {
			t.Fatalf("a seek to %d landed at %d: %v", sample, landed, err)
		}
	}
	dst := audio.Get(med.Info().Default().Fmt, 4096)
	defer audio.Put(dst)
	var out []float32
	for {
		err := med.ReadChunk(dst)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
		out = append(out, dst.ChanF(0)[:dst.N]...)
	}
}

func id3v2Tag(n int) []byte {
	return append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, byte(n >> 7), byte(n & 0x7f)}, make([]byte, n)...)
}

func id3v1Tag() []byte {
	tag := make([]byte, 128)
	copy(tag, "TAGtitle")
	return tag
}

// titleTag is an ID3v2.3 tag holding a title frame and body behind it, its
// header declaring the frame, body and more bytes behind them.
func titleTag(body []byte, more int) []byte {
	frame := slices.Concat([]byte("TIT2\x00\x00\x00\x08\x00\x00\x00between"), body)
	n := len(frame) + more
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, frame)
}

func apeTag(t *testing.T) []byte {
	t.Helper()
	b, err := apev2.Build([]apev2.Tag{{Key: "TITLE", Value: "a title long enough to reach past a frame header"}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// gainTag is the APEv2 tag mp3gain 1.6.2 left behind a file it levelled.
const gainTag = "APETAGEX\xd0\x07\x00\x00\xae\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\xa0\x00\x00\x00\x00\x00\x00\x00\x00" +
	"\x07\x00\x00\x00\x00\x00\x00\x00MP3GAIN_MINMAX\x00169,220" +
	"\x0b\x00\x00\x00\x00\x00\x00\x00MP3GAIN_UNDO\x00-010,-010,N" +
	"\x0c\x00\x00\x00\x00\x00\x00\x00REPLAYGAIN_TRACK_GAIN\x00+0.140000 dB" +
	"\x08\x00\x00\x00\x00\x00\x00\x00REPLAYGAIN_TRACK_PEAK\x000.621267" +
	"APETAGEX\xd0\x07\x00\x00\xae\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\x80\x00\x00\x00\x00\x00\x00\x00\x00"

// quotesTag opens the ID3v1 tag id3v2 0.1.12 wrote for "Café Zoë – “Live”".
const quotesTag = "TAGCafi Zok \x13 \x1cLive\x1d"

// TestJoinedFilesPlayThrough: two files with metadata frames, one after the
// other, play each as it plays alone. The first header's counts end where the
// second file begins, so the length is both streams' own, each trimmed by its
// own header: the second stream's metadata frame is no audio, its delay comes
// off at the joint, and the first stream loses its padding there. The open
// states it, a walk confirms it under Strict, and a read and a seek on either
// side of the joint deliver it.
func TestJoinedFilesPlayThrough(t *testing.T) {
	for _, name := range []string{"sine-cbr128.mp3", "sine-vbr.mp3"} {
		raw := mp3Fixture(t, name)
		alone := decodeFrom(t, raw, 0)
		// 21 frames a stream, 1152 samples a frame, the trims the tag states.
		const frames, spf, delay, padding = 21, 1152, 1105, 1037
		if len(alone) != frames*spf-delay-padding {
			t.Fatalf("%s decodes to %d samples alone", name, len(alone))
		}
		want := slices.Concat(alone, alone)
		// What the joint takes: the first stream's padding, the second's
		// metadata frame and its delay.
		const joint = padding + spf + delay
		for _, tc := range []struct {
			name  string
			raw   []byte
			notes int
		}{
			{"end to end", slices.Concat(raw, raw), 0},
			{"a tag between", slices.Concat(raw, id3v2Tag(37), raw), 1},
			{"tags behind", slices.Concat(raw, raw, apeTag(t), id3v1Tag()), 0},
			// A tag whose size claims the joined file's metadata frame and
			// more ends where its frames do, where that frame opens.
			{"a tag over its metadata frame", slices.Concat(raw, titleTag(nil, 1000), raw), 1},
			{"a tag over the whole of it", slices.Concat(raw, titleTag(nil, len(raw)), raw), 1},
			// The first file ends with an ID3v1 tag, the second opens with
			// an ID3v2 one, as files joined with cat do.
			{"an ID3v1 tag and a tag between", slices.Concat(raw, id3v1Tag(), titleTag(nil, 0), raw), 1},
			// id3lib keeps the low bits of a character past Latin-1, control
			// bytes among them, and a year is whatever its user typed.
			{"id3v2's tag for a dash and curly quotes", slices.Concat(raw, []byte(quotesTag), make([]byte, 128-len(quotesTag)), titleTag(nil, 0), raw), 1},
			{"id3v2's tag for a title in Cyrillic, alone", slices.Concat(raw, []byte("TAG\x13;020 1"), make([]byte, 118), raw), 1},
			{"an ID3v1 tag of about a year", slices.Concat(raw, []byte("TAGtitle"), make([]byte, 85), []byte("c. 1"), make([]byte, 31), raw), 1},
			// Files mp3gain levelled before they were joined.
			{"mp3gain's tag between", slices.Concat(raw, []byte(gainTag), raw), 1},
			{"mp3gain's tag in front of those", slices.Concat(raw, []byte(gainTag), id3v1Tag(), titleTag(nil, 0), raw), 1},
		} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				d, err := mpaOpen(tc.raw, false)
				if err != nil {
					t.Fatal(err)
				}
				if tr := d.Tracks()[0]; tr.Samples != int64(len(want)) || tr.Delay != delay || tr.Padding != padding || tr.MidPadding != joint {
					t.Errorf("the open states %d samples, trims %d/%d, %d inside; want %d, %d/%d, %d",
						tr.Samples, tr.Delay, tr.Padding, tr.MidPadding, len(want), delay, padding, joint)
				}
				track, ws, err := walked(t, tc.raw, true)
				if err != nil {
					t.Fatalf("a strict walk refused a joined file: %v", err)
				}
				if track.Samples != int64(len(want)) || !track.SamplesExact || track.MidPadding != joint || !track.MidTrimsComplete() {
					t.Errorf("a walk settled %d samples (exact %v), %d inside at %v; want %d, %d", track.Samples, track.SamplesExact,
						track.MidPadding, track.MidTrims, len(want), joint)
				}
				if got := findings(ws, container.Damage); len(got) != 0 {
					t.Errorf("damage = %v", got)
				}
				if got := findings(ws, container.Note); len(got) != tc.notes {
					t.Errorf("notes = %v, want %d", got, tc.notes)
				}
				if err := readToEnd(t, tc.raw, true); err != nil {
					t.Errorf("a strict read = %v", err)
				}
				got := decodeFrom(t, tc.raw, 0)
				if !slices.Equal(got, want) {
					t.Fatalf("a read delivered %d samples, not the %d of each stream as it plays alone", len(got), len(want))
				}
				n := int64(len(alone))
				for _, from := range []int64{n - 3000, n - 1, n, n + 1, n + 47, n + 5000} {
					if !slices.Equal(decodeFrom(t, tc.raw, from), got[from:]) {
						t.Errorf("a read behind a seek to %d differs from the read from the start", from)
					}
				}
			})
		}
	}
}

// piped is raw's packets as this tree's muxer writes them where it cannot seek
// back, a stream the daemon sends: its metadata frame counts frames, no bytes.
func piped(t *testing.T, raw []byte) []byte {
	t.Helper()
	d, err := mpaOpen(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	track := d.Tracks()[0]
	m := mpa.NewMuxer(&out, &mpa.MuxerOptions{Delay: int(track.Delay), DecodedTrims: true})
	if err := m.Begin([]container.Track{track}); err != nil {
		t.Fatal(err)
	}
	var pkt container.Packet
	for {
		if err := d.ReadPacket(&pkt); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if err := m.WritePacket(pkt); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.End(codec.Trailer{Samples: track.Samples, Delay: track.Delay, Padding: track.Padding}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// behind is what bare, frames with no metadata frame, plays behind the file
// first, whose decoder state it opens on: the end of the two files' audio frames
// read as the one stream they are without first's metadata frame.
func behind(t *testing.T, first, bare []byte) []float32 {
	t.Helper()
	offs := frameOffsets(t, first)
	return decodeFrom(t, slices.Concat(first[offs[1]:], bare), 0)[(len(offs)-1)*1152:]
}

// TestJoinedStreamsWithNoByteCountPlay: this tree's muxer states the frames of
// a stream it cannot seek back in, as one the daemon sends, and no bytes. Such
// files joined play each as it plays alone, whatever their bit rates: a stream
// ends behind the frames it counts.
func TestJoinedStreamsWithNoByteCountPlay(t *testing.T) {
	sent, err := os.ReadFile(filepath.Join("testdata", "golden-44k-stereo-128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	counted := mp3Fixture(t, "sine-cbr128.mp3")
	bare := counted[frameOffsets(t, counted)[1]:]
	for name, raw := range map[string][]byte{
		"encoded":                 sent,
		"copied":                  piped(t, counted),
		"copied at varying rates": piped(t, mp3Fixture(t, "sine-vbr.mp3")),
	} {
		alone := decodeFrom(t, raw, 0)
		for _, tc := range []struct {
			name string
			raw  []byte
			want []float32
		}{
			{"alone", raw, alone},
			{"alone, tags behind", slices.Concat(raw, id3v1Tag()), alone},
			{"end to end", slices.Concat(raw, raw, raw), slices.Concat(alone, alone, alone)},
			{"tags between", slices.Concat(raw, id3v1Tag(), titleTag(nil, 0), raw), slices.Concat(alone, alone)},
			{"a file that counts its bytes behind", slices.Concat(raw, counted, raw), slices.Concat(alone, decodeFrom(t, counted, 0), alone)},
			{"a file with no header behind", slices.Concat(raw, bare), slices.Concat(alone, behind(t, raw, bare))},
			{"two and a file with no header", slices.Concat(raw, raw, bare), slices.Concat(alone, alone, behind(t, raw, bare))},
		} {
			if got := decodeFrom(t, tc.raw, 0); !slices.Equal(got, tc.want) {
				t.Errorf("%s, %s: a read gives %d samples, want each file's as it plays alone, %d", name, tc.name, len(got), len(tc.want))
			}
			track, ws, err := walked(t, tc.raw, true)
			if err != nil || track.Samples != int64(len(tc.want)) || !track.SamplesExact {
				t.Errorf("%s, %s: a strict walk settles %d samples (exact %v, %v), want %d; findings %v",
					name, tc.name, track.Samples, track.SamplesExact, err, len(tc.want), ws)
			}
		}
		// Alone, the open states the length without a walk.
		d, err := mpaOpen(raw, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Tracks()[0].Samples; got != int64(len(alone)) {
			t.Errorf("%s: the open of one states %d samples, want %d", name, got, len(alone))
		}
	}
}

// TestATaggedFileBetweenFilesWithNoHeader: where the first file states no
// length, a file with a metadata frame still ends behind the frames it counts,
// so its end trim comes off there and the file joined behind it plays whole.
func TestATaggedFileBetweenFilesWithNoHeader(t *testing.T) {
	tagged := mp3Fixture(t, "sine-cbr128.mp3")
	bare := tagged[frameOffsets(t, tagged)[1]:]
	want := slices.Concat(decodeFrom(t, bare, 0), decodeFrom(t, tagged, 0), behind(t, tagged, bare))
	for name, raw := range map[string][]byte{
		"end to end":   slices.Concat(bare, tagged, bare),
		"tags between": slices.Concat(bare, id3v1Tag(), tagged, id3v1Tag(), titleTag(nil, 0), bare),
	} {
		if got := decodeFrom(t, raw, 0); !slices.Equal(got, want) {
			t.Errorf("%s: a read gives %d samples, want each file's as it plays alone, %d", name, len(got), len(want))
		}
		at := int64(len(want) - 3000)
		if !slices.Equal(decodeFrom(t, raw, at), want[at:]) {
			t.Errorf("%s: a seek into the last file does not play it", name)
		}
	}
}

// TestWhatNoReaderKnowsBetweenJoinedFiles: a file joined behind bytes that are
// no tag this tree passes plays on, though the first file's header counts no
// more than its own frames: a metadata frame opens a stream whatever stands in
// front of it. The bytes are damage. Frames with none behind such bytes are no
// other file's, and the count ends the run as before.
func TestWhatNoReaderKnowsBetweenJoinedFiles(t *testing.T) {
	raw := mp3Fixture(t, "sine-cbr128.mp3")
	alone := decodeFrom(t, raw, 0)
	want := slices.Concat(alone, alone, alone)
	for name, between := range map[string][]byte{
		"a Lyrics3 block":           slices.Concat([]byte("LYRICSBEGININD0000210LYR00005hello000032LYRICS200"), id3v1Tag(), titleTag(nil, 0)),
		"zeros":                     make([]byte, 700),
		"a tag cut short":           []byte(gainTag)[:100],
		"zeros longer than a frame": make([]byte, 40_000),
	} {
		t.Run(name, func(t *testing.T) {
			joined := slices.Concat(raw, between, raw, between, raw)
			d, err := mpaOpen(joined, false)
			if err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Samples != int64(len(want)) {
				t.Errorf("the open states %d samples, want the three files' %d", tr.Samples, len(want))
			}
			if got := decodeFrom(t, joined, 0); !slices.Equal(got, want) {
				t.Errorf("a read gives %d samples, want the three files' %d, each as it plays alone", len(got), len(want))
			}
			if at := int64(len(alone)*2 + 5000); !slices.Equal(decodeFrom(t, joined, at), want[at:]) {
				t.Errorf("a seek into the third file does not play it")
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if n := d.DamageCount(); n != 2 {
				t.Errorf("%d findings of damage, want one a joint: %v", n, d.Warnings())
			}
		})
	}
	// The same file's own last frames, behind bytes that are none.
	bare := raw[len(raw)-3*418:]
	joined := slices.Concat(raw, make([]byte, 700), bare)
	if got := decodeFrom(t, joined, 0); !slices.Equal(got, alone) {
		t.Errorf("frames with no header of their own behind the count: %d samples, want the count's %d", len(got), len(alone))
	}
}

// TestJoinedOntoFramesWithNoCount: frames joined onto a counted stream with
// no metadata frame of their own are a stream with no trims. The first
// stream ends where its counts say, losing its padding there, and every frame
// behind it plays. Nothing states where the run ends, so its length is the
// walk's, on a read as on a walk.
func TestJoinedOntoFramesWithNoCount(t *testing.T) {
	raw := mp3Fixture(t, "sine-cbr128.mp3")
	offs := frameOffsets(t, raw)
	rest := raw[offs[1]:]
	joined := slices.Concat(raw, rest)
	const frames, spf, delay, padding = 21, 1152, 1105, 1037
	want := int64(2*frames*spf - delay - padding)
	d, err := mpaOpen(joined, false)
	if err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples != -1 || tr.Delay != delay || tr.Padding != 0 || tr.MidPadding != padding {
		t.Errorf("the open states %d samples, trims %d/%d, %d inside; want no length, %d/0, %d",
			tr.Samples, tr.Delay, tr.Padding, tr.MidPadding, delay, padding)
	}
	track, ws, err := walked(t, joined, true)
	if err != nil || track.Samples != want || !track.SamplesExact || track.MidPadding != padding || len(ws) != 0 {
		t.Errorf("a strict walk = %v, %d samples (exact %v), %d inside, findings %v; want %d, %d and none",
			err, track.Samples, track.SamplesExact, track.MidPadding, ws, want, padding)
	}
	got := decodeFrom(t, joined, 0)
	if int64(len(got)) != want {
		t.Fatalf("a read delivered %d samples, want %d", len(got), want)
	}
	alone := decodeFrom(t, raw, 0)
	if !slices.Equal(got[:len(alone)], alone) {
		t.Error("the first stream's samples are not what it decodes to alone")
	}
	// The frames behind carry on from the first stream's decoder state, so
	// they match their decode alone from their second frame on.
	if second := decodeFrom(t, rest, 0); !slices.Equal(got[len(alone)+spf:], second[spf:]) {
		t.Error("the frames joined on are not what they decode to alone")
	}
	for _, from := range []int64{int64(len(alone)) - 500, int64(len(alone)), int64(len(alone)) + 3000} {
		if !slices.Equal(decodeFrom(t, joined, from), got[from:]) {
			t.Errorf("a read behind a seek to %d differs from the read from the start", from)
		}
	}
}

// TestFramesJoinedOntoAVBRFilePlay: a file of lame -t output joined onto one
// of lame -V 5 output, as chapters joined with cat are. The second file has
// no metadata frame, as LAME's to stdout, sox's and GStreamer's without
// xingmux have none, so only a walk of the first file's frames bears its
// count out. Each plays as it does alone: the first trimmed by its header to
// 22050 samples, the second's 21 frames untrimmed, 46242 in all, which
// mpg123 --gapless and waxlabel count too. The fixture is half a second of a
// two-tone sine encoded each way by LAME 3.101 and joined with cat.
func TestFramesJoinedOntoAVBRFilePlay(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "producers", "joined-lamev5-then-lame-t.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	// Where the second file begins, the first's end trim less the decoder's
	// delay, and the length.
	const second, padding, want = 6941, 1566 - 529, 22050 + 21*1152
	d, err := mpaOpen(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples != -1 || tr.Delay != 1105 || tr.Padding != 0 || tr.MidPadding != padding {
		t.Errorf("the open states %d samples, trims %d/%d, %d inside; want no length, 1105/0, %d",
			tr.Samples, tr.Delay, tr.Padding, tr.MidPadding, padding)
	}
	track, ws, err := walked(t, raw, true)
	if err != nil || track.Samples != want || !track.SamplesExact || track.MidPadding != padding || len(ws) != 0 {
		t.Errorf("a strict walk = %v, %d samples (exact %v), %d inside, findings %v; want %d, %d and none",
			err, track.Samples, track.SamplesExact, track.MidPadding, ws, want, padding)
	}
	got := decodeFrom(t, raw, 0)
	if len(got) != want {
		t.Fatalf("a read delivered %d samples, want %d", len(got), want)
	}
	alone := decodeFrom(t, raw[:second], 0)
	if len(alone) != 22050 || !slices.Equal(got[:len(alone)], alone) {
		t.Error("the first file's samples are not what it decodes to alone")
	}
	// The second file carries on from the first's decoder state, so it
	// matches its decode alone from its second frame on.
	if rest := decodeFrom(t, raw[second:], 0); !slices.Equal(got[len(alone)+1152:], rest[1152:]) {
		t.Error("the second file's samples are not what it decodes to alone")
	}
	for _, from := range []int64{int64(len(alone)) - 500, int64(len(alone)), int64(len(alone)) + 3000} {
		if !slices.Equal(decodeFrom(t, raw, from), got[from:]) {
			t.Errorf("a read behind a seek to %d differs from the read from the start", from)
		}
	}
}

// TestAJoinTheWalkStepsPastStillPlaysEachStream: the first file's last frame
// claims more bytes than it holds, reaching into the joined file's metadata
// frame, which the open does not read. The walk resyncs on the second file's
// first audio frame, and the join the head names opens there with that
// file's trims: no audio of either stream is lost to the length the head
// stated, and the second plays as alone from its second frame on, its first
// following the damaged frame with no metadata frame between to clear the
// decoder.
func TestAJoinTheWalkStepsPastStillPlaysEachStream(t *testing.T) {
	raw := mp3Fixture(t, "sine-vbr.mp3")
	offs := frameOffsets(t, raw)
	alone := decodeFrom(t, raw, 0)
	last, info := int(offs[len(offs)-1]), int(offs[1])
	size := len(raw) - last
	damaged := slices.Concat(raw, raw)
	for bi := int(raw[last+2]>>4) + 1; bi < 15; bi++ {
		damaged[last+2] = byte(bi)<<4 | raw[last+2]&0x0F
		if h, err := mp3.ParseHeader(damaged[last:]); err == nil && h.Size() > size+4 && h.Size() < size+info {
			break
		}
		if bi == 14 {
			t.Fatal("no bitrate reaches into the metadata frame")
		}
	}
	got := decodeFrom(t, damaged, 0)
	n := len(alone)
	if len(got) != 2*n {
		t.Fatalf("a read delivered %d samples, want both streams' %d", len(got), 2*n)
	}
	// The damaged frame is the first stream's last, which keeps 1152 less its
	// 1037-sample end trim; the second stream keeps 47 of its first frame.
	const tail, head = 1152 - 1037, 1152 - 1105
	if !slices.Equal(got[:n-tail], alone[:n-tail]) {
		t.Error("the first stream's samples are not what it decodes to alone")
	}
	if !slices.Equal(got[n+head:], alone[head:]) {
		t.Error("the second stream is not what it decodes to alone from its second frame on")
	}
	// The bytes stepped past are reported, and so is the second stream's
	// metadata frame they hid, which the joined count holds, though it held
	// no audio: nothing is truncated.
	d, err := mpaOpen(damaged, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Walk(context.Background()); err != nil || len(findings(d.Warnings(), container.Damage)) != 2 || d.TruncatedSamples(0) != 0 {
		t.Errorf("a walk = %v, damage %v, %d samples truncated; want the bytes stepped past and the count, none truncated",
			err, findings(d.Warnings(), container.Damage), d.TruncatedSamples(0))
	}
}

// TestAByteCountInsideAFrameJoinsNothing: a byte count that ends on no frame
// is merely wrong, and the tag's frame count and trims bound the run as they
// do with a right one.
func TestAByteCountInsideAFrameJoinsNothing(t *testing.T) {
	raw := slices.Clone(mp3Fixture(t, "sine-cbr128.mp3"))
	offs := frameOffsets(t, raw)
	setByteCount(t, raw, int(offs[9])+17)
	track, ws, err := walked(t, raw, true)
	if err != nil || track.Samples != 22050 || track.Padding != 1037 || len(ws) != 0 {
		t.Errorf("a strict walk = %v, %d samples, padding %d, findings %v; want the tag's own 22050", err, track.Samples, track.Padding, ws)
	}
	if n := decodeLength(t, raw); n != 22050 {
		t.Errorf("a decode delivered %d, want 22050", n)
	}
}

// TestTruncatedFinalFrameBehindTags: a last frame cut short ends at the tags
// behind it and is dropped, as it is with nothing behind it: the same
// samples on a read and behind a seek, the same length and findings from a
// walk, and the same refusal under Strict. Bounded by the end of the file
// the frame fit again and decoded the tags' bytes as audio.
func TestTruncatedFinalFrameBehindTags(t *testing.T) {
	for _, name := range []string{"sine-untagged.mp3", "sine-cbr128.mp3"} {
		raw := mp3Fixture(t, name)
		cut := raw[:len(raw)-100]
		want := decodeFrom(t, cut, 0)
		wantTrack, wantFindings, err := walked(t, cut, false)
		if err != nil {
			t.Fatal(err)
		}
		for tail, tags := range map[string][]byte{
			"id3v1":        id3v1Tag(),
			"apev2, id3v1": slices.Concat(apeTag(t), id3v1Tag()),
		} {
			t.Run(name+" "+tail, func(t *testing.T) {
				tagged := slices.Concat(cut, tags)
				if !slices.Equal(decodeFrom(t, tagged, 0), want) {
					t.Error("a read delivers other samples than the cut stream alone")
				}
				if from := int64(len(want)) - 3000; !slices.Equal(decodeFrom(t, tagged, from), want[from:]) {
					t.Error("a read behind a seek delivers other samples than the cut stream alone")
				}
				track, ws, err := walked(t, tagged, false)
				if err != nil {
					t.Fatal(err)
				}
				if track.Samples != wantTrack.Samples || !track.SamplesExact || !slices.Equal(ws, wantFindings) {
					t.Errorf("a walk settled %d samples with %v, want %d with %v", track.Samples, ws, wantTrack.Samples, wantFindings)
				}
				if _, _, err := walked(t, tagged, true); !errors.Is(err, waxerr.ErrMalformedInput) {
					t.Errorf("a strict walk = %v, want the cut frame refused", err)
				}
				if err := readToEnd(t, tagged, true); !errors.Is(err, waxerr.ErrMalformedInput) {
					t.Errorf("a strict read = %v, want the cut frame refused", err)
				}
			})
		}
	}
}

// TestAJoinedRunCutShortSettlesWhatItDelivers: a run of two counted files cut
// anywhere past the first, its last frame the second's metadata frame or a
// frame cut short, settles to the samples a read delivers, and what it counts
// truncated is what the head stated past that. A cut that leaves the second
// file's metadata frame and none of its audio delivers the first file alone.
func TestAJoinedRunCutShortSettlesWhatItDelivers(t *testing.T) {
	raw := mp3Fixture(t, "sine-vbr.mp3")
	joined := slices.Concat(raw, raw)
	offs := frameOffsets(t, raw)
	info := int(offs[1])
	// One byte short of the end of the second file's first audio frame,
	// which leaves its count room to stand.
	inFirst := len(raw) + int(offs[2]) - 1
	const alone = 22050
	for cut := len(raw); cut <= len(joined); cut++ {
		if cut > len(raw)+3*info && cut%29 != 0 && cut != len(joined) && cut != inFirst {
			continue
		}
		data := joined[:cut]
		d, err := mpaOpen(data, false)
		if err != nil {
			t.Fatal(err)
		}
		stated := d.Tracks()[0].Samples
		if err := d.Walk(t.Context()); err != nil {
			t.Fatal(err)
		}
		tr := d.Tracks()[0]
		got := decodeLength(t, data)
		if tr.Samples != got {
			t.Fatalf("cut at %d: a walk settled %d samples, a read delivers %d", cut, tr.Samples, got)
		}
		if n := d.TruncatedSamples(0); n != 0 && n != stated-got {
			t.Fatalf("cut at %d: %d samples counted truncated, want the %d the head stated past the %d delivered", cut, n, stated-got, got)
		}
		if cut == inFirst && (stated != 2*alone || got != alone || d.TruncatedSamples(0) != alone) {
			t.Errorf("cut inside the second file's first frame: %d stated, %d delivered, %d truncated; want %d, %d and %d",
				stated, got, d.TruncatedSamples(0), 2*alone, alone, alone)
		}
	}
}

// TestATrailingTagHoldsFramesOrEndsTheRun: a tag that runs to the end of the
// file with frames past its own, running to its end, holds a stream joined
// there, which plays behind the file in front, trimmed as that file plays
// alone; frames inside a frame of such a tag are the tag's, and the run ends
// at it. Neither is damage, and a tag whose size claims frames behind its
// own, between two runs, ends where its frames do.
func TestATrailingTagHoldsFramesOrEndsTheRun(t *testing.T) {
	cbr, raw := mp3Fixture(t, "sine-cbr128.mp3"), mp3Fixture(t, "sine-untagged.mp3")
	offs := frameOffsets(t, raw)
	raw20 := raw[:offs[20]]
	priv := slices.Concat([]byte("PRIV"), []byte{0, 0, byte((len(raw20) + 2) >> 8), byte(len(raw20) + 2), 0, 0, 'x', 0}, raw20)
	frames := int64(len(offs))
	const alone = 22050
	for _, tc := range []struct {
		name   string
		raw    []byte
		want   int64
		notes  int
		prefix []byte // what the read opens with
	}{
		{"frames past its frames, behind a counted file", slices.Concat(cbr, titleTag(raw20, 0)), alone + 20*1152, 1, cbr},
		{"frames past its frames, behind frames", slices.Concat(raw, titleTag(raw20, 0)), (frames + 20) * 1152, 1, raw},
		{"frames inside a frame of it", slices.Concat(raw, titleTag(priv, 0)), frames * 1152, 0, raw},
		{"a tag between that claims three frames", slices.Concat(raw, titleTag(nil, int(offs[3])), raw), 2 * frames * 1152, 1, raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			track, ws, err := walked(t, tc.raw, true)
			if err != nil || track.Samples != tc.want || len(findings(ws, container.Note)) != tc.notes || len(findings(ws, container.Damage)) != 0 {
				t.Fatalf("a strict walk = %v, %d samples, findings %v; want %d and %d notes", err, track.Samples, ws, tc.want, tc.notes)
			}
			got := decodeFrom(t, tc.raw, 0)
			if int64(len(got)) != tc.want {
				t.Fatalf("a read delivered %d samples, want %d", len(got), tc.want)
			}
			if first := decodeFrom(t, tc.prefix, 0); !slices.Equal(got[:len(first)], first) {
				t.Error("the run in front is not what it decodes to alone")
			}
			if from := tc.want - 3000; !slices.Equal(decodeFrom(t, tc.raw, from), got[from:]) {
				t.Error("a read behind a seek differs from the read from the start")
			}
		})
	}
}

// TestJoinedMP3sAreListed: each file joined in is listed by its first sample, its
// length and its bytes, tags and all, as far as a read or the walk has met it. A
// list handed out stays as it was while the walk goes on.
func TestJoinedMP3sAreListed(t *testing.T) {
	file, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	const samples = 22050 // of file, its encoder's delay and padding off
	chapter := slices.Concat(titleTag(nil, 0), file)
	raw, part := bytes.Repeat(chapter, 3), int64(len(chapter))
	for _, base := range []int64{0, 7} {
		d, err := mpa.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Base: base})
		if err != nil {
			t.Fatal(err)
		}
		if got := d.JoinedStreams(); got != nil {
			t.Errorf("base %d: %+v listed before a joint is met", base, got)
		}
		var pkt container.Packet
		for d.JoinedStreams() == nil {
			if err := d.ReadPacket(&pkt); err != nil {
				t.Fatal(err)
			}
		}
		met := d.JoinedStreams()
		want := []container.JoinedStream{
			{Samples: samples, End: base + part},
			{Start: samples, Samples: -1, Offset: base + part, End: -1, Unread: true},
		}
		if !slices.Equal(met, want) {
			t.Errorf("base %d: a read past the first joint lists %+v, want %+v", base, met, want)
		}
		if err := d.Walk(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(met, want) {
			t.Errorf("base %d: the walk changed the list handed out in front of it to %+v", base, met)
		}
		want[1].Samples, want[1].End = samples, base+2*part
		want = append(want, container.JoinedStream{Start: 2 * samples, Samples: samples, Offset: base + 2*part, End: base + 3*part, Unread: true})
		if got := d.JoinedStreams(); !slices.Equal(got, want) {
			t.Errorf("base %d: the walk lists %+v, want %+v", base, got, want)
		}
		if allocs := testing.AllocsPerRun(10, func() { d.JoinedStreams() }); allocs != 0 {
			t.Errorf("base %d: a second look at the list allocates %v times", base, allocs)
		}
	}
}
