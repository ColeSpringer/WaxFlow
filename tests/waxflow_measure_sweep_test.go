package waxflow_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
)

// measureSweep is one committed fixture per container and codec the tree
// decodes, with the route MeasureLength takes for it.
var measureSweep = []struct {
	what, route string
	path        []string
}{
	{"flac", "exact", []string{"testdata", "sine-s16.flac"}},
	{"wav pcm", "exact", []string{"testdata", "sine-s16.wav"}},
	{"wav a-law", "exact", []string{"testdata", "sine-alaw.wav"}},
	{"wav mu-law", "exact", []string{"testdata", "sine-ulaw.wav"}},
	{"wav ima adpcm", "exact", []string{"testdata", "sine-ima.wav"}},
	{"wav ms adpcm", "exact", []string{"testdata", "sine-msadpcm.wav"}},
	{"wav mp3", "walk", []string{"container", "riff", "testdata", "mp3.wav"}},
	{"aiff pcm", "exact", []string{"testdata", "sine-s16.aiff"}},
	{"aiff-c ima4", "exact", []string{"testdata", "sine-ima4.aifc"}},
	{"ogg vorbis", "exact", []string{"container", "ogg", "testdata", "golden-vorbis.ogg"}},
	{"ogg opus", "exact", []string{"container", "ogg", "testdata", "golden-opus.opus"}},
	{"ogg flac", "exact", []string{"testdata", "sine-s16.oga"}},
	{"mp4 alac", "seek", []string{"container", "mp4", "testdata", "alac-stereo.m4a"}},
	{"mp4 he-aac", "seek", []string{"codec", "aac", "testdata", "fdk_he_v1.m4a"}},
	{"mp4 pcm", "seek", []string{"container", "mp4", "testdata", "pcm-sowt.mov"}},
	{"mp4 g.711", "seek", []string{"container", "mp4", "testdata", "g711-alaw.mov"}},
	{"mp4 mp3", "seek", []string{"container", "mp4", "testdata", "mp3.mp4"}},
	{"mp4 fragmented ima4", "walk", []string{"container", "mp4", "testdata", "ima4-frag.mov"}},
	{"matroska opus", "walk", []string{"container", "mka", "testdata", "seed-opus.webm"}},
	{"matroska flac", "walk", []string{"container", "mka", "testdata", "seed-flac.mka"}},
	{"matroska pcm", "walk", []string{"container", "mka", "testdata", "seed-pcm.mka"}},
	{"adts aac-lc", "walk", []string{"container", "adts", "testdata", "golden-lc-44k-stereo.aac"}},
	{"adts he-aac", "walk", []string{"codec", "aac", "testdata", "fdk_he_v1.aac"}},
	{"monkey's audio", "exact", []string{"testdata", "sine-s16.ape"}},
	{"wavpack", "exact", []string{"testdata", "sine-s16.wv"}},
	{"wma v1", "walk", []string{"container", "asf", "testdata", "sine-wmav1.wma"}},
	{"wma v2", "walk", []string{"testdata", "sine-s16.wma"}},
	{"wma v2 windows", "walk", []string{"container", "asf", "testdata", "ms-v2-44100-2ch-128k.wma"}},
	{"wma pro", "decode", []string{"container", "asf", "testdata", "pro-s16.wma"}},
	{"wma lossless", "decode", []string{"container", "asf", "testdata", "lossless-s16.wma"}},
	{"wma voice", "decode", []string{"container", "asf", "testdata", "voice-mono.wma"}},
	{"musepack sv7", "exact", []string{"container", "mpc", "testdata", "seek-sv7.mpc"}},
	{"musepack sv8", "exact", []string{"container", "mpc", "testdata", "seek.mpc"}},
	{"mp3 cbr", "walk", []string{"testdata", "sine-cbr128.mp3"}},
	{"mp3 vbr", "walk", []string{"testdata", "sine-vbr.mp3"}},
}

// measureRouteOf names the route MeasureLength takes for a freshly opened
// media, the way it chooses: a settled length, then a walk, then a decode for
// a rounded container, then a seek past the end.
func measureRouteOf(t *testing.T, med format.Media) string {
	t.Helper()
	exact := func() bool { tr := med.Info().Default(); return tr.SamplesExact && tr.Samples >= 0 }
	if exact() {
		return "exact"
	}
	if err := format.WalkMedia(context.Background(), med); err != nil {
		t.Fatal(err)
	}
	switch {
	case exact():
		return "walk"
	case med.Info().Default().SamplesAdvisory:
		return "decode"
	default:
		return "seek"
	}
}

// TestMeasureLengthEqualsTheDecode is the premise an exact length rests on:
// whatever route MeasureLength takes, it comes back exact and equal to what a
// read of the same file delivers. A slice holds an open span to that length,
// so a route that over-measured would turn every open span of the format into
// a refusal, and one that under-measured would cut the tail off. The routes
// are recorded so a format that changes route is seen to.
func TestMeasureLengthEqualsTheDecode(t *testing.T) {
	for _, c := range measureSweep {
		t.Run(c.what, func(t *testing.T) {
			raw, err := os.ReadFile(repoPath(c.path...))
			if err != nil {
				t.Fatal(err)
			}
			measureEqualsDecode(t, raw, filepath.Ext(c.path[len(c.path)-1])[1:], c.route)
		})
	}
	// Ogg streams starting past granule 0, and a native FLAC whose first frame
	// is not numbered 0, built at test time.
	for _, c := range oggStartCases(t, 2) {
		t.Run("ogg "+c.name+" start", func(t *testing.T) {
			measureEqualsDecode(t, c.shifted, c.hint, "exact")
		})
	}
	t.Run("flac first frame past 0", func(t *testing.T) {
		twin := transcodeBytes(t, loopedWAV(t, 2), waxflow.TranscodeOptions{Format: "flac"})
		measureEqualsDecode(t, testutil.RenumberFLACFrames(t, twin, 1000), "flac", "exact")
	})
}

// measureEqualsDecode is one row of the sweep: raw takes route, and measures
// exactly what a read delivers, of the measured media and of a fresh open.
func measureEqualsDecode(t *testing.T, raw []byte, hint, wantRoute string) {
	t.Helper()
	open := func() format.Media {
		med, err := format.Open(container.BytesSource(raw), hint, nil)
		if err != nil {
			t.Fatal(err)
		}
		return med
	}
	med := open()
	route := measureRouteOf(t, med)
	med.Close()
	if route != wantRoute {
		t.Errorf("MeasureLength takes the %s route, the table says %s", route, wantRoute)
	}
	med = open()
	got, err := waxflow.MeasureLength(t.Context(), med)
	if err != nil {
		med.Close()
		t.Fatal(err)
	}
	if !got.SamplesExact || got.SamplesAdvisory {
		t.Errorf("measured %d with exact %v advisory %v", got.Samples, got.SamplesExact, got.SamplesAdvisory)
	}
	// The measure leaves med at its start, so this is the read the measure
	// promises; a fresh open's read is the one nothing walked.
	if read := readLength(t, med); got.Samples != read {
		t.Errorf("measured %d, a read of the measured media delivers %d", got.Samples, read)
	}
	if fresh := readLength(t, open()); fresh != got.Samples {
		t.Errorf("measured %d, a read of a fresh open delivers %d", got.Samples, fresh)
	}
}

// readLength reads med to the end, closes it, and returns what it delivered.
func readLength(t *testing.T, med format.Media) int64 {
	t.Helper()
	n, err := readUntilEnd(med)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
