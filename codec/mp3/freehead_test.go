package mp3

import "testing"

func TestFreeFormatHead(t *testing.T) {
	for _, tc := range []struct {
		name string
		head []byte
		want bool
	}{
		{"free MPEG-1", []byte{0xFF, 0xFB, 0x00, 0xC4}, true},
		{"free MPEG-2", []byte{0xFF, 0xF3, 0x04, 0xC4}, true},
		{"128 kbit/s", []byte{0xFF, 0xFB, 0x90, 0x00}, false},
		{"forbidden index", []byte{0xFF, 0xFB, 0xF0, 0x00}, false},
		{"Layer II", []byte{0xFF, 0xFD, 0x00, 0xC4}, false},
		{"no sync", []byte{0x00, 0xFB, 0x00, 0xC4}, false},
		{"short", []byte{0xFF, 0xFB}, false},
		{"nil", nil, false},
	} {
		if got := FreeFormatHead(tc.head); got != tc.want {
			t.Errorf("%s: FreeFormatHead = %v, want %v", tc.name, got, tc.want)
		}
	}
}
