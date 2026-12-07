package mp3

// FreeFormatHead reports whether b opens a Layer III frame whose header
// states no bit rate, the free format. Every reader sets a track's free-format
// flag by it, so they agree on which streams are.
func FreeFormatHead(b []byte) bool {
	h, err := ParseHeader(b)
	return err == nil && h.Bitrate == 0
}
