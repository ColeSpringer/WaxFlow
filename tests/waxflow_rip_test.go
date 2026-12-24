package waxflow_test

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// oggFixture is a file of container/ogg's testdata.
func oggFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(repoPath("container", "ogg", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// codecChangingRip is a rip of a station that changed its codec behind a song: that
// song, one second of stereo Opus, and the Vorbis songs behind it.
func codecChangingRip(t *testing.T) (song, rest []byte) {
	t.Helper()
	songs := oggFixture(t, "ezstream-opus.opus")
	// Up to the page the second song's head is on.
	const head = 28 // a page header with one segment
	return songs[:100+bytes.Index(songs[100:], []byte("OpusHead"))-head], oggFixture(t, "ezstream-vorbis.ogg")
}

// packetsOf is every packet a demuxer reads of raw, and what they play.
func packetsOf(t *testing.T, raw []byte, hint string) (out [][]byte, samples int64) {
	t.Helper()
	demux, _, err := format.OpenDemuxer(container.BytesSource(raw), hint, nil)
	if err != nil {
		t.Fatal(err)
	}
	var pkt container.Packet
	for demux.ReadPacket(&pkt) == nil {
		out = append(out, bytes.Clone(pkt.Data))
	}
	m, err := waxflow.MeasureLength(context.Background(), openJoined(t, container.BytesSource(raw), hint, false))
	if err != nil {
		t.Fatal(err)
	}
	return out, m.Samples
}

// TestTheCopyRungsTakeARipThatChangesCodec: an open cannot tell which codec the
// songs behind a rip's first are in, so it states the file chained, which no copy
// carries. A measure that finds none of them playable says there is nothing chained
// on, and every copy of the first song then runs in the song's own packets, handed
// that measure or, for a walk of its own, none. A rip whose songs go on in the
// first's codec still declines, whoever measured it.
func TestTheCopyRungsTakeARipThatChangesCodec(t *testing.T) {
	ctx, e, opts := context.Background(), waxflow.New(), waxflow.TranscodeOptions{Format: "opus"}
	const grid, samples = 960, 48000
	spans := []waxflow.Span{{From: 9600, To: 38400}}
	knows := func() (int, error) { return grid, nil }
	segOpts := waxflow.SegmentedOptions{SegmentSamples: 24 * grid}
	file := func(run func(dst *testutil.MemWriteSeeker) error) ([]byte, error) {
		dst := &testutil.MemWriteSeeker{}
		err := run(dst)
		return dst.Buf, err
	}
	copies := []struct {
		name  string
		plays int64
		// init is the header the plan of a segmented copy writes.
		init func(track container.Track) ([]byte, error)
		run  func(src container.Source, measured container.Track, emit func(mp4.Segment) error) ([]byte, error)
	}{
		{"Remux", samples, nil, func(src container.Source, measured container.Track, _ func(mp4.Segment) error) ([]byte, error) {
			return file(func(dst *testutil.MemWriteSeeker) error {
				_, err := e.Remux(ctx, src, "opus", dst, opts, waxflow.WithMeasured(measured))
				return err
			})
		}},
		{"CutStream", 28800, nil, func(src container.Source, measured container.Track, _ func(mp4.Segment) error) ([]byte, error) {
			return file(func(dst *testutil.MemWriteSeeker) error {
				_, err := e.CutStream(ctx, src, "opus", dst, opts, spans, grid, measured)
				return err
			})
		}},
		{"RemuxSegments", samples, func(track container.Track) ([]byte, error) {
			plan, err := e.PlanRemuxSegments(track, opts, 0.5, knows)
			if plan == nil || err != nil {
				return nil, err
			}
			return e.RemuxInitSegment(plan)
		}, func(src container.Source, measured container.Track, emit func(mp4.Segment) error) ([]byte, error) {
			_, err := e.RemuxSegments(ctx, src, "opus", opts, measured, segOpts, emit)
			return nil, err
		}},
		{"CutSegments", 28800, func(track container.Track) ([]byte, error) {
			plan, err := e.PlanCutSegments(track, opts, spans, knows, 0.5)
			if plan == nil || err != nil {
				return nil, err
			}
			return e.CutInitSegment(plan)
		}, func(src container.Source, measured container.Track, emit func(mp4.Segment) error) ([]byte, error) {
			_, err := e.CutSegments(ctx, src, "opus", opts, spans, grid, measured, segOpts, emit)
			return nil, err
		}},
	}
	song, rest := codecChangingRip(t)
	own, _ := packetsOf(t, song, "opus")
	for _, rip := range []struct {
		name string
		raw  []byte
		one  bool // plays one song
	}{
		{"a rip that changes codec", slices.Concat(song, rest), true},
		{"a rip that keeps it", oggFixture(t, "ezstream-opus.opus"), false},
	} {
		track, err := waxflow.MeasureLength(ctx, openJoined(t, container.BytesSource(rip.raw), "opus", false))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range copies {
			for _, m := range []struct {
				name  string
				track container.Track
			}{{"measured", track}, {"not measured", container.Track{Samples: -1}}} {
				var out []byte
				if c.init != nil {
					if out, err = c.init(track); err != nil || (out != nil) != rip.one {
						t.Fatalf("%s of %s: planned %v (%v)", c.name, rip.name, out != nil, err)
					}
				}
				got, err := c.run(container.BytesSource(rip.raw), m.track, func(s mp4.Segment) error { out = append(out, s.Data...); return nil })
				if code := waxerr.CodeOf(err); !rip.one {
					if code != waxerr.CodeInvalidRequest && code != waxerr.CodeUnsupportedFormat {
						t.Errorf("%s of %s, %s, answered %v, want it declined", c.name, rip.name, m.name, err)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s of %s, %s: %v", c.name, rip.name, m.name, err)
					continue
				}
				packets, plays := packetsOf(t, append(out, got...), "")
				from := slices.IndexFunc(own, func(p []byte) bool { return bytes.Equal(p, packets[0]) })
				if from < 0 || from+len(packets) > len(own) || !slices.EqualFunc(packets, own[from:from+len(packets)], bytes.Equal) {
					t.Errorf("%s of %s, %s: its %d packets are no run of the song's own %d", c.name, rip.name, m.name, len(packets), len(own))
				}
				if plays != c.plays {
					t.Errorf("%s of %s, %s, plays %d samples, want %d", c.name, rip.name, m.name, plays, c.plays)
				}
			}
		}
	}
}

// TestACopyThatCannotWorkReadsNoRip: a copy of a chained rip that no measure of it could
// allow, for its format, its container or an option, is refused before one is taken.
func TestACopyThatCannotWorkReadsNoRip(t *testing.T) {
	ctx, e := context.Background(), waxflow.New()
	_, rest := codecChangingRip(t)
	raw := slices.Concat(remuxFixture(t, waxflow.TranscodeOptions{Format: "opus"}, 20*48000), rest)
	open := &testutil.CountingSource{Src: container.BytesSource(raw)}
	if _, _, err := format.OpenDemuxer(open, "opus", nil); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []waxflow.TranscodeOptions{{Format: "flac"}, {Format: "mp3"}, {Format: "nonsense"}, {Format: "opus", Rate: 24000}, {Format: "opus", Container: "nonsense"}} {
		for name, run := range map[string]func(container.Source) error{
			"Remux": func(src container.Source) error {
				_, err := e.Remux(ctx, src, "opus", &bytes.Buffer{}, opts)
				return err
			},
			"RemuxSegments": func(src container.Source) error {
				_, err := e.RemuxSegments(ctx, src, "opus", opts, container.Track{Samples: -1}, waxflow.SegmentedOptions{SegmentSamples: 48000}, func(mp4.Segment) error { return nil })
				return err
			},
		} {
			src := &testutil.CountingSource{Src: container.BytesSource(raw)}
			if err := run(src); err == nil || src.Bytes > open.Bytes {
				t.Errorf("%s to %q in %q at %d Hz: %d bytes read (%v), want it refused behind the open's %d", name, opts.Format, opts.Container, opts.Rate, src.Bytes, err, open.Bytes)
			}
		}
	}
}

// TestASegmentedCopyWalksNoRipItsPlanMeasured: an HLS stream's run from its head, handed
// the plan's track, does not walk the rip for its own.
func TestASegmentedCopyWalksNoRipItsPlanMeasured(t *testing.T) {
	ctx, e, opts := context.Background(), waxflow.New(), waxflow.TranscodeOptions{Format: "opus"}
	_, rest := codecChangingRip(t)
	// Longer than one window of reads, which a walk would leave in memory.
	raw := slices.Concat(remuxFixture(t, opts, 20*48000), rest)
	track, err := waxflow.MeasureLength(ctx, openJoined(t, container.BytesSource(raw), "opus", false))
	if err != nil || track.Chained != 0 {
		t.Fatalf("the rip measures %+v (%v)", track, err)
	}
	read := func(measured container.Track) int64 {
		src := &testutil.CountingSource{Src: container.BytesSource(raw)}
		if _, err := e.RemuxSegments(ctx, src, "opus", opts, measured, waxflow.SegmentedOptions{SegmentSamples: 48000},
			func(mp4.Segment) error { return nil }); err != nil {
			t.Fatal(err)
		}
		return src.Bytes
	}
	if got, walked := read(track), read(container.Track{Samples: -1}); walked-got < int64(len(raw))*9/10 {
		t.Errorf("a run handed the measure reads %d bytes and one that walks the rip's %d reads %d, want the walk saved", got, len(raw), walked)
	}
}
