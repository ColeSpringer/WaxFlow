package oracletest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxlabel"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/cli/label"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/meta"
)

// TestTheEngineSaysWhatAnUnmeasuredParseDoesNot: the mapper leaves the audio
// unmeasured (cli/label), and on every audio file of the tree, whole and cut
// short, that parse reads the metadata a measured one does. It lacks only
// warnings a walk of the audio raises, and what those tell a user, damage or
// streams whose tags go unread, the engine's own read tells, or it refuses the
// file.
func TestTheEngineSaysWhatAnUnmeasuredParseDoesNot(t *testing.T) {
	exts := []string{".aac", ".aif", ".aifc", ".aiff", ".ape", ".flac", ".m4a", ".m4b", ".m4s", ".mka", ".mkv", ".mov", ".mp3", ".mp4",
		".mpc", ".oga", ".ogg", ".opus", ".wav", ".webm", ".wma", ".wv"}
	files := map[string][]byte{}
	for _, dir := range []string{"testdata", "container", "codec", "oracletest/testdata"} {
		err := filepath.WalkDir(filepath.Join("..", filepath.FromSlash(dir)), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !slices.Contains(exts, strings.ToLower(filepath.Ext(path))) {
				return err
			}
			files[path], err = os.ReadFile(path)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) < 300 {
		t.Fatalf("%d audio files found, want the tree's", len(files))
	}
	// No fixture is of tagged files joined end to end.
	files["joined.mp3"] = bytes.Repeat(files[filepath.Join("..", "testdata", "sine-id3.mp3")], 3)
	for path, raw := range maps.Clone(files) {
		ext := filepath.Ext(path)
		files[strings.TrimSuffix(path, ext)+" cut"+ext] = raw[:len(raw)*3/4]
	}

	walked := []waxlabel.WarningCode{waxlabel.WarnTruncatedAudio, waxlabel.WarnTrailingBytes, waxlabel.WarnPageGap, waxlabel.WarnChainedStream}
	metadata := func(d *waxlabel.Document) map[string]any {
		return map[string]any{"tags": d.Tags(), "families": d.Families(), "comments": d.Comments(), "lyrics": d.Lyrics(),
			"chapters": d.Chapters(), "pictures": d.Pictures(), "synced lyrics": d.SyncedLyrics(), "legacy content": d.LegacyContent(),
			"opaque": d.HasOpaqueLegacyContent(), "uncarried": d.HasUncarriedLegacyContent(), "filler": d.Capabilities().TextDefaultLanguage()}
	}
	damaged, joined, links := 0, 0, 0
	for path, raw := range files {
		measured, err := waxlabel.Parse(t.Context(), container.BytesSource(raw))
		got, gotErr := waxlabel.Parse(t.Context(), container.BytesSource(raw), waxlabel.WithUnmeasuredAudio())
		if fmt.Sprint(err) != fmt.Sprint(gotErr) {
			t.Errorf("%s: %v measured, %v unmeasured", path, err, gotErr)
		}
		if err != nil || gotErr != nil {
			continue
		}
		unmeasured := metadata(got)
		for what, m := range metadata(measured) {
			if u := unmeasured[what]; !reflect.DeepEqual(m, u) {
				t.Errorf("%s: %s reads %v, and unmeasured %v", path, what, m, u)
			}
		}
		left := got.Warnings()
		var lost []waxlabel.Warning
		for _, w := range measured.Warnings() {
			if i := slices.IndexFunc(left, func(l waxlabel.Warning) bool { return l.String() == w.String() }); i >= 0 {
				left = slices.Delete(left, i, i+1)
				continue
			}
			if lost = append(lost, w); !slices.Contains(walked, w.Code) {
				t.Errorf("%s: unmeasured lacks %s, which takes no walk to tell", path, w)
			}
		}
		if len(left) > 0 {
			t.Errorf("%s: unmeasured alone warns %v", path, left)
		}
		if len(lost) == 0 {
			continue
		}
		res, err := waxflow.New().Transcode(t.Context(), container.BytesSource(raw), strings.TrimPrefix(filepath.Ext(path), "."),
			io.Discard, waxflow.TranscodeOptions{Format: "wav"})
		if err != nil {
			continue
		}
		for _, w := range lost {
			switch {
			case w.Code == waxlabel.WarnChainedStream:
				if got, want := res.JoinedTags(), unreadLinks(t, raw); got != want {
					t.Errorf("%s: the engine counts %d links whose tags go unread, want %d", path, got, want)
				}
				for i, s := range res.Joined {
					doc, err := waxlabel.Parse(t.Context(), io.NewSectionReader(bytes.NewReader(raw), s.Offset, s.End-s.Offset))
					if err != nil {
						t.Errorf("%s: link %d, bytes %d to %d, is no file of its own: %v", path, i, s.Offset, s.End, err)
						continue
					}
					if n := doc.Properties().First().TotalSamples; n == 0 {
						t.Errorf("%s: link %d is listed and holds no audio", path, i)
					}
					if want := i > 0 && len(doc.Families()) > 0; s.Unread != want {
						t.Errorf("%s: link %d's tags go unread %v, want %v", path, i, s.Unread, want)
					}
				}
				links += len(res.Joined)
				joined++
			case strings.Contains(w.Message, "between joined"):
				if res.JoinedTags() == 0 {
					t.Errorf("%s: unmeasured %s goes untold", path, w)
				}
				joined++
			default:
				if len(res.InputWarnings) == 0 {
					t.Errorf("%s: unmeasured %s goes untold", path, w)
				}
				damaged++
			}
		}
	}
	if damaged < 20 || joined < 10 || links < 20 {
		t.Errorf("%d warnings of damage and %d of joined streams were lost, and %d links listed: too few to show who tells them", damaged, joined, links)
	}
}

// TestJoinedTagsAreThoseNothingReads: of three chapters joined into one MP3 or
// ADTS file, in every mix of the ways real tools tag them, the engine counts
// those whose title the mapper does not read of the whole. So it does where the
// joined file was then tagged as a whole, at one end or at both, over what its
// first and last chapter had there. Which title is read is the library's rule:
// that of the ID3v2 tag the file opens with, else of the APEv2 tag, else of the
// ID3v1 tag it ends with. Each chapter is listed by the bytes that were joined,
// which the mapper reads as it reads the chapter's own file.
func TestJoinedTagsAreThoseNothingReads(t *testing.T) {
	front := func(title string) []byte {
		return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, byte(11 + len(title))}, []byte("TIT2\x00\x00\x00"),
			[]byte{byte(1 + len(title)), 0, 0, 0}, []byte(title))
	}
	behind := func(title string) []byte {
		b := make([]byte, 128)
		copy(b[copy(b, "TAG"):33], title)
		return b
	}
	// ape is an APEv2 tag as mp3gain and foobar2000 leave one: a header, the
	// items and a footer.
	ape := func(items ...string) []byte {
		var b []byte
		for i := 0; i < len(items); i += 2 {
			b = binary.LittleEndian.AppendUint64(b, uint64(len(items[i+1])))
			b = append(append(append(b, items[i]...), 0), items[i+1]...)
		}
		end := func(flags uint32) []byte {
			e := binary.LittleEndian.AppendUint32([]byte("APETAGEX"), 2000)
			e = binary.LittleEndian.AppendUint32(e, uint32(len(b)+32))
			e = binary.LittleEndian.AppendUint32(e, uint32(len(items)/2))
			return append(binary.LittleEndian.AppendUint32(e, flags), make([]byte, 8)...)
		}
		return slices.Concat(end(0xA0000000), b, end(0x80000000))
	}
	gain := func(dB string) []byte {
		return ape("MP3GAIN_MINMAX", "169,220", "MP3GAIN_UNDO", "-010,-010,N", "REPLAYGAIN_TRACK_GAIN", dB, "REPLAYGAIN_TRACK_PEAK", "0.621267")
	}
	titled := func(title string) []byte { return ape("Title", title, "Artist", "Some Author") }
	stamp := []byte("ID3\x04\x00\x00\x00\x00\x00\x18TSSE\x00\x00\x00\x0e\x00\x00\x03Lavf62.3.100\x00")
	level := []byte("ID3\x04\x00\x00\x00\x00\x00\x2dTXXX\x00\x00\x00\x23\x00\x00\x00replaygain_track_gain\x00+0.740000 dB")
	none := func(string) []byte { return nil }
	always := func(b []byte) func(string) []byte { return func(string) []byte { return b } }
	kinds := []chapterKind{
		{"no tag", none, none},
		{"a stamp", always(stamp), none},
		{"levels in ID3v2", always(level), none},
		{"levels in APEv2", none, always(gain("+0.740000 dB"))},
		{"ID3v2", front, none},
		{"ID3v1", none, behind},
		{"ID3v2 and ID3v1", front, behind},
		{"APEv2", none, titled},
		{"APEv2 and ID3v1", none, func(title string) []byte { return slices.Concat(titled(title), behind(title)) }},
	}
	const whole = "The Whole Book, Read By Its Author And Many More"
	tags := []wholeTag{
		{"left as it is", nil, nil},
		{"tagged in ID3v2", front(whole), nil},
		{"tagged in ID3v2 and ID3v1", front(whole), behind(whole)},
		{"tagged in ID3v2, APEv2 and ID3v1", front(whole), slices.Concat(titled(whole), behind(whole))},
	}
	t.Run("mp3", func(t *testing.T) {
		joinedTagMixes(t, "mp3", filepath.Join("..", "testdata", "sine-cbr128.mp3"), 22050, tags, kinds)
	})
	t.Run("aac", func(t *testing.T) {
		joinedTagMixes(t, "aac", filepath.Join("..", "container", "adts", "testdata", "stereo.aac"), 8192, tags, kinds)
	})
}

// joinedTagMixes holds every mix of kinds over three copies of the file at path,
// of that many samples, under each of tags, to what
// TestJoinedTagsAreThoseNothingReads says.
func joinedTagMixes(t *testing.T, ext, path string, samples int64, tags []wholeTag, kinds []chapterKind) {
	audio, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n, wrong, chapters := 0, 0, []string{"one", "two", "three"}
mixes:
	for i := range len(tags) * len(kinds) * len(kinds) * len(kinds) {
		tag := tags[i%len(tags)]
		i /= len(tags)
		var raw []byte
		var want []container.JoinedStream
		mix, held := []string{tag.name}, map[string]bool{}
		for c, title := range chapters {
			k := kinds[i%len(kinds)]
			i /= len(kinds)
			at, after := k.front(title), k.behind(title)
			if c > 0 && len(at) == 0 && ext == "aac" && bytes.HasSuffix(raw, audio) {
				continue mixes // only a tag tells where another ADTS stream opens
			}
			if c == 0 && tag.front != nil {
				at = tag.front
			}
			if c == 2 && tag.behind != nil {
				after = tag.behind
			}
			s := container.JoinedStream{Start: int64(c) * samples, Samples: samples, Offset: int64(len(raw))}
			raw = slices.Concat(raw, at, audio, after)
			s.End = int64(len(raw))
			want = append(want, s)
			mix = append(mix, k.name)
			held[title] = bytes.Contains(slices.Concat(at, after), []byte(title))
		}
		info, err := label.New().Read(t.Context(), container.BytesSource(raw), ext, meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for c, title := range chapters {
			want[c].Unread = held[title] && !slices.Contains(info.Tags["TITLE"], title)
		}
		if n++; len(info.Tags["TITLE"]) > 1 {
			t.Errorf("%s: the mapper reads the titles %q of one file", strings.Join(mix, ", "), info.Tags["TITLE"])
		}
		med, err := format.Open(container.BytesSource(raw), ext, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := format.WalkMedia(t.Context(), med); err != nil {
			t.Fatal(err)
		}
		if got := med.Info().Joined; !slices.Equal(got, want) {
			if wrong++; wrong <= 20 {
				t.Errorf("%s: the engine lists %+v, and the mapper reads %q of the whole; want %+v",
					strings.Join(mix, ", "), got, info.Tags["TITLE"], want)
			}
		}
		// The second's tags are its own under every tag of the whole.
		second := io.NewSectionReader(bytes.NewReader(raw), want[1].Offset, want[1].End-want[1].Offset)
		own, err := label.New().Read(t.Context(), second, ext, meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := own.Tags["TITLE"]; len(got) > 1 || slices.Contains(got, chapters[1]) != held[chapters[1]] {
			t.Errorf("%s: the mapper reads the titles %q of the second chapter's bytes, tagged %v", strings.Join(mix, ", "), got, held[chapters[1]])
		}
		med.Close()
	}
	if wrong > 0 || n < 1000 {
		t.Errorf("%d of %d mixes listed wrong; want none of a thousand or more", wrong, n)
	}
}

// chapterKind is a way a chapter is tagged: what stands in front of its audio
// and behind it for a title.
type chapterKind struct {
	name          string
	front, behind func(title string) []byte
}

// wholeTag is what a joined file was tagged with as a whole, at each end, nil
// where it keeps the chapter's own.
type wholeTag struct {
	name          string
	front, behind []byte
}

// unreadLinks is how many links of a chained Ogg file, behind the first that
// plays, play and hold tags, as the library reads each link alone.
func unreadLinks(t *testing.T, raw []byte) (n int) {
	t.Helper()
	playing := false
	for len(raw) > 0 {
		end, first := 0, true // the link's first pages run together
		for end+27 < len(raw) && string(raw[end:end+4]) == "OggS" && (first || raw[end+5]&2 == 0) {
			first = first && raw[end+5]&2 != 0
			size := 27 + int(raw[end+26])
			for _, l := range raw[end+27 : min(end+size, len(raw))] {
				size += int(l)
			}
			end += size
		}
		if end == 0 {
			break // damage, or what is left of a cut page
		}
		end = min(end, len(raw))
		doc, err := waxlabel.Parse(t.Context(), container.BytesSource(raw[:end]))
		if raw = raw[end:]; err != nil || doc.Properties().First().TotalSamples == 0 {
			continue
		}
		if playing && len(doc.Families()) > 0 {
			n++
		}
		playing = true
	}
	return n
}
