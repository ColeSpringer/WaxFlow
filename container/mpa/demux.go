package mpa

import (
	"context"
	"fmt"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/diag"
	"github.com/colespringer/waxflow/container/internal/jointtag"
	"github.com/colespringer/waxflow/container/internal/mpegframes"
	"github.com/colespringer/waxflow/container/internal/trailer"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/waxerr"
)

var (
	_ container.Demuxer = (*Demuxer)(nil)
	_ container.Seeker  = (*Demuxer)(nil)
	_ container.Warner  = (*Demuxer)(nil)
	_ container.Joined  = (*Demuxer)(nil)
)

// Hostile-input caps. The walk's own caps live in
// container/internal/mpegframes; these are the tag baggage around it.
const (
	// maxID3Tags bounds leading tag skipping (tags stack).
	maxID3Tags = 8
	// trailerScan is how far back trailing tag recognition looks.
	trailerScan = 64 << 10
)

// DemuxerVersion is this demuxer's term in the cache key, carried
// by its track. Bump it for a change that makes the demuxer deliver other
// samples for a file that has not changed.
const DemuxerVersion = "mpa-demux-7"

// Demuxer reads one MP3 track from an elementary stream source.
type Demuxer struct {
	// walk is the frame index and the window it walks, pkts the packet
	// stream over it; this package owns the tags around them and the track
	// those frames describe.
	walk  *mpegframes.Walker
	pkts  *mpegframes.Reader
	track container.Track
	log   diag.Log
	// indexer answers container.Indexer and container.Walker over pkts.
	indexer mpegframes.Indexed
	size    int64           // the source's
	joined  jointtag.Listed // what JoinedStreams handed out
}

// NewDemuxer parses the stream head (tags, the VBR metadata frame) and
// positions on the first audio frame. The returned Demuxer implements
// container.Seeker and container.Warner.
func NewDemuxer(src container.Source, opts *container.DemuxerOptions) (*Demuxer, error) {
	d := &Demuxer{log: diag.New("mp3: ", opts), size: src.Size()}
	var front map[string][]string
	if opts != nil {
		front = opts.Front
	}
	d.walk = mpegframes.New(src, src.Size(), mpegframes.Options{
		Prefix:  "mp3: ",
		Warn:    func(off int64, msg string) error { return d.warn(off, "%s", msg) },
		Note:    func(off int64, msg string) { d.note(off, "%s", msg) },
		Trailer: d.recognizedTrailer,
		// Padding is not asked for: nothing here confirms a peel, and a
		// run of NULs behind the frames is recognizedTrailer's to answer.
		Trailers: trailer.APEv2 | trailer.ID3v1 | trailer.ID3v2 | trailer.Lyrics3,
		Joined:   true,
		Front:    front,
		Free:     true,
	})
	if err := d.parse(); err != nil {
		return nil, err
	}
	return d, nil
}

// warn records tolerated damage, or fails in strict mode.
func (d *Demuxer) warn(off int64, format string, args ...any) error {
	return d.log.Warn(off, format, args...)
}

// note records a finding Strict must not escalate: the file is loose rather
// than damaged, and it still reads exactly as it stands.
func (d *Demuxer) note(off int64, format string, args ...any) {
	d.log.Note(off, format, args...)
}

func (d *Demuxer) parse() error {
	// Skip leading ID3v2 tags (stacked ones included).
	off := int64(0)
	for range maxID3Tags {
		head := d.walk.Bytes(off, 10)
		n := id3.Size(head)
		if n == 0 || off+n > d.walk.DataEnd() {
			break
		}
		off += n
	}

	if _, _, err := d.walk.Begin(off); err != nil {
		return err
	}
	d.pkts = d.walk.Reader()
	d.indexer = mpegframes.NewIndexed(d.pkts, &d.track)

	f := d.walk.Header().PCMFormat()
	if err := f.Valid(); err != nil {
		return container.UnusableFormat("mp3", f, err)
	}

	// Files joined end to end play each as it plays alone: the head states
	// the trims at the joins its byte counts name, and a walk finds the rest
	// (mpegframes.Walker.Stated).
	stated := d.walk.Stated()
	d.track = container.Track{
		Codec:          codec.MP3,
		Fmt:            f,
		DemuxerVersion: DemuxerVersion,
		Samples:        stated.Samples,
		Delay:          stated.Delay,
		Padding:        stated.Padding,
		MidPadding:     stated.MidPadding,
		FreeFormat:     d.walk.FreeFormat(),
		Default:        true,
	}
	return nil
}

// Tracks returns the single MP3 track.
func (d *Demuxer) Tracks() []container.Track { return []container.Track{d.track} }

// Warnings returns damage tolerated during parsing.
func (d *Demuxer) Warnings() []container.Warning { return d.log.List() }

// DamageCount implements container.Damaged.
func (d *Demuxer) DamageCount() int { return d.log.DamageCount() }

// TruncatedSamples implements container.Truncated: what the metadata frame's
// count declares past the run, known once the walk has reached its end.
func (d *Demuxer) TruncatedSamples(int) int64 { return d.walk.Truncated() }

// JoinedStreams implements container.Joined.
func (d *Demuxer) JoinedStreams() []container.JoinedStream {
	return d.joined.Of(d.walk.Streams(), d.walk.Done(), d.walk.StreamStart, d.log.At, func() (end, total int64) {
		if !d.walk.Done() {
			return -1, -1
		}
		t := d.Tracks()[0]
		if err := d.pkts.SettleLength(&t); err != nil {
			return -1, -1 // refused, so not the end
		}
		return d.log.At(d.size), t.Samples
	})
}

// recognizedTrailer reports whether the region from off to the end of
// data is plain tag baggage: ID3v1, APEv2, an appended ID3v2, Lyrics3,
// or NUL padding, possibly stacked. It is what makes a bare stream's end
// different from a wrapped one's, where the chunk bounds the frames and
// anything else inside it is damage. The whole tags at the file's end are
// already peeled off the data (mpegframes.Options.Trailers), and the walk ends
// at ID3 tags that reach the end where what they hold bears out their sizes
// (jointtag.Pass), so what reaches here is what lies in front of them:
// padding, or a tag cut short.
func (d *Demuxer) recognizedTrailer(off int64) bool {
	if d.walk.DataEnd()-off > trailerScan {
		return false
	}
	b := d.walk.Bytes(off, int(d.walk.DataEnd()-off))
	for len(b) > 0 {
		switch {
		case len(b) >= 3 && string(b[:3]) == "TAG":
			b = b[min(128, len(b)):]
		case len(b) >= 8 && string(b[:8]) == "APETAGEX":
			return true // size fields point forward; accept the rest
		case id3.Size(b) > 0:
			n := id3.Size(b)
			if n > int64(len(b)) {
				return true // truncated tag is still a tag
			}
			b = b[n:]
		case len(b) >= 11 && string(b[:11]) == "LYRICSBEGIN":
			return true
		case b[0] == 0:
			i := 0
			for i < len(b) && b[i] == 0 {
				i++
			}
			b = b[i:]
		default:
			return false
		}
	}
	return true
}

// ReadPacket yields one whole frame. Packet data is reused across calls.
func (d *Demuxer) ReadPacket(pkt *container.Packet) error { return d.pkts.ReadPacket(pkt) }

// SeekSample repositions so the reader is far enough before the target
// that decoder state converges; see mpegframes.Walker.Landing. format.Media
// decodes and discards from the landing, so the seek is sample-exact
// regardless of the backoff depth.
func (d *Demuxer) SeekSample(ctx context.Context, track int, sample int64) (int64, error) {
	if track != 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, fmt.Sprintf("mp3: no track %d", track))
	}
	if sample < 0 {
		return 0, waxerr.New(waxerr.CodeInvalidRequest, "mp3: negative seek target")
	}
	return d.pkts.SeekSample(ctx, sample)
}
