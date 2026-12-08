package oracletest

// The length waxlabel reports for a raw stream against the one WaxFlow's own
// demuxer counts. On a mapper-wired route both readers speak for one file,
// and a consumer that takes its duration from the tag library and its
// samples from the engine sees the difference as a gap or a cut. waxlabel
// v1.11.0 trims the delay and padding a LAME or Info header states, with a
// frame count or without, counts the frames of an MP3 with no such header,
// of one bitrate or several, and only the whole frames of one cut short, and
// measures files joined end to end as the sum of each stream alone, which is
// what the engine delivers; the rows are the raw shapes where the two have to
// count alike, tagged, cut short and joined ones among them. Where they do
// not, the row names the distance and its cause and fails when either side
// moves it.

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
)

// repoFile reads a committed fixture by its path from the repository root.
func repoFile(t *testing.T, path ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{".."}, path...)...))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// mp3Frames returns where each frame of an MP3 with no leading tag starts.
func mp3Frames(t *testing.T, raw []byte) []int {
	t.Helper()
	var offs []int
	for off := 0; off+mp3.HeaderLen <= len(raw); {
		h, err := mp3.ParseHeader(raw[off:])
		if err != nil || h.Size() == 0 || off+h.Size() > len(raw) {
			break
		}
		offs = append(offs, off)
		off += h.Size()
	}
	if len(offs) < 4 {
		t.Fatalf("found %d frames", len(offs))
	}
	return offs
}

// withoutCounts is raw, an MP3 that opens with a Xing or Info frame, with
// flags cleared from that frame and the fields they flag taken out, the
// frame's length kept.
func withoutCounts(t *testing.T, raw []byte, flags uint32) []byte {
	t.Helper()
	at := bytes.Index(raw[:200], []byte("Xing"))
	if at < 0 {
		at = bytes.Index(raw[:200], []byte("Info"))
	}
	if at < 0 {
		t.Fatal("no metadata frame")
	}
	have := binary.BigEndian.Uint32(raw[at+4:])
	size := mp3Frames(t, raw)[1]
	frame := bytes.Clone(raw[:size])
	binary.BigEndian.PutUint32(frame[at+4:], have&^flags)
	// The frame count comes first and the byte count behind it, each where
	// it is flagged.
	head, fields := frame[:at+8], frame[at+8:]
	var kept []byte
	for _, f := range []uint32{1, 2} {
		if have&f == 0 {
			continue
		}
		if flags&f == 0 {
			kept = append(kept, fields[:4]...)
		}
		fields = fields[4:]
	}
	cut := len(frame) - len(head) - len(kept) - len(fields)
	return slices.Concat(head, kept, fields, make([]byte, cut), raw[size:])
}

// titleTag is an ID3v2.3 tag holding a title frame and body behind it, its
// header declaring the frame, body and more bytes behind them.
func titleTag(body []byte, more int) []byte {
	frame := slices.Concat([]byte("TIT2\x00\x00\x00\x08\x00\x00\x00between"), body)
	n := len(frame) + more
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, frame)
}

// privFrame is an ID3v2.3 PRIV frame holding b.
func privFrame(b []byte) []byte {
	n := len(b) + 2
	return slices.Concat([]byte("PRIV"), []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n), 0, 0, 'x', 0}, b)
}

// wvBlocks returns where each block of a WavPack stream starts, and the
// stream's end.
func wvBlocks(t *testing.T, raw []byte) (offs []int, end int) {
	t.Helper()
	for end+wavpack.BlockHeaderLen <= len(raw) && wavpack.SyncOK(raw[end:]) {
		h, err := wavpack.ParseBlockHeader(raw[end:])
		if err != nil || end+int(h.Size) > len(raw) {
			break
		}
		offs = append(offs, end)
		end += int(h.Size)
	}
	if len(offs) < 3 {
		t.Fatalf("found %d blocks", len(offs))
	}
	return offs, end
}

func TestWaxlabelAgreesRawStreamLength(t *testing.T) {
	stereo := audio.Format{Rate: 44100, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	v1 := make([]byte, 128)
	copy(v1, "TAGtitle")
	// An APEv2 tag of one item, footer only: version 2000, the size of the
	// item and the footer, one item, no flags.
	ape := []byte("\x01\x00\x00\x00\x00\x00\x00\x00Title\x00t")
	ape = append(ape, "APETAGEX"...)
	for _, v := range []uint32{2000, uint32(len(ape) - 8 + 32), 1, 0, 0, 0} {
		ape = binary.LittleEndian.AppendUint32(ape, v)
	}

	vbr := repoFile(t, "testdata", "sine-vbr.mp3")
	adts := repoFile(t, "container", "adts", "testdata", "stereo.aac")
	var adtsFrames []int
	for off := 0; off+7 <= len(adts) && len(adtsFrames) < 4; off += int(adts[off+3]&3)<<11 | int(adts[off+4])<<3 | int(adts[off+5])>>5 {
		adtsFrames = append(adtsFrames, off)
	}
	wv := repoFile(t, "container", "wv", "testdata", "seek-mono.wv")
	blocks, wvEnd := wvBlocks(t, wv)
	// No stated total: the all-ones escape an encoder writing to a pipe
	// leaves in every block.
	noTotal := bytes.Clone(wv[:wvEnd])
	for _, off := range blocks {
		binary.LittleEndian.PutUint32(noTotal[off+12:], 0xFFFFFFFF)
	}
	var piped bytes.Buffer
	wav, _ := synthWAV(t, stereo, 30000)
	if _, err := waxflow.New().Transcode(context.Background(), container.BytesSource(wav), "", &piped, waxflow.TranscodeOptions{Format: "wavpack"}); err != nil {
		t.Fatal(err)
	}

	cbr := repoFile(t, "testdata", "sine-cbr128.mp3")
	free := repoFile(t, "testdata", "freeformat.mp3")
	mono := repoFile(t, "testdata", "sine-mono-cbr64.mp3")
	untagged := repoFile(t, "testdata", "sine-untagged.mp3")
	long := bytes.Repeat(untagged, 36) // about 300 KiB of frames with no header
	cut := untagged[:len(untagged)-100]
	vbrA := transcodeToBytes(t, stereo, 30000, waxflow.TranscodeOptions{Format: "mp3", VBR: true})
	// Frames of several bitrates with no header, which both readers walk.
	bare := vbr[mp3Frames(t, vbr)[1]:]
	bare20 := bare[:mp3Frames(t, bare)[20]]
	cbrFrames := mp3Frames(t, cbr)
	vbrB := transcodeToBytes(t, stereo, 44100, waxflow.TranscodeOptions{Format: "mp3", VBR: true})
	// A v2.4 tag whose TXXX frame's size reads 128 sync-safe and 256 plain,
	// both fitting, its data-length indicator stating the sync-safe one, the
	// size 3 frames over its frames: over a joined file's metadata frame.
	twoWays := slices.Concat([]byte("TXXX\x00\x00\x01\x00\x00\x01\x00\x00\x00\x7c\x00desc\x00"), make([]byte, 118),
		[]byte("TIT2\x00\x00\x00\x06\x00\x00\x00title"))
	declared := len(twoWays) + cbrFrames[3]
	twoWays = slices.Concat([]byte{'I', 'D', '3', 4, 0, 0}, []byte{byte(declared >> 21 & 0x7F), byte(declared >> 14 & 0x7F), byte(declared >> 7 & 0x7F), byte(declared & 0x7F)}, twoWays)

	for _, tc := range []struct {
		name, hint string
		raw        []byte
		// damaged marks a file Strict refuses: its count is a tolerant walk's.
		damaged bool
		// deficit is how far waxlabel's length is known to lie from the
		// demuxer's, waxlabel's less the demuxer's, and why. The row fails
		// when the distance moves either way, so a change on either side
		// says so here.
		deficit time.Duration
		why     string
	}{
		{"mp3, Info header, CBR", "mp3", repoFile(t, "testdata", "sine-cbr128.mp3"), false, 0, ""},
		{"mp3, Xing header, VBR", "mp3", vbr, false, 0, ""},
		{"mp3, Info header, 8 kHz MPEG-2.5", "mp3", repoFile(t, "testdata", "sine-8000-cbr16.mp3"), false, 0, ""},
		{"mp3, the engine's CBR", "mp3", transcodeToBytes(t, stereo, 30000, waxflow.TranscodeOptions{Format: "mp3"}), false, 0, ""},
		{"mp3, the engine's VBR", "mp3", transcodeToBytes(t, stereo, 30000, waxflow.TranscodeOptions{Format: "mp3", VBR: true}), false, 0, ""},
		// The Xing frame dropped: frames of several bitrates and no count.
		{"mp3, mixed bitrates, no header", "mp3", vbr[mp3Frames(t, vbr)[1]:], false, 0, ""},
		// Files joined end to end: each stream is trimmed by its own header,
		// its metadata frame no audio, so the run is the streams alone added
		// up, whichever of their paddings differ and whatever their bitrate.
		{"mp3, one VBR file joined to itself", "mp3", slices.Concat(vbr, vbr), false, 0, ""},
		{"mp3, two VBR files joined", "mp3", slices.Concat(vbrA, vbrB), false, 0, ""},
		{"mp3, two CBR files joined", "mp3", slices.Concat(cbr, cbr), false, 0, ""},
		// Frames joined onto a counted stream with no metadata frame of
		// their own: a stream with no trims behind one trimmed by its own.
		{"mp3, frames joined onto a counted stream", "mp3", slices.Concat(cbr, cbr[mp3Frames(t, cbr)[1]:]), false, 0, ""},
		// A file joined behind frames with no header: no byte count names
		// the join, and both walk the frames and find the joined file's
		// metadata frame, behind frames of its bitrate or of another, tags
		// between them or none: a cat of two rips, one with no header.
		{"mp3, VBR file joined onto frames with no header", "mp3", slices.Concat(untagged, vbr), false, 0, ""},
		{"mp3, CBR file joined onto frames with no header", "mp3", slices.Concat(untagged, cbr), false, 0, ""},
		{"mp3, CBR file joined onto tagged frames with no header", "mp3", slices.Concat(untagged, v1, titleTag(nil, 0), cbr), false, 0, ""},
		{"mp3, frames with no header joined behind a CBR file", "mp3", slices.Concat(cbr, untagged), false, 0, ""},
		{"mp3, two tagged runs of frames with no header", "mp3", slices.Concat(untagged, v1, untagged, v1), false, 0, ""},
		// Runs longer than the 64 KiB at each end that waxlabel once read of a
		// stream with no header, a file joined in the middle.
		{"mp3, CBR file joined between long runs of frames with no header", "mp3", slices.Concat(long, cbr, long), false, 0, ""},
		// Free-format files: frames whose headers state no bit rate, as long
		// as their headers stand apart (the witness counts are below).
		{"mp3, free format", "mp3", free, false, 0, ""},
		{"mp3, free format, MPEG-2", "mp3", repoFile(t, "testdata", "freeformat22.mp3"), false, 0, ""},
		{"mp3, free format, CRC", "mp3", repoFile(t, "testdata", "freeformat-crc.mp3"), false, 0, ""},
		{"mp3, free format without its Info frame", "mp3", free[653:], false, 0, ""},
		{"mp3, free format joined to itself", "mp3", slices.Concat(free, free), false, 0, ""},
		{"mp3, free format joined behind a CBR file", "mp3", slices.Concat(mono, free), false, 0, ""},
		{"mp3, CBR file joined behind free format", "mp3", slices.Concat(free, mono), false, 0, ""},
		// Deficits: a mono free-format file joined behind stereo frames, or
		// ahead of them. The engine plays one channel layout a track, so
		// frames of another are no frames of it, and the walk ends where they
		// begin as on damage; waxlabel counts both streams. Sized streams of
		// two layouts joined read so too.
		{"mp3, free format joined behind stereo frames", "mp3", slices.Concat(bare, free), true, 999999999 * time.Nanosecond,
			"the engine's track is one channel layout; waxlabel adds the mono stream"},
		{"mp3, stereo frames joined behind free format", "mp3", slices.Concat(free, bare), true, 548571428 * time.Nanosecond,
			"the engine's track is one channel layout; waxlabel adds the stereo frames"},
		// ID3 tags between joined files, the ID3v1 tag the first ends with
		// among them, and tags whose sizes claim frames behind their own:
		// such a tag ends where its frames do when the joined file's
		// metadata frame opens there, or frames run on from there to where
		// its size lands.
		{"mp3, an ID3v1 and an ID3v2 tag between joined files", "mp3", slices.Concat(cbr, v1, titleTag(nil, 0), cbr), false, 0, ""},
		{"mp3, a tag over a joined file's metadata frame", "mp3", slices.Concat(cbr, titleTag(nil, cbrFrames[3]), cbr), false, 0, ""},
		{"mp3, a tag over the whole of a joined file", "mp3", slices.Concat(cbr, titleTag(nil, len(cbr)), cbr), false, 0, ""},
		{"mp3, a tag claiming three frames between frames", "mp3", slices.Concat(bare, titleTag(nil, mp3Frames(t, bare)[3]), bare), false, 0, ""},
		// The deficit: a v2.4 tag whose two readings of its sizes end apart,
		// neither at its size. waxlabel settles the readings by the frames'
		// bytes (here a data-length indicator), ends the tag where the likelier
		// does and reads the joined file from its metadata frame; the engine
		// takes such a tag as long as it declares and resyncs inside the file.
		{"mp3, a v2.4 tag read two ways over a joined file's metadata frame", "mp3", slices.Concat(cbr, twoWays, cbr), false, 3673469 * time.Nanosecond,
			"waxlabel settles two readings of a v2.4 tag's sizes by its frames' bytes; the engine takes the tag as long as it declares"},
		// A tag that runs to the end of the file: frames past its own that
		// run to its end are a stream joined there, frames inside a frame of
		// it are the tag's.
		{"mp3, frames past a trailing tag's frames, behind a counted file", "mp3", slices.Concat(cbr, titleTag(bare20, 0)), false, 0, ""},
		{"mp3, frames past a trailing tag's frames", "mp3", slices.Concat(bare, titleTag(bare20, 0)), false, 0, ""},
		{"mp3, frames inside a trailing tag's frame", "mp3", slices.Concat(bare, titleTag(privFrame(bare20), 0)), false, 0, ""},
		// A metadata frame that states no frame count, or neither count:
		// its trims stand, and the frames are counted.
		{"mp3, header with no frame count", "mp3", withoutCounts(t, vbr, 1), false, 0, ""},
		{"mp3, header with neither count", "mp3", withoutCounts(t, vbr, 3), false, 0, ""},
		// A last frame cut short, no header: both count the whole frames, the
		// demuxer dropping one that is not whole, with tags behind it or
		// without.
		{"mp3, last frame cut", "mp3", cut, true, 0, ""},
		{"mp3, last frame cut, tagged", "mp3", slices.Concat(cut, v1), true, 0, ""},
		{"wavpack, the engine's to a pipe", "wv", piped.Bytes(), false, 0, ""},
		{"wavpack, total of all ones", "wv", noTotal, false, 0, ""},
		{"wavpack, no total, cut at a block", "wv", noTotal[:blocks[len(blocks)-2]], false, 0, ""},
		{"adts", "aac", adts, false, 0, ""},
		{"adts, tagged", "aac", slices.Concat(adts, ape, v1), false, 0, ""},
		{"adts, last frame cut, tagged", "aac", slices.Concat(adts[:len(adts)-30], v1), true, 0, ""},
		// Streams joined across tags, one whose size claims three frames
		// behind its own: the tags are noted, not damage.
		{"adts, tags between joined streams", "aac", slices.Concat(adts, v1, titleTag(nil, 0), adts), false, 0, ""},
		{"adts, a tag claiming three frames between joined streams", "aac", slices.Concat(adts, titleTag(nil, adtsFrames[3]), adts), false, 0, ""},
		{"musepack SV7", "mpc", repoFile(t, "container", "mpc", "testdata", "seek-sv7.mpc"), false, 0, ""},
		{"musepack SV8", "mpc", repoFile(t, "container", "mpc", "testdata", "seek.mpc"), false, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := waxlabelTrack(t, tc.raw)
			native := nativeLength(t, tc.raw, tc.hint, tc.damaged)
			want := time.Duration(math.Round(float64(native.Samples) / float64(native.Fmt.Rate) * float64(time.Second)))
			diff := tr.Duration - want
			if off := diff - tc.deficit; off < -time.Millisecond || off > time.Millisecond {
				t.Errorf("waxlabel reads %v (%d samples at %d Hz), the demuxer counts %d samples at %d Hz, %v: apart by %v, want %v within 1ms %s",
					tr.Duration, tr.TotalSamples, tr.SampleRate, native.Samples, native.Fmt.Rate, want, diff, tc.deficit, tc.why)
			}
		})
	}
}

// nativeLength is the default track as the engine's own demuxer measures it:
// a strict probe, which walks what a tolerant one defers, or for a damaged
// file a tolerant open and the same walk.
func nativeLength(t *testing.T, raw []byte, hint string, damaged bool) container.Track {
	t.Helper()
	if !damaged {
		info, err := format.Probe(t.Context(), container.BytesSource(raw), hint, &format.Options{Strict: true})
		if err != nil {
			t.Fatalf("a strict probe: %v", err)
		}
		return info.Default()
	}
	med, err := format.Open(container.BytesSource(raw), hint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if err := format.WalkMedia(t.Context(), med); err != nil {
		t.Fatal(err)
	}
	if len(med.Info().Warnings) == 0 {
		t.Fatal("the file reads clean: the row pins nothing")
	}
	return med.Info().Default()
}

// TestFreeFormatLengthsAreTheWitness: ffmpeg decodes no free-format frame
// ("Header missing"), so mpg123 1.32.5 is the witness of these files' lengths:
// the sample frames "mpg123 -q -s FILE" writes, measured once and kept here.
// Both readers state them. The files and their recipes are described where
// container/mpa's tests read them (free_test.go).
func TestFreeFormatLengthsAreTheWitness(t *testing.T) {
	for name, mpg123 := range map[string]int64{"freeformat.mp3": 44100, "freeformat22.mp3": 22050, "freeformat-crc.mp3": 44100} {
		raw := repoFile(t, "testdata", name)
		if native := nativeLength(t, raw, "mp3", false); native.Samples != mpg123 {
			t.Errorf("%s: the demuxer counts %d samples, mpg123 %d", name, native.Samples, mpg123)
		}
		if tr := waxlabelTrack(t, raw); int64(tr.TotalSamples) != mpg123 {
			t.Errorf("%s: waxlabel counts %d samples, mpg123 %d", name, tr.TotalSamples, mpg123)
		}
	}
}
