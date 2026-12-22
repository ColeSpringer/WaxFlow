// Package flacmask reads and writes the tag that names the speakers of a FLAC
// stream. FLAC assigns each channel count one layout (RFC 9639 section 9.1.3),
// and a Vorbis comment states any other (section 8.6.2): 4.0, 2.1, 3.1.
package flacmask

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
)

// Tag is the comment's field name.
const Tag = "WAVEFORMATEXTENSIBLE_CHANNEL_MASK"

// CommentBlock is the type of the metadata block that holds the comments.
const CommentBlock = 4

const (
	backs = audio.BackLeft | audio.BackRight
	sides = audio.SideLeft | audio.SideRight
	// known is every speaker the RFC names.
	known = audio.TopBackRight<<1 - 1
)

// Layout is the speakers of a stream of channels channels beside comment, the
// body of its VORBIS_COMMENT block: the ones the tag names, else FLAC's own for
// the count.
func Layout(comment []byte, channels int) audio.ChannelMask {
	_, b := cut(comment) // the vendor
	if len(b) >= 4 {
		b = b[4:] // the count
	}
	for len(b) > 0 {
		var c []byte
		c, b = cut(b)
		key, value, _ := bytes.Cut(c, []byte("="))
		if len(key) == len(Tag) && strings.EqualFold(string(key), Tag) {
			return plays(parse(string(value), channels), channels)
		}
	}
	return plays(0, channels)
}

// cut splits off b's first length-prefixed run, and ends b where that runs past
// its end.
func cut(b []byte) (run, rest []byte) {
	if len(b) < 4 {
		return nil, nil
	}
	n := binary.LittleEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil
	}
	return b[4 : 4+n], b[4+n:]
}

// parse is the mask a tag's value states for channels channels, 0 where it
// does not name a speaker for each.
func parse(value string, channels int) audio.ChannelMask {
	hex, ok := strings.CutPrefix(strings.ToLower(value), "0x")
	n, err := strconv.ParseUint(hex, 16, 32)
	l := audio.ChannelMask(n)
	if !ok || err != nil || l&^known != 0 || l.Count() != channels {
		return 0
	}
	return l
}

// plays is the layout a stream tagged l reads as. Mono and stereo are that
// whatever the tag calls them, and so is a layout that differs from FLAC's own
// only in calling its one pair of surrounds side or back.
func plays(l audio.ChannelMask, channels int) audio.ChannelMask {
	own := audio.DefaultLayout(channels)
	if l == 0 || channels <= 2 || onePair(l) == onePair(own) {
		return own
	}
	return l
}

// onePair is l with a lone side pair named as the back pair.
func onePair(l audio.ChannelMask) audio.ChannelMask {
	if l&sides == sides && l&backs == 0 {
		return l&^sides | backs
	}
	return l
}

// Own reports whether FLAC's own assignment for the count says f's speakers.
func Own(f audio.Format) bool {
	return plays(f.Layout, f.Channels) == audio.DefaultLayout(f.Channels)
}

// Fit readies tags for a stream of format f. A mask among them stays where it
// names f's speakers, and add is the comment to write beside them, "" where
// FLAC's own assignment or a mask that stays says it.
func Fit(tags []container.Tag, f audio.Format) (kept []container.Tag, add string) {
	said := f.Layout == 0 || f.Layout == audio.DefaultLayout(f.Channels)
	masked := false
	for _, t := range tags {
		if strings.EqualFold(t.Key, Tag) {
			l := parse(t.Value, f.Channels)
			if masked || l == 0 || plays(l, f.Channels) != plays(f.Layout, f.Channels) {
				continue
			}
			masked = true
		}
		kept = append(kept, t)
	}
	if !said && !masked {
		add = fmt.Sprintf("%s=0x%04X", Tag, uint32(f.Layout))
	}
	return kept, add
}

// Block is the VORBIS_COMMENT metadata block, last of its header, that names
// f's speakers, nil where FLAC's own assignment does.
func Block(f audio.Format) []byte {
	_, add := Fit(nil, f)
	body := Append(nil, add)
	if body == nil {
		return nil
	}
	return append([]byte{0x80 | CommentBlock, 0, 0, byte(len(body))}, body...)
}

// Append adds comment to body, a VORBIS_COMMENT block's, nil for one that
// holds none yet. An empty comment adds nothing.
func Append(body []byte, comment string) []byte {
	if comment == "" {
		return body
	}
	if body == nil {
		const vendor = "WaxFlow"
		body = binary.LittleEndian.AppendUint32(nil, uint32(len(vendor)))
		body = append(body, vendor...)
		body = binary.LittleEndian.AppendUint32(body, 0)
	}
	count := body[4+binary.LittleEndian.Uint32(body):]
	binary.LittleEndian.PutUint32(count, binary.LittleEndian.Uint32(count)+1)
	body = binary.LittleEndian.AppendUint32(body, uint32(len(comment)))
	return append(body, comment...)
}
