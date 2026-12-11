package mp4

import (
	"encoding/binary"

	"github.com/colespringer/waxflow/container"
)

// readCutMoov reads the moov at off when the source ends inside it, the box
// a download cut in the tags at the end of a moov-at-end file leaves (ffmpeg
// and fdkaac write the moov last, and a tagger puts the cover art at its end,
// in udta). It returns the payload cut to the boxes in it that are whole
// (wholeBoxes), and nil when the box at off is not a moov, is past the moov
// cap, or keeps no movie header. Whether what is left holds a whole sound
// track is the caller's to find out: the track tree is parsed from the boxes
// that are.
func (d *Demuxer) readCutMoov(off int64) ([]byte, error) {
	var hdr [16]byte
	if off > d.size-8 || container.ReadFull(d.src, hdr[:8], off) != nil || string(hdr[4:8]) != "moov" {
		return nil, nil
	}
	size, hdrLen := int64(be32(hdr[:])), int64(8)
	if size == 1 {
		if off > d.size-16 || container.ReadFull(d.src, hdr[8:16], off+8) != nil {
			return nil, nil
		}
		size, hdrLen = int64(be64(hdr[8:])), 16
	}
	if size-hdrLen > maxMoovBytes || size <= d.size-off {
		return nil, nil
	}
	buf := make([]byte, d.size-off-hdrLen)
	if err := container.ReadFull(d.src, buf, off+hdrLen); err != nil {
		return nil, err
	}
	moov := buf[:wholeBoxes(buf, 0)]
	if findChild(moov, "mvhd") == nil {
		return nil, nil
	}
	return moov, nil
}

// wholeBoxes trims body, the payload of a box the source ends inside, to the
// boxes in it that are whole and returns how many of its bytes that keeps: the
// boxes that end inside it as they are, and the one the cut runs through
// trimmed to what it holds whole when it is a box tags or a track survive a
// cut in (a trak, udta, meta or ilst), and dropped otherwise. The trimmed
// box's size is restated in place, so what is kept is a prefix of body. A
// track's mdia is never trimmed, so a sound track cut anywhere in its sample
// tables is no sound track.
func wholeBoxes(body []byte, depth int) int {
	at := 0
	for len(body)-at >= 8 {
		b := body[at:]
		size, hdr := int64(be32(b)), 8
		switch size {
		case 0:
			size = int64(len(b))
		case 1:
			if len(b) < 16 {
				return at
			}
			size, hdr = int64(be64(b[8:])), 16
		}
		if size < int64(hdr) {
			return at
		}
		if size <= int64(len(b)) {
			at += int(size)
			continue
		}
		payload := b[hdr:]
		lead := 0
		switch string(b[4:8]) {
		case "trak", "udta", "ilst":
		case "meta":
			// A FullBox in ISO files and a plain box in QuickTime ones, told
			// apart as scanGapless tells them.
			if len(payload) < 8 {
				return at
			}
			if string(payload[4:8]) != "hdlr" {
				lead = 4
			}
		default:
			return at
		}
		if depth >= maxDepth {
			return at
		}
		n := hdr + lead + wholeBoxes(payload[lead:], depth+1)
		if hdr == 16 {
			binary.BigEndian.PutUint64(b[8:], uint64(n))
		} else {
			binary.BigEndian.PutUint32(b, uint32(n))
		}
		return at + n
	}
	return at
}
