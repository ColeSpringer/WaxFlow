package mp4

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// The fixtures and their recipes are in endtrim_read_test.go, which reads
// them through format.

// TestShortLastSampleRidesOnThePacket: the track's final sample goes out as
// the whole frame it decodes to, carrying what lies past its stated duration
// as its Padding, and the track counts that trim as its end padding: at open
// where the sample table holds the last sample, and from Walk where a
// fragment does, until which the trims are unread. No other sample carries
// one, so the packet timeline is the stated one up to the last frame.
func TestShortLastSampleRidesOnThePacket(t *testing.T) {
	for _, tc := range []struct {
		name       string
		frame, pad int64
		fragmented bool
	}{
		{"frag-aac.m4a", 1024, 956, true},
		{"hybrid-aac.m4a", 1024, 956, true},
		{"frag-aac.ismv", 1024, 956, true},
		{"frag-mp3.mp4", 1152, 875, true},
		{"frag-opus.mp4", 960, 648, true},
		{"noelst-aac.m4a", 1024, 956, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := open(t, fixture(t, tc.name))
			opened := d.Tracks()[0]
			if opened.TrimsUnread != tc.fragmented {
				t.Errorf("at open TrimsUnread = %v, want %v", opened.TrimsUnread, tc.fragmented)
			}
			if !tc.fragmented && opened.Padding != tc.pad {
				t.Errorf("at open Padding = %d, want the last frame's %d", opened.Padding, tc.pad)
			}
			var pkt container.Packet
			var trims, raw int64
			for {
				err := d.ReadPacket(&pkt)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if pkt.Padding != 0 {
					trims++
				}
				raw = pkt.PTS + pkt.Dur
			}
			if pkt.Dur != tc.frame || pkt.Padding != tc.pad || trims != 1 {
				t.Fatalf("the last packet: Dur %d Padding %d, want %d and %d, and %d packets trimmed, want it alone",
					pkt.Dur, pkt.Padding, tc.frame, tc.pad, trims)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			tr := d.Tracks()[0]
			if tr.Padding != tc.pad || tr.TrimsUnread {
				t.Errorf("walked: Padding %d TrimsUnread %v, want %d and read", tr.Padding, tr.TrimsUnread, tc.pad)
			}
			if got := tr.Delay + tr.Samples + tr.Padding; got != raw {
				t.Errorf("walked: Delay+Samples+Padding = %d, the packets end at %d", got, raw)
			}
		})
	}
}

// TestFragmentTimelineIsTheTickSum: a fragment's samples are timed off the
// running tick sum, rescaled once, not off each duration rescaled on its own.
// An ismv times AAC frames in 10 MHz ticks, 232199 or 232200 apiece, and the
// per-sample floor counted the shorter ones as 1023 samples: every PTS after
// the first drifted, and the 45124-sample file measured 45104.
func TestFragmentTimelineIsTheTickSum(t *testing.T) {
	d := open(t, fixture(t, "frag-aac.ismv"))
	_, pts := readFrag(t, d)
	for i, p := range pts {
		if p != int64(i)*1024 {
			t.Fatalf("sample %d at %d, want %d", i, p, i*1024)
		}
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d.Tracks()[0].Samples; got != 45124 {
		t.Errorf("walked Samples = %d, want the tick sum's 45124", got)
	}
}

// TestEditListUnknownSegmentDuration: a segment_duration of all ones is the
// spec's "unknown", in an edit list as in a header. A fragmented movie used
// to take the 32-bit one as a length of 4294967295 samples, exact, and Strict
// then refused the intact file for falling short of it.
func TestEditListUnknownSegmentDuration(t *testing.T) {
	const npkt, preSkip = 4, 312
	track, pkts := opusTrackFor(preSkip, npkt*960-preSkip, npkt)
	init, media := segmentize(t, track, pkts, 2*960)
	at := indexBox(init, "elst")
	if at < 0 || be32(init[at:]) != 36 {
		t.Fatal("the init carries no one-entry version 1 edit list")
	}
	// Rewritten in place as version 0, which is 8 bytes shorter: one entry
	// of all-ones duration and the same media_time, the rest left as padding.
	elst := init[at+8:]
	elst[0] = 0
	binary.BigEndian.PutUint32(elst[8:], 0xFFFFFFFF)
	binary.BigEndian.PutUint32(elst[12:], preSkip)
	binary.BigEndian.PutUint32(elst[16:], 1<<16)
	clear(elst[20:28])
	raw := append(init, media...)

	d, err := openFrag(t, raw, true)
	if err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples != -1 || tr.SamplesExact || tr.Delay != preSkip {
		t.Fatalf("Samples %d exact %v Delay %d, want unknown and the edit's delay %d", tr.Samples, tr.SamplesExact, tr.Delay, preSkip)
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatalf("a strict walk of an intact file: %v", err)
	}
	if got := d.Tracks()[0].Samples; got != npkt*960-preSkip {
		t.Errorf("walked Samples = %d, want %d", got, npkt*960-preSkip)
	}
}

// TestCutFragmentEndsTheChain: a file cut inside a fragment's samples, or
// inside a moof, ends where the cut lands. The walk and the read keep the
// same samples and name the same Damage once; Strict refuses the read at the
// cut, and again on the read after it.
func TestCutFragmentEndsTheChain(t *testing.T) {
	whole := fixture(t, "frag300-aac.m4a")
	var moofs []int
	for off, size := 0, 0; off+8 <= len(whole); off += size {
		if size = int(be32(whole[off:])); size < 8 {
			t.Fatalf("a box of %d bytes at %d", size, off)
		}
		if string(whole[off+4:off+8]) == "moof" {
			moofs = append(moofs, off)
		}
	}
	if len(moofs) != 4 {
		t.Fatalf("%d moofs, want ffmpeg's three of 13 frames and one of 6", len(moofs))
	}
	for _, tc := range []struct {
		name string
		cut  int
		says string
		want int64 // frames kept
	}{
		{"inside the samples", len(whole) * 2 / 3, "runs past the end of the source, 2 of 13 samples kept", 28},
		{"inside a moof", moofs[1] + 50, "fragment chain ends at", 13},
		{"inside a box header", moofs[1] + 4, "fragment chain ends at", 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cut := whole[:tc.cut]
			d := open(t, cut)
			got, _ := readFrag(t, d)
			if int64(len(got)) != tc.want {
				t.Fatalf("the read kept %d samples, want %d", len(got), tc.want)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if s := d.Tracks()[0].Samples; s != tc.want*1024 {
				t.Errorf("the walk settled %d samples, the read kept %d frames", s, tc.want)
			}
			var named int
			for _, w := range d.Warnings() {
				if w.Kind == container.Damage {
					named++
					if !strings.Contains(w.Msg, tc.says) {
						t.Errorf("Damage %q, want one saying %q", w.Msg, tc.says)
					}
				}
			}
			if named != 1 {
				t.Errorf("%d Damage warnings, want the cut named once: %v", named, d.Warnings())
			}

			strict, err := NewDemuxer(container.BytesSource(cut), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			var pkt container.Packet
			for err == nil {
				err = strict.ReadPacket(&pkt)
			}
			if !errors.Is(err, waxerr.ErrMalformedInput) {
				t.Fatalf("a strict read of a cut file ended with %v, want malformed", err)
			}
			if again := strict.ReadPacket(&pkt); !errors.Is(again, waxerr.ErrMalformedInput) {
				t.Errorf("the read after a strict refusal = %v, want the same refusal", again)
			}
		})
	}
}

// TestEndTrimReadsOneHead: what the end trim costs. An Opus packet states its
// own length in its first bytes, so the walk reads the two of the last sample
// a fragment holds, and an open the two of a sample table's last; no other
// codec's trim reads any payload.
func TestEndTrimReadsOneHead(t *testing.T) {
	// payloadRead is how many bytes of the read spans lie inside an mdat's
	// payload, whose header may be the 16-byte largesize form.
	payloadRead := func(raw []byte, spans [][2]int64) (n int64) {
		for off := 0; off+16 <= len(raw); {
			size, hdr := int(be32(raw[off:])), 8
			if size == 1 {
				size, hdr = int(be64(raw[off+8:])), 16
			}
			if size < hdr || off+size > len(raw) {
				break
			}
			if string(raw[off+4:off+8]) == "mdat" {
				for _, s := range spans {
					n += max(min(s[1], int64(off+size))-max(s[0], int64(off+hdr)), 0)
				}
			}
			off += size
		}
		return n
	}
	for _, tc := range []struct {
		name string
		want int64
	}{
		{"frag-opus.mp4", 2},
		{"frag-aac.m4a", 0},
		{"frag-mp3.mp4", 0},
	} {
		t.Run("walk "+tc.name, func(t *testing.T) {
			raw := fixture(t, tc.name)
			src := &testutil.CountingSource{Src: container.BytesSource(raw), Log: true}
			d, err := NewDemuxer(src, nil)
			if err != nil {
				t.Fatal(err)
			}
			src.Reset()
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := payloadRead(raw, src.Spans); got != tc.want {
				t.Errorf("the walk read %d bytes of sample data, want %d", got, tc.want)
			}
		})
	}

	t.Run("open of a progressive opus table", func(t *testing.T) {
		const npkt, last = 8, 312
		track, pkts := opusTrackFor(0, -1, npkt)
		for i := range pkts {
			pkts[i].Data = []byte{0x08, byte(i), 0x5A} // SILK NB 20 ms: 960 samples
		}
		pkts[npkt-1].Dur = last
		raw := muxProgressive(t, track, pkts, codec.Trailer{Samples: (npkt-1)*960 + last})
		src := &testutil.CountingSource{Src: container.BytesSource(raw), Log: true}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payloadRead(raw, src.Spans); got != 2 {
			t.Errorf("the open read %d bytes of sample data, want the last packet's 2", got)
		}
		if tr := d.Tracks()[0]; tr.Padding != 960-last || tr.Samples != (npkt-1)*960+last {
			t.Errorf("Samples %d Padding %d, want %d and %d", tr.Samples, tr.Padding, (npkt-1)*960+last, 960-last)
		}
	})
}

// TestEndTrimByCodec: what a last sample decodes past its stated duration,
// codec by codec. A clock coarser than the samples states a duration to
// within a tick, and the trim leaves that tick standing.
func TestEndTrimByCodec(t *testing.T) {
	audioAt := func(rate int) audio.Format {
		return audio.Format{Rate: rate, Channels: 1, Layout: audio.DefaultLayout(1), Type: audio.Float, BitDepth: 32}
	}
	for _, tc := range []struct {
		name string
		t    track
		dur  int64
		head []byte
		want int64
	}{
		{"aac", track{codec: codec.AACLC, perAU: 1024, fmt: audioAt(44100), timescale: 44100}, 68, nil, 956},
		{"aac whole", track{codec: codec.AACLC, perAU: 1024, fmt: audioAt(44100), timescale: 44100}, 1024, nil, 0},
		{"he-aac on its core clock", track{codec: codec.HEAAC, perAU: 2048, fmt: audioAt(48000), timescale: 24000}, 1000, nil, 1046},
		{"aac on a 96 kHz clock", track{codec: codec.AACLC, perAU: 1024, fmt: audioAt(44100), timescale: 96000}, 68, nil, 956},
		{"aac on a 96 kHz clock, whole", track{codec: codec.AACLC, perAU: 1024, fmt: audioAt(44100), timescale: 96000}, 1024, nil, 0},
		{"aac on a 10 MHz clock", track{codec: codec.AACLC, perAU: 1024, fmt: audioAt(44100), timescale: 10_000_000}, 68, nil, 956},
		{"mpeg-1 layer iii", track{codec: codec.MP3, fmt: audioAt(44100), timescale: 44100}, 277, nil, 875},
		{"mpeg-2 layer iii", track{codec: codec.MP3, fmt: audioAt(22050), timescale: 22050}, 100, nil, 476},
		{"opus 20 ms", track{codec: codec.Opus, fmt: audioAt(48000), timescale: 48000}, 312, []byte{0x08, 0}, 648},
		{"opus, no head", track{codec: codec.Opus, fmt: audioAt(48000), timescale: 48000}, 312, nil, 0},
		{"ima4 block", track{codec: codec.IMAADPCM, unitDur: 64, fmt: audioAt(44100), timescale: 44100}, 4, nil, 60},
		{"pcm", track{codec: codec.PCM, unitDur: 1, fmt: audioAt(44100), timescale: 44100}, 1, nil, 0},
		{"flac", track{codec: codec.FLAC, fmt: audioAt(44100), timescale: 44100}, 100, nil, 0},
	} {
		if got := endTrim(&tc.t, tc.dur, tc.head); got != tc.want {
			t.Errorf("%s: trim of a %d-sample last sample = %d, want %d", tc.name, tc.dur, got, tc.want)
		}
	}
}

// TestRescaledTableTrimsOnlyTheTail: a sample table on a clock that is not the
// sample rate floors each duration it rescales, and the last sample's must not
// read as a trim for that. Each cell restates noelst-aac.m4a's table on
// another clock, each sample's end rounded from its exact place as a writer
// rounds a running sum, once as ffmpeg wrote it (a last frame of 68 samples)
// and once with the last frame whole. A full frame of 2229 ticks at 96 kHz
// floored to 1023 samples and lost one of its own. A clock coarser than the
// samples is held only to never trimming audio.
func TestRescaledTableTrimsOnlyTheTail(t *testing.T) {
	src := fixture(t, "noelst-aac.m4a")
	const rate, frames, frame = 44100, 45, 1024
	for _, ts := range []int64{44100, 48000, 88200, 90000, 96000, 176400, 10_000_000, 22050, 11025, 8000, 1000, 600} {
		for _, last := range []int64{68, frame} {
			var ends []int64 // each sample's end in ticks
			for i := range int64(frames) {
				exact := i*frame + min(last, frame)
				if i < frames-1 {
					exact = (i + 1) * frame
				}
				ends = append(ends, (exact*ts+rate/2)/rate)
			}
			raw := retimeTable(t, src, ts, ends)
			d := open(t, raw)
			var pkt container.Packet
			for d.ReadPacket(&pkt) == nil {
			}
			trim := frame - last
			switch {
			case ts >= rate && pkt.Padding != trim:
				t.Errorf("%d Hz clock, last frame %d: trim %d, want %d", ts, last, pkt.Padding, trim)
			case pkt.Padding > trim:
				t.Errorf("%d Hz clock, last frame %d: trim %d cuts into the %d samples it holds", ts, last, pkt.Padding, last)
			case pkt.Padding < trim-2*((rate+ts-1)/ts):
				t.Errorf("%d Hz clock, last frame %d: trim %d leaves more than two ticks of the %d", ts, last, pkt.Padding, trim)
			}
		}
	}

	// A last frame of one tick on a clock between once and twice the rate,
	// placed where its two ends rescale to the same sample. The timeline gives
	// it one sample, so the trim leaves that one, not the whole frame.
	for _, ts := range []int64{48000, 50000, 88199} {
		var ends []int64
		for i := range int64(frames - 1) {
			ends = append(ends, ((i+1)*frame*ts+rate/2)/rate)
		}
		p := ends[len(ends)-1]
		for (p*rate+ts/2)/ts != ((p+1)*rate+ts/2)/ts {
			p++
		}
		ends[len(ends)-1] = p
		raw := retimeTable(t, src, ts, append(ends, p+1))
		d := open(t, raw)
		var pkt container.Packet
		for d.ReadPacket(&pkt) == nil {
		}
		if got := pkt.Dur - pkt.Padding; got != 1 || pkt.Padding != frame-1 {
			t.Errorf("%d Hz clock, a one-tick last frame: Dur %d Padding %d, want the one sample its timeline gives it", ts, pkt.Dur, pkt.Padding)
		}
	}
}

// retimeTable restates a progressive movie's one sound track on a media clock
// of ts ticks, each sample ending at ends: the mdhd timescale and the stts.
// The moov sits behind the mdat, so no chunk offset moves.
func retimeTable(t *testing.T, raw []byte, ts int64, ends []int64) []byte {
	t.Helper()
	if indexBox(raw, "mdat") > indexBox(raw, "moov") {
		t.Fatal("the moov is ahead of the mdat")
	}
	var runs [][]byte
	count, prev, at := uint32(0), int64(-1), int64(0)
	flush := func() {
		if count > 0 {
			runs = append(runs, u32(count), u32(uint32(prev)))
		}
	}
	for _, end := range ends {
		if delta := end - at; delta != prev {
			flush()
			count, prev = 0, delta
		}
		count++
		at = end
	}
	flush()
	stts := makeFullBox("stts", 0, 0, append([][]byte{u32(uint32(len(runs) / 2))}, runs...)...)
	out := replaceBox(raw, "stts", stts)
	mdhd := indexBox(out, "mdhd")
	if mdhd < 0 || out[mdhd+8] != 0 {
		t.Fatal("no version 0 mdhd")
	}
	// size(4) type(4) version and flags(4) creation(4) modification(4)
	binary.BigEndian.PutUint32(out[mdhd+20:], uint32(ts))
	return out
}

// failingAt is a source whose reads of n bytes at off fail with err.
type failingAt struct {
	container.Source
	off int64
	n   int
	err error
}

func (f failingAt) ReadAt(p []byte, off int64) (int, error) {
	if off == f.off && len(p) == f.n {
		return 0, f.err
	}
	return f.Source.ReadAt(p, off)
}

// TestTableTrimReadFailsTheOpen: an Opus table's last packet states its own
// length, so the open reads its head. A source that fails that read fails the
// open, where the open used to take the frame as whole and say nothing, and
// then probe and read disagreed. A source that ends short of its size there
// is the one failure the open lets by: the frame plays whole.
func TestTableTrimReadFailsTheOpen(t *testing.T) {
	const npkt, last = 8, 312
	track, pkts := opusTrackFor(0, -1, npkt)
	for i := range pkts {
		pkts[i].Data = []byte{0x08, byte(i), 0x5A} // SILK NB 20 ms: 960 samples
	}
	pkts[npkt-1].Dur = last
	raw := muxProgressive(t, track, pkts, codec.Trailer{Samples: (npkt-1)*960 + last})
	st := open(t, raw).sel.st
	off := st.offsets[st.total-1]

	boom := errors.New("the disk went away")
	_, err := NewDemuxer(failingAt{container.BytesSource(raw), off, 2, boom}, nil)
	if !errors.Is(err, boom) {
		t.Errorf("an open whose read of the last packet's head failed = %v, want that failure", err)
	}
	d, err := NewDemuxer(failingAt{container.BytesSource(raw), off, 2, io.EOF}, nil)
	if err != nil {
		t.Fatalf("an open whose source ended at the last packet's head: %v", err)
	}
	if p := d.Tracks()[0].Padding; p != 0 {
		t.Errorf("Padding %d over a head the source did not deliver, want the frame whole", p)
	}
}

// TestIndexBesideAnEditReadsOneMoof: what telling a sidx's two timelines
// apart costs the open. Beside an edit list's delay the open reads the first
// fragment's moof, once, and nothing past it. An Opus track with no edit
// reads it once too, for how its first sample is timed (opusLead).
func TestIndexBesideAnEditReadsOneMoof(t *testing.T) {
	for _, tc := range []struct {
		name, codec string
		rate        int
		flags       string
		moofs       int
	}{
		{"aac +dash+delay_moov", "aac", 44100, "+dash+delay_moov", 1},
		{"opus +dash", "libopus", 48000, "+dash", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f.mp4")
			testutil.FFmpegGenerateDuration(t, path, 1, tc.rate, 1, tc.codec, "-movflags", tc.flags)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			src := &testutil.CountingSource{Src: container.BytesSource(raw), Log: true}
			if _, err := NewDemuxer(src, nil); err != nil {
				t.Fatal(err)
			}
			var read, first int64
			for off, size := 0, 0; off+8 <= len(raw); off += size {
				if size = int(be32(raw[off:])); size < 8 {
					t.Fatalf("a box of %d bytes at %d", size, off)
				}
				if string(raw[off+4:off+8]) != "moof" {
					continue
				}
				if first == 0 {
					first = int64(size - 8)
				}
				for _, s := range src.Spans {
					read += max(min(s[1], int64(off+size))-max(s[0], int64(off+8)), 0)
				}
			}
			if want := int64(tc.moofs) * first; read != want {
				t.Errorf("the open read %d bytes of moof payload, want %d", read, want)
			}
		})
	}
}
