package riff

import (
	"context"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/adpcm"
	"github.com/colespringer/waxflow/codec/pcm"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/blocks"
	"github.com/colespringer/waxflow/container/internal/mpegframes"
	"github.com/colespringer/waxflow/internal/testutil"
)

// minMPEGFrame is the smallest compliant Layer III frame (8 kbit/s at
// 24 kHz), which bounds how many packets a frame-walked payload can yield.
const minMPEGFrame = 24

// FuzzDemux asserts the hostile-input invariants on arbitrary bytes: no
// panics, no unbounded allocations, errors instead of garbage tracks, and
// the strict progress guarantee (packet reading terminates in a bounded
// number of iterations).
func FuzzDemux(f *testing.F) {
	// Seed with real muxer output in the shapes the parser branches on.
	seed := func(cfg pcm.Config, channels, frames int, announce int64, opts *MuxerOptions) []byte {
		fm := cfg.PCMFormat(44100, channels, audio.DefaultLayout(channels))
		cfgBytes, err := cfg.MarshalBinary()
		if err != nil {
			f.Fatal(err)
		}
		ws := &memWS{}
		m := NewMuxer(ws, opts)
		track := container.Track{Codec: codec.PCM, CodecConfig: cfgBytes, Fmt: fm, Samples: announce}
		if err := m.Begin([]container.Track{track}); err != nil {
			f.Fatal(err)
		}
		wire := make([]byte, cfg.BytesPerFrame(channels)*frames)
		err = m.WritePacket(container.Packet{Packet: codec.Packet{Data: wire, Dur: int64(frames), Sync: true}})
		if err != nil {
			f.Fatal(err)
		}
		if err := m.End(codec.Trailer{Samples: int64(frames)}); err != nil {
			f.Fatal(err)
		}
		return ws.Buf
	}
	f.Add(seed(pcm.Config{Encoding: pcm.SignedInt, Bits: 16}, 2, 64, 64, nil))
	f.Add(seed(pcm.Config{Encoding: pcm.Float, Bits: 32}, 1, 40, 40, nil))
	f.Add(seed(pcm.Config{Encoding: pcm.SignedInt, Bits: 32, ValidBits: 24}, 6, 16, 16, nil))
	f.Add(seed(pcm.Config{Encoding: pcm.SignedInt, Bits: 16}, 2, 300, 300, &MuxerOptions{SizeLimit: 128}))
	// The compressed tags, which the muxer cannot write: their block geometry
	// lives in the fmt chunk's extra bytes and their length in a fact chunk,
	// so a mutation of one of these edits a block size, a samples-per-block
	// count, a predictor table or a declared length, none of which a PCM seed
	// carries at all.
	f.Add(wavHeader(tagALaw, 1, 8000, 1, 8, nil, make([]byte, 64), 64))
	f.Add(wavHeader(tagMuLaw, 2, 8000, 2, 8, nil, make([]byte, 64), -1))
	f.Add(wavHeader(tagIMAADPCM, 1, 8000, 20, 4, imaExtra(33), make([]byte, 80), 100))
	f.Add(wavHeader(tagIMAADPCM, 2, 44100, 24, 4, imaExtra(17), make([]byte, 96), -1))
	f.Add(wavHeader(tagMSADPCM, 1, 8000, 20, 4, msExtra(28, adpcm.DefaultCoefs), make([]byte, 80), 100))
	f.Add(wavHeader(tagMSADPCM, 2, 44100, 32, 4, msExtra(20, adpcm.DefaultCoefs), make([]byte, 128), -1))
	// MP3, whose payload is not a flat array at all: the frames state their
	// own lengths, so a mutation here edits a frame header rather than a
	// geometry field and the walk has to resync from it.
	f.Add(fixtureBytes(f, "mp3.wav"))
	f.Add(wavHeader(tagMP3, 1, 22050, 576, 0, mp3Extra(1393), nil, 23616))
	// A frame run long enough for the walker to give an index snapshot.
	f.Add(wavHeader(tagMP3, 1, 24000, 1, 0, mp3Extra(0), testutil.ShortMP3Frames(mpegframes.IdxMinFrames+16), -1))
	// An ID3v1 tag behind the RIFF chunk, in plain RIFF and in RF64.
	f.Add(fixtureBytes(f, "id3v1.wav"))
	f.Add(fixtureBytes(f, "id3v1-rf64.wav"))
	f.Add([]byte("RIFF\xff\xff\xff\xffWAVE"))
	f.Add([]byte("RF64\xff\xff\xff\xffWAVEds64"))

	f.Fuzz(func(t *testing.T, data []byte) {
		// What the open stated, what the read added up to, and the last
		// packet's length.
		var (
			track        container.Track
			units        *blocks.Reader
			byUnits      bool
			got, lastDur int64
		)
		testutil.DemuxFuzz{
			Open: func(src container.Source, strict bool) (container.Demuxer, error) {
				return NewDemuxer(src, &container.DemuxerOptions{Strict: strict})
			},
			Targets: []int64{0, 1000, 1 << 20, 1 << 40},
			SeekPTS: true,
			Walk:    true,
			Restore: true,
			Opened: func(t testing.TB, d container.Demuxer, _ bool) {
				track, got, lastDur = d.Tracks()[0], 0, 0
				// Unknown is the one negative length a track may state, and
				// only where nothing in the file counted the samples: a frame
				// run with no metadata frame and no fact chunk.
				units, byUnits = d.(*Demuxer).payload.(*blocks.Reader)
				if track.Samples < 0 && (byUnits || track.Samples != -1) {
					t.Fatalf("accepted track with sample count %d", track.Samples)
				}
			},
			// Progress guarantee: every packet carries at least one unit,
			// and the smallest unit either shape can deliver is bounded
			// below, so the read is bounded by the input size.
			MaxPackets: func(raw []byte) int64 {
				if !byUnits {
					return int64(len(raw))/minMPEGFrame + 2 // one frame per packet
				}
				// Whole units up to StandardChunk frames, so every packet but
				// the last holds over half that, and 4-bit ADPCM, the densest
				// unit here, spends a byte on two frames.
				return int64(len(raw))/int64(audio.StandardChunk/4) + 2
			},
			Packet: func(_ testing.TB, pkt *container.Packet) {
				got += pkt.Dur
				lastDur = pkt.Dur
			},
			Read: func(t testing.TB, dm container.Demuxer, strict bool, _ error) {
				d := dm.(*Demuxer)
				if byUnits {
					// The walk delivers whole UNITS, which for a block codec is
					// more than the track's length: the file's declared count can
					// stop inside the last block, and format.Media trims there.
					// What is bounded is the payload, which the declared length
					// also cannot exceed.
					capacity := units.Units() * units.UnitFrames()
					if got > capacity {
						t.Fatalf("read %d samples from a payload holding %d", got, capacity)
					}
					if track.Samples > capacity {
						t.Fatalf("track declares %d samples from a payload holding %d", track.Samples, capacity)
					}
				} else if track.Samples > 0 {
					// A frame walk has no capacity to compare against without
					// running the walk itself, but the payload's byte length still
					// bounds it: nothing shorter than minMPEGFrame is a frame, so
					// a declared length above that many frames' worth is one the
					// file cannot be describing. This is the shape a fact chunk of
					// four billion samples takes on a four-kilobyte payload.
					ceiling := int64(len(data)) / minMPEGFrame * lastDur
					if lastDur > 0 && track.Samples > ceiling {
						t.Fatalf("track declares %d samples from %d bytes of frames (at most %d)",
							track.Samples, len(data), ceiling)
					}
				}

				// A seek mid-file lands at or before the target, on a unit
				// boundary or the frame the reservoir backoff reaches, and the
				// packet read after it starts there, as SeekPTS holds elsewhere.
				if track.Samples <= 0 {
					return
				}
				target := track.Samples / 2
				landed, err := d.SeekSample(context.Background(), 0, target)
				if err != nil {
					// A frame walk builds its index on demand, so a seek is
					// the call that reaches damage further down the payload,
					// and under Strict it fails there rather than at open.
					// That is the only way a seek may fail: a unit walk
					// computes its landing, and a tolerant frame walk records
					// the damage and carries on.
					if byUnits || !strict {
						t.Fatalf("SeekSample(%d): %v", target, err)
					}
					return
				}
				if landed > target {
					t.Fatalf("SeekSample(%d) landed at %d", target, landed)
				}
				if byUnits && landed != target/units.UnitFrames()*units.UnitFrames() {
					t.Fatalf("SeekSample(%d) = %d, want the unit boundary at or before it", target, landed)
				}
				var pkt container.Packet
				if err := d.ReadPacket(&pkt); err == nil && pkt.PTS != landed {
					t.Fatalf("post-seek PTS = %d, want %d", pkt.PTS, landed)
				}
			},
		}.Run(t, data)
	})
}
