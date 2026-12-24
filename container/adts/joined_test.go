package adts

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
)

// TestJoinedADTSFilesAreListed: each file joined in is listed by its first sample,
// its length and its bytes, tags and all. Of files tagged in front a reader of the
// whole takes the first's tags, and of files tagged behind the last's.
func TestJoinedADTSFilesAreListed(t *testing.T) {
	file := fixture(t, "stereo.aac")
	offs, _ := frameSpans(t, file)
	samples := int64(len(offs)) * 1024
	for _, tc := range []struct {
		name    string
		chapter []byte
		unread  [3]bool
	}{
		{"tagged in front", slices.Concat(titleTag(nil, 0), file), [3]bool{false, true, true}},
		{"tagged behind", slices.Concat(file, apeTag(t, "chapter")), [3]bool{true, true, false}},
	} {
		d, err := NewDemuxer(container.BytesSource(bytes.Repeat(tc.chapter, 3)), &container.DemuxerOptions{Base: 7})
		if err != nil {
			t.Fatal(err)
		}
		if got := d.JoinedStreams(); got != nil {
			t.Errorf("%s: %+v listed before a joint is met", tc.name, got)
		}
		if err := d.Walk(context.Background()); err != nil {
			t.Fatal(err)
		}
		part := int64(len(tc.chapter))
		want := []container.JoinedStream{
			{Start: 0, Samples: samples, Offset: 0, End: 7 + part, Unread: tc.unread[0]},
			{Start: samples, Samples: samples, Offset: 7 + part, End: 7 + 2*part, Unread: tc.unread[1]},
			{Start: 2 * samples, Samples: samples, Offset: 7 + 2*part, End: 7 + 3*part, Unread: tc.unread[2]},
		}
		if got := d.JoinedStreams(); !slices.Equal(got, want) {
			t.Errorf("%s: the walk lists %+v, want %+v", tc.name, got, want)
		}
		if allocs := testing.AllocsPerRun(10, func() { d.JoinedStreams() }); allocs != 0 {
			t.Errorf("%s: a second look at the list allocates %v times", tc.name, allocs)
		}
	}
}
