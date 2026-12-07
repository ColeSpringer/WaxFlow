// Package headcopy tells a stream from a copy of its head a tagger left ahead
// of it, for formats whose streams open with a marker they hold nowhere else
// (Monkey's Audio, Musepack): by the format layer's rule (format pastCopies),
// the tag library's, and where that does not reach, by the copy's bytes.
package headcopy

const (
	// MarkerLen is how many bytes of a marker two of one kind share, the
	// version byte behind Musepack's "MP+" among them.
	MarkerLen = 4
	// Match is how many bytes of the stream's head a copy repeats where
	// nothing confirms a stream behind it.
	Match = 64
	// Window is how far ahead of a stream the format layer and the tag
	// library pass a copy for its marker alone.
	Window = 64 << 10
)

// Ahead reports whether b, the bytes from one marker of a format up to the
// next, are a copy of the head of the stream that opens at the next, cut
// short. That stream must hold audio (audio): its header and its first audio
// packet or frame, whole, or a cut stream would pass for a copy of a stub of
// its head. The bytes open with its marker and hold no stream to its end
// (whole), and either the format confirms the stream there by its structure
// (opens), within Window, or they repeat its first Match bytes, all of b
// where it is shorter. head is up to Match bytes from the next marker on.
func Ahead(b, head []byte, opens, audio bool, whole func([]byte) bool) bool {
	if !audio {
		return false
	}
	same := 0
	for same < len(b) && same < len(head) && b[same] == head[same] {
		same++
	}
	if same < MarkerLen || whole(b) {
		return false
	}
	return opens && len(b) <= Window || same >= min(Match, len(b))
}
