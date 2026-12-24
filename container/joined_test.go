package container

import (
	"slices"
	"testing"
)

// TestJoinedWithin: a window keeps each stream it holds any of, by that
// stream's own extent, so a list may have gaps, overlaps and an end not met.
func TestJoinedWithin(t *testing.T) {
	file := []JoinedStream{{Start: 0, Samples: 100, Offset: 0, End: 10}, {Start: 100, Samples: 0, Offset: 10, End: 20},
		{Start: 100, Samples: 150, Offset: 20, End: 30, Unread: true}, {Start: 250, Samples: -1, Offset: 30, End: -1}}
	// A timeline's: a gap behind the first, and two that overlap in a crossfade.
	line := []JoinedStream{{Start: 0, Samples: 100, Offset: 0}, {Start: 300, Samples: 50, Offset: 10, Member: 2},
		{Start: 340, Samples: 50, Offset: 20, Member: 3}}
	for _, tc := range []struct {
		name     string
		in       []JoinedStream
		from, to int64
		offsets  []int64 // of the entries kept
		starts   []int64
		samples  []int64
	}{
		{"the whole", file, 0, -1, []int64{0, 20, 30}, []int64{0, 100, 250}, []int64{100, 150, -1}},
		{"one stream", file, 100, 250, []int64{20}, []int64{0}, []int64{150}},
		{"across a joint", file, 50, 120, []int64{0, 20}, []int64{0, 50}, []int64{50, 20}},
		{"the last, to the end", file, 250, -1, []int64{30}, []int64{0}, []int64{-1}},
		{"inside one whose end is not met", file, 300, 400, []int64{30}, []int64{0}, []int64{100}},
		{"an empty window", file, 10, 10, nil, nil, nil},
		{"a gap", line, 150, 250, nil, nil, nil},
		{"a crossfade", line, 345, 348, []int64{10, 20}, []int64{0, 0}, []int64{3, 3}},
		{"past the last", line, 390, -1, nil, nil, nil},
	} {
		got := JoinedWithin(tc.in, tc.from, tc.to)
		var offsets, starts, samples []int64
		for _, s := range got {
			offsets, starts, samples = append(offsets, s.Offset), append(starts, s.Start), append(samples, s.Samples)
			// What says which stream it is, and of its tags, is the source's.
			i := slices.IndexFunc(tc.in, func(in JoinedStream) bool { return in.Offset == s.Offset })
			if in := tc.in[i]; s.End != in.End || s.Unread != in.Unread || s.Member != in.Member {
				t.Errorf("%s: the stream at %d comes out as %+v, want it %+v", tc.name, s.Offset, s, in)
			}
		}
		if !slices.Equal(offsets, tc.offsets) || !slices.Equal(starts, tc.starts) || !slices.Equal(samples, tc.samples) {
			t.Errorf("%s: streams at %v starting at %v for %v; want %v, %v, %v",
				tc.name, offsets, starts, samples, tc.offsets, tc.starts, tc.samples)
		}
		if len(tc.offsets) == 0 && got != nil {
			t.Errorf("%s: an empty list, want nil", tc.name)
		}
	}
	if JoinedWithin(nil, 0, -1) != nil {
		t.Error("the window of no list is a list")
	}
	whole := JoinedWithin(file, 0, -1)
	whole[0].Offset = 99
	if file[0].Offset != 0 {
		t.Error("the window shares its source's list")
	}
}

// TestUnreadJoinedCountsAStreamOnce, however many entries of a timeline's list
// are spans of it, and one of each member's file.
func TestUnreadJoinedCountsAStreamOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []JoinedStream
		want int
	}{
		{"none", nil, 0},
		{"two spans of one, and another file's", []JoinedStream{{Offset: 10}, {Offset: 10, Unread: true}, {Offset: 10, Member: 1, Unread: true}, {Offset: 20}}, 2},
		{"spans apart in the list", []JoinedStream{{Offset: 10, Unread: true}, {Offset: 20, Unread: true}, {Offset: 10, Unread: true}}, 2},
	} {
		if got := UnreadJoined(tc.in); got != tc.want {
			t.Errorf("%s: %d streams unread, want %d", tc.name, got, tc.want)
		}
	}
}
