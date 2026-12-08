package mpc_test

import (
	"context"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/apev2"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/waxerr"
)

// TestSV7HeaderFields parses a hand-built header, every field with a value
// that would show a swapped or shifted read.
func TestSV7HeaderFields(t *testing.T) {
	h := sv7Header{frames: 3, ms: true, maxBand: 27, profile: 10, freq: 1, gapless: true, last: 700,
		encVersion: 116, pns: true, titleGain: 0, titlePeak: 0}
	frames := []sv7Frame{randomFrame(1, 300), randomFrame(2, 517), randomFrame(3, 33)}
	decay := randomFrame(4, 100)
	raw := buildSV7(h, frames, 700, &decay)
	d := open(t, raw, true)
	track := d.Tracks()[0]
	cfg, err := musepack.ParseConfig(track.CodecConfig)
	if err != nil {
		t.Fatal(err)
	}
	want := musepack.Config{StreamVersion: 7, Rate: 48000, Channels: 2, MaxBand: 27, MS: true, PNS: 1, TrueGapless: true, LastFrameSamples: 700}
	if cfg != want {
		t.Errorf("config %+v, want %+v", cfg, want)
	}
	if track.Codec != codec.Musepack || track.Delay != musepack.SynthDelay || !track.SamplesExact {
		t.Errorf("track %+v", track)
	}
	if want := int64(2*musepack.FrameLength + 700); track.Samples != want {
		t.Errorf("Samples = %d, want %d", track.Samples, want)
	}
	if d.TotalForTest() != 4 {
		t.Errorf("delivers %d packets, want 3 frames plus the decay frame", d.TotalForTest())
	}
	if len(d.Warnings()) != 0 {
		t.Errorf("warnings on a clean stream: %v", d.Warnings())
	}
}

// TestSV7Realignment pins the packet payloads: each is the frame's bits
// realigned to a byte boundary, pad bits zero, the header stating the length,
// and the same bits the stream carried.
func TestSV7Realignment(t *testing.T) {
	h := sv7Header{frames: 4, maxBand: 20, freq: 0, gapless: true, last: 480}
	frames := []sv7Frame{randomFrame(11, 8), randomFrame(12, 4091), randomFrame(13, 9), randomFrame(14, 2999)}
	raw := buildSV7(h, frames, 480, nil)
	d := open(t, raw, true)
	cfg, _ := musepack.ParseConfig(d.Tracks()[0].CodecConfig)
	pkts := readAll(t, d)
	if len(pkts) != len(frames) {
		t.Fatalf("%d packets for %d frames", len(pkts), len(frames))
	}
	for i, p := range pkts {
		hd, state, payload, err := musepack.ParsePacketHeader(p.Data, cfg)
		if err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		if hd.Frames != 1 || hd.BitLen != frames[i].n || state != nil {
			t.Errorf("packet %d header %+v, want one frame of %d bits and no state", i, hd, frames[i].n)
		}
		if len(payload) != (frames[i].n+7)/8 {
			t.Errorf("packet %d payload is %d bytes for %d bits", i, len(payload), frames[i].n)
		}
		for b := 0; b < len(payload)*8; b++ {
			want := uint64(0)
			if b < frames[i].n {
				want = bitAt(frames[i].bits, b)
			}
			if got := bitAt(payload, b); got != want {
				t.Fatalf("packet %d bit %d = %d, want %d", i, b, got, want)
			}
		}
		if p.PTS != int64(i)*musepack.FrameLength || p.Dur != musepack.FrameLength || p.Sync != (i == 0) {
			t.Errorf("packet %d PTS %d Dur %d Sync %v", i, p.PTS, p.Dur, p.Sync)
		}
	}
}

// TestSV7TailRegimes pins the decay-frame rule and the length that follows
// from it: the frame past the header's count exists exactly when the last
// frame's sample count exceeds what the synthesis delay leaves in the frame
// before it, and the stream's own count wins over the header's, as the
// reference plays it. A header count of 1152 against another in the stream
// is mppenc's stdout output, no damage, so Strict takes it; any other
// difference is damage.
func TestSV7TailRegimes(t *testing.T) {
	frames := []sv7Frame{randomFrame(1, 200), randomFrame(2, 300), randomFrame(3, 250)}
	decay := randomFrame(4, 120)
	cases := []struct {
		name        string
		gapless     bool
		headerLast  int
		tail        int
		decay       bool
		wantSamples int64
		wantTotal   int64
		warn        string
		note        bool // the warning is a note, which Strict takes
	}{
		{"short tail, no decay frame", true, 480, 480, false, 2*1152 + 480, 3, "", false},
		{"exactly the threshold", true, 671, 671, false, 2*1152 + 671, 3, "", false},
		{"long tail with its decay frame", true, 700, 700, true, 2*1152 + 700, 4, "", false},
		{"full last frame written as zero", true, 0, 0, true, 3 * 1152, 4, "", false},
		{"stream and header disagree", true, 500, 700, true, 2*1152 + 700, 4, "the header says the last frame holds 500 samples, the stream says 700", false},
		{"header whole, stream short", true, 1152, 700, true, 2*1152 + 700, 4, "the header says the last frame holds 1152 samples, the stream says 700", true},
		{"header whole, stream whole", true, 1152, 0, true, 3 * 1152, 4, "", false},
		{"header short, stream whole", true, 700, 1152, true, 3 * 1152, 4, "the header says the last frame holds 700 samples, the stream says 1152", false},
		{"header 0, stream short", true, 0, 416, false, 2*1152 + 416, 3, "the header says the last frame holds 0 samples, a whole frame, the stream says 416", false},
		{"decay frame missing", true, 700, 700, false, 3*1152 - 481, 3, "need a decay frame the stream does not hold", false},
		{"not gapless", false, 700, 700, false, 3*1152 - 481, 3, "", false},
		{"tail past a frame", true, 480, 1500, false, 2*1152 + 480, 3, "more than a frame holds", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := sv7Header{frames: 3, maxBand: 20, gapless: c.gapless, last: c.headerLast}
			var dec *sv7Frame
			if c.decay {
				dec = &decay
			}
			raw := buildSV7(h, frames, c.tail, dec)
			d := open(t, raw, false)
			if got := d.Tracks()[0].Samples; got != c.wantSamples {
				t.Errorf("Samples = %d, want %d", got, c.wantSamples)
			}
			if got := d.TotalForTest(); got != c.wantTotal {
				t.Errorf("delivers %d packets, want %d", got, c.wantTotal)
			}
			pkts := readAll(t, d)
			if int64(len(pkts)) != c.wantTotal {
				t.Errorf("read %d packets, want %d", len(pkts), c.wantTotal)
			}
			warnings := d.Warnings()
			switch {
			case c.warn == "" && len(warnings) != 0:
				t.Errorf("unexpected warnings: %v", warnings)
			case c.warn != "" && !hasWarning(warnings, c.warn):
				t.Errorf("warnings %v lack %q", warnings, c.warn)
			}
			if c.warn != "" {
				_, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
				switch {
				case c.note && err != nil:
					t.Errorf("strict mode refused a stream that only noted: %v", err)
				case !c.note && err == nil:
					t.Error("strict mode accepted a stream that warned")
				}
			}
		})
	}
}

func hasWarning(ws []container.Warning, sub string) bool {
	for _, w := range ws {
		if strings.Contains(w.Msg, sub) {
			return true
		}
	}
	return false
}

// TestSV8Packets parses a hand-built packet stream: SH, RG, EI, SO pointing at
// an ST, audio blocks, chapters, SE. The frame total follows from the count
// the way the reference decodes, and the last block's frame count lands in
// its packet header.
func TestSV8Packets(t *testing.T) {
	const count, silence = 3000, 100
	h := sv8Header{count: count, silence: silence, freq: 2, maxBand: 25, channels: 1, ms: false, blockPwr: 2}
	// 3000+481 samples need 4 frames; with 4 frames per block that is one
	// block. Two blocks are written: the second is tolerated and unread.
	stream := buildSV8(
		sv8Packet("SH", shPayload(h)),
		sv8Packet("RG", rgPayload(1, 17000, 21000, 18000, 22000)),
		sv8Packet("EI", eiPayload(80, true, 1, 30, 1)),
		sv8Packet("XX", []byte{1, 2, 3}), // an unknown key is skipped by size
		sv8Packet("AP", apBlock(50)),
		sv8Packet("AP", apBlock(60)),
		sv8Packet("SE", nil),
	)
	d := open(t, stream, true)
	track := d.Tracks()[0]
	cfg, err := musepack.ParseConfig(track.CodecConfig)
	if err != nil {
		t.Fatal(err)
	}
	want := musepack.Config{StreamVersion: 8, Rate: 37800, Channels: 1, MaxBand: 25, BlockPwr: 2, PNS: 1, TrueGapless: true}
	if cfg != want {
		t.Errorf("config %+v, want %+v", cfg, want)
	}
	if track.Samples != count-silence || track.Delay != musepack.SynthDelay+silence || !track.SamplesExact {
		t.Errorf("track Samples %d Delay %d exact %v", track.Samples, track.Delay, track.SamplesExact)
	}
	pkts := readAll(t, d)
	if len(pkts) != 1 {
		t.Fatalf("%d packets, want 1", len(pkts))
	}
	hd, _, payload, err := musepack.ParsePacketHeader(pkts[0].Data, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if hd.Frames != framesFor(count) || hd.BitLen != 0 || string(payload) != string(apBlock(50)) {
		t.Errorf("packet header %+v with %d payload bytes", hd, len(payload))
	}
	if !pkts[0].Sync || pkts[0].PTS != 0 || pkts[0].Dur != int64(hd.Frames)*musepack.FrameLength {
		t.Errorf("packet PTS %d Dur %d Sync %v", pkts[0].PTS, pkts[0].Dur, pkts[0].Sync)
	}
	tags := d.Tags()
	if got := tags["REPLAYGAIN_TRACK_GAIN"]; len(got) != 1 || got[0] != gainString(17000) {
		t.Errorf("REPLAYGAIN_TRACK_GAIN = %v, want %q", got, gainString(17000))
	}
	if got := tags["REPLAYGAIN_ALBUM_PEAK"]; len(got) != 1 || got[0] != peakString(22000) {
		t.Errorf("REPLAYGAIN_ALBUM_PEAK = %v, want %q", got, peakString(22000))
	}

	// Fewer blocks than the count needs: a warning, and the length shrinks to
	// what the blocks deliver.
	h2 := sv8Header{count: 20000, silence: 0, freq: 0, maxBand: 25, channels: 2, ms: true, blockPwr: 0}
	short := buildSV8(sv8Packet("SH", shPayload(h2)), sv8Packet("AP", apBlock(10)), sv8Packet("AP", apBlock(10)), sv8Packet("SE", nil))
	d = open(t, short, false)
	if got := d.Tracks()[0].Samples; got != 2*musepack.FrameLength-musepack.SynthDelay {
		t.Errorf("truncated stream Samples = %d, want %d", got, 2*musepack.FrameLength-musepack.SynthDelay)
	}
	if !hasWarning(d.Warnings(), "only 2 blocks are present") {
		t.Errorf("warnings %v", d.Warnings())
	}
	if got, want := container.TruncatedOf(d, 0), 20000-d.Tracks()[0].Samples; got != want {
		t.Errorf("%d samples truncated, want the %d the header declares past the blocks", got, want)
	}
	if _, err := mpc.NewDemuxer(container.BytesSource(short), &container.DemuxerOptions{Strict: true}); err == nil {
		t.Error("strict mode accepted a stream short of its declared blocks")
	}

	// An unknown length whose last block is not parsable (the payloads here
	// are arbitrary bytes): every block is read as a full one, the length is
	// what those frames deliver and is advisory, and the shape warns.
	h3 := sv8Header{count: 0, freq: 0, maxBand: 25, channels: 2, blockPwr: 2}
	unknown := buildSV8(sv8Packet("SH", shPayload(h3)), sv8Packet("AP", apBlock(10)), sv8Packet("AP", apBlock(10)), sv8Packet("SE", nil))
	d = open(t, unknown, false)
	if tr := d.Tracks()[0]; tr.Samples != 2*4*musepack.FrameLength-musepack.SynthDelay || tr.SamplesExact || d.TotalForTest() != 2 {
		t.Errorf("unknown-length track %+v delivering %d packets", tr, d.TotalForTest())
	}
	if !hasWarning(d.Warnings(), "does not parse") {
		t.Errorf("warnings %v", d.Warnings())
	}
	pkts = readAll(t, d)
	if hd, _, _, _ := musepack.ParsePacketHeader(pkts[1].Data, musepack.Config{StreamVersion: 8, Rate: 44100, Channels: 2, MaxBand: 25, BlockPwr: 2}); hd.Frames != 4 {
		t.Errorf("unknown-length blocks carry %d frames, want the full 4", hd.Frames)
	}
}

// TestUnknownLengthCountsTheLastBlock pins the unknown-length shape on real
// frames: a fixture's header rewritten to state no count derives its last
// block's frame count by parsing, delivers every frame less the synthesis
// delay as an exact length, and decodes exactly as the counted stream does.
func TestUnknownLengthCountsTheLastBlock(t *testing.T) {
	raw := codecFixture(t, "sv8-blocks.mpc")
	counted := open(t, raw, true)
	cfg, _ := musepack.ParseConfig(counted.Tracks()[0].CodecConfig)
	// Rewrite SH: the same fields with the count zeroed and the CRC redone.
	blk, ok := counted.SV8HeaderForTest(4)
	if !ok || blk.Key != "SH" {
		t.Fatal("no SH at offset 4")
	}
	sh := shPayload(sv8Header{count: 0, silence: 0, freq: 0, maxBand: cfg.MaxBand, channels: cfg.Channels, ms: cfg.MS, blockPwr: cfg.BlockPwr})
	rewritten := append([]byte("MPCK"), sv8Packet("SH", sh)...)
	rewritten = append(rewritten, raw[4+blk.HdrLen+int(blk.Payload):]...)
	d := open(t, rewritten, true)
	track := d.Tracks()[0]
	if !track.SamplesExact || d.TotalForTest() != counted.TotalForTest() {
		t.Fatalf("unknown-length track %+v delivering %d packets, the counted stream %d", track, d.TotalForTest(), counted.TotalForTest())
	}
	got := decodeAll(t, d)
	want := decodeAll(t, counted)
	if len(got) != len(want) {
		t.Fatalf("%d vs %d raw samples", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("sample %d differs", i)
		}
	}
	// Every frame less the delay: the counted stream's own frames end past
	// its count by the encoder's flush, and that is what an uncounted stream
	// delivers.
	if want := int64(len(got)/cfg.Channels) - musepack.SynthDelay; track.Samples != want {
		t.Errorf("Samples = %d, want %d", track.Samples, want)
	}
}

// gainString and peakString spell the replay gain tags the way the demuxer
// does from the storage form.
func gainString(gain uint16) string {
	return strconv.FormatFloat(64.82-float64(gain)/256, 'f', 2, 64) + " dB"
}

func peakString(peak uint16) string {
	return strconv.FormatFloat(math.Pow(10, float64(peak)/256/20)/32768, 'f', 6, 64)
}

// TestDemuxPackets pins PTS, duration and sync on the committed fixtures.
func TestDemuxPackets(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc", "seek-pns.mpc", "gapless-sv7.mpc"} {
		t.Run(name, func(t *testing.T) {
			d := open(t, fixture(t, name), true)
			track := d.Tracks()[0]
			cfg, _ := musepack.ParseConfig(track.CodecConfig)
			fpb := int64(cfg.FramesPerBlock())
			pkts := readAll(t, d)
			if len(pkts) < 3 {
				t.Fatalf("%d packets; the fixture is meant to have several", len(pkts))
			}
			var pts int64
			for i, p := range pkts {
				hd, _, _, err := musepack.ParsePacketHeader(p.Data, cfg)
				if err != nil {
					t.Fatalf("packet %d: %v", i, err)
				}
				if p.PTS != pts || p.Dur != int64(hd.Frames)*musepack.FrameLength {
					t.Errorf("packet %d PTS %d Dur %d, want PTS %d Dur %d", i, p.PTS, p.Dur, pts, int64(hd.Frames)*musepack.FrameLength)
				}
				if cfg.StreamVersion == 8 {
					// A block is an exact resume point when nothing draws from
					// the noise generator, or at the stream's start.
					if want := i == 0 || cfg.PNS == 0; p.Sync != want {
						t.Errorf("SV8 packet %d Sync %v, want %v (PNS %d)", i, p.Sync, want, cfg.PNS)
					}
					if i < len(pkts)-1 && int64(hd.Frames) != fpb {
						t.Errorf("SV8 packet %d carries %d frames, want a full block of %d", i, hd.Frames, fpb)
					}
				} else if p.Sync != (i == 0) {
					t.Errorf("SV7 packet %d Sync %v", i, p.Sync)
				}
				pts += p.Dur
			}
			if pts < track.Delay+track.Samples {
				t.Errorf("packets cover %d raw samples, the track needs %d", pts, track.Delay+track.Samples)
			}
			if cfg.StreamVersion == 8 {
				last, _, _, _ := musepack.ParsePacketHeader(pkts[len(pkts)-1].Data, cfg)
				if int64(last.Frames) >= fpb {
					t.Errorf("the last block is full (%d frames); the fixture is meant to end short", last.Frames)
				}
			}
		})
	}
}

// TestSeekLandsEarlyEnough pins the landing rule: at or before the frame that
// starts synthWarmup samples ahead of the target, never past the target, and
// a past-the-end target lands on the last packet.
func TestSeekLandsEarlyEnough(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc", "seek-pns.mpc"} {
		t.Run(name, func(t *testing.T) {
			d := open(t, fixture(t, name), true)
			track := d.Tracks()[0]
			raw := track.Delay + track.Samples
			for _, target := range []int64{0, 1, 511, 512, 513, 1152, 1663, 1664, 5000, 9999, raw / 2, raw - 1} {
				landed, err := d.SeekSample(context.Background(), 0, target)
				if err != nil {
					t.Fatalf("seek to %d: %v", target, err)
				}
				early := max(target-mpc.SynthWarmupForTest, 0)
				if landed > target || (landed > early && landed != 0) {
					t.Errorf("seek to %d landed at %d; want at or before %d", target, landed, early)
				}
				if landed%musepack.FrameLength != 0 {
					t.Errorf("seek to %d landed at %d, not a frame boundary", target, landed)
				}
				var pkt container.Packet
				if err := d.ReadPacket(&pkt); err != nil {
					t.Fatalf("read after seek to %d: %v", target, err)
				}
				if pkt.PTS != landed || !pkt.Sync {
					t.Errorf("seek to %d: first packet PTS %d Sync %v, landed %d", target, pkt.PTS, pkt.Sync, landed)
				}
			}
			landed, err := d.SeekSample(context.Background(), 0, raw+100000)
			if err != nil {
				t.Fatal(err)
			}
			var pkt container.Packet
			if err := d.ReadPacket(&pkt); err != nil {
				t.Fatalf("read after a past-the-end seek: %v", err)
			}
			if pkt.PTS != landed || pkt.PTS+pkt.Dur < raw {
				t.Errorf("past-the-end seek landed at %d on a packet %d..%d, raw end %d", landed, pkt.PTS, pkt.PTS+pkt.Dur, raw)
			}
			if err := d.ReadPacket(&pkt); err != io.EOF {
				t.Errorf("read past the last packet = %v, want io.EOF", err)
			}
		})
	}
}

// TestSeekDecodesTheRightSamples is the seek gate: a decode resumed at the
// landing, with a fresh decoder and the state the packet carries, is
// bit-identical to the linear decode from the landing on, once the synthesis
// history has refilled. Both noise-substitution fixtures are in the matrix, so
// the generator state the landing carries is what makes them pass; so are
// streams whose header holds mppenc's placeholder count, walked to their
// trailer, one past a quiet tail whose frames read as one.
func TestSeekDecodesTheRightSamples(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc", "seek-pns.mpc", "gapless-sv7.mpc", "stdout-pipe-1000-sv7.mpc", "quiet-tail-sv7.mpc"} {
		t.Run(name, func(t *testing.T) {
			raw := fixture(t, name)
			d := open(t, raw, true)
			track := d.Tracks()[0]
			cfg, _ := musepack.ParseConfig(track.CodecConfig)
			ch := cfg.Channels
			linear := decodeAll(t, d)
			end := track.Delay + track.Samples
			for _, target := range []int64{0, 600, 1700, 4000, end / 3, end / 2, end - 2000, end - 1} {
				landed, err := d.SeekSample(context.Background(), 0, target)
				if err != nil {
					t.Fatalf("seek to %d: %v", target, err)
				}
				got := decodeAll(t, d)
				ref := linear[int(landed)*ch:]
				if len(got) != len(ref) {
					t.Fatalf("seek to %d: resumed decode is %d samples, the linear tail %d", target, len(got), len(ref))
				}
				warm := min(mpc.SynthWarmupForTest*ch, len(got))
				for i := warm; i < len(got); i++ {
					if got[i] != ref[i] {
						t.Fatalf("seek to %d (landed %d): sample %d differs, %v vs %v", target, landed, i, got[i], ref[i])
					}
				}
				if target >= mpc.SynthWarmupForTest && landed > target-mpc.SynthWarmupForTest {
					t.Errorf("seek to %d landed at %d, inside the warm-up", target, landed)
				}
			}
		})
	}
}

// TestTags reads the APEv2 tag mppenc wrote and the ID3v1 the generator
// appended; both are peeled as trailers, neither draws a warning.
func TestTags(t *testing.T) {
	d := open(t, fixture(t, "tagged.mpc"), true)
	tags := d.Tags()
	for key, want := range map[string]string{
		"ARTIST": "Wax Test", "ALBUM": "Fixtures", "TITLE": "Tagged", "RECORDINGDATE": "2026", "TRACKNUMBER": "3",
	} {
		if got := tags[key]; len(got) != 1 || got[0] != want {
			t.Errorf("%s = %v, want %q", key, got, want)
		}
	}
	if len(d.Warnings()) != 0 {
		t.Errorf("warnings on a tagged fixture: %v", d.Warnings())
	}
	if got := d.Tracks()[0].Samples; got != 8000 {
		t.Errorf("Samples = %d, want 8000", got)
	}
	// The tag block must not be read as audio: every packet decodes.
	decodeAll(t, d)
}

// TestReplayGain pins the gain conversion from both header forms against the
// tag spellings: the SV7 header carries the gain in hundredths of a dB and the
// peak as a 16-bit sample value, the SV8 packet the storage form directly, and
// the tag surfaces both as replay gain dB and a linear peak. A tag that
// already carries the keys wins.
func TestReplayGain(t *testing.T) {
	// SV7: -6.50 dB and a peak of half scale.
	titleGain := int16(-650)
	h := sv7Header{frames: 1, maxBand: 20, gapless: true, last: 480, titleGain: uint16(titleGain), titlePeak: 16384,
		albumGain: 325, albumPeak: 32767}
	d := open(t, buildSV7(h, []sv7Frame{randomFrame(1, 40)}, 480, nil), true)
	tags := d.Tags()
	if got := tags["REPLAYGAIN_TRACK_GAIN"]; len(got) != 1 || got[0] != "-6.50 dB" {
		t.Errorf("SV7 REPLAYGAIN_TRACK_GAIN = %v, want -6.50 dB", got)
	}
	if got := tags["REPLAYGAIN_ALBUM_GAIN"]; len(got) != 1 || got[0] != "+3.25 dB" {
		t.Errorf("SV7 REPLAYGAIN_ALBUM_GAIN = %v, want +3.25 dB", got)
	}
	peak := func(key string) float64 {
		got := tags[key]
		if len(got) != 1 {
			t.Fatalf("%s = %v", key, got)
		}
		v, err := strconv.ParseFloat(got[0], 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if p := peak("REPLAYGAIN_TRACK_PEAK"); math.Abs(p-0.5) > 1e-3 {
		t.Errorf("SV7 track peak %v, want about 0.5", p)
	}
	if p := peak("REPLAYGAIN_ALBUM_PEAK"); math.Abs(p-1) > 1e-3 {
		t.Errorf("SV7 album peak %v, want about 1", p)
	}
	// SV8: version 1 read, any other version ignored.
	sh := sv8Header{count: 1000, freq: 0, maxBand: 20, channels: 2, blockPwr: 0}
	d = open(t, buildSV8(sv8Packet("SH", shPayload(sh)), sv8Packet("RG", rgPayload(1, 18258, 21578, 0, 0)), sv8Packet("AP", apBlock(8)), sv8Packet("AP", apBlock(8)), sv8Packet("SE", nil)), true)
	tags = d.Tags()
	if got := tags["REPLAYGAIN_TRACK_GAIN"]; len(got) != 1 || got[0] != "-6.50 dB" {
		t.Errorf("SV8 REPLAYGAIN_TRACK_GAIN = %v, want -6.50 dB", got)
	}
	if _, ok := tags["REPLAYGAIN_ALBUM_GAIN"]; ok {
		t.Error("a zero album gain surfaced as a tag")
	}
	d = open(t, buildSV8(sv8Packet("SH", shPayload(sh)), sv8Packet("RG", rgPayload(2, 18258, 21578, 0, 0)), sv8Packet("AP", apBlock(8)), sv8Packet("AP", apBlock(8)), sv8Packet("SE", nil)), true)
	if got := d.Tags(); got != nil {
		t.Errorf("an RG packet of version 2 produced tags %v; the reference ignores it", got)
	}
}

// TestChapters pins the chapter search the reference performs: the CT run
// right after the seek table an SO packet points at, or else the run ending at
// the end marker; a run interrupted by another packet is not seen.
func TestChapters(t *testing.T) {
	sh := sv8Header{count: 10 * 1152, freq: 0, maxBand: 20, channels: 2, blockPwr: 0}
	ct := func(sample uint64, title string) []byte { return sv8Packet("CT", ctPayload(sample, title)) }
	blocks := func(n int) [][]byte {
		var out [][]byte
		for i := range n {
			out = append(out, sv8Packet("AP", apBlock(8+i)))
		}
		return out
	}
	// Chapters before SE, after the last audio block: a title alone, the
	// three-item tag the editor writes with the title last (here under an
	// upper-case key), a chapter with no tag at all, and a record whose item
	// count stops short of the title, which the reference's reader leaves
	// unread and this one does too. A strict demuxer that opens has no
	// warnings by construction, so the tolerant open is the one that checks
	// the run drew none.
	tail := append(blocks(11),
		ct(0, "one"),
		sv8Packet("CT", ctPayloadTag(3000, ctTag([2]string{"Artist", "A"}, [2]string{"Track", "2/3"}, [2]string{"TITLE", "two"}))),
		sv8Packet("CT", ctPayloadTag(6000, nil)),
		sv8Packet("CT", ctPayloadTag(9000, countOf(1, ctTag([2]string{"Artist", "A"}, [2]string{"Title", "unread"})))),
		sv8Packet("SE", nil))
	raw := buildSV8(append([][]byte{sv8Packet("SH", shPayload(sh))}, tail...)...)
	d := open(t, raw, false)
	chapters := d.Chapters()
	if len(chapters) != 4 || chapters[0].Title != "one" || chapters[1].Title != "two" || chapters[2].Title != "" || chapters[3].Title != "" {
		t.Errorf("chapters %+v", chapters)
	}
	if len(chapters) == 4 && (chapters[1].Start.Seconds() < 0.068 || chapters[1].Start.Seconds() > 0.069) {
		t.Errorf("second chapter starts at %v, want 3000 samples", chapters[1].Start)
	}
	if w := d.Warnings(); len(w) != 0 {
		t.Errorf("warnings %v on a run the editor writes", w)
	}
	open(t, raw, true)
	// A tag that does not start with a header record is nothing the editor
	// writes: too short for one, bare items, a full tag with its preamble,
	// zero bytes. The chapter is listed untitled with a warning, the run goes
	// on, and strict mode refuses it.
	bare := ctTag([2]string{"Title", "bare items, long enough to pass for a record"})[24:]
	full, err := apev2.Build([]apev2.Tag{{Key: "TITLE", Value: "full"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tag := range map[string][]byte{"short": {1, 2, 3}, "bare items": bare, "preambled": full, "zeros": make([]byte, 40)} {
		malformed := append(blocks(11), sv8Packet("CT", ctPayloadTag(0, tag)), ct(3000, "after"), sv8Packet("SE", nil))
		raw := buildSV8(append([][]byte{sv8Packet("SH", shPayload(sh))}, malformed...)...)
		d = open(t, raw, false)
		if got := d.Chapters(); len(got) != 2 || got[0].Title != "" || got[1].Title != "after" {
			t.Errorf("%s: chapters %+v", name, got)
		}
		if w := d.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "header record") {
			t.Errorf("%s: warnings %v, want one about the header record", name, w)
		}
		if _, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil {
			t.Errorf("%s: strict mode accepted a chapter tag with no header record", name)
		}
	}
	// A run interrupted by an audio block is not the run before SE.
	mid := append([][]byte{sv8Packet("SH", shPayload(sh))}, blocks(5)...)
	mid = append(mid, ct(0, "lost"))
	mid = append(mid, blocks(6)...)
	mid = append(mid, sv8Packet("SE", nil))
	if got := open(t, buildSV8(mid...), true).Chapters(); len(got) != 0 {
		t.Errorf("a CT between audio blocks surfaced: %+v", got)
	}
	// SO pointing at an ST: the run after the ST is the one read, even with
	// audio blocks after it before SE.
	st := sv8Packet("ST", stPayload())
	head := [][]byte{sv8Packet("SH", shPayload(sh))}
	body := blocks(11)
	var bodyLen int
	for _, p := range body {
		bodyLen += len(p)
	}
	// The SO offset is from the SO packet's own start to the ST packet's, and
	// the packet's own length depends on the offset's width: iterate to the
	// fixed point.
	ptr := bodyLen
	for {
		so := sv8Packet("SO", varint(uint64(ptr)))
		if len(so)+bodyLen == ptr {
			break
		}
		ptr = len(so) + bodyLen
	}
	so := sv8Packet("SO", varint(uint64(ptr)))
	stream := buildSV8(append(append(append(head, so), body...), st, ct(1152, "after st"), sv8Packet("AP", apBlock(3)), sv8Packet("SE", nil))...)
	d = open(t, stream, false)
	chapters = d.Chapters()
	if len(chapters) != 1 || chapters[0].Title != "after st" {
		t.Errorf("chapters after the seek table: %+v", chapters)
	}
}

// TestChapterStartBounds: a start the sample arithmetic cannot hold is
// skipped with a warning (the header's own count bound), a start past the end
// of the stream is kept with a warning, as the editor writes it, and a run
// longer than the chapter cap is cut with a note rather than passed off as
// complete. Strict refuses the first two, which are lengths the file states
// impossibly; the chapter cap is this build's own, so strict reads through it.
func TestChapterStartBounds(t *testing.T) {
	sh := sv8Header{count: 10 * 1152, freq: 0, maxBand: 20, channels: 2, blockPwr: 0}
	stream := func(run ...[]byte) []byte {
		packets := [][]byte{sv8Packet("SH", shPayload(sh))}
		for i := range 11 {
			packets = append(packets, sv8Packet("AP", apBlock(8+i)))
		}
		return buildSV8(append(append(packets, run...), sv8Packet("SE", nil))...)
	}
	huge := stream(sv8Packet("CT", ctPayload(1<<41, "beyond")), sv8Packet("CT", ctPayload(0, "kept")))
	d := open(t, huge, false)
	if got := d.Chapters(); len(got) != 1 || got[0].Title != "kept" {
		t.Errorf("chapters with a start beyond the bound: %+v", got)
	}
	if w := d.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "bound") {
		t.Errorf("warnings %v, want one about the bound", w)
	}
	past := stream(sv8Packet("CT", ctPayload(0, "first")), sv8Packet("CT", ctPayload(20000, "past")))
	d = open(t, past, false)
	if got := d.Chapters(); len(got) != 2 || got[1].Title != "past" {
		t.Errorf("chapters with a start past the end: %+v", got)
	}
	if w := d.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "past the end") {
		t.Errorf("warnings %v, want one about the end of the stream", w)
	}
	var run [][]byte
	for i := 0; i <= 1024; i++ {
		run = append(run, sv8Packet("CT", ctPayloadTag(uint64(i), nil)))
	}
	d = open(t, stream(run...), false)
	if got := d.Chapters(); len(got) != 1024 {
		t.Errorf("%d chapters past the cap", len(got))
	}
	if w := d.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "1024") {
		t.Errorf("warnings %v, want one about the cap", w)
	}
	// A chapter start the file states impossibly is damage and strict refuses
	// it. The count cap is ours, not the format's, so a file with more
	// chapters than this build reads is not damaged for having them and
	// strict must accept it.
	for name, raw := range map[string][]byte{"beyond the bound": huge, "past the end": past} {
		if _, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil {
			t.Errorf("strict mode accepted a chapter %s", name)
		}
	}
	if _, err := mpc.NewDemuxer(container.BytesSource(stream(run...)), &container.DemuxerOptions{Strict: true}); err != nil {
		t.Errorf("strict mode refused a file with more chapters than this build reads: %v", err)
	}
	if w := d.Warnings(); len(w) != 1 || w[0].Kind != container.Note {
		t.Errorf("the cap remark is %v, want one Note", w)
	}
}

// TestChaptersStartOrder: the editor writes the run in its .ini's order, so a
// run can be unsorted; the chapters come back in start order, stable, so two
// sharing a start keep their file order. The API's span rule (a chapter ends
// where the next starts) and the mp4 chapter track need starts that advance,
// and the tag library sorts the same way.
func TestChaptersStartOrder(t *testing.T) {
	sh := sv8Header{count: 10 * 1152, freq: 0, maxBand: 20, channels: 2, blockPwr: 0}
	packets := [][]byte{sv8Packet("SH", shPayload(sh))}
	for i := range 11 {
		packets = append(packets, sv8Packet("AP", apBlock(8+i)))
	}
	packets = append(packets,
		sv8Packet("CT", ctPayload(6000, "third")),
		sv8Packet("CT", ctPayload(0, "first")),
		sv8Packet("CT", ctPayload(3000, "second a")),
		sv8Packet("CT", ctPayload(3000, "second b")),
		sv8Packet("SE", nil))
	var got []string
	for _, ch := range open(t, buildSV8(packets...), true).Chapters() {
		got = append(got, ch.Title)
	}
	if want := []string{"first", "second a", "second b", "third"}; !slices.Equal(got, want) {
		t.Errorf("chapters %q, want %q", got, want)
	}
}

// TestChaptersFixture reads the run the reference chapter editor wrote into
// chapters.mpc (docs/notes/musepack-chapters.md): the titles sit behind the
// APEv2 header record it writes without the preamble, one chapter carries
// three items with the title last, one has no tag at all.
func TestChaptersFixture(t *testing.T) {
	raw := fixture(t, "chapters.mpc")
	d := open(t, raw, false)
	want := []struct {
		title string
		start float64 // seconds; the .ini lists these out of order
	}{{"Intro", 0}, {"Middle", 8000.0 / 44100}, {"Coda", 16000.0 / 44100}, {"", 19000.0 / 44100}}
	got := d.Chapters()
	if len(got) != len(want) {
		t.Fatalf("chapters %+v, want %d", got, len(want))
	}
	for i, w := range want {
		if got[i].Title != w.title || math.Abs(got[i].Start.Seconds()-w.start) > 1e-6 || got[i].End != 0 {
			t.Errorf("chapter %d = %+v, want %q at %.4f s", i, got[i], w.title, w.start)
		}
	}
	if w := d.Warnings(); len(w) != 0 {
		t.Errorf("warnings %v", w)
	}
	open(t, raw, true)
}

// TestBeginningSilence pins the SV8 field only mpccut writes: the cut fixture
// starts on a block boundary and declares the remainder as beginning silence,
// so its delivered samples are the origin's from the cut point, bit for bit.
func TestBeginningSilence(t *testing.T) {
	cut := open(t, codecFixture(t, "sv8-cut.mpc"), true)
	origin := open(t, codecFixture(t, "sv8-blocks.mpc"), true)
	ct, ot := cut.Tracks()[0], origin.Tracks()[0]
	if ct.Delay <= musepack.SynthDelay {
		t.Fatalf("the cut fixture declares no beginning silence (Delay %d)", ct.Delay)
	}
	const from = 5000
	if ct.Samples != ot.Samples-from {
		t.Errorf("cut delivers %d samples, the origin's tail is %d", ct.Samples, ot.Samples-from)
	}
	ch := ct.Fmt.Channels
	got := decodeAll(t, cut)[int(ct.Delay)*ch : int(ct.Delay+ct.Samples)*ch]
	want := decodeAll(t, origin)[int(ot.Delay+from)*ch : int(ot.Delay+ot.Samples)*ch]
	if len(got) != len(want) {
		t.Fatalf("%d vs %d samples", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("sample %d: cut %v, origin %v", i, got[i], want[i])
		}
	}
}

// TestLeadingID3v2 rebases every position on a tag in front of the stream.
func TestLeadingID3v2(t *testing.T) {
	for _, name := range []string{"seek.mpc", "seek-sv7.mpc"} {
		raw := fixture(t, name)
		tag := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 1, 20}, make([]byte, 148)...)
		tagged := append(tag, raw...)
		plain := readAll(t, open(t, raw, true))
		shifted := readAll(t, open(t, tagged, true))
		if len(plain) != len(shifted) {
			t.Fatalf("%s: %d packets plain, %d behind a tag", name, len(plain), len(shifted))
		}
		for i := range plain {
			if string(plain[i].Data) != string(shifted[i].Data) || plain[i].PTS != shifted[i].PTS {
				t.Fatalf("%s: packet %d differs behind a leading tag", name, i)
			}
		}
	}
}

// id3Lead is n bytes that open with an ID3v2 header stating size bytes in all.
func id3Lead(size, n int) []byte {
	b := make([]byte, n)
	copy(b, "ID3\x04\x00\x00")
	body := size - 10
	b[6], b[7], b[8], b[9] = byte(body>>21)&0x7f, byte(body>>14)&0x7f, byte(body>>7)&0x7f, byte(body)&0x7f
	return b
}

// TestALeadingTagPastTheEndIsRefusedByName: a leading ID3v2 tag that states
// more bytes than the data holds, with no stream behind its frames and
// padding, is refused in words that say so. A tag that ends at the end of the
// data leaves a scan of what is left.
func TestALeadingTagPastTheEndIsRefusedByName(t *testing.T) {
	for _, tc := range []struct {
		name string
		file []byte
		want string
	}{
		{"past the end", id3Lead(5002, 100), "musepack: leading ID3v2 tag declares 5002 bytes, past the 100 the data holds"},
		{"a byte past the end", id3Lead(101, 100), "musepack: leading ID3v2 tag declares 101 bytes, past the 100 the data holds"},
		{"ends at the end", id3Lead(100, 100), "musepack: not a Musepack stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, strict := range []bool{false, true} {
				_, err := mpc.NewDemuxer(container.BytesSource(tc.file), &container.DemuxerOptions{Strict: strict})
				if err == nil {
					t.Fatalf("strict %v: accepted", strict)
				}
				if waxerr.CodeOf(err) != waxerr.CodeMalformedInput || err.Error() != tc.want {
					t.Errorf("strict %v: refused with %s %q, want %s %q", strict, waxerr.CodeOf(err), err, waxerr.CodeMalformedInput, tc.want)
				}
			}
		})
	}
}

// TestTruncatedTailIsReported pins the declared-length invariant: a stream cut
// short warns and fails strict mode, reports what it can deliver, and what
// the probe reports is what a read delivers. A cut that loses audio shrinks
// the length; a cut that only clips the SV8 end marker leaves it standing,
// since every block is still there.
func TestTruncatedTailIsReported(t *testing.T) {
	for _, name := range []string{"seek.mpc", "gapless-sv7.mpc", "seek-sv7.mpc"} {
		full := fixture(t, name)
		whole := open(t, full, true).Tracks()[0]
		for _, cut := range []int{len(full) - 1, len(full) * 3 / 4, len(full) / 2} {
			t.Run(name+"/"+strconv.Itoa(cut), func(t *testing.T) {
				raw := full[:cut]
				d, err := mpc.NewDemuxer(container.BytesSource(raw), nil)
				if err != nil {
					t.Fatalf("a truncated stream refused outright: %v", err)
				}
				track := d.Tracks()[0]
				if track.Samples > whole.Samples {
					t.Errorf("truncated to %d bytes and declares %d samples, more than the whole file's %d", cut, track.Samples, whole.Samples)
				}
				if cut <= len(full)*3/4 && track.Samples >= whole.Samples {
					t.Errorf("truncated to %d bytes and still declares %d samples (whole %d)", cut, track.Samples, whole.Samples)
				}
				if len(d.Warnings()) == 0 {
					t.Error("no warning on a truncated stream")
				}
				delivered := int64(len(decodeAll(t, d)) / track.Fmt.Channels)
				if delivered < track.Delay+track.Samples {
					t.Errorf("probe reports %d samples after %d of delay, the read delivers %d raw", track.Samples, track.Delay, delivered)
				}
				if _, err := mpc.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true}); err == nil {
					t.Error("strict mode accepted a truncated stream")
				}
			})
		}
	}
}

// TestRefusals pins every by-name refusal through the demuxer.
func TestRefusals(t *testing.T) {
	sh := sv8Header{count: 1000, freq: 0, maxBand: 20, channels: 2, blockPwr: 0}
	badCRC := shPayload(sh)
	badCRC[0] ^= 0xFF
	cases := map[string]struct {
		raw  []byte
		want string
		code waxerr.Code
	}{
		"SV4":            {append([]byte("MP+\x04"), make([]byte, 64)...), "Musepack SV4 is not supported", waxerr.CodeUnsupportedFormat},
		"SV6":            {append([]byte("MP+\x06"), make([]byte, 64)...), "Musepack SV6 is not supported", waxerr.CodeUnsupportedFormat},
		"three channels": {buildSV8(sv8Packet("SH", shPayload(sv8Header{count: 1000, maxBand: 20, channels: 3})), sv8Packet("AP", apBlock(4)), sv8Packet("SE", nil)), "3 channels", waxerr.CodeUnsupportedFormat},
		"bad SH CRC":     {buildSV8(sv8Packet("SH", badCRC), sv8Packet("AP", apBlock(4)), sv8Packet("SE", nil)), "CRC", waxerr.CodeMalformedInput},
		"reserved rate":  {buildSV8(sv8Packet("SH", shPayload(sv8Header{count: 1000, freq: 5, maxBand: 20, channels: 2})), sv8Packet("AP", apBlock(4)), sv8Packet("SE", nil)), "reserved", waxerr.CodeMalformedInput},
		"no SH":          {buildSV8(sv8Packet("RG", rgPayload(1, 0, 0, 0, 0)), sv8Packet("AP", apBlock(4)), sv8Packet("SE", nil)), "no stream header", waxerr.CodeMalformedInput},
		"SH version 7":   {buildSV8(sv8Packet("SH", func() []byte { p := shPayload(sh); p[4] = 7; return p }()), sv8Packet("AP", apBlock(4))), "", waxerr.CodeMalformedInput},
		"oversized varint": {append([]byte("MPCK"), append([]byte("SH"), []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01}...)...),
			"no whole packet", waxerr.CodeMalformedInput},
		"last frame past a frame": {buildSV7(sv7Header{frames: 1, maxBand: 20, gapless: true, last: 1200}, []sv7Frame{randomFrame(1, 40)}, 1200, nil), "more than a frame holds", waxerr.CodeMalformedInput},
		"max band 0":              {buildSV7(sv7Header{frames: 1, maxBand: 0, gapless: true, last: 480}, []sv7Frame{randomFrame(1, 40)}, 480, nil), "max band", waxerr.CodeMalformedInput},
		"junk":                    {[]byte("zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"), "not a Musepack stream", waxerr.CodeMalformedInput},
		"oversized SH packet":     {buildSV8(sv8Packet("SH", make([]byte, mpc.MaxHeaderPacketForTest+1))), "exceeds", waxerr.CodeMalformedInput},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := mpc.NewDemuxer(container.BytesSource(c.raw), nil)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.HasPrefix(err.Error(), "musepack: ") {
				t.Errorf("error %q lacks the container name", err)
			}
			if c.want != "" && !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not name %q", err, c.want)
			}
			// Per case: an SV this build does not read and a channel count
			// past its scope are unsupported; a bad CRC, a reserved rate
			// index and a truncated packet are damage.
			if got := waxerr.CodeOf(err); got != c.code {
				t.Errorf("code %v, want %v", got, c.code)
			}
		})
	}
}

// TestSubMinimumFrameEndsTheStream pins the fuzzer's finding: an SV7 length
// field below the two band-zero resolutions is damage, and the stream ends at
// the frame before it rather than emitting a packet no decoder could parse.
func TestSubMinimumFrameEndsTheStream(t *testing.T) {
	frames := []sv7Frame{randomFrame(1, 100), randomFrame(2, 0), randomFrame(3, 100)}
	raw := buildSV7(sv7Header{frames: 3, maxBand: 20, gapless: true, last: 480}, frames, 480, nil)
	d := open(t, raw, false)
	if d.TotalForTest() != 1 || !hasWarning(d.Warnings(), "no frame can hold") {
		t.Errorf("delivers %d packets with warnings %v", d.TotalForTest(), d.Warnings())
	}
	// Three frames declared, the last holding 480 samples; one delivered.
	const declared = 2*musepack.FrameLength + 480
	if got, want := container.TruncatedOf(d, 0), declared-d.Tracks()[0].Samples; got != want || want <= 0 {
		t.Errorf("%d samples truncated, want the %d the header declares past the frames", got, want)
	}
	cfg, _ := musepack.ParseConfig(d.Tracks()[0].CodecConfig)
	for _, p := range readAll(t, d) {
		if _, _, _, err := musepack.ParsePacketHeader(p.Data, cfg); err != nil {
			t.Errorf("emitted a packet the decoder cannot parse: %v", err)
		}
	}
}

// TestOversizedSeekTableIsSubsampledNotRefused pins the block table's
// retention: past the cap the table halves its density and keeps every
// entry at a multiple of its stride, as the reference does with its own.
func TestOversizedSeekTableIsSubsampledNotRefused(t *testing.T) {
	n := mpc.MaxSeekEntriesKeptForTest*2 + 5
	offsets := make([]int64, n)
	for i := range offsets {
		offsets[i] = int64(i) * 100
	}
	kept, stride := mpc.RetainForTest(offsets)
	if len(kept) > mpc.MaxSeekEntriesKeptForTest {
		t.Errorf("kept %d entries, the cap is %d", len(kept), mpc.MaxSeekEntriesKeptForTest)
	}
	if stride == 0 {
		t.Error("the stride never grew")
	}
	for i, off := range kept {
		if want := int64(i<<stride) * 100; off != want {
			t.Fatalf("entry %d is block %d, want block %d", i, off/100, i<<stride)
		}
	}
}

// TestEOFIsTheSentinel pins the read contract: the bare io.EOF, repeatedly.
func TestEOFIsTheSentinel(t *testing.T) {
	d := open(t, fixture(t, "gapless-sv7.mpc"), true)
	readAll(t, d)
	var pkt container.Packet
	for range 3 {
		if err := d.ReadPacket(&pkt); err != io.EOF {
			t.Fatalf("ReadPacket after the end = %v, want io.EOF", err)
		}
	}
}

// TestSTAgreesWithTheWalk cross-checks the seek table an encoder wrote against
// the block positions the walk found: every table entry names a block header
// at the table's spacing. Positions are never taken from the table, so this is
// what proves the table was read right (the Golomb sign rule included).
func TestSTAgreesWithTheWalk(t *testing.T) {
	check := func(t *testing.T, raw []byte) {
		d := open(t, raw, true)
		st, exp := d.SeekTableForTest()
		if len(st) < 2 {
			t.Skipf("the stream carries a seek table of %d entries", len(st))
		}
		blocks, err := d.BlockOffsetsForTest()
		if err != nil {
			t.Fatal(err)
		}
		every := 1 << exp
		for i, off := range st {
			b := i * every
			if b >= len(blocks) {
				break
			}
			if off != blocks[b] {
				t.Errorf("seek table entry %d says block %d is at %d, the walk found it at %d", i, b, off, blocks[b])
			}
		}
	}
	for _, name := range []string{"seek.mpc", "seek-pns.mpc"} {
		t.Run(name, func(t *testing.T) { check(t, fixture(t, name)) })
	}
	for _, name := range []string{"sv8-stereo.mpc", "sv8-frames0.mpc", "sv8-repack.mpc"} {
		t.Run(name, func(t *testing.T) { check(t, codecFixture(t, name)) })
	}
	t.Run("inside-mp8.mpc", func(t *testing.T) {
		raw, err := readVector(t, "musepack/inside-mp8.mpc")
		if err != nil {
			t.Skip(err)
		}
		check(t, raw)
	})
}
