package label

import (
	"encoding/binary"
	"math/bits"

	"github.com/colespringer/waxflow/container"
)

// What the library reads in front of a run of audio: a Matroska file's magic
// and a cluster's ID, and the GUID and length of an ASF Data Object's header.
const (
	ebmlID        = "\x1A\x45\xDF\xA3"
	clusterID     = "\x1F\x43\xB6\x75"
	asfData       = "\x36\x26\xB2\x75\x8E\x66\xCF\x11\xA6\xD9\x00\xAA\x00\x62\xCE\x6C"
	asfDataHeader = 24
)

// unmeasured is a source that hides the audio of a Matroska or WMA file, whose
// clusters and data packets read as 0xFF. The library walks each to measure the
// audio, which Read has no use for and which goes through the whole of a movie
// or an hour's mix, and ends the walk at an element or a packet that does not
// parse, as those bytes do not. A cluster that states no size is left as it is,
// since its children say where it ends.
type unmeasured struct {
	container.Source
	matroska bool  // the file's magic was read
	from, to int64 // the audio behind the header that was read last
}

func (u *unmeasured) ReadAt(p []byte, off int64) (int, error) {
	if off < u.from || off >= u.to {
		n, err := u.Source.ReadAt(p, off)
		u.header(p[:n], off)
		return n, err
	}
	in := p[:min(int64(len(p)), u.to-off)]
	for i := range in {
		in[i] = 0xFF
	}
	if len(in) == len(p) {
		return len(p), nil
	}
	n, err := u.Source.ReadAt(p[len(in):], u.to)
	return len(in) + n, err
}

// header takes what the library read at off, where that is the header in front
// of a run of audio, which it reads on its own: an ASF Data Object's whole, a
// cluster's eight bytes at a time.
func (u *unmeasured) header(b []byte, off int64) {
	switch {
	case len(b) == asfDataHeader && string(b[:len(asfData)]) == asfData:
		// Behind the header come a file ID, a packet count and two bytes.
		u.hide(off+asfDataHeader+16+8+2, off, binary.LittleEndian.Uint64(b[len(asfData):]))
	case len(b) >= len(ebmlID) && string(b[:len(ebmlID)]) == ebmlID:
		u.matroska = true
	case u.matroska && len(b) >= len(clusterID) && len(b) <= 8 && string(b[:len(clusterID)]) == clusterID:
		var size [8]byte
		off += int64(len(clusterID))
		if n, _ := u.Source.ReadAt(size[:], off); n < len(size) || size[0] == 0 {
			return
		}
		width := bits.LeadingZeros8(size[0]) + 1
		unknown := uint64(1)<<(7*width) - 1
		if stated := binary.BigEndian.Uint64(size[:]) >> (64 - 8*width) & unknown; stated != unknown {
			u.hide(off+int64(width), off+int64(width), stated)
		}
	}
}

// hide has the bytes from from to size behind at, or to the end of a file cut
// short of that, read as 0xFF.
func (u *unmeasured) hide(from, at int64, size uint64) {
	u.from, u.to = from, at+int64(min(size, uint64(u.Size()-at)))
}
