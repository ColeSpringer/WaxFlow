// Package filestamp tells the tags that speak of a recording from those tools
// leave about the file they wrote (Is), all false on another encoding of the
// same audio, and about how loud it plays (Level). ffmpeg carries most of the
// first into any format it converts a file to. What still holds is not among
// them: who encoded the source, its coding history, and its fingerprint, which
// names the recording and is exact wherever the samples are.
package filestamp

import "strings"

var stamps = map[string]bool{
	// The encoder that wrote the file and how it was run, as opusenc,
	// dBpoweramp, Picard, foobar2000 and Matroska name that, mp3gain's record of
	// the steps it moved the frames by (undoing it on another encode would shift
	// a level that was never moved), and the length an ID3 tag states.
	"ENCODER": true, "ENCODER_OPTIONS": true, "ENCODER SETTINGS": true, "ENCODERSETTINGS": true, "ENCODING SETTINGS": true,
	"ENCODER_SETTINGS": true, "ENCODING_SETTINGS": true, "TLEN": true,
	"MP3GAIN_UNDO": true, "MP3GAIN_MINMAX": true, "MP3GAIN_ALBUM_MINMAX": true,
	// What iTunes says of its encode, and an MP4 of its container.
	"ITUNSMPB": true, "ITUNNORM": true, "ENCODING PARAMS": true, "ENCODING_PARAMS": true,
	"MAJOR_BRAND": true, "MINOR_VERSION": true, "COMPATIBLE_BRANDS": true, "HANDLER_NAME": true, "VENDOR_ID": true,
	"COM.ANDROID.VERSION": true,
	// Windows' WMA encoders'.
	"MEDIAFOUNDATIONVERSION": true, "ISVBR": true, "WMFSDKVERSION": true, "WMFSDKNEEDED": true, "DEVICECONFORMANCETEMPLATE": true,
	"WMADRCPEAKREFERENCE": true, "WMADRCPEAKTARGET": true, "WMADRCAVERAGEREFERENCE": true, "WMADRCAVERAGETARGET": true,
	"WM/WMADRCPEAKREFERENCE": true, "WM/WMADRCPEAKTARGET": true, "WM/WMADRCAVERAGEREFERENCE": true, "WM/WMADRCAVERAGETARGET": true,
	// The statistics mkvmerge and ffmpeg keep of a Matroska track.
	"BPS": true, "DURATION": true, "NUMBER_OF_FRAMES": true, "NUMBER_OF_BYTES": true,
}

// Is reports whether key, in upper case, names a file stamp. A track's
// statistics are listed under _STATISTICS_ names, and older mkvmerge and
// MakeMKV give each the language "eng", which ffmpeg spells behind the name;
// MakeMKV's SOURCE_ID is one of them only so, the plain name being where a
// download came from.
func Is(key string) bool {
	return stamps[key] || stamps[strings.TrimSuffix(key, "-ENG")] || key == "SOURCE_ID-ENG" || strings.HasPrefix(key, "_STATISTICS_")
}

// Level reports whether key, in upper case, names a figure a loudness scan
// left, true of the stream it scanned at the level it had.
func Level(key string) bool {
	return strings.HasPrefix(key, "REPLAYGAIN_") || strings.HasPrefix(key, "R128_")
}

// Speaks reports whether key, in upper case, says something of the recording:
// it names neither a file stamp nor a level.
func Speaks(key string) bool { return !Is(key) && !Level(key) }
