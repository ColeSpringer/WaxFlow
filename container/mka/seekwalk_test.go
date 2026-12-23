package mka

// Seeks walk the clusters as far as their target and no further: where they
// land, what they read, and what a walk that stopped leaves the next one.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/testutil"
)

// seekFixture is a 40 s PCM file of ten clusters, and its samples.
func seekFixture(t *testing.T) ([]byte, int64) {
	t.Helper()
	const packets = 4000 // 480 samples each
	f := audio.Format{Rate: 48000, Channels: 2, Layout: audio.DefaultLayout(2), Type: audio.Int, BitDepth: 16}
	track := container.Track{Codec: codec.PCM, Fmt: f, Samples: packets * 480, Default: true}
	var pkts []codec.Packet
	for i := range packets {
		data := make([]byte, 480*4)
		for j := range data {
			data[j] = byte(i*17 + j*3)
		}
		pkts = append(pkts, codec.Packet{Data: data, PTS: int64(i * 480), Dur: 480})
	}
	return muxToSeekable(t, track, nil, pkts, codec.Trailer{Samples: packets * 480}), packets * 480
}

// landAll seeks to each target on one fresh demuxer, returning the landings,
// the bytes served, and the demuxer.
func landAll(t *testing.T, file []byte, targets []int64) ([]int64, int64, *Demuxer) {
	t.Helper()
	c := &testutil.CountingSource{Src: container.BytesSource(file)}
	d, err := NewDemuxer(c, nil)
	if err != nil {
		t.Fatalf("NewDemuxer: %v", err)
	}
	var landed []int64
	for _, want := range targets {
		got, err := d.SeekSample(context.Background(), 0, want)
		if err != nil {
			t.Fatalf("seek to %d: %v", want, err)
		}
		landed = append(landed, got)
	}
	return landed, c.Bytes, d
}

// TestASeekExtendsTheWalk: a scrub must not re-walk what it already counted.
func TestASeekExtendsTheWalk(t *testing.T) {
	file, total := seekFixture(t)
	scrub := []int64{total / 10, total / 5, total * 3 / 10}

	stepped, steppedRead, _ := landAll(t, file, scrub)
	deepest, deepestRead, _ := landAll(t, file, scrub[len(scrub)-1:])

	if stepped[len(stepped)-1] != deepest[0] {
		t.Errorf("scrubbed to %d, direct seek landed at %d", stepped[len(stepped)-1], deepest[0])
	}
	// A restarting walk costs 0.1n + 0.2n + 0.3n against one walk's 0.3n.
	if steppedRead > deepestRead*3/2 {
		t.Errorf("three deepening seeks read %d bytes, one seek to the deepest read %d; the walk restarts",
			steppedRead, deepestRead)
	}
	t.Logf("scrub read %d bytes, single deep seek %d", steppedRead, deepestRead)
}

// assertTailExact requires identical payloads from the later of two landings.
func assertTailExact(t *testing.T, good, bad []byte, target int64) {
	t.Helper()
	gotAt, gotPkts := seekAndRead(t, bad, target)
	wantAt, wantPkts := seekAndRead(t, good, target)
	// Either may be the earlier one, so advance whichever is behind. Both sit
	// on packet boundaries by construction.
	advance := func(at int64, pkts [][]byte, to int64) (int64, [][]byte) {
		for at < to && len(pkts) > 0 {
			at += int64(len(pkts[0]) / 4) // stereo int16: four bytes a frame
			pkts = pkts[1:]
		}
		return at, pkts
	}
	gotAt, gotPkts = advance(gotAt, gotPkts, wantAt)
	wantAt, wantPkts = advance(wantAt, wantPkts, gotAt)
	if gotAt != wantAt {
		t.Fatalf("landings %d and %d do not converge on a packet boundary", gotAt, wantAt)
	}
	if len(gotPkts) != len(wantPkts) {
		t.Fatalf("read %d packets from the corrupted index, %d from the sound one", len(gotPkts), len(wantPkts))
	}
	for i := range gotPkts {
		if !bytes.Equal(gotPkts[i], wantPkts[i]) {
			t.Fatalf("packet %d after the seek differs", i)
		}
	}
}

// seekAndRead seeks to target and drains the rest of the stream.
func seekAndRead(t *testing.T, file []byte, target int64) (int64, [][]byte) {
	t.Helper()
	d, err := NewDemuxer(container.BytesSource(file), nil)
	if err != nil {
		t.Fatalf("NewDemuxer: %v", err)
	}
	landed, err := d.SeekSample(context.Background(), 0, target)
	if err != nil {
		t.Fatalf("seek to %d: %v", target, err)
	}
	var out [][]byte
	for {
		var pkt container.Packet
		err := d.ReadPacket(&pkt)
		if err == io.EOF {
			return landed, out
		}
		if err != nil {
			t.Fatalf("ReadPacket: %v", err)
		}
		out = append(out, append([]byte(nil), pkt.Data...))
	}
}

// TestASeekInASegmentRecording: ffmpeg's segment muxer, which cuts a radio
// recording by the hour, starts each file's clock where the last one ended, in
// its blocks and its Cues alike. A seek counts samples, so it lands in the last
// file as it does in the first.
func TestASeekInASegmentRecording(t *testing.T) {
	testutil.FFmpeg(t)
	dir := t.TempDir()
	testutil.FFmpegGenerateDuration(t, filepath.Join(dir, "rec%d.mka"), 30.0, 48000, 2, "flac",
		"-cluster_time_limit", "500", "-f", "segment", "-segment_time", "10", "-segment_format", "matroska")
	for _, name := range []string{"rec0.mka", "rec2.mka"} {
		file, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		checkSeeks(t, name, file)
	}
}

// TestAVorbisSeekWalksToItsTarget: a Vorbis frame's duration depends on the
// block before it, and the walk's cursor carries that, so a Vorbis seek stops
// at its target like any other codec's and the resumed walk settles the length
// a whole walk does.
func TestAVorbisSeekWalksToItsTarget(t *testing.T) {
	testutil.FFmpegEncoder(t, "libvorbis")
	path := filepath.Join(t.TempDir(), "vorbis.mka")
	testutil.FFmpegGenerateDuration(t, path, 8.0, 44100, 2, "libvorbis", "-q:a", "4", "-cluster_time_limit", "500")
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	full, err := NewDemuxer(container.BytesSource(file), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := full.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := full.Tracks()[0]
	total := want.Samples

	c := &testutil.CountingSource{Src: container.BytesSource(file)}
	d, err := NewDemuxer(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantLand, err := full.SeekSample(context.Background(), 0, total/4)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.SeekSample(context.Background(), 0, total/4)
	if err != nil {
		t.Fatal(err)
	}
	if d.walked {
		t.Error("a Vorbis seek walked the whole file")
	}
	if got != wantLand {
		t.Errorf("a Vorbis seek landed at %d, behind a whole walk at %d", got, wantLand)
	}
	if err := d.Walk(context.Background()); err != nil {
		t.Fatal(err)
	}
	if settled := d.Tracks()[0]; settled.Samples != total || settled.Padding != want.Padding {
		t.Errorf("the walk resumed past the bound settled %d samples (padding %d), a whole walk %d (%d)",
			settled.Samples, settled.Padding, total, want.Padding)
	}
}

// flakySource fails reads of any byte of a range while armed.
type flakySource struct {
	src      container.Source
	from, to int64
	armed    bool
}

func (f *flakySource) ReadAt(p []byte, off int64) (int, error) {
	if f.armed && off < f.to && off+int64(len(p)) > f.from {
		return 0, errors.New("flaky source")
	}
	return f.src.ReadAt(p, off)
}

func (f *flakySource) Size() int64 { return f.src.Size() }

// TestASeekRetriesAFailedWalk: a walk a read failure stopped goes on from
// there once the source serves, counting nothing twice. Strict is what fails
// the seek with it.
func TestASeekRetriesAFailedWalk(t *testing.T) {
	file, total := seekFixture(t)
	shallow, deep := total/10, total/2
	want, _, _ := landAll(t, file, []int64{shallow, deep})

	f := &flakySource{src: container.BytesSource(file)}
	d, err := NewDemuxer(f, &container.DemuxerOptions{Strict: true})
	if err != nil {
		t.Fatalf("NewDemuxer: %v", err)
	}
	// A shallow seek first, so there is a resume point to be wrong about: a
	// first walk starts from zero and leaves nothing stale behind.
	if got, err := d.SeekSample(context.Background(), 0, shallow); err != nil {
		t.Fatalf("shallow seek: %v", err)
	} else if got != want[0] {
		t.Fatalf("shallow seek landed at %d, want %d", got, want[0])
	}
	if !d.walkBegun {
		t.Fatal("the shallow seek left no resume point; there is nothing for the retry to trip over")
	}

	// Fail inside the stretch the deeper seek walks.
	f.from, f.to, f.armed = int64(len(file))*3/10, int64(len(file))*45/100, true
	if _, err := d.SeekSample(context.Background(), 0, deep); err == nil {
		t.Fatal("the deep seek succeeded through a failing source")
	}
	if d.walkErr != nil {
		t.Fatal("the source's fault was kept as the file's")
	}

	f.armed = false
	got, err := d.SeekSample(context.Background(), 0, deep)
	if err != nil {
		t.Fatalf("retry after the source recovered: %v", err)
	}
	if got != want[1] {
		t.Errorf("retry landed at %d, a clean run lands at %d: the walk resumed onto a double count",
			got, want[1])
	}
}

// TestASeekToTheStartWalksNothing: a target of zero lands on the first cluster
// by definition, so the walk must read no audio at all.
func TestASeekToTheStartWalksNothing(t *testing.T) {
	file, total := seekFixture(t)

	c := &testutil.CountingSource{Src: container.BytesSource(file)}
	d, err := NewDemuxer(c, nil)
	if err != nil {
		t.Fatalf("NewDemuxer: %v", err)
	}
	opened := c.Bytes

	landed, err := d.SeekSample(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("SeekSample(0): %v", err)
	}
	if landed != 0 {
		t.Errorf("seek to 0 landed at %d", landed)
	}
	if walked := c.Bytes - opened; walked > 0 {
		t.Errorf("seeking to 0 read %d bytes", walked)
	}

	// The cheap path must leave the walk resumable, not wedged.
	deep := total / 2
	got, err := d.SeekSample(context.Background(), 0, deep)
	if err != nil {
		t.Fatalf("deep seek after seeking to 0: %v", err)
	}
	want, _, _ := landAll(t, file, []int64{deep})
	if got != want[0] {
		t.Errorf("deep seek after a seek to 0 landed at %d, a fresh one lands at %d", got, want[0])
	}
}

// TestASeekReadsNoCues: a walk's own count says where it may stop, so a file
// whose index cannot be read, as a partial download's, seeks as one whose can.
func TestASeekReadsNoCues(t *testing.T) {
	file, total := seekFixture(t)
	want, _, _ := landAll(t, file, []int64{total / 3})
	_, dataOff, _ := segment(t, file)
	body, pos, ok := segChild(t, file, idCues)
	if !ok {
		t.Fatal("the fixture has no Cues element")
	}
	d, err := NewDemuxer(&flakySource{src: container.BytesSource(file), from: int64(dataOff + pos),
		to: int64(dataOff + pos + len(body) + 16), armed: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.SeekSample(context.Background(), 0, total/3); err != nil || got != want[0] {
		t.Errorf("landed at %d (%v), a readable index lands at %d", got, err, want[0])
	}
}
