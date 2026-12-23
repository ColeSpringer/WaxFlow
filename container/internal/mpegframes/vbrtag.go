package mpegframes

import (
	"encoding/binary"

	"github.com/colespringer/waxflow/codec/mp3"
)

// VBRInfo is a parsed Xing, Info, or VBRI metadata frame: the fields a
// demuxer consumes today. The tags carry more (TOCs, a CBR marker) that
// nothing reads yet; parsing skips over it.
type VBRInfo struct {
	// Frames is the audio frame count, 0 when absent.
	Frames int64
	// Bytes is the stream's byte count from the metadata frame's own first
	// byte, 0 when absent. It is where the stream this frame describes ends,
	// which is how a file joined onto it is told from its own frames.
	Bytes int64
	// Delay and Padding are the LAME gapless fields (encoder samples),
	// -1 when the tag carries no LAME extension.
	Delay, Padding int64
	// Music is the extension's music length, the stream's bytes as its
	// encoder counted them, 0 when it states none.
	Music int64
	// Constant says the frame is an Info frame, whose stream is of one bit
	// rate.
	Constant bool
	// Joined says the run goes on past the stream this frame counts (see
	// Options.Joined). Frames is then the whole run's count where every
	// joined stream stated its own, each later stream's metadata frame among
	// them, and 0 where one did not.
	Joined bool
	// Vouched says the counts stand for the stream this frame opens: a VBRI
	// frame's always do, and a Xing or Info frame's where it carries the
	// extension LAME and libav write and that extension's music length is
	// the byte count, or there is no byte count. GStreamer's xingmux writes
	// no extension and counts its own frame; mp3splt rewrites a piece's
	// counts and keeps its source's extension, whose music length is then
	// the source's. container/mpa's muxer wrote the music length less the
	// metadata frame until mpa-mux-6, and the files it wrote then vouch as
	// well. A frame with no extension vouches where its counts hold at its
	// own bit rate (countsHold).
	Vouched bool
}

// ParseVBRTag inspects a frame's payload for a Xing/Info or VBRI tag. h is
// the frame's parsed header, frame its whole bytes.
func ParseVBRTag(h mp3.Header, frame []byte) (VBRInfo, bool) {
	off := mp3.HeaderLen + h.SideInfoLen()
	if h.Protected {
		off += 2
	}
	return withCBRVouch(h, frame, off)
}

// withCBRVouch is parseVBRTagAt, a frame with no extension vouched for where
// its counts hold at its own bit rate (countsHold).
func withCBRVouch(h mp3.Header, frame []byte, off int) (VBRInfo, bool) {
	tag, ok := parseVBRTagAt(frame, off)
	if ok && !tag.Vouched && countsHold(h, tag) {
		tag.Vouched = true
	}
	return tag, ok
}

// countsHold reports whether a Xing or Info frame with no extension states
// counts its stream bears out at one bit rate: its byte count is that many
// frames and its own at its header's bit rate, within the two bytes the
// padding slots move a total by. That is what a correct writer of a stream of
// one bit rate states: mpa's muxer for a copy whose source states no trim,
// which it writes without an extension so that no reader trims it, and libav
// 9. GStreamer's xingmux counts its own frame, so its counts miss by a whole
// frame, as a stream of varying bit rate does by far more.
func countsHold(h mp3.Header, tag VBRInfo) bool {
	if tag.Delay >= 0 || tag.Frames <= 0 || tag.Bytes <= 0 || h.Bitrate <= 0 || h.Rate <= 0 {
		return false
	}
	// In bits times the rate, where every frame is SamplesPerFrame*Bitrate.
	got := 8 * int64(h.Rate) * tag.Bytes
	want := (tag.Frames + 1) * int64(h.SamplesPerFrame()) * int64(h.Bitrate)
	diff := got - want
	if diff < 0 {
		diff = -diff
	}
	return diff <= 2*8*int64(h.Rate)
}

// ParseBareVBRTag is ParseVBRTag for a bare stream, whose writers put the
// tag of a frame whose header says a CRC follows where it would lie with
// none, as LAME does: that offset is tried first, then the one past the CRC.
// It cannot misread: the CRC-less offset of a protected frame covers the side
// information's last two bytes and the first two of the tag, which spell
// neither magic.
func ParseBareVBRTag(h mp3.Header, frame []byte) (VBRInfo, bool) { return parseVBRTag(h, frame, true) }

// parseVBRTag is ParseBareVBRTag where bare says the frame is a bare
// stream's, and ParseVBRTag where not.
func parseVBRTag(h mp3.Header, frame []byte, bare bool) (VBRInfo, bool) {
	off := mp3.HeaderLen + h.SideInfoLen()
	if !bare || !h.Protected {
		return ParseVBRTag(h, frame)
	}
	if tag, ok := withCBRVouch(h, frame, off); ok {
		return tag, true
	}
	return withCBRVouch(h, frame, off+2)
}

// parseVBRTagAt reads a Xing or Info tag at off, or a VBRI tag at its fixed
// offset.
func parseVBRTagAt(frame []byte, off int) (VBRInfo, bool) {
	tag := VBRInfo{Delay: -1, Padding: -1}

	if len(frame) >= off+8 {
		magic := string(frame[off : off+4])
		if magic == "Xing" || magic == "Info" {
			tag.Constant = magic == "Info"
			flags := binary.BigEndian.Uint32(frame[off+4:])
			p := off + 8
			take := func(n int) []byte {
				if p+n > len(frame) {
					p = len(frame)
					return nil
				}
				b := frame[p : p+n]
				p += n
				return b
			}
			if flags&1 != 0 {
				if b := take(4); b != nil {
					tag.Frames = int64(binary.BigEndian.Uint32(b))
				}
			}
			if flags&2 != 0 {
				if b := take(4); b != nil {
					tag.Bytes = int64(binary.BigEndian.Uint32(b))
				}
			}
			if flags&4 != 0 {
				take(100) // TOC: coarse byte hints; the exact index supersedes it
			}
			if flags&8 != 0 {
				take(4) // quality
			}
			// LAME extension: encoder string, then the gapless delay and
			// padding packed in three bytes at its offset 21, and the music
			// length at its offset 28.
			if enc := take(9); enc != nil {
				switch string(enc[:4]) {
				case "LAME", "Lavc", "Lavf", "WaxF":
					if p+12+3 <= len(frame) {
						b := frame[p+12:]
						tag.Delay = int64(b[0])<<4 | int64(b[1])>>4
						tag.Padding = int64(b[1]&0xF)<<8 | int64(b[2])
						if p+19+4 <= len(frame) {
							tag.Music = int64(binary.BigEndian.Uint32(frame[p+19:]))
						}
						waxflow := string(enc) == "LAME WaxF" || string(enc[:4]) == "WaxF"
						tag.Vouched = tag.Bytes == 0 || tag.Music == tag.Bytes ||
							waxflow && tag.Music == tag.Bytes-int64(len(frame))
					}
				}
			}
			return tag, true
		}
	}

	// VBRI (Fraunhofer): fixed 32 bytes after the header.
	off = mp3.HeaderLen + 32
	if len(frame) >= off+26 && string(frame[off:off+4]) == "VBRI" {
		tag.Bytes = int64(binary.BigEndian.Uint32(frame[off+10:]))
		tag.Frames = int64(binary.BigEndian.Uint32(frame[off+14:]))
		tag.Vouched = true
		return tag, true
	}
	return VBRInfo{}, false
}
