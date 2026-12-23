package ogg

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/waxerr"
)

// TestTheOpenSaysAFileEndsInsideAPage: a decode stops at the stream's exact
// length and may never ask for the page behind it, so a partial download that
// ends inside one is told of by the open, whatever part of the page is left,
// once, and Strict refuses it. A file that ends with a page is whole, and so is
// one with something else behind it, as a tag.
func TestTheOpenSaysAFileEndsInsideAPage(t *testing.T) {
	for _, name := range []string{"golden-vorbis.ogg", "golden-opus.opus", "golden-flac.oga", "gst-flac.oga", "chained-vorbis.ogg", "chained-opus.opus"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		last := 0
		for off := 0; off < len(raw); {
			last = off
			off += 27 + int(raw[off+26])
			for _, l := range raw[last+27 : off] {
				off += int(l)
			}
		}
		for what, tc := range map[string]struct {
			file []byte
			cut  bool
		}{
			"whole":                    {raw, false},
			"a tag behind it":          {slices.Concat(raw, []byte("TAG"), make([]byte, 125)), false},
			"cut in the magic":         {raw[:last+2], true},
			"cut in the header":        {raw[:last+15], true},
			"cut in the lacing":        {raw[:last+27], true},
			"cut in the body":          {raw[:(last+27+len(raw))/2], true},
			"its last page damaged":    {slices.Concat(raw[:len(raw)-1], []byte{^raw[len(raw)-1]}), true},
			"cut in front of the page": {raw[:last], false},
		} {
			t.Run(name+", "+what, func(t *testing.T) {
				d, err := NewDemuxer(container.BytesSource(tc.file), nil)
				if err != nil {
					t.Fatal(err)
				}
				told := func() (n int) {
					for _, w := range d.Warnings() {
						if w.Kind == container.Damage && w.Offset == int64(last) {
							n++
						}
					}
					return n
				}
				want := 0
				if tc.cut {
					want = 1
				}
				if got := told(); got != want {
					t.Errorf("the open tells of the page at %d %d times, want %d: %v", last, got, want, d.Warnings())
				}
				damaged := d.DamageCount() > 0 // a FLAC stream short of its STREAMINFO is, too
				var pkt container.Packet
				for err == nil {
					err = d.ReadPacket(&pkt)
				}
				if err != io.EOF {
					t.Fatal(err)
				}
				if got := told(); got != want {
					t.Errorf("the open and a read to the end tell of it %d times, want %d: %v", got, want, d.Warnings())
				}
				_, err = NewDemuxer(container.BytesSource(tc.file), &container.DemuxerOptions{Strict: true})
				if refused := errors.Is(err, waxerr.ErrMalformedInput); refused != damaged {
					t.Errorf("strict: %v, want a refusal %v", err, damaged)
				}
			})
		}
	}
}
