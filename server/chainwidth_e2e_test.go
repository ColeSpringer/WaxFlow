package server_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/waxerr"
)

// TestHLSMasterRefusesAMixedWidthChainUpFront: an Icecast rip whose links
// differ in width (container/ogg/testdata/ezstream-opus.opus, stereo with a
// mono link) asked for mono is refused by its master playlist, before any
// segment runs: the walk that settles its length records the widths on the
// track the plan reads. At its own width the master lists it.
func TestHLSMasterRefusesAMixedWidthChainUpFront(t *testing.T) {
	env := newTestEnv(t, nil)
	raw, err := os.ReadFile(filepath.Join("..", "container", "ogg", "testdata", "ezstream-opus.opus"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.root, "rip.opus"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, env.get(t, "/hls/master.m3u8?src=lib/rip.opus&format=opus&ch=1", nil),
		http.StatusBadRequest, waxerr.CodeInvalidRequest, "this source chains links of different channel counts")
	for _, ch := range []string{"", "&ch=2"} {
		resp := env.get(t, "/hls/master.m3u8?src=lib/rip.opus&format=opus"+ch, nil)
		if body := readBody(t, resp); resp.StatusCode != http.StatusOK {
			t.Errorf("the master at its own width (%q) answered %d: %s", ch, resp.StatusCode, body)
		}
	}
}
