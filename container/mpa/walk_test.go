package mpa_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/waxerr"
)

func mp3Fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// frameOffsets walks the run's frame headers the way the demuxer does, so a
// test can cut a file exactly on a boundary rather than into a frame. The
// first entry is the metadata frame.
func frameOffsets(t *testing.T, raw []byte) []int64 {
	t.Helper()
	var offs []int64
	for off := int64(0); off < int64(len(raw)); {
		h, err := mp3.ParseHeader(raw[off:])
		if err != nil || h.Size() == 0 || off+int64(h.Size()) > int64(len(raw)) {
			break
		}
		offs = append(offs, off)
		off += int64(h.Size())
	}
	if len(offs) < 4 {
		t.Fatalf("found %d frames, want a run to cut", len(offs))
	}
	return offs
}

// decodeLength reads raw to the end through the whole stack and reports the
// samples it delivered: the independent measurement a settled length is a
// claim about.
func decodeLength(t *testing.T, raw []byte) int64 {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "mp3", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	dst := audio.Get(med.Info().Default().Fmt, 4096)
	defer audio.Put(dst)
	var got int64
	for {
		err := med.ReadChunk(dst)
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
		got += int64(dst.N)
	}
}

func mpaOpen(raw []byte, strict bool) (*mpa.Demuxer, error) {
	return mpa.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: strict})
}

func walked(t *testing.T, raw []byte, strict bool) (container.Track, []container.Warning, error) {
	t.Helper()
	d, err := mpaOpen(raw, strict)
	if err != nil {
		return container.Track{}, nil, err
	}
	err = d.Walk(context.Background())
	return d.Tracks()[0], d.Warnings(), err
}

// readToEnd drains every packet, which is the other path to the end of the
// run: the comparison lives in the walker so that a read and a walk of the
// same file reach the same verdict.
func readToEnd(t *testing.T, raw []byte, strict bool) error {
	t.Helper()
	d, err := mpa.NewDemuxer(container.BytesSource(raw), &container.DemuxerOptions{Strict: strict})
	if err != nil {
		return err
	}
	var pkt container.Packet
	for {
		err := d.ReadPacket(&pkt)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func findings(ws []container.Warning, kind container.WarningKind) []string {
	var out []string
	for _, w := range ws {
		if w.Kind == kind {
			out = append(out, w.Msg)
		}
	}
	return out
}

// TestWalkSettlesAnUntaggedRun is the simple half: a stream that states no
// length at all is exactly its frames' worth once the walk has counted them.
func TestWalkSettlesAnUntaggedRun(t *testing.T) {
	raw := mp3Fixture(t, "sine-untagged.mp3")
	track, ws, err := walked(t, raw, true)
	if err != nil {
		t.Fatalf("strict Walk: %v", err)
	}
	if !track.SamplesExact || track.SamplesAdvisory {
		t.Errorf("flags exact=%v advisory=%v, want exact", track.SamplesExact, track.SamplesAdvisory)
	}
	if n := decodeLength(t, raw); track.Samples != n {
		t.Errorf("walked length %d, a decode delivered %d", track.Samples, n)
	}
	if len(ws) != 0 {
		t.Errorf("findings on a clean run: %v", ws)
	}
}

// TestWalkConfirmsAXingCount is the case the walk used to leave alone: a
// tagged stream whose count is right stays at that count, now confirmed
// rather than taken on trust.
func TestWalkConfirmsAXingCount(t *testing.T) {
	raw := mp3Fixture(t, "sine-cbr128.mp3")
	track, ws, err := walked(t, raw, true)
	if err != nil {
		t.Fatalf("strict Walk: %v", err)
	}
	if track.Samples != 22050 || !track.SamplesExact {
		t.Errorf("walked to %d (exact %v), want 22050 exact", track.Samples, track.SamplesExact)
	}
	if track.Delay != 1105 || track.Padding != 1037 {
		t.Errorf("trims moved to %d/%d, want 1105/1037", track.Delay, track.Padding)
	}
	if len(ws) != 0 {
		t.Errorf("findings on an intact tagged run: %v", ws)
	}
	if n := decodeLength(t, raw); n != 22050 {
		t.Errorf("a decode delivered %d, want 22050", n)
	}
}

// TestTruncatedTaggedRunShrinks is the request that started this: a Xing
// count is a claim, and a run that cannot fill it shrinks to what its packets
// hold rather than promising audio the file does not have.
func TestTruncatedTaggedRunShrinks(t *testing.T) {
	raw := mp3Fixture(t, "sine-cbr128.mp3")
	cut := raw[:len(raw)-100] // into the final frame's payload

	track, ws, err := walked(t, cut, false)
	if err != nil {
		t.Fatalf("tolerant Walk: %v", err)
	}
	if n := decodeLength(t, cut); track.Samples != n {
		t.Errorf("settled to %d, a decode of the same bytes delivers %d", track.Samples, n)
	}
	if track.Samples >= 22050 {
		t.Errorf("settled to %d, want less than the declared 22050", track.Samples)
	}
	if !track.SamplesExact {
		t.Error("a finished walk must report its measurement exact")
	}
	if got := findings(ws, container.Damage); len(got) != 2 {
		t.Errorf("damage = %v, want the dropped frame and the shortfall", got)
	}
	if _, _, err := walked(t, cut, true); !errors.Is(err, waxerr.ErrMalformedInput) {
		t.Errorf("strict Walk = %v, want malformed", err)
	}
	if err := readToEnd(t, cut, true); !errors.Is(err, waxerr.ErrMalformedInput) {
		t.Errorf("strict read = %v, want malformed", err)
	}
}

// TestADownloadCutEarlyKeepsItsDelay: a LAME file cut inside its third frame,
// as an interrupted download is, is cut so early that its Info frame's count
// is more than the bytes can hold. The count is no count, and the cut took
// the padding, but the delay is still the encoder's: the two whole frames
// play less it, 1199 samples, which mpg123 --gapless and waxlabel count too,
// and they are the frames' own decode from the delay on. The fixture is lame
// -b 128 (3.101) of three seconds of a two-tone sine, its first 1461 bytes.
func TestADownloadCutEarlyKeepsItsDelay(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "producers", "cut-early-lame-cbr128.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := mpaOpen(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if tr := d.Tracks()[0]; tr.Samples != -1 || tr.Delay != 1105 || tr.Padding != 0 {
		t.Errorf("the open states %d samples, trims %d/%d; want no length, 1105/0", tr.Samples, tr.Delay, tr.Padding)
	}
	track, ws, err := walked(t, raw, false)
	if err != nil || track.Samples != 1199 || !track.SamplesExact || track.Padding != 0 {
		t.Errorf("a walk = %v, %d samples (exact %v), padding %d; want 1199, exact, 0", err, track.Samples, track.SamplesExact, track.Padding)
	}
	if got := findings(ws, container.Damage); len(got) != 2 {
		t.Errorf("damage = %v, want the count and the cut frame", got)
	}
	h, err := mp3.ParseHeader(raw)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeFrom(t, raw, 0)
	if frames := decodeFrom(t, raw[h.Size():], 0); len(frames) != 2*1152 || !slices.Equal(got, frames[1105:]) {
		t.Errorf("a read delivered %d samples, not the %d the frames decode to past the delay", len(got), len(frames)-1105)
	}
	if !slices.Equal(decodeFrom(t, raw, 600), got[600:]) {
		t.Error("a read behind a seek differs from the read from the start")
	}
	if _, err := mpaOpen(raw, true); !errors.Is(err, waxerr.ErrMalformedInput) {
		t.Errorf("a strict open = %v, want the count refused", err)
	}
	// Joined with cat behind another file, as a chapter is, it keeps its
	// delay as it does alone: the first file's 22050 samples, then its 1199,
	// which waxlabel counts too.
	first, err := os.ReadFile(filepath.Join("testdata", "producers", "joined-lamev5-then-lame-t.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	joined := slices.Concat(first[:6941], raw)
	if track, _, err := walked(t, joined, false); err != nil || track.Samples != 22050+1199 {
		t.Errorf("a walk of it joined on = %v, %d samples; want %d", err, track.Samples, 22050+1199)
	}
	if all := decodeFrom(t, joined, 0); len(all) != 22050+1199 || !slices.Equal(all[22050:], got) {
		t.Errorf("a read of it joined on delivered %d samples, want the first file's and its own as alone", len(all))
	}
}

// TestAShortfallOnACleanCutIsFoundByBothPaths is why the comparison sits in
// the walker. Cut exactly on a frame boundary there is no truncated frame and
// no trailing junk, so a read has nothing of its own to notice: without the
// walker-side check a strict walk would refuse a file a strict read accepted.
//
// One frame is the tolerance rather than the case, since an encoder that
// counts its own metadata frame produces exactly that on an intact file.
func TestAShortfallOnACleanCutIsFoundByBothPaths(t *testing.T) {
	raw := mp3Fixture(t, "sine-cbr128.mp3")
	offs := frameOffsets(t, raw)

	one := raw[:offs[len(offs)-1]]
	track, ws, err := walked(t, one, true)
	if err != nil {
		t.Fatalf("one frame short must be tolerated even under Strict: %v", err)
	}
	if got := findings(ws, container.Note); len(got) != 1 {
		t.Errorf("notes = %v, want the one-frame shortfall", got)
	}
	if got := findings(ws, container.Damage); len(got) != 0 {
		t.Errorf("damage = %v, want none for a one-frame shortfall", got)
	}
	if n := decodeLength(t, one); track.Samples != n {
		t.Errorf("settled to %d, a decode delivers %d", track.Samples, n)
	}

	two := raw[:offs[len(offs)-2]]
	if _, _, err := walked(t, two, true); !errors.Is(err, waxerr.ErrMalformedInput) {
		t.Errorf("strict Walk of a two-frame shortfall = %v, want malformed", err)
	}
	if err := readToEnd(t, two, true); !errors.Is(err, waxerr.ErrMalformedInput) {
		t.Errorf("strict read of a two-frame shortfall = %v, want malformed", err)
	}
	track, ws, err = walked(t, two, false)
	if err != nil {
		t.Fatalf("tolerant Walk: %v", err)
	}
	if got := findings(ws, container.Damage); len(got) != 1 {
		t.Errorf("damage = %v, want the shortfall alone (the cut is on a boundary)", got)
	}
	if n := decodeLength(t, two); track.Samples != n {
		t.Errorf("settled to %d, a decode delivers %d", track.Samples, n)
	}
}

// setByteCount rewrites the byte count in the metadata frame raw opens with.
func setByteCount(t *testing.T, raw []byte, n int) {
	t.Helper()
	h, err := mp3.ParseHeader(raw)
	if err != nil {
		t.Fatal(err)
	}
	off := mp3.HeaderLen + h.SideInfoLen()
	if tag := string(raw[off : off+4]); tag != "Xing" && tag != "Info" || binary.BigEndian.Uint32(raw[off+4:])&3 != 3 {
		t.Fatalf("the fixture opens with no metadata frame stating both counts")
	}
	binary.BigEndian.PutUint32(raw[off+12:], uint32(n))
}

// TestARunPastItsCountIsANote is the other direction: the frames the tag
// named are all there, and more behind them, inside the bytes the tag counts.
// Nothing is missing, so it is the file being loose rather than damaged, and
// the trims still bound the length.
func TestARunPastItsCountIsANote(t *testing.T) {
	raw := mp3Fixture(t, "sine-vbr.mp3")
	offs := frameOffsets(t, raw)
	last := raw[offs[len(offs)-1]:]
	grown := append(append([]byte(nil), raw...), last...)
	grown = append(grown, last...)
	// Frames behind the byte count are another stream's (see the joined
	// tests); these are the tag's own.
	setByteCount(t, grown, len(grown))

	track, ws, err := walked(t, grown, true)
	if err != nil {
		t.Fatalf("strict Walk must tolerate an overrun: %v", err)
	}
	if got := findings(ws, container.Note); len(got) != 1 {
		t.Fatalf("notes = %v, want the overrun", got)
	}
	if got := findings(ws, container.Damage); len(got) != 0 {
		t.Errorf("damage = %v, want none", got)
	}
	if track.Samples != 22050 {
		t.Errorf("settled to %d, want the declared 22050: the cap still bounds it", track.Samples)
	}
	if n := decodeLength(t, grown); track.Samples != n {
		t.Errorf("settled to %d, a decode delivers %d", track.Samples, n)
	}
}
