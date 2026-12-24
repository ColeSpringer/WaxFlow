// Package codec defines the compressed-domain types and the Decoder and
// Encoder interfaces every WaxFlow codec implements. Everything
// is demuxer -> packets -> packet-decoder, even self-framing formats, so
// each codec meets each container through one uniform packet model.
//
// The package imports audio only; container wraps these types with track
// routing and codec never learns about containers.
package codec

import (
	"errors"

	"github.com/colespringer/waxflow/audio"
)

// ID names a codec. IDs appear in probe output, /caps, and cache keys, so
// they are part of the public contract.
type ID string

const (
	PCM     ID = "pcm"
	FLAC    ID = "flac"
	ALAC    ID = "alac"
	MP3     ID = "mp3"
	AACLC   ID = "aac-lc"
	HEAAC   ID = "he-aac"
	Opus    ID = "opus"
	Vorbis  ID = "vorbis"
	WavPack ID = "wavpack"
	APE     ID = "ape"
	// WMA covers Windows Media Audio 1 and 2 under one ID: the version rides
	// in the track's WAVEFORMATEX config, so a second ID would double the
	// registry, caps, and cache-key bookkeeping for what the config carries.
	WMA ID = "wma"
	// Musepack covers stream versions 7 and 8 under one ID for the same
	// reason: the version rides in the track's config.
	Musepack ID = "musepack"
	// WMALossless is its own ID rather than a version of WMA. The
	// one-ID-per-package rule above covers versions of one codec that a config
	// field discriminates; this is a different codec with a different
	// bitstream, different gates and its own revision lifecycle, and a
	// revision of one must not invalidate cached decodes of the other.
	WMALossless ID = "wmalossless"
	// WMAPro is its own ID for the same reason: a different bitstream with a
	// different table set, its own gates and its own revision lifecycle, and a
	// Pro revision must not invalidate cached decodes of a v2 or a lossless
	// source.
	WMAPro ID = "wmapro"
	// WMAVoice is its own ID for the same reason again. It shares nothing with
	// the other three but the container: a CELP speech coder rather than a
	// transform codec, with its own table set, its own gates and its own
	// revision lifecycle.
	WMAVoice ID = "wmavoice"
	// ALaw and MuLaw are the two G.711 companding laws, and they are two IDs
	// rather than one with the law in a config. The WMA rule above puts a
	// version in the config because nothing outside the decoder names the
	// versions apart; here everything does. A WAVE format tag, an AIFF-C
	// compression type, a QuickTime fourcc, ffprobe (pcm_alaw/pcm_mulaw) and
	// waxlabel all state the law, so an ID that did not would be the only
	// name in the chain that has to be unpacked to be read.
	ALaw  ID = "alaw"
	MuLaw ID = "mulaw"
	// IMAADPCM and MSADPCM are the two 4-bit ADPCM families, separate for the
	// WMALossless reason: different predictors, different block layouts and
	// their own revision lifecycles, so a fix to one must not invalidate
	// cached decodes of the other. The IMA layouts (WAV and
	// QuickTime) DO ride in the config, since they are one predictor written
	// two ways and no name outside the container tells them apart.
	IMAADPCM ID = "ima-adpcm"
	MSADPCM  ID = "ms-adpcm"
)

// Packet is one compressed unit as a codec defines it: a FLAC frame, an
// MP3 frame, an Opus packet, a run of PCM frames. PTS and Dur are sample
// counts in the codec's output timeline; Sync marks packets a decoder can
// start from after a seek.
//
// Discont marks a packet that does not follow the one delivered before it:
// the container dropped something in between, as damage it chose to read
// past. Nothing a decoder carries across packets survives a hole (a bit
// reservoir, a carried superframe, an adaptive codebook's history), so the
// format layer restarts the decoder there as it does after a seek, and tells
// a Positioner where the packet lands.
type Packet struct {
	Data    []byte
	PTS     int64
	Dur     int64
	Sync    bool
	Discont bool
}

// Positioner is implemented by a decoder whose output depends on where the
// decode began, so a resumed decode can be told its landing and produce what a
// decode from the start would have produced there.
//
// It is not bookkeeping in codec/wmavoice: its comfort-noise frames draw from
// a codebook at an offset that is a function of the frame index since the
// decoder started, so a resumed decode that starts counting at zero draws
// different noise in every silent passage, for good. Decoders that do not
// implement this are unaffected; the format layer calls it only when a
// decoder offers it.
type Positioner interface {
	// SetPosition names the output sample the next packet's first decoded
	// sample carries. It is called after Reset and before the first packet of
	// a resumed run.
	SetPosition(sample int64)
}

// Restarter is implemented by a decoder that reads a decode from the start of
// the stream differently from one resumed mid-stream. Reset leaves it
// resumed: it passes over the shapes only a landing produces and reports
// ErrNeedsHistory for state from before its landing. Restart puts it where a
// fresh decoder starts, where those shapes are damage. The format layer
// restarts it for a landing on the stream's first packet and resets it
// everywhere else, a hole included: a stamp says where a decode resumes, not
// whether it does.
type Restarter interface {
	Restart()
}

// ErrNeedsHistory is what a decode resumed mid-stream reports when the
// stream reuses state from before its landing that nothing restates, so a
// landing that early cannot produce what a linear decode produces there. The
// caller can land earlier and decode again. A decode from the start of the
// stream meets the same shape as damage and reports that instead.
var ErrNeedsHistory = errors.New("codec: the decode needs state from before its landing")

// Trailer carries gapless finalization from an encoder to a muxer:
// Samples is the true source length, Delay the encoder priming to trim
// from the front, Padding the trailing samples to trim.
//
// Samples carries container.Track's -1-means-unknown sentinel, and it is
// load-bearing rather than decorative: the muxers that can check a
// declared length against what they wrote do so as
// "Samples >= 0 && Samples != written", so a -1 is what lets a producer
// that genuinely does not know the length stay silent instead of asserting
// a wrong one. A zero is not that sentinel. It is a claim that the stream
// is empty, and those muxers will say so.
type Trailer struct {
	Samples int64
	Delay   int64
	Padding int64
}

// Decoder turns packets into PCM buffers.
//
// Emitted buffers are borrowed: they are valid only during the emit
// callback and the decoder may reuse them immediately after it returns.
// Decoders never stamp Buffer.Pos; position authority belongs to
// format.Media.
type Decoder interface {
	// Decode consumes one packet's payload and emits 0..n buffers (bit
	// reservoirs and decoder delay make packet-to-buffer non-1:1).
	Decode(pkt []byte, emit func(*audio.Buffer) error) error
	// Drain flushes decoder latency at end of stream.
	Drain(emit func(*audio.Buffer) error) error
	// Reset discards internal state after a seek.
	Reset()
}

// Mender is implemented by a decoder whose stream plays on past a packet it refuses.
// Every packet decodes to one length, and damage in one shows nowhere but in the
// decode: the format layer resets the decoder and makes a hole of the packet, a few in a
// row at most, counted as any other is (format.Info.Lost). Decode refuses a packet before
// it emits any of it.
type Mender interface {
	// PacketSamples is how many samples a packet decodes to.
	PacketSamples() int64
	// Torn says that the packet decoded next may be damaged, which its container
	// can tell where the packet itself does not.
	Torn()
}

// Releaser is optionally implemented by decoders and encoders that hold
// pooled scratch buffers. Release returns them to the pool; the codec
// must not be used afterward. format.Media calls it on Close, so codecs
// that borrow from audio's pool should implement it rather than leaving
// scratch to the garbage collector.
type Releaser interface {
	Release()
}

// Encoder turns PCM buffers into packets.
//
// Emitted packets are borrowed: Data is valid only during the emit
// callback.
type Encoder interface {
	// InputFormat is the exact PCM format Encode expects; the pipeline
	// converts upstream (for example opus: 48kHz float32).
	InputFormat() audio.Format
	// FrameSize is the encoder's native frame length in samples for the
	// framer stage to re-chunk to, or 0 when any length is accepted.
	FrameSize() int
	Encode(src *audio.Buffer, emit func(Packet) error) error
	// Finish flushes delayed packets and returns the gapless Trailer for
	// Muxer.End.
	Finish(emit func(Packet) error) (Trailer, error)
	// CodecConfig returns the out-of-band configuration blob the target
	// container stores (ASC, OpusHead, STREAMINFO, magic cookie).
	CodecConfig() []byte
}
