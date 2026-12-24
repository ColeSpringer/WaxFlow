package server_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// TestARipThatChangesCodecIsServedByCopy: a station's rip that goes on in another
// codec plays its first song and nothing chained on behind it, which the daemon's
// measure says and the open cannot. What is planned from that measure, a span of it
// and an HLS stream, is served by moving the song's own packets.
func TestARipThatChangesCodecIsServedByCopy(t *testing.T) {
	env := newTestEnv(t, nil)
	var raws [2][]byte
	for i, name := range []string{"ezstream-opus.opus", "ezstream-vorbis.ogg"} {
		raw, err := os.ReadFile(filepath.Join("..", "container", "ogg", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		raws[i] = raw
	}
	// The first of the Opus songs: up to the page the second's head is on.
	const head = 28 // a page header with one segment
	song := raws[0][:100+bytes.Index(raws[0][100:], []byte("OpusHead"))-head]
	if err := os.WriteFile(filepath.Join(env.root, "rip.opus"), slices.Concat(song, raws[1]), 0o644); err != nil {
		t.Fatal(err)
	}
	own := hlsPayloads(t, container.BytesSource(song), "opus")

	hls := func(params map[string]string) func() []byte {
		return func() []byte {
			params["src"], params["format"] = "lib/rip.opus", "opus"
			return fetchHLSPresentation(t, env, mintHLS(t, env, params))
		}
	}
	for _, tc := range []struct {
		name          string
		get           func() []byte
		samples       int64
		remuxes, cuts uint64
	}{
		{"a span on /stream", func() []byte {
			return readBody(t, env.get(t, "/stream?src=lib/rip.opus&format=opus&from=9600&to=38400", nil))
		}, 28800, 0, 1},
		{"a span over HLS", hls(map[string]string{"from": "9600", "to": "38400"}), 28800, 0, 1},
		{"an HLS stream", hls(map[string]string{}), 48000, 1, 0},
	} {
		met := env.srv.Metrics()
		remuxes, cuts := met.Remuxes.Load(), met.Cuts.Load()
		body := tc.get()
		if r, c := met.Remuxes.Load()-remuxes, met.Cuts.Load()-cuts; r != tc.remuxes || c != tc.cuts {
			t.Errorf("%s ran %d copies and %d cuts, want %d and %d", tc.name, r, c, tc.remuxes, tc.cuts)
		}
		if got := decodedBodyFrames(t, body, ""); got != tc.samples {
			t.Errorf("%s plays %d samples, want %d", tc.name, got, tc.samples)
		}
		for i, p := range hlsPayloads(t, container.BytesSource(body), "") {
			if !slices.ContainsFunc(own, func(o []byte) bool { return bytes.Equal(o, p) }) {
				t.Errorf("%s: packet %d is none of the song's own", tc.name, i)
				break
			}
		}
	}
}
