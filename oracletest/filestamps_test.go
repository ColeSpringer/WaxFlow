package oracletest

import (
	"slices"
	"testing"

	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxflow/internal/meta"
)

// TestFileStampsAreTheLibrarys: what a file output leaves behind of its
// source's tags (meta.WithoutFileStamps) is what the tag library's copy leaves
// out as describing the source file, but for the ones an encode of the same
// audio keeps true: its loudness, who encoded the source and how, its
// fingerprint and its speakers. The library's copy carries the encoder's
// settings where dBpoweramp, Picard and Matroska name them, a named entry. The
// list there is written by hand, since the root module imports no library.
func TestFileStampsAreTheLibrarys(t *testing.T) {
	stillTrue := []string{"REPLAYGAIN_TRACK_GAIN", "REPLAYGAIN_TRACK_PEAK", "REPLAYGAIN_ALBUM_GAIN", "REPLAYGAIN_ALBUM_PEAK",
		"REPLAYGAIN_REFERENCE_LOUDNESS", "REPLAYGAIN_TRACK_RANGE", "REPLAYGAIN_ALBUM_RANGE", "R128_TRACK_GAIN", "R128_ALBUM_GAIN",
		"ENCODEDBY", "ENCODING_HISTORY", "ACOUSTID_FINGERPRINT", "WAVEFORMATEXTENSIBLE_CHANNEL_MASK"}
	stamps := []string{"ENCODER", "ENCODER_OPTIONS", "TLEN", "MP3GAIN_UNDO", "MP3GAIN_MINMAX", "MP3GAIN_ALBUM_MINMAX",
		"ITUNSMPB", "ITUNNORM", "ENCODING PARAMS", "ENCODING_PARAMS", "MAJOR_BRAND", "MINOR_VERSION", "COMPATIBLE_BRANDS",
		"HANDLER_NAME", "VENDOR_ID", "COM.ANDROID.VERSION", "MEDIAFOUNDATIONVERSION", "ISVBR", "WMFSDKVERSION", "WMFSDKNEEDED",
		"DEVICECONFORMANCETEMPLATE", "WMADRCPEAKREFERENCE", "WMADRCPEAKTARGET", "WMADRCAVERAGEREFERENCE", "WMADRCAVERAGETARGET",
		"WM/WMADRCPEAKREFERENCE", "WM/WMADRCPEAKTARGET", "WM/WMADRCAVERAGEREFERENCE", "WM/WMADRCAVERAGETARGET",
		"BPS", "DURATION", "NUMBER_OF_FRAMES", "NUMBER_OF_BYTES", "BPS-ENG", "DURATION-ENG", "NUMBER_OF_FRAMES-ENG", "NUMBER_OF_BYTES-ENG",
		"SOURCE_ID-ENG", "_STATISTICS_WRITING_APP", "_STATISTICS_WRITING_DATE_UTC-ENG", "_STATISTICS_TAGS"}
	settings := []string{"ENCODER SETTINGS", "ENCODERSETTINGS", "ENCODER_SETTINGS"}
	work := []string{"TITLE", "ARTIST", "ALBUM", "SOURCE_ID", "SOURCEMEDIA", "ISRC", "ACOUSTID_ID", "COMMENT", "BPM", "CONTENTRATING"}
	tags := map[string][]string{}
	for _, k := range slices.Concat(stillTrue, stamps, settings, work) {
		tags[k] = []string{"v"}
	}
	left := meta.WithoutFileStamps(&meta.Info{Tags: tags}).Tags
	for k := range tags {
		_, carried := left[k]
		own := tag.Key(k).DescribesOwnAudio()
		if slices.Contains(settings, k) {
			if carried || own {
				t.Errorf("%s: carried %v, the library's own %v; the entry names it left behind here and not there", k, carried, own)
			}
			continue
		}
		if want := !own || slices.Contains(stillTrue, k); carried != want {
			t.Errorf("%s: carried %v; the library says it describes the file: %v", k, carried, own)
		}
	}
}
