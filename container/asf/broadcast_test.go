package asf_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/asf"
)

// pipeFixtures are ffmpeg writing WMA v1 and v2, mono and stereo, with tags
// and two chapters, to a pipe (testdata/MANIFEST.md has the recipe). It cannot
// seek back, so it sets the File Properties Object's Broadcast flag and leaves
// the play duration at the pre-roll, both packet counts at zero and the Data
// Object's size at its own 50 bytes.
var pipeFixtures = []string{
	"pipe-wmav1-mono.wma", "pipe-wmav1-stereo.wma", "pipe-wmav2-mono.wma", "pipe-wmav2-stereo.wma",
}

// pipeSamples is what each pipe fixture's seekable twin, the same command
// writing to a file, delivers: the packets are byte for byte the same. ffmpeg
// and Windows play 65536, a frame fewer, as on every ffmpeg file
// (docs/notes/wma-bitstream.md).
const pipeSamples = 67584

// TestABroadcastFileRunsToTheEndOfItsData: a file with the Broadcast flag
// set reads as a live capture. Its packets run to the end of the file and its
// length is unknown until a walk counts them, with a note rather than damage,
// so Strict reads it, chapters and tags included, and a decode and the walk
// agree with the seekable twin.
func TestABroadcastFileRunsToTheEndOfItsData(t *testing.T) {
	want := []container.Chapter{{Start: 0, Title: "One"}, {Start: 700 * time.Millisecond, Title: "Two"}}
	for _, name := range pipeFixtures {
		t.Run(name, func(t *testing.T) {
			raw := fixture(t, name)
			d, err := asf.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			notes := 0
			for _, w := range d.Warnings() {
				if w.Kind != container.Note || !strings.Contains(w.Msg, "Broadcast") {
					t.Errorf("finding %q, want only the Broadcast note", w.Msg)
				}
				notes++
			}
			if notes != 1 || d.DamageCount() != 0 {
				t.Errorf("%d notes and %d damage, want the one note", notes, d.DamageCount())
			}
			if tr := d.Tracks()[0]; tr.Samples != -1 || !tr.SamplesAdvisory || tr.SamplesExact {
				t.Errorf("before the walk: Samples %d advisory %v exact %v, want an unknown length",
					tr.Samples, tr.SamplesAdvisory, tr.SamplesExact)
			}
			if got := d.Chapters(); !slices.Equal(got, want) {
				t.Errorf("chapters = %+v, want %+v", got, want)
			}
			if got := d.Tags(); !slices.Equal(got["TITLE"], []string{"Pipe Title"}) || !slices.Equal(got["ARTIST"], []string{"Pipe Artist"}) {
				t.Errorf("tags = %v", got)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Samples != pipeSamples || !tr.SamplesExact {
				t.Errorf("after the walk: Samples %d exact %v, want %d exact", tr.Samples, tr.SamplesExact, pipeSamples)
			}
			if got := decodedLength(t, raw); got != pipeSamples {
				t.Errorf("a decode delivers %d samples, want the twin's %d", got, pipeSamples)
			}
		})
	}
}

// TestABroadcastSizeIsReadWhereItHoldsPackets: the Data Object's size is
// invalid under the flag, so only one that holds packets inside the file
// bounds them; one past the end is no damage either. A trusted size keeps a
// Simple Index behind the packets from being read as one.
func TestABroadcastSizeIsReadWhereItHoldsPackets(t *testing.T) {
	pipe := fixture(t, "pipe-wmav2-stereo.wma")
	start, packetLen, _ := packetGeometry(t, pipe)
	packets := (int64(len(pipe)) - start) / packetLen
	dataAt := start - 50
	setSize := func(raw []byte, size uint64) []byte {
		raw = bytes.Clone(raw)
		le.PutUint64(raw[dataAt+16:], size)
		return raw
	}
	held := uint64(50 + packets*packetLen)
	// An index object longer than a packet, which read as one would be damage.
	indexed := appendSimpleIndex(setSize(pipe[:start+packets*packetLen], held), int(packetLen)/6+1, 1_000_0000)
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"stated", setSize(pipe, held)},
		{"stated with an index", indexed},
		{"past the end", setSize(pipe, 1<<40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := asf.NewDemuxer(container.BytesSource(tc.raw), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := readAll(t, d); err != io.EOF {
				t.Fatal(err)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := d.Tracks()[0].Samples; got != pipeSamples {
				t.Errorf("Samples = %d, want %d", got, pipeSamples)
			}
		})
	}
}

// fileProps is raw's File Properties Object body.
func fileProps(t *testing.T, raw []byte) []byte { return headerBody(t, raw, guidFileProperties) }

// asBroadcast is raw cut at the end of its packets with the header ffmpeg
// leaves behind a pipe: the Broadcast flag, a play duration of the pre-roll,
// no packet counts and a Data Object of its own 50 bytes.
func asBroadcast(t *testing.T, raw []byte) []byte {
	t.Helper()
	start, packetLen, packets := packetGeometry(t, raw)
	raw = bytes.Clone(raw[:start+packets*packetLen])
	fp := fileProps(t, raw)
	le.PutUint32(fp[64:], le.Uint32(fp[64:])|1)
	le.PutUint64(fp[40:], le.Uint64(fp[56:])*10_000)
	le.PutUint64(fp[32:], 0)
	le.PutUint64(raw[start-50+16:], 50)
	le.PutUint64(raw[start-50+40:], 0)
	return raw
}

// packetRun is every packet a tolerant read of raw delivers, time and bytes.
func packetRun(t *testing.T, raw []byte) []string {
	t.Helper()
	d, err := asf.NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	var run []string
	for {
		var pkt container.Packet
		err := d.ReadPacket(&pkt)
		if err == io.EOF {
			return run
		}
		if err != nil {
			t.Fatal(err)
		}
		run = append(run, fmt.Sprintf("%d %x", pkt.PTS, pkt.Data))
	}
}

// TestABroadcastFileOfAnUncountedCodecKeepsAnUnknownLength: WMA Pro,
// Lossless and Voice count no frames, so under the flag their length stays
// unknown, a walk under Strict included, while the read delivers every
// packet the file without the flag does.
func TestABroadcastFileOfAnUncountedCodecKeepsAnUnknownLength(t *testing.T) {
	for _, name := range []string{"pro-s16.wma", "lossless-s16.wma", "voice-mono.wma"} {
		t.Run(name, func(t *testing.T) {
			orig := fixture(t, name)
			raw := asBroadcast(t, orig)
			d, err := asf.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Samples != -1 || !tr.SamplesAdvisory || tr.SamplesExact {
				t.Errorf("after the walk: Samples %d advisory %v exact %v, want an unknown length",
					tr.Samples, tr.SamplesAdvisory, tr.SamplesExact)
			}
			if d.DamageCount() != 0 {
				t.Errorf("damage: %v", d.Warnings())
			}
			got, want := packetRun(t, raw), packetRun(t, orig)
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Errorf("the read delivers %d packets, the file without the flag %d, or other ones", len(got), len(want))
			}
		})
	}
}

// TestABroadcastHeaderIsNotRead: under the flag neither packet count is read,
// a stale one included, and a play duration is not read even where it is
// true. The file here carries no chapters, so nothing but the packets decides.
func TestABroadcastHeaderIsNotRead(t *testing.T) {
	plain := bytes.Clone(fixture(t, "pipe-wmav2-stereo.wma"))
	off, _, ok := headerObjectAt(plain, guidMarker)
	if !ok {
		t.Fatal("no Marker Object")
	}
	copy(plain[off:off+16], bytes.Repeat([]byte{0xA5}, 16)) // an object nothing reads
	start, packetLen, _ := packetGeometry(t, plain)
	packets := (int64(len(plain)) - start) / packetLen
	for _, tc := range []struct {
		name string
		edit func(b []byte)
	}{
		{"as written", func([]byte) {}},
		{"a stale Data Object count", func(b []byte) { le.PutUint64(b[start-50+40:], 99) }},
		{"a stale File Properties count", func(b []byte) { le.PutUint64(fileProps(t, b)[32:], 99) }},
		{"true sizes and a true duration", func(b []byte) {
			le.PutUint64(b[start-50+16:], uint64(50+packets*packetLen))
			le.PutUint64(b[start-50+40:], uint64(packets))
			le.PutUint64(fileProps(t, b)[32:], uint64(packets))
			le.PutUint64(fileProps(t, b)[40:], (3100+1500)*10_000)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := bytes.Clone(plain)
			tc.edit(raw)
			d, err := asf.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := d.Tracks()[0].Samples; got != -1 {
				t.Errorf("before the walk: Samples %d, want unknown", got)
			}
			if got := packetRun(t, raw); int64(len(got)) < packets {
				t.Errorf("the read delivers %d objects from %d packets", len(got), packets)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; tr.Samples != pipeSamples || !tr.SamplesExact {
				t.Errorf("after the walk: Samples %d exact %v, want %d exact", tr.Samples, tr.SamplesExact, pipeSamples)
			}
			if got := decodedLength(t, raw); got != pipeSamples {
				t.Errorf("a decode delivers %d samples, want %d", got, pipeSamples)
			}
		})
	}
}
