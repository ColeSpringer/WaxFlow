package id3

import (
	"bytes"
	"encoding/binary"
	"io"
	"reflect"
	"slices"
	"testing"
)

// mem is a Source over bytes that counts what is read of it.
type mem struct {
	b     []byte
	reads int
	bytes int64
}

func (m *mem) ReadAt(p []byte, off int64) (int, error) {
	m.reads++
	m.bytes += int64(len(p))
	if off >= int64(len(m.b)) {
		return 0, io.EOF
	}
	n := copy(p, m.b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *mem) Size() int64 { return int64(len(m.b)) }

func syncsafeOf(n int) []byte {
	return []byte{byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}
}

// frame is a frame of a tag of major whose size field states n, written
// sync-safe in v2.4 unless plain.
func frame(major byte, id string, body []byte, n int, plain bool) []byte {
	switch {
	case major == 2:
		return slices.Concat([]byte(id), []byte{byte(n >> 16), byte(n >> 8), byte(n)}, body)
	case major == 3 || plain:
		return slices.Concat([]byte(id), binary.BigEndian.AppendUint32(nil, uint32(n)), []byte{0, 0}, body)
	}
	return slices.Concat([]byte(id), syncsafeOf(n), []byte{0, 0}, body)
}

func text(major byte, id, s string) []byte {
	body := append([]byte{0}, s...)
	return frame(major, id, body, len(body), false)
}

// tag is a tag of major and flags holding body, declaring over bytes more
// than it holds.
func tag(major, flags byte, over int, body ...[]byte) []byte {
	b := slices.Concat(body...)
	return slices.Concat([]byte{'I', 'D', '3', major, 0, flags}, syncsafeOf(len(b)+over), b)
}

// TestWalkReadsWhatTheFramesSay: a title, an album and a track number come out of
// a tag in every encoding taggers write them in, and frames that name nothing
// leave them out or, where none says anything of a recording, nothing at all.
func TestWalkReadsWhatTheFramesSay(t *testing.T) {
	type says = map[string][]string
	flagged := text(4, "TIT2", "a")
	flagged[9] = 0x08 // compressed
	for _, tc := range []struct {
		name string
		tag  []byte
		want says
	}{
		{"mutagen, UTF-16", []byte("ID3\x03\x00\x00\x00\x00\x00FTIT2\x00\x00\x00\x13\x00\x00\x01\xff\xfe\x13\x04;\x040\x042\x040\x04 \x001\x00\x00\x00TRCK\x00\x00\x00\x06\x00\x00\x001/12\x00TALB\x00\x00\x00\x0f\x00\x00\x01\xff\xfe\x1a\x04=\x048\x043\x040\x04\x00\x00"),
			says{"TITLE": {"Глава 1"}, "ALBUM": {"Книга"}, "TRACKNUMBER": {"1/12"}}},
		{"mutagen, UTF-8, two titles", []byte("ID3\x04\x00\x00\x00\x00\x00PTIT2\x00\x00\x00\"\x00\x00\x03\xd0\x93\xd0\xbb\xd0\xb0\xd0\xb2\xd0\xb0 1\x00\xd0\x92\xd1\x82\xd0\xbe\xd1\x80\xd0\xbe\xd0\xb5 \xd0\xb8\xd0\xbc\xd1\x8f\x00TRCK\x00\x00\x00\x03\x00\x00\x001\x00TALB\x00\x00\x00\x0d\x00\x00\x03\xd0\x9a\xd0\xbd\xd0\xb8\xd0\xb3\xd0\xb0 \x00"),
			says{"TITLE": {"Глава 1", "Второе имя"}, "ALBUM": {"Книга"}, "TRACKNUMBER": {"1"}}},
		{"mutagen, UTF-16 with no mark", []byte("ID3\x04\x00\x00\x00\x00\x00\x1bTIT2\x00\x00\x00\x11\x00\x00\x02\x04\x13\x04;\x040\x042\x040\x00 \x001\x00\x00"),
			says{"TITLE": {"Глава 1"}}},
		{"kid3, no NUL behind", []byte("ID3\x03\x00\x00\x00\x00\x002TIT2\x00\x00\x00\x11\x00\x00\x01\xff\xfe\x13\x04;\x040\x042\x040\x04 \x001\x00TALB\x00\x00\x00\x0d\x00\x00\x01\xff\xfe\x1a\x04=\x048\x043\x040\x04"),
			says{"TITLE": {"Глава 1"}, "ALBUM": {"Книга"}}},
		{"Latin-1", tag(3, 0, 0, text(3, "TIT2", "\xc9t\xe9"), text(3, "TPE1", "Someone")), says{"TITLE": {"Été"}}},
		{"v2.2", tag(2, 0, 0, text(2, "TT2", "a"), text(2, "TAL", "b"), text(2, "TRK", "3")), says{"TITLE": {"a"}, "ALBUM": {"b"}, "TRACKNUMBER": {"3"}}},
		{"the first of two titles", tag(3, 0, 0, text(3, "TIT2", "a"), text(3, "TIT2", "b")), says{"TITLE": {"a"}}},
		{"a compressed frame", tag(4, 0, 0, flagged, text(4, "TALB", "b")), says{"ALBUM": {"b"}}},
		{"an artist alone", tag(3, 0, 0, text(3, "TPE1", "Someone")), says{}},
		{"frames that cannot be stepped over", tag(3, 0x80, 0, text(3, "TIT2", "a")), says{}},
		{"an empty title", tag(3, 0, 0, text(3, "TIT2", "")), nil},
		{"an encoder and a level", tag(3, 0, 0, text(3, "TSSE", "LAME"), text(3, "TXXX", "replaygain_track_gain\x00-3 dB")), nil},
		{"no frame", tag(3, 0, 0, make([]byte, 40)), nil},
	} {
		got, ok, err := Walk(&mem{b: tc.tag}, 0, int64(len(tc.tag)), nil)
		if err != nil || !ok || !reflect.DeepEqual(got.Says, tc.want) {
			t.Errorf("%s: says %q (%v, %v), want %q", tc.name, got.Says, ok, err, tc.want)
		}
	}
}

func TestWalkReadsWhereTheFramesAndPaddingEnd(t *testing.T) {
	stream := slices.Concat([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{0x55}, 400))
	frames3 := slices.Concat(text(3, "TIT2", "Tag Title"), text(3, "TALB", "Tag Album")) // 20 + 20
	two := frame(4, "COMM", slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("d"), 251)), 256, true)
	hi := frame(4, "COMM", slices.Concat([]byte("\x00eng\x00"), bytes.Repeat([]byte("c"), 195)), 200, true)
	runsOn := slices.Concat(text(3, "TIT2", "Tag Title"), frame(3, "TALB", []byte("\x00Tag Album"), 110, false))
	for _, tc := range []struct {
		name     string
		raw      []byte
		declared int64
		readings []Reading
	}{
		{"true size", slices.Concat(tag(3, 0, 0, frames3), stream), 50,
			[]Reading{{End: 50, Frames: 50, Final: 30, Last: 30}}},
		{"padding", slices.Concat(tag(3, 0, 0, frames3, make([]byte, 300)), stream), 350,
			[]Reading{{End: 350, Frames: 50, Final: 30, Last: 30}}},
		{"past the end", slices.Concat(tag(3, 0, 5000, frames3), stream), 5050,
			[]Reading{{End: 50, Frames: 50, Final: 30, Last: 30}}},
		{"over by 100", slices.Concat(tag(3, 0, 100, frames3), stream), 150,
			[]Reading{{End: 50, Frames: 50, Final: 30, Last: 30}}},
		{"header alone", slices.Concat(tag(3, 0, 5000), stream), 5010,
			[]Reading{{End: 10, Frames: 10, Final: -1, Last: 10}}},
		// A frame of an unknown ID bears out nothing of the frame ahead.
		{"unknown frame", slices.Concat(tag(3, 0, 0, text(3, "TIT2", "a"), text(3, "XYZ1", "b"), text(3, "TALB", "c")), stream), 46,
			[]Reading{{End: 46, Frames: 46, Final: 34, Last: 10}}},
		// A printable ID that is no A-Z and 0-9 one is stepped over by its
		// size, as a reader does; nothing bears it out.
		{"printable ID", slices.Concat(tag(3, 0, 0, text(3, "TIT2", "a"), text(3, "Tit3", "b"), text(3, "TALB", "c")), stream), 46,
			[]Reading{{End: 46, Frames: 46, Final: 34, Last: 10}}},
		// The last frame's size runs on into the stream: it is stepped over.
		{"runs on", slices.Concat(tag(3, 0, 5000, runsOn), stream), 5050,
			[]Reading{{End: 150, Frames: 150, Final: 30, Last: 30}}},
		// v2.4: a size byte of 0x80 or more reads plain whatever the reading.
		{"v2.4 high byte", slices.Concat(tag(4, 0, 0, hi, text(4, "TIT2", "Hi")), stream), 233,
			[]Reading{{End: 233, Frames: 233, Final: 220, Last: 220}}},
		// v2.4: 00 00 01 00 reads 128 sync-safe and 256 plain, and both fit.
		{"v2.4 two ways", slices.Concat(tag(4, 0, 0, two, text(4, "TIT2", "Two")), stream), 290,
			[]Reading{{End: 148, Frames: 148, Final: 10, Last: 10},
				{End: 290, Frames: 290, Final: 276, Last: 276}}},
		{"v2.2", slices.Concat(tag(2, 0, 0, text(2, "TT2", "a"), text(2, "TAL", "b"), make([]byte, 4)), stream), 30,
			[]Reading{{End: 30, Frames: 26, Final: 18, Last: 18}}},
		{"v2.4 footer", slices.Concat(tag(4, 0x10, 0, text(4, "TIT2", "a"), make([]byte, 6)), []byte{'3', 'D', 'I', 4, 0, 0x10, 0, 0, 0, 18}, stream), 38,
			[]Reading{{End: 38, Frames: 22, Final: 10, Last: 10}}},
		{"v2.3 extended header", slices.Concat(tag(3, 0x40, 0, binary.BigEndian.AppendUint32(nil, 6), make([]byte, 6), text(3, "TIT2", "a")), stream), 32,
			[]Reading{{End: 32, Frames: 32, Final: 20, Last: 20}}},
		// Another tag, and a stream whose magic is a valid ID, end the walk.
		{"tag behind", slices.Concat(tag(3, 0, 100, text(3, "TIT2", "a")), tag(3, 0, 0, text(3, "TIT2", "b"))), 122,
			[]Reading{{End: 22, Frames: 22, Final: 10, Last: 10}}},
		{"stop", slices.Concat(tag(3, 0, 100, text(3, "TIT2", "a")), []byte("MPCK"), make([]byte, 40)), 122,
			[]Reading{{End: 22, Frames: 22, Final: 10, Last: 10}}},
		// What no walk steps over unread has no reading.
		{"v2.3 unsynchronised", slices.Concat(tag(3, 0x80, 0, frames3), stream), 50, nil},
		{"v2.2 compressed", slices.Concat(tag(2, 0x40, 0, text(2, "TT2", "a")), stream), 18, nil},
		{"version 5", slices.Concat(tag(5, 0, 0, frames3), stream), 50, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &mem{b: tc.raw}
			got, ok, err := Walk(src, 0, src.Size(), func(b []byte) bool { return bytes.HasPrefix(b, []byte("MPCK")) })
			if err != nil || !ok {
				t.Fatalf("Walk = %v, %v", ok, err)
			}
			if got.Declared != tc.declared || !slices.Equal(got.Readings, tc.readings) {
				t.Errorf("declared %d, readings %+v; want %d, %+v", got.Declared, got.Readings, tc.declared, tc.readings)
			}
		})
	}
}

// TestWalkAtAnOffset: a tag anywhere in a source is walked in that source's
// offsets, and a source that holds none there says so.
func TestWalkAtAnOffset(t *testing.T) {
	stream := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, 50)
	raw := slices.Concat(stream, tag(3, 0, 40, text(3, "TIT2", "a")), stream)
	got, ok, err := Walk(&mem{b: raw}, 200, int64(len(raw)), nil)
	want := []Reading{{End: 222, Frames: 222, Final: 210, Last: 210}}
	if err != nil || !ok || got.Off != 200 || got.Declared != 262 || !slices.Equal(got.Readings, want) {
		t.Errorf("Walk = %+v, %v, %v; want the tag at 200 declaring 62 bytes, %+v", got, ok, err, want)
	}
	if _, ok, err := Walk(&mem{b: raw}, 100, int64(len(raw)), nil); ok || err != nil {
		t.Errorf("Walk where no tag is = %v, %v", ok, err)
	}
}

// TestWalkStepsOverACoverUnread: a frame of any size is passed by its
// header, so a walk reads a window at the tag and a small one per frame
// behind it, not the frame.
func TestWalkStepsOverACoverUnread(t *testing.T) {
	cover := frame(3, "APIC", bytes.Repeat([]byte{0xA5}, 1<<20), 1<<20, false)
	raw := slices.Concat(tag(3, 0, 5000, text(3, "TIT2", "a"), cover, text(3, "TALB", "b")), []byte{0xFF, 0xFB, 0x90, 0}, make([]byte, 100))
	src := &mem{b: raw}
	got, _, err := Walk(src, 0, src.Size(), nil)
	if end := int64(10 + 12 + len(cover) + 12); err != nil || got.Readings[0].End != end {
		t.Fatalf("Walk = %+v, %v; want the frames to end at %d", got, err, end)
	}
	if src.bytes > 2*window {
		t.Errorf("the walk read %d bytes in %d reads", src.bytes, src.reads)
	}
}

// TestWalkReadsLittlePadding: zeros that run on past StopLen behind the
// frames reach the bound unread where the StopLen bytes ahead of it are
// zeros too and a stream opens at it, as stop says, or with no stop, so a
// tag of a true size and a large padding costs two small reads. Otherwise
// the padding is read on to where its zeros end, up to the read budget: a
// size that runs into a stream, past zeros of the stream's own or onto bytes
// that open none.
func TestWalkReadsLittlePadding(t *testing.T) {
	frames := slices.Concat(text(3, "TIT2", "Tag Title"), text(3, "TALB", "Tag Album"))
	sync := []byte{0xFF, 0xFB, 0x90, 0}
	stop := func(b []byte) bool { return len(b) > 1 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 }
	// A stream that opens with a marker and holds 6 KiB of zeros behind it.
	zeroed := slices.Concat([]byte("fLaC"), make([]byte, 6<<10), []byte{0x12, 0x34}, sync)
	for _, pad := range []int{2 << 10, 60 << 10, 1 << 20} {
		for _, stop := range []func([]byte) bool{stop, nil} {
			src := &mem{b: slices.Concat(tag(3, 0, 0, frames, make([]byte, pad)), sync, make([]byte, 100))}
			got, ok, err := Walk(src, 0, src.Size(), stop)
			if end := int64(50 + pad); err != nil || !ok || got.Readings[0].End != end {
				t.Fatalf("pad %d: %+v, %v, %v; want the end at %d", pad, got, ok, err, end)
			}
			if src.bytes > 4*StopLen || src.reads > 2 {
				t.Errorf("pad %d: %d bytes in %d reads", pad, src.bytes, src.reads)
			}
		}
		for name, over := range map[string][]byte{
			"a size into the stream":             slices.Concat(tag(3, 0, 100, frames, make([]byte, pad)), sync, make([]byte, 100)),
			"a size into the stream's zeros":     slices.Concat(tag(3, 0, 5<<10, frames, make([]byte, pad)), zeroed),
			"a size onto what follows its zeros": slices.Concat(tag(3, 0, 6<<10+4, frames, make([]byte, pad)), zeroed),
		} {
			// The walk finds where the zeros end within its read budget, and
			// past it ends short of the stream, unread.
			src := &mem{b: over}
			got, ok, err := Walk(src, 0, src.Size(), stop)
			if err != nil || !ok {
				t.Fatalf("pad %d, %s: %v, %v", pad, name, ok, err)
			}
			r := got.Readings[0]
			if pad < maxRead && r.End != int64(50+pad) || pad >= maxRead && (r.End >= int64(50+pad) || src.bytes > maxRead) {
				t.Errorf("pad %d, %s: %+v after %d bytes read, the zeros ending at %d", pad, name, r, src.bytes, 50+pad)
			}
		}
	}
}

// TestWalkReadsLittlePaddingAheadOfAFooter: the zeros of a v2.4 tag's
// padding end at its footer, and where they run on past StopLen behind the
// frames and up to the footer, with a stream behind the tag, the walk reads
// two small windows and ends past the footer.
func TestWalkReadsLittlePaddingAheadOfAFooter(t *testing.T) {
	frames := slices.Concat(text(4, "TIT2", "Tag Title"), text(4, "TALB", "Tag Album"))
	stop := func(b []byte) bool { return len(b) > 1 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 }
	for _, pad := range []int{60 << 10, 1 << 20} {
		body := slices.Concat(frames, make([]byte, pad))
		footer := slices.Concat([]byte("3DI\x04\x00\x10"), syncsafeOf(len(body)))
		src := &mem{b: slices.Concat(tag(4, 0x10, 0, body), footer, []byte{0xFF, 0xFB, 0x90, 0}, make([]byte, 100))}
		got, ok, err := Walk(src, 0, src.Size(), stop)
		if end := int64(10 + len(body) + 10); err != nil || !ok || got.Readings[0].End != end {
			t.Fatalf("pad %d: %+v, %v, %v; want the end at %d", pad, got, ok, err, end)
		}
		if src.bytes > 4*StopLen+HeaderLen || src.reads > 2 {
			t.Errorf("pad %d: %d bytes in %d reads", pad, src.bytes, src.reads)
		}
	}
}

// budgeted is a mem whose walks share a padding budget.
type budgeted struct {
	*mem
	left int64
}

func (b *budgeted) PaddingBudget() *int64 { return &b.left }

// TestWalksShareAPaddingBudget: walks of a Budgeted source read on into
// padding no more than its budget together: the first finds where a tag's
// zeros end, and the one behind it, the budget spent, ends where it is,
// unread.
func TestWalksShareAPaddingBudget(t *testing.T) {
	frames := slices.Concat(text(3, "TIT2", "Tag Title"), text(3, "TALB", "Tag Album"))
	// A byte that is no zero 100 bytes short of the tag's end, so its
	// padding is read on.
	one := tag(3, 0, 0, frames, make([]byte, 600<<10))
	one[len(one)-100] = 1
	src := &budgeted{mem: &mem{b: slices.Concat(one, one, []byte{0xFF, 0xFB, 0x90, 0})}, left: 1 << 20}
	first, _, err := Walk(src, 0, src.Size(), nil)
	if r := first.Readings[0]; err != nil || r.End != int64(len(one)-100) {
		t.Fatalf("the first walk: %+v, %v; want the end at %d", r, err, len(one)-100)
	}
	second, _, err := Walk(src, int64(len(one)), src.Size(), nil)
	if r := second.Readings[0]; err != nil || r.End >= int64(2*len(one)-100) {
		t.Errorf("the second walk: %+v, %v; want it short of %d", r, err, 2*len(one)-100)
	}
	if src.bytes > 1<<20+8*StopLen || src.left > 0 {
		t.Errorf("the walks read %d bytes, %d of the budget left", src.bytes, src.left)
	}
}

// TestWalkIsBounded: a crafted tag costs the walk no more than its frame cap
// and read budget, whatever it declares.
func TestWalkIsBounded(t *testing.T) {
	tiny := bytes.Repeat(text(3, "TIT2", ""), 1<<16)
	// Zeros up to a last byte that is none: the padding is read on.
	pad := make([]byte, 8<<20)
	pad[len(pad)-1] = 1
	cover := bytes.Repeat(frame(3, "APIC", make([]byte, StopLen+1), StopLen+1, false), 1<<10)
	for name, body := range map[string][]byte{"tiny frames": tiny, "padding": pad, "covers": cover} {
		src := &mem{b: tag(3, 0, 0, body)}
		got, ok, err := Walk(src, 0, src.Size(), nil)
		if err != nil || !ok {
			t.Fatalf("%s: %v, %v", name, ok, err)
		}
		if src.bytes > maxRead+window {
			t.Errorf("%s: read %d bytes in %d reads", name, src.bytes, src.reads)
		}
		if end := got.Readings[0].End; end >= got.Declared {
			t.Errorf("%s: the walk read to %d, past its budget", name, end)
		}
	}
}

func FuzzWalk(f *testing.F) {
	f.Add(slices.Concat(tag(3, 0, 100, text(3, "TIT2", "a"), text(3, "TALB", "b")), []byte{0xFF, 0xFB}), int64(0))
	f.Add(slices.Concat(tag(4, 0x10, 10, text(4, "TIT2", "a")), []byte("3DI\x04\x00\x10\x00\x00\x00\x0c")), int64(0))
	f.Add(slices.Concat(tag(4, 0, 0, frame(4, "COMM", make([]byte, 256), 256, true), text(4, "TIT2", "a"))), int64(0))
	f.Add(slices.Concat(tag(2, 0, 0, text(2, "TT2", "a"))), int64(0))
	f.Add(slices.Concat(tag(3, 0x40, 0, []byte{0, 0, 0, 6}, make([]byte, 6))), int64(0))
	f.Add(slices.Concat([]byte{1, 2, 3}, tag(3, 0, 0)), int64(3))
	// Padding past the first window, the size true and 100 over.
	f.Add(slices.Concat(tag(3, 0, 0, text(3, "TIT2", "a"), make([]byte, 9<<10)), []byte{0xFF, 0xFB, 0x90, 0}), int64(0))
	f.Add(slices.Concat(tag(3, 0, 100, text(3, "TIT2", "a"), make([]byte, 9<<10)), []byte{0xFF, 0xFB, 0x90, 0}, make([]byte, 200)), int64(0))
	f.Fuzz(func(t *testing.T, raw []byte, off int64) {
		src := &mem{b: raw}
		// A sync byte opens no frame header, so this stop says yes only where
		// padding ends.
		stop := func(b []byte) bool { return len(b) > 1 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 }
		got, ok, err := Walk(src, off, src.Size(), stop)
		if err != nil || !ok {
			return
		}
		if src.bytes > maxRead+window+HeaderLen {
			t.Fatalf("read %d bytes", src.bytes)
		}
		if got.Declared < got.Off+HeaderLen || got.Body < got.Off+HeaderLen || len(got.Readings) > 2 {
			t.Fatalf("tag %+v", got)
		}
		bound := min(got.Declared, src.Size())
		for _, r := range got.Readings {
			if r.Frames < got.Body || r.Frames > r.End || r.End > bound || r.Last < got.Body || r.Last > r.Frames {
				t.Fatalf("reading %+v of tag %+v in %d bytes", r, got, src.Size())
			}
			if r.Final >= r.Frames || r.Final >= 0 && r.Final < got.Body {
				t.Fatalf("reading %+v of tag %+v", r, got)
			}
		}
	})
}
