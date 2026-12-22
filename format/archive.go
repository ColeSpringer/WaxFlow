package format

import "bytes"

// packings names the archives albums are shared in, each by its magic and where
// that lies. All of them store what they cannot shrink as it is.
var packings = []struct {
	at          int
	magic, name string
}{
	{0, "PK\x03\x04", "a ZIP archive"},
	{0, "Rar!\x1A\x07", "a RAR archive"},
	{0, "7z\xBC\xAF\x27\x1C", "a 7z archive"},
	{257, "ustar", "a tar archive"},
}

// packing names the archive head opens, "" for none. An album download's zip
// holds its MP3s whole behind a short header, where a search for a stream
// behind leading bytes finds the first and plays it as the file.
func packing(head []byte) string {
	for _, p := range packings {
		if len(head) > p.at && bytes.HasPrefix(head[p.at:], []byte(p.magic)) {
			return p.name
		}
	}
	return ""
}
