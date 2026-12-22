package mp4_test

import (
	"bytes"
	"encoding/binary"
	"maps"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/mp4"
)

// GStreamer's mp4mux and qtmux (Rhythmbox, Sound Juicer, SoundConverter) put a
// file's tags and cover in the sound track's own udta. Made with GStreamer
// 1.28.2 from a FLAC tagged and given a cover by flac 1.5.0:
//
//	gst-launch-1.0 filesrc location=src.flac ! decodebin ! audioconvert \
//	    ! avenc_aac bitrate=32000 ! aacparse ! mp4mux ! filesink location=gst-trak-tags.m4a
//
// gst-trak-tags-frag.m4a has mp4mux fragment-duration=100, and
// gst-trak-tags-retagged.m4a is the first after mutagen 1.47.0 set its title
// and date, which it writes to the movie's store, leaving the track's as it was.
var gstTags = map[string][]string{
	"TITLE": {"Song"}, "ARTIST": {"Band"}, "ALBUM": {"Record"}, "ALBUMARTIST": {"Bands"}, "TRACKNUMBER": {"3"}, "TRACKTOTAL": {"12"},
	"DISCNUMBER": {"1"}, "GENRE": {"Rock"}, "COMPOSER": {"Writer"}, "COMMENT": {"hello"},
}

func tagsOf(t *testing.T, raw []byte) map[string][]string {
	t.Helper()
	d, err := mp4.NewDemuxer(container.BytesSource(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	return d.Tags()
}

// TestTagsInTheSoundTrackAreRead: the track's own store gives the keys no
// store of the movie holds, so an edit made in the movie's wins over the
// value it left behind.
func TestTagsInTheSoundTrackAreRead(t *testing.T) {
	retagged := maps.Clone(gstTags)
	retagged["TITLE"], retagged["RECORDINGDATE"] = []string{"New Song"}, []string{"2024"}
	for _, tc := range []struct {
		name string
		want map[string][]string
	}{
		{"gst-trak-tags.m4a", gstTags}, {"gst-trak-tags-frag.m4a", gstTags}, {"gst-trak-tags-retagged.m4a", retagged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tagsOf(t, readFixture(t, tc.name)); !maps.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("tags = %v\nwant   %v", got, tc.want)
			}
		})
	}
}

// TestTrackTagsSurviveACutInTheCover: a download cut inside the track's own
// udta keeps each item that ends ahead of the cut, as one cut in the movie's
// does, so one cut in the cover, the last item, keeps them all.
func TestTrackTagsSurviveACutInTheCover(t *testing.T) {
	raw := readFixture(t, "gst-trak-tags.m4a")
	item := func(name string) [2]int { return boxSpan(t, raw, "moov", "trak", "udta", "meta", "ilst", name) }
	udta, album, title, covr := boxSpan(t, raw, "moov", "trak", "udta"), item("\xa9alb"), item("\xa9nam"), item("covr")
	for cut := udta[0]; cut < udta[1]; cut++ {
		got := tagsOf(t, raw[:cut])
		if has := got["ALBUM"] != nil; has != (cut >= album[1]) {
			t.Fatalf("cut at %d: album read %v, its item ends at %d", cut, has, album[1])
		}
		if has := got["TITLE"] != nil; has != (cut >= title[1]) {
			t.Fatalf("cut at %d: title read %v, its item ends at %d", cut, has, title[1])
		}
		if cut >= covr[0] && !maps.EqualFunc(got, gstTags, slices.Equal) {
			t.Fatalf("cut at %d, in the cover: tags = %v, want %v", cut, got, gstTags)
		}
	}
}

// TestOnlyTheSoundTracksTagsAreRead: a store in a track this build does not
// play describes another stream.
func TestOnlyTheSoundTracksTagsAreRead(t *testing.T) {
	raw := readFixture(t, "gst-trak-tags.m4a")
	// The handler says what the track is: as video it is passed over, and the
	// sound track laid behind it, with no store of its own, is the one played.
	moov, trak := boxSpan(t, raw, "moov"), boxSpan(t, raw, "moov", "trak")
	udta := boxSpan(t, raw, "moov", "trak", "udta")
	if moov[1] != len(raw) {
		t.Fatal("the fixture's moov is not its last box")
	}
	video := bytes.Clone(raw[trak[0]:trak[1]])
	i := bytes.Index(video, []byte("soun"))
	copy(video[i:], "vide")
	sound := bytes.Clone(raw[trak[0]:udta[0]])
	binary.BigEndian.PutUint32(sound, uint32(len(sound)))
	out := slices.Concat(raw[:trak[0]], video, sound, raw[trak[1]:])
	binary.BigEndian.PutUint32(out[moov[0]:], uint32(moov[1]-moov[0]+len(sound)))
	if got := tagsOf(t, out); len(got) != 0 {
		t.Errorf("tags = %v, want none", got)
	}
}
