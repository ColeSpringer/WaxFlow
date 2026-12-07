// Package mp3carrier wraps the frames of an MP3 in an MP4 or a Matroska file,
// for the carriers no tool will make: ffmpeg cannot read the free format, and the
// container muxers here write no MP3. The files are the smallest the two
// demuxers read: one audio track, one frame a sample or a cluster, and the
// 1105-sample head trim LAME's encoder and decoder leave.
package mp3carrier

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/colespringer/waxflow/codec/mp3"
)

// MP3CarrierDelay is the head trim both carriers state, in samples.
const MP3CarrierDelay = 1105

// MP3Frames returns the audio frames of an MP3 file, free-format or sized,
// the metadata frame ahead of them left out, and the stream's sample rate and
// channel count. It reads no tags: the file starts at its first frame.
func MP3Frames(t testing.TB, raw []byte) (frames [][]byte, rate, channels int) {
	t.Helper()
	first, err := mp3.ParseHeader(raw)
	if err != nil {
		t.Fatalf("not an MP3: %v", err)
	}
	free := 0
	if first.Bitrate == 0 {
		if free = mp3.FreeLength(raw, true); free == 0 {
			t.Fatal("no free-format frame length")
		}
	}
	for p := 0; p+mp3.HeaderLen <= len(raw); {
		h, err := mp3.ParseHeader(raw[p:])
		if err != nil {
			break
		}
		size := h.SizeWith(free)
		if size == 0 || p+size > len(raw) {
			break
		}
		if p > 0 || !hasInfoTag(raw[:size]) {
			frames = append(frames, raw[p:p+size])
		}
		p += size
	}
	if len(frames) == 0 {
		t.Fatal("no audio frames")
	}
	return frames, first.Rate, first.Channels
}

// hasInfoTag reports whether the frame is a metadata frame: an Info or Xing
// tag within the side information's reach, or a VBRI tag at its fixed offset,
// 32 bytes behind the header.
func hasInfoTag(frame []byte) bool {
	for i := 0; i+4 <= len(frame) && i < 64; i++ {
		if s := string(frame[i : i+4]); s == "Info" || s == "Xing" {
			return true
		}
	}
	return len(frame) >= mp3.HeaderLen+32+4 && string(frame[mp3.HeaderLen+32:mp3.HeaderLen+36]) == "VBRI"
}

// MP3InMKA wraps MP3 frames in a Matroska file, one frame a cluster,
// trimmed at the head by MP3CarrierDelay samples.
func MP3InMKA(frames [][]byte, rate, channels int) []byte {
	el := func(id uint32, body ...[]byte) []byte {
		n := 0
		for _, b := range body {
			n += len(b)
		}
		var out []byte
		for s := 24; s >= 0; s -= 8 {
			if v := byte(id >> s); v != 0 || len(out) > 0 {
				out = append(out, v)
			}
		}
		out = append(out, 0x01, 0, 0, byte(n>>32), byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		for _, b := range body {
			out = append(out, b...)
		}
		return out
	}
	num := func(id uint32, v uint64) []byte {
		return el(id, binary.BigEndian.AppendUint64(nil, v))
	}
	f64 := binary.BigEndian.AppendUint64(nil, math.Float64bits(float64(rate)))
	delayNs := (MP3CarrierDelay*1_000_000_000 + rate/2) / rate

	head := el(0x1A45DFA3,
		num(0x4286, 1), num(0x42F7, 1), num(0x42F2, 4), num(0x42F3, 8),
		el(0x4282, []byte("matroska")), num(0x4287, 4), num(0x4285, 2))
	info := el(0x1549A966, num(0x2AD7B1, 1_000_000))
	tracks := el(0x1654AE6B, el(0xAE,
		num(0xD7, 1), num(0x73C5, 1), num(0x83, 2),
		el(0x86, []byte("A_MPEG/L3")),
		num(0x56AA, uint64(delayNs)),
		el(0xE1, el(0xB5, f64), num(0x9F, uint64(channels)))))
	body := append(info, tracks...)
	perFrame := 1152
	if rate < 32000 {
		perFrame = 576
	}
	for i, f := range frames {
		ms := uint64(i) * uint64(perFrame) * 1000 / uint64(rate)
		block := append([]byte{0x81, 0, 0, 0x80}, f...)
		body = append(body, el(0x1F43B675, num(0xE7, ms), el(0xA3, block))...)
	}
	return append(head, el(0x18538067, body)...)
}

// MP3InMP4 wraps MP3 frames in an MP4 file, one sample a frame under a
// '.mp3' entry, with an edit list that trims the head by
// MP3CarrierDelay samples.
func MP3InMP4(frames [][]byte, rate, channels int) []byte {
	u16 := func(v uint16) []byte { return []byte{byte(v >> 8), byte(v)} }
	u32 := func(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
	box := func(typ string, parts ...[]byte) []byte {
		n := 8
		for _, p := range parts {
			n += len(p)
		}
		out := append(u32(uint32(n)), typ...)
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	flagged := func(typ string, flags uint32, parts ...[]byte) []byte {
		return box(typ, append([][]byte{u32(flags)}, parts...)...)
	}
	full := func(typ string, parts ...[]byte) []byte { return flagged(typ, 0, parts...) }
	perFrame := 1152
	if rate < 32000 {
		perFrame = 576
	}
	total := len(frames) * perFrame
	matrix := func() []byte {
		var m []byte
		for _, v := range []uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000} {
			m = append(m, u32(v)...)
		}
		return m
	}()

	sizes := []byte{}
	var data []byte
	for _, f := range frames {
		sizes = append(sizes, u32(uint32(len(f)))...)
		data = append(data, f...)
	}
	entry := box(".mp3", make([]byte, 6), u16(1), u16(0), u16(0), u32(0),
		u16(uint16(channels)), u16(16), u16(0), u16(0), u32(uint32(rate)<<16))
	stbl := func(base int) []byte {
		return box("stbl",
			full("stsd", u32(1), entry),
			full("stts", u32(1), u32(uint32(len(frames))), u32(uint32(perFrame))),
			full("stsc", u32(1), u32(1), u32(uint32(len(frames))), u32(1)),
			full("stsz", u32(0), u32(uint32(len(frames))), sizes),
			full("stco", u32(1), u32(uint32(base))))
	}
	moov := func(base int) []byte {
		edts := box("edts", full("elst", u32(1),
			u32(uint32(total-MP3CarrierDelay)), u32(MP3CarrierDelay), u32(0x00010000)))
		return box("moov",
			full("mvhd", u32(0), u32(0), u32(uint32(rate)), u32(uint32(total)),
				u32(0x00010000), u16(0x0100), u16(0), make([]byte, 8), matrix, make([]byte, 24), u32(2)),
			box("trak",
				flagged("tkhd", 7, u32(0), u32(0), u32(1), u32(0), u32(uint32(total)),
					make([]byte, 8), u16(0), u16(0), u16(0x0100), u16(0), matrix, u32(0), u32(0)),
				edts,
				box("mdia",
					full("mdhd", u32(0), u32(0), u32(uint32(rate)), u32(uint32(total)), u16(0x55C4), u16(0)),
					full("hdlr", u32(0), []byte("soun"), make([]byte, 12), []byte{0}),
					box("minf",
						full("smhd", u16(0), u16(0)),
						box("dinf", full("dref", u32(1), flagged("url ", 1))),
						stbl(base)))))
	}
	ftyp := box("ftyp", []byte("M4A "), u32(0), []byte("M4A "), []byte("isom"))
	base := len(ftyp) + len(moov(0)) + 8
	out := append(ftyp, moov(base)...)
	return append(out, box("mdat", data)...)
}
