package mka

import (
	"context"
	"testing"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
	"github.com/colespringer/waxflow/internal/testutil"
)

// movie is a movie of one-second clusters, each holding so many pictures of
// size bytes on track 1 and 100 blocks of 480 PCM frames on track 2 between
// them. Its clock starts at start and jumps by jump halfway, in milliseconds,
// with no audio in between. Its Cues name the pictures alone, as ffmpeg and
// mkvmerge write a movie's, each by the cluster of the picture cue ms into it.
type movie struct{ clusters, pictures, size, cue, start, jump int }

// file is the movie as a file, and its audio's samples.
func (m movie) file() ([]byte, int64) {
	const blocks, frames = 100, 480
	entry := func(number, kind uint64, codecID string, more []byte) []byte {
		e := appendUint(nil, idTrackNumber, number)
		e = appendUint(e, idTrackUID, number)
		e = appendUint(e, idTrackType, kind)
		e = appendString(e, idCodecID, codecID)
		return appendElement(nil, idTrackEntry, append(e, more...))
	}
	a := appendFloat(nil, idSamplingFreq, 48000)
	a = appendUint(a, idChannels, 2)
	a = appendUint(a, idBitDepth, 16)
	head := appendElement(nil, idInfo, appendUint(nil, idTimestampScale, 1_000_000))
	head = appendElement(head, idTracks, append(entry(1, 1, "V_MPEG4/ISO/AVC", nil),
		entry(2, trackTypeAudio, "A_PCM/INT/LIT", appendElement(nil, idAudio, a))...))

	block := func(track byte, rel int, data []byte) []byte {
		b := blockBody(int16(rel), data, 0x80)
		b[0] = 0x80 | track
		return appendElement(nil, idSimpleBlock, b)
	}
	picture, data := make([]byte, m.size), make([]byte, frames*4)
	var media, cues []byte
	seekLen := len(movieSeekHead(0))
	for c := range m.clusters {
		ms := m.start + c*1000
		if c >= m.clusters/2 {
			ms += m.jump
		}
		body := appendUint(nil, idTimestamp, uint64(ms))
		for i := range blocks {
			if i%(blocks/m.pictures) == 0 {
				body = append(body, block(1, i*10, picture)...)
			}
			for j := range data {
				data[j] = byte((c*blocks+i)*17 + j*3)
			}
			body = append(body, block(2, i*10, data)...)
		}
		at := appendUint(nil, idCueTrack, 1)
		at = appendUint(at, idCueClusterPosition, uint64(seekLen+len(head)+len(media)))
		cues = appendElement(cues, idCuePoint, appendElement(appendUint(nil, idCueTime, uint64(ms+m.cue)), idCueTrackPositions, at))
		media = appendElement(media, idCluster, body)
	}
	seg := append(movieSeekHead(seekLen+len(head)+len(media)), head...)
	seg = appendElement(append(seg, media...), idCues, cues)
	return appendElement((&Muxer{}).ebmlHeader(), idSegment, seg), int64(m.clusters * blocks * frames)
}

// movieSeekHead is a SeekHead placing the Cues at pos, as long whatever pos is.
func movieSeekHead(pos int) []byte {
	e := appendElement(nil, idSeekID, appendID(nil, idCues))
	return appendElement(nil, idSeekHead, appendElement(nil, idSeek, appendUintFixed(e, idSeekPosition, uint64(pos), 8)))
}

// checkSeeks holds seeks all over file, each on a demuxer of its own, to land
// where one behind a walk of the whole file does, and to read about as much of
// the file as lies in front of their target.
func checkSeeks(t *testing.T, name string, file []byte) {
	t.Helper()
	full, err := NewDemuxer(container.BytesSource(file), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := full.Walk(t.Context()); err != nil {
		t.Fatal(err)
	}
	total := full.Tracks()[0].Samples
	const steps = 40
	for k := range int64(steps) {
		for _, off := range []int64{0, -480, 481} {
			target := max(total*k/steps+off, 0)
			landed, read, d := landAll(t, file, []int64{target})
			if want, err := full.SeekSample(context.Background(), 0, target); err != nil || landed[0] != want {
				t.Errorf("%s: a seek to %d landed at %d, behind a whole walk at %d (%v)", name, target, landed[0], want, err)
			}
			if d.walked {
				t.Errorf("%s: a seek to %d of %d walked the whole file", name, target, total)
			}
			if most := int64(len(file))*(k+2)/steps + 2*srcwin.Chunk; read > most {
				t.Errorf("%s: a seek to %d of %d read %d of %d bytes, want at most %d", name, target, total, read, len(file), most)
			}
		}
	}
}

// TestASeekWalksToItsTarget: a seek walks the clusters until it has counted the
// target, by the count alone. A movie's index names its pictures, a segment of a
// recording starts its clock where the last one ended, one that lost packets
// jumps, and a stream written to a pipe has no index.
func TestASeekWalksToItsTarget(t *testing.T) {
	audio, _ := seekFixture(t)
	checkSeeks(t, "audio alone", audio)
	for name, m := range map[string]movie{
		"a movie": {clusters: 20, pictures: 4, size: 20 << 10},
		"a movie, a keyframe inside each cluster": {clusters: 20, pictures: 4, size: 20 << 10, cue: 500},
		"a movie from twenty minutes on":          {clusters: 20, pictures: 4, size: 20 << 10, start: 1_200_000},
		"a movie whose clock jumps":               {clusters: 20, pictures: 4, size: 20 << 10, jump: 30_000},
	} {
		file, total := m.file()
		checkSeeks(t, name, file)
		assertTailExact(t, file, file[:len(file)-1], total/2+1000)
	}
	track, pkts := pcmCase(t, 4000, 4000*480)
	checkSeeks(t, "a stream with no index", muxToBytes(t, track, nil, pkts, codec.Trailer{Samples: 4000 * 480}))
}

// TestAWalkReadsAsTheBlocksLie: a walk needs a block's header and no picture.
// Pictures longer than the window are passed over, and where the audio lies
// close, in a movie of small pictures as in an audio file, a read takes in
// many blocks.
func TestAWalkReadsAsTheBlocksLie(t *testing.T) {
	walk := func(t *testing.T, file []byte) *testutil.CountingSource {
		src := &testutil.CountingSource{Src: container.BytesSource(file)}
		d, err := NewDemuxer(src, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Walk(t.Context()); err != nil {
			t.Fatal(err)
		}
		return src
	}
	t.Run("large pictures", func(t *testing.T) {
		file, total := movie{clusters: 10, pictures: 4, size: 400 << 10}.file()
		src := walk(t, file)
		if most := int64(len(file)) / 5; src.Bytes > most {
			t.Errorf("a walk read %d of %d bytes, %d of them audio; want at most %d", src.Bytes, len(file), total*4, most)
		}
	})
	audio, _ := seekFixture(t)
	small, _ := movie{clusters: 20, pictures: 20, size: 8 << 10}.file()
	for name, file := range map[string][]byte{"small pictures": small, "audio alone": audio} {
		t.Run(name, func(t *testing.T) {
			src := walk(t, file)
			// A window's worth takes a header and the fill behind it.
			if most := len(file)/srcwin.Chunk*2 + 40; src.Reads > most {
				t.Errorf("a walk of %d bytes took %d reads, want at most %d", len(file), src.Reads, most)
			}
			if src.Bytes > int64(len(file))*5/4 {
				t.Errorf("a walk of %d bytes read %d", len(file), src.Bytes)
			}
		})
	}
}
