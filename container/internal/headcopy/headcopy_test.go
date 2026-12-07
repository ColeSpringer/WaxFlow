package headcopy

import (
	"bytes"
	"slices"
	"testing"
)

// TestAhead: a copy of a head opens with its marker, is no whole stream, and
// has a stream with audio behind it; the format confirming that stream within
// Window, the marker is match enough, and otherwise it repeats Match bytes of
// the head, all of it where it is shorter. With no audio behind, nothing is a
// copy.
func TestAhead(t *testing.T) {
	head := slices.Concat([]byte("MPCK"), bytes.Repeat([]byte{1, 2, 3, 4, 5, 6, 7}, 20))
	whole := func(b []byte) bool { return len(b) == 77 }
	for _, tc := range []struct {
		name  string
		b     []byte
		opens bool
		want  bool
	}{
		{"40 bytes right ahead", head[:40], false, true},
		{"64 bytes, padded", slices.Concat(head[:64], make([]byte, 30)), false, true},
		{"40 bytes, padded", slices.Concat(head[:40], make([]byte, 10)), false, false},
		{"40 bytes, padded, the stream confirmed", slices.Concat(head[:40], make([]byte, 10)), true, true},
		{"the marker alone", slices.Concat(head[:4], make([]byte, 100)), false, false},
		{"another marker, the stream confirmed", slices.Concat([]byte("MP+\x07"), head[4:40]), true, false},
		{"a whole stream", head[:77], true, false},
		{"40 bytes, padded past the window, the stream confirmed", slices.Concat(head[:40], make([]byte, Window)), true, false},
		{"64 bytes, padded past the window", slices.Concat(head[:64], make([]byte, Window)), false, true},
	} {
		if Ahead(tc.b, head[:min(len(head), Match)], tc.opens, false, whole) {
			t.Errorf("%s: a copy of a head with no audio behind it", tc.name)
		}
		if got := Ahead(tc.b, head[:min(len(head), Match)], tc.opens, true, whole); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
