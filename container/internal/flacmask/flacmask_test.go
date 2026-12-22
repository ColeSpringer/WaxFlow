package flacmask

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
)

const (
	front   = audio.FrontLeft | audio.FrontRight
	four0   = front | audio.FrontCenter | audio.BackCenter
	two1    = front | audio.LowFrequency
	side51  = front | audio.FrontCenter | audio.LowFrequency | audio.SideLeft | audio.SideRight
	wide71  = front | audio.FrontCenter | audio.LowFrequency | audio.BackLeft | audio.BackRight | audio.FrontLeftOfCenter | audio.FrontRightOfCenter
	back61  = front | audio.FrontCenter | audio.LowFrequency | audio.BackLeft | audio.BackRight | audio.BackCenter
	quadSde = front | audio.SideLeft | audio.SideRight
)

// body is a VORBIS_COMMENT block's body holding comments.
func body(comments ...string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 4)
	b = append(b, "test"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(comments)))
	for _, c := range comments {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(c)))
		b = append(b, c...)
	}
	return b
}

func TestLayout(t *testing.T) {
	mask := func(v string) []byte { return body("TITLE=x", Tag+"="+v, "ARTIST=y") }
	whole := mask("0x0107")
	for _, tc := range []struct {
		name     string
		comment  []byte
		channels int
		want     audio.ChannelMask
	}{
		{"as flac pads it", mask("0x0107"), 4, four0},
		{"as ffmpeg writes it", mask("0x107"), 4, four0},
		{"another case", body(strings.ToLower(Tag) + "=0X00fF"), 8, wide71},
		{"2.1", mask("0xb"), 3, two1},
		{"behind an empty comment", body("", Tag+"=0x107"), 4, four0},
		{"no comment", body(), 4, audio.DefaultLayout(4)},
		{"no block", nil, 4, audio.DefaultLayout(4)},
		{"no tag", body("TITLE=x"), 4, audio.DefaultLayout(4)},
		{"no speakers at all", mask("0x0"), 4, audio.DefaultLayout(4)},
		{"fewer speakers than channels", mask("0x3"), 4, audio.DefaultLayout(4)},
		{"not a mask", mask("quad"), 4, audio.DefaultLayout(4)},
		{"a speaker nothing names", mask("0x80000007"), 4, audio.DefaultLayout(4)},
		{"cut inside the tag", whole[:len(whole)-14], 4, audio.DefaultLayout(4)},
		// One pair of surrounds is one pair, side or back.
		{"5.1 with side surrounds", mask("0x060F"), 6, audio.DefaultLayout(6)},
		{"5.1", mask("0x003F"), 6, audio.DefaultLayout(6)},
		{"quad with side surrounds", mask("0x603"), 4, audio.DefaultLayout(4)},
		{"6.1 with back surrounds", mask("0x13F"), 7, audio.DefaultLayout(7)},
		// Mono and stereo play as they do whatever the tag calls them.
		{"mono called left", mask("0x1"), 1, audio.DefaultLayout(1)},
		{"stereo called surrounds", mask("0x600"), 2, audio.DefaultLayout(2)},
	} {
		if got := Layout(tc.comment, tc.channels); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFit(t *testing.T) {
	title := container.Tag{Key: "TITLE", Value: "x"}
	carried := func(v string) container.Tag { return container.Tag{Key: Tag, Value: v} }
	for _, tc := range []struct {
		name   string
		tags   []container.Tag
		layout audio.ChannelMask
		kept   []container.Tag
		add    string
	}{
		{"FLAC's own", []container.Tag{title}, audio.DefaultLayout(4), []container.Tag{title}, ""},
		{"undeclared", []container.Tag{title}, 0, []container.Tag{title}, ""},
		{"named", []container.Tag{title}, four0, []container.Tag{title}, Tag + "=0x0107"},
		{"carried", []container.Tag{carried("0x107"), title}, four0, []container.Tag{carried("0x107"), title}, ""},
		{"carried for others", []container.Tag{carried("0x603"), title}, four0, []container.Tag{title}, Tag + "=0x0107"},
		{"carried for another count", []container.Tag{carried("0x3F"), title}, audio.DefaultLayout(4), []container.Tag{title}, ""},
		{"carried twice", []container.Tag{carried("0x107"), carried("0x107")}, four0, []container.Tag{carried("0x107")}, ""},
	} {
		kept, add := Fit(tc.tags, audio.Format{Channels: 4, Layout: tc.layout})
		if !slices.Equal(kept, tc.kept) || add != tc.add {
			t.Errorf("%s: %v and %q, want %v and %q", tc.name, kept, add, tc.kept, tc.add)
		}
	}
	// flac and ffmpeg both read six untagged channels as 5.1(side), and this
	// tree as 5.1, so what a WAV calls them is said.
	if _, add := Fit(nil, audio.Format{Channels: 6, Layout: side51}); add != Tag+"=0x060F" {
		t.Errorf("5.1(side): %q", add)
	}
	// A tag that came off a 5.1(side) FLAC, which reads as 5.1, stays.
	if kept, add := Fit([]container.Tag{carried("0x060F")}, audio.Format{Channels: 6, Layout: audio.DefaultLayout(6)}); len(kept) != 1 || add != "" {
		t.Errorf("5.1 carrying 5.1(side): %v and %q", kept, add)
	}
}

func TestOwn(t *testing.T) {
	for l, want := range map[audio.ChannelMask]bool{
		audio.DefaultLayout(4): true, quadSde: true, four0: false,
		audio.DefaultLayout(6): true, side51: true,
		audio.DefaultLayout(7): true, back61: true,
		audio.DefaultLayout(8): true, wide71: false,
		two1: false, audio.FrontLeft: true,
	} {
		if got := Own(audio.Format{Channels: l.Count(), Layout: l}); got != want {
			t.Errorf("%v is FLAC's own: %v, want %v", l, got, want)
		}
	}
	if !Own(audio.Format{Channels: 4}) {
		t.Error("an undeclared layout is not FLAC's own")
	}
}

func TestBlock(t *testing.T) {
	if b := Block(audio.Format{Channels: 4, Layout: audio.DefaultLayout(4)}); b != nil {
		t.Errorf("FLAC's own layout got a block, %x", b)
	}
	b := Block(audio.Format{Channels: 4, Layout: four0})
	if len(b) < 4 || b[0] != 0x80|CommentBlock || int(b[1])<<16|int(b[2])<<8|int(b[3]) != len(b)-4 {
		t.Fatalf("block %x is not a last VORBIS_COMMENT of its length", b)
	}
	if got := Layout(b[4:], 4); got != four0 {
		t.Errorf("the block reads back as %v", got)
	}
}
