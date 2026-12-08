package trailer

import (
	"bytes"
	"strconv"
	"strings"
)

// ID3v1Len is the fixed size of an ID3v1 tag.
const ID3v1Len = id3v1Len

// ReadID3v1 reads b as an ID3v1 or ID3v1.1 tag, under the keys the tag library
// reads one under, and reports false where b is not one. Past the "TAG"
// magic, b has to hold together as text: a year of digits, spaces or NULs
// and text fields with no control bytes, so bytes that merely open with the
// magic are not taken for a tag. A field ends at its first NUL; its trailing
// spaces are padding. Empty fields are left out, and a genre number past the
// table names nothing.
//
// A demuxer that finds the tag where the tag library reads none (behind a
// WAV or AIFF chunk) surfaces these as its container tags: the same floor as
// every legacy block, which the fold applies only to keys the mapper's tags
// do not hold.
func ReadID3v1(b []byte) (map[string][]string, bool) {
	if len(b) != id3v1Len || string(b[:3]) != "TAG" {
		return nil, false
	}
	// ID3v1.1 keeps a track number in the comment's last byte behind a NUL.
	comment := b[97:127]
	track := 0
	if comment[28] == 0 && comment[29] != 0 {
		track = int(comment[29])
		comment = comment[:28]
	}
	for _, c := range b[93:97] {
		if (c < '0' || c > '9') && c != ' ' && c != 0 {
			return nil, false
		}
	}
	if !textual(b[3:93]) || !textual(comment) {
		return nil, false
	}
	tags := map[string][]string{}
	add := func(key, v string) {
		if v != "" {
			tags[key] = []string{v}
		}
	}
	add("TITLE", v1Field(b[3:33]))
	add("ARTIST", v1Field(b[33:63]))
	add("ALBUM", v1Field(b[63:93]))
	add("RECORDINGDATE", v1Field(b[93:97]))
	add("COMMENT", v1Field(comment))
	if g := int(b[127]); g < len(Genres) {
		add("GENRE", Genres[g])
	}
	if track > 0 {
		add("TRACKNUMBER", strconv.Itoa(track))
	}
	return tags, true
}

// textual reports whether b holds no control byte a Latin-1 text field never
// does: NUL, tab, CR and LF pass, as does every byte from 0x20 up but DEL.
func textual(b []byte) bool {
	for _, c := range b {
		if c < 0x20 && c != 0 && c != '\t' && c != '\n' && c != '\r' || c == 0x7f {
			return false
		}
	}
	return true
}

// v1Field decodes a Latin-1 field up to its first NUL, trailing spaces off.
func v1Field(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	var s strings.Builder
	for _, c := range b {
		s.WriteRune(rune(c))
	}
	return strings.TrimRight(s.String(), " ")
}

// Genres is the ID3v1 numeric genre table with the Winamp extensions (0 to
// 191).
var Genres = [...]string{
	"Blues", "Classic Rock", "Country", "Dance", "Disco", "Funk", "Grunge",
	"Hip-Hop", "Jazz", "Metal", "New Age", "Oldies", "Other", "Pop", "R&B",
	"Rap", "Reggae", "Rock", "Techno", "Industrial", "Alternative", "Ska",
	"Death Metal", "Pranks", "Soundtrack", "Euro-Techno", "Ambient", "Trip-Hop",
	"Vocal", "Jazz+Funk", "Fusion", "Trance", "Classical", "Instrumental",
	"Acid", "House", "Game", "Sound Clip", "Gospel", "Noise", "Alt. Rock",
	"Bass", "Soul", "Punk", "Space", "Meditative", "Instrumental Pop",
	"Instrumental Rock", "Ethnic", "Gothic", "Darkwave", "Techno-Industrial",
	"Electronic", "Pop-Folk", "Eurodance", "Dream", "Southern Rock", "Comedy",
	"Cult", "Gangsta Rap", "Top 40", "Christian Rap", "Pop/Funk", "Jungle",
	"Native American", "Cabaret", "New Wave", "Psychedelic", "Rave",
	"Showtunes", "Trailer", "Lo-Fi", "Tribal", "Acid Punk", "Acid Jazz",
	"Polka", "Retro", "Musical", "Rock & Roll", "Hard Rock", "Folk",
	"Folk-Rock", "National Folk", "Swing", "Fast-Fusion", "Bebop", "Latin",
	"Revival", "Celtic", "Bluegrass", "Avantgarde", "Gothic Rock",
	"Progressive Rock", "Psychedelic Rock", "Symphonic Rock", "Slow Rock",
	"Big Band", "Chorus", "Easy Listening", "Acoustic", "Humour", "Speech",
	"Chanson", "Opera", "Chamber Music", "Sonata", "Symphony", "Booty Bass",
	"Primus", "Porn Groove", "Satire", "Slow Jam", "Club", "Tango", "Samba",
	"Folklore", "Ballad", "Power Ballad", "Rhythmic Soul", "Freestyle", "Duet",
	"Punk Rock", "Drum Solo", "A Cappella", "Euro-House", "Dance Hall", "Goa",
	"Drum & Bass", "Club-House", "Hardcore", "Terror", "Indie", "BritPop",
	"Afro-Punk", "Polsk Punk", "Beat", "Christian Gangsta Rap", "Heavy Metal",
	"Black Metal", "Crossover", "Contemporary Christian", "Christian Rock",
	"Merengue", "Salsa", "Thrash Metal", "Anime", "JPop", "Synthpop",
	"Abstract", "Art Rock", "Baroque", "Bhangra", "Big Beat", "Breakbeat",
	"Chillout", "Downtempo", "Dub", "EBM", "Eclectic", "Electro", "Electroclash",
	"Emo", "Experimental", "Garage", "Global", "IDM", "Illbient",
	"Industro-Goth", "Jam Band", "Krautrock", "Leftfield", "Lounge",
	"Math Rock", "New Romantic", "Nu-Breakz", "Post-Punk", "Post-Rock",
	"Psytrance", "Shoegaze", "Space Rock", "Trop Rock", "World Music",
	"Neoclassical", "Audiobook", "Audio Theatre", "Neue Deutsche Welle",
	"Podcast", "Indie Rock", "G-Funk", "Dubstep", "Garage Rock", "Psybient",
}
