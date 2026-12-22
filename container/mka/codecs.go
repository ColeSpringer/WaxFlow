package mka

import (
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/codec/pcm"
	"github.com/colespringer/waxflow/codec/vorbis"
	"github.com/colespringer/waxflow/container/internal/flacmask"
	"github.com/colespringer/waxflow/waxerr"
)

// trackEntry is the subset of a Matroska TrackEntry the demuxer keeps: enough
// to select the audio track and wire its decoder.
type trackEntry struct {
	number    uint64
	trackType uint64
	codecID   string
	codecName string // trimmed codecID prefix, for diagnostics
	codecPriv []byte
	rate      int // 8000 unless the Audio element states one
	channels  int // 1 unless the Audio element states one
	bitDepth  int
	// rateStated and channelsStated say the file wrote the two above rather
	// than leaving them to the format's defaults.
	rateStated     bool
	channelsStated bool
	codecDelay     int64 // nanoseconds
	seekPreRoll    int64 // nanoseconds
	def            bool
	enabled        bool
	// framePrefix is what header removal stripped from the front of every
	// frame, put back before anything reads one. encErr refuses a track
	// whose ContentEncodings this build cannot undo.
	framePrefix []byte
	encErr      error
}

// codecSetup is the result of resolving a TrackEntry to a wired codec: the
// container.Track fields plus the state per-frame durations need.
type codecSetup struct {
	id     codec.ID
	config []byte
	fmt    audio.Format

	pcmBytesPerFrame int
	aacFrameLength   int
	aacCfg           aac.Config
	haveAAC          bool
	vorbisCfg        vorbis.Config
	vorbisModeBits   int
	haveVorbis       bool

	// warning is a note the resolving demuxer records once the track is
	// selected, for a limitation knowable from the codec config alone (an
	// explicitly signalled HE-AAC band limit). Empty for a clean track.
	warning string
}

// mkvCodecID maps a Matroska CodecID to a waxflow codec.ID, or "" for one this
// build does not decode; track selection names those by codecName.
func mkvCodecID(codecID string) codec.ID {
	switch {
	case codecID == "A_OPUS":
		return codec.Opus
	case codecID == "A_VORBIS":
		return codec.Vorbis
	case codecID == "A_FLAC":
		return codec.FLAC
	case codecID == "A_AAC" || hasPrefix(codecID, "A_AAC/"):
		return codec.AACLC
	case hasPrefix(codecID, "A_PCM/"):
		return codec.PCM
	case codecID == "A_MPEG/L3":
		return codec.MP3
	default:
		return ""
	}
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

// resolveCodec builds the codec setup for an audio TrackEntry with one of the
// six wired codecs. The container's CodecPrivate is translated to the
// Track.CodecConfig the matching decoder parses.
func resolveCodec(t *trackEntry) (codecSetup, error) {
	switch mkvCodecID(t.codecID) {
	case codec.Opus:
		return setupOpus(t)
	case codec.Vorbis:
		return setupVorbis(t)
	case codec.FLAC:
		return setupFLAC(t)
	case codec.AACLC:
		return setupAAC(t)
	case codec.PCM:
		return setupPCM(t)
	case codec.MP3:
		return setupMP3(t), nil
	default:
		return codecSetup{}, unsupported("codec %q is not one this build decodes", t.codecID)
	}
}

// setupMP3 wires an MPEG audio Layer III track from the Audio element. It has
// no CodecPrivate: each frame states its own rate and channel mode, so the
// first frame's header has the last word (selectTrack). The format is the
// decoder's output, which is floating point whatever BitDepth says.
func setupMP3(t *trackEntry) codecSetup {
	return codecSetup{id: codec.MP3, fmt: mp3.Header{Rate: t.rate, Channels: t.channels}.PCMFormat()}
}

// setupOpus wires an Opus track: CodecPrivate is the OpusHead the decoder and
// the Ogg mapping both parse, passed through unchanged.
func setupOpus(t *trackEntry) (codecSetup, error) {
	cfg, err := opus.ParseOpusHead(t.codecPriv)
	if err != nil {
		return codecSetup{}, err
	}
	return codecSetup{id: codec.Opus, config: t.codecPriv, fmt: cfg.Format()}, nil
}

// setupVorbis wires a Vorbis track: CodecPrivate is the Xiph-laced trio of
// header packets, the exact blob PackHeaders produces, so it is the codec
// config directly. The parsed config also drives per-packet durations.
func setupVorbis(t *trackEntry) (codecSetup, error) {
	cfg, err := vorbis.ParseConfig(t.codecPriv)
	if err != nil {
		return codecSetup{}, err
	}
	return codecSetup{
		id:             codec.Vorbis,
		config:         t.codecPriv,
		fmt:            cfg.Format(),
		vorbisCfg:      cfg,
		vorbisModeBits: vorbis.ModeBits(cfg),
		haveVorbis:     true,
	}, nil
}

// setupFLAC wires a FLAC track: CodecPrivate is the native fLaC header, from
// which the 34-byte STREAMINFO the decoder needs is extracted, and the speakers
// where a comment names them.
func setupFLAC(t *trackEntry) (codecSetup, error) {
	si, blocks, err := flacStreamInfo(t.codecPriv)
	if err != nil {
		return codecSetup{}, err
	}
	parsed, err := flac.ParseStreamInfo(si)
	if err != nil {
		return codecSetup{}, err
	}
	f := parsed.PCMFormat()
	for len(blocks) >= 4 {
		n := min(4+(int(blocks[1])<<16|int(blocks[2])<<8|int(blocks[3])), len(blocks))
		if blocks[0]&0x7F == flacmask.CommentBlock {
			f.Layout = flacmask.Layout(blocks[4:n], f.Channels)
		}
		blocks = blocks[n:]
	}
	return codecSetup{id: codec.FLAC, config: si, fmt: f}, nil
}

// setupAAC wires an AAC-LC track: CodecPrivate is the AudioSpecificConfig the
// decoder parses. The ASC is authoritative for rate and channels; the Audio
// element's channel count fills in only when the ASC left it implicit.
func setupAAC(t *trackEntry) (codecSetup, error) {
	if len(t.codecPriv) == 0 {
		return codecSetup{}, malformed("AAC track has no CodecPrivate (AudioSpecificConfig)")
	}
	cfg, err := aac.ParseASC(t.codecPriv)
	if err != nil {
		return codecSetup{}, err
	}
	// ParseASC leaves Channels 0 for an in-band PCE, whose element order the
	// decoder cannot know. Fill from the Audio element only up to stereo, the
	// two shapes where every element order agrees; past that Format refuses,
	// so a PCE track the container claims is multichannel is rejected by name
	// rather than decoded into the wrong speakers. A stated configuration
	// (1-6) carries its own count and layout and needs no fill-in.
	if cfg.Channels == 0 && t.channels >= 1 && t.channels <= 2 {
		cfg.Channels = t.channels
	}
	f, err := cfg.Format()
	if err != nil {
		return codecSetup{}, err
	}
	return aacSetup(cfg, t.codecPriv, f), nil
}

// aacSetup is the codec setup for an AAC track of config cfg, whose
// AudioSpecificConfig is asc, decoding to f.
func aacSetup(cfg aac.Config, asc []byte, f audio.Format) codecSetup {
	return codecSetup{
		id:             aac.TrackID(cfg),
		config:         asc,
		fmt:            f,
		aacFrameLength: cfg.OutputSamplesPerAU(),
		aacCfg:         cfg,
		haveAAC:        true,
		warning:        cfg.SBRWarning(),
	}
}

// preRoll is the sample count a seek should land before its target so an
// overlap-add decoder has rebuilt its inter-frame state by the first delivered
// sample. FLAC and PCM carry no such state and need none.
func (s codecSetup) preRoll() int64 {
	switch s.id {
	case codec.Opus:
		return 3840 // 80 ms at 48 kHz (RFC 7845)
	case codec.Vorbis:
		if s.haveVorbis {
			return int64(s.vorbisCfg.LongBlock())
		}
	case codec.AACLC:
		return 1024 // one IMDCT frame of overlap history
	case codec.HEAAC:
		return aac.HESeekPreroll
	case codec.MP3:
		return mp3SeekPreroll
	}
	return 0
}

const (
	// mp3SeekPreroll is three frames of the longest MPEG audio frame (1152
	// samples), for the filterbank's IMDCT overlap and synthesis window. The
	// bit reservoir is counted in bytes, which mp3Backoff covers.
	mp3SeekPreroll = 3 * 1152
	// mp3ReservoirBytes is the most main data a frame may take from the ones
	// before it (511 bytes) plus container/mpa's 64-byte margin.
	mp3ReservoirBytes = 511 + 64
	// mp3BackoffClusters bounds mp3Backoff, so a file of tiny clusters cannot
	// make a seek walk back to the start.
	mp3BackoffClusters = 128
)

// mp3FrameOverhead is what one frame of f spends ahead of its main data: the
// header, a CRC assumed present, and the side info, which is largest for
// MPEG-1 (32 kHz and up) stereo.
func mp3FrameOverhead(f audio.Format) int64 {
	h := mp3.Header{Channels: f.Channels, Version: mp3.MPEG2}
	if f.Rate >= 32000 {
		h.Version = mp3.MPEG1
	}
	return int64(mp3.HeaderLen + 2 + h.SideInfoLen())
}

// setupPCM wires a raw-PCM track from the CodecID (endianness and encoding)
// and the Audio element (rate, channels, bit depth).
func setupPCM(t *trackEntry) (codecSetup, error) {
	var enc pcm.Encoding
	switch t.codecID {
	case "A_PCM/INT/LIT":
		enc = pcm.SignedInt
	case "A_PCM/INT/BIG":
		enc = pcm.SignedInt
	case "A_PCM/FLOAT/IEEE":
		enc = pcm.Float
	default:
		return codecSetup{}, unsupported("unsupported PCM flavor %q", t.codecID)
	}
	if t.bitDepth == 0 {
		return codecSetup{}, malformed("PCM track has no BitDepth")
	}
	c := pcm.Config{Encoding: enc, Bits: t.bitDepth, BigEndian: t.codecID == "A_PCM/INT/BIG"}
	cfgBytes, err := c.MarshalBinary()
	if err != nil {
		// The depth came out of the file's Audio element, so the code follows
		// the reason: a depth this build does not carry is unsupported, and a
		// depth no PCM stream may state is damage.
		return codecSetup{}, waxerr.Annotate("mka: unusable PCM config", err)
	}
	if t.channels < 1 {
		return codecSetup{}, malformed("PCM track with %d channels", t.channels)
	}
	if t.channels > audio.MaxChannels {
		return codecSetup{}, unsupported("PCM track with %d channels; this build mixes at most %d",
			t.channels, audio.MaxChannels)
	}
	f := c.PCMFormat(t.rate, t.channels, audio.DefaultLayout(t.channels))
	return codecSetup{
		id:               codec.PCM,
		config:           cfgBytes,
		fmt:              f,
		pcmBytesPerFrame: c.BytesPerFrame(t.channels),
	}, nil
}

// flacStreamInfo extracts the 34-byte STREAMINFO body from a Matroska A_FLAC
// CodecPrivate, as the tag library reads it, with the metadata blocks behind
// it. The canonical form is a four
// byte marker and the STREAMINFO metadata block: the marker's bytes are not
// checked, as ffmpeg's demuxer leaves them. A bare 34-byte body that does not
// open with "fLaC" also reads. Two forms the library passes over still read
// here, so no file that read before stops: the marker with a bare body, and a
// block with no marker. The block with no marker is taken first, by its
// header (STREAMINFO, length 34): its byte 4 is the minimum block size's high
// byte, zero under 256, which the marker form would read as its block type.
func flacStreamInfo(priv []byte) (si, blocks []byte, err error) {
	at := func(b []byte) ([]byte, []byte, error) {
		return append([]byte(nil), b[:flac.StreamInfoLen]...), b[flac.StreamInfoLen:], nil
	}
	switch {
	case len(priv) == flac.StreamInfoLen && string(priv[:4]) != "fLaC":
		return at(priv) // bare STREAMINFO body
	case len(priv) >= 4+flac.StreamInfoLen && priv[0]&0x7F == 0 && priv[1] == 0 && priv[2] == 0 && priv[3] == flac.StreamInfoLen:
		return at(priv[4:]) // block, no marker
	case len(priv) >= 8+flac.StreamInfoLen && priv[4]&0x7F == 0:
		return at(priv[8:])
	}
	b := priv
	if len(b) >= 4 && string(b[:4]) == "fLaC" {
		b = b[4:]
	}
	if len(b) == flac.StreamInfoLen {
		return at(b) // bare STREAMINFO body
	}
	// Metadata block: a 1-byte type/flags header, a 24-bit length, then body.
	if len(b) < 4 {
		return nil, nil, malformed("FLAC CodecPrivate of %d bytes too short", len(priv))
	}
	if typ := b[0] & 0x7F; typ != 0 {
		return nil, nil, malformed("FLAC CodecPrivate first block is type %d, want STREAMINFO", typ)
	}
	length := int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	if length != flac.StreamInfoLen || 4+length > len(b) {
		return nil, nil, malformed("FLAC CodecPrivate STREAMINFO length %d", length)
	}
	return at(b[4:])
}

// frameSamples returns one codec frame's output length in samples, in the
// codec's decode timeline, from the frame's header. It drives per-packet
// PTS/Dur and the walk's raw total, once per frame in stream order as each
// block is timed (timeBlock); Vorbis carries state across the call, which is
// why that order matters, and a seek restart resets it (resetReading). The
// walk sums them into the seek index, so every codec's must be what its
// decoder delivers. A frame it cannot measure returns 0 rather than failing,
// and moves the anchors behind it by what the decoder makes of that frame.
func (d *Demuxer) frameSamples(data []byte) int64 {
	switch d.setup.id {
	case codec.Opus:
		n, err := opus.PacketSamples(data)
		if err != nil {
			return 0
		}
		return int64(n)
	case codec.AACLC, codec.HEAAC:
		// The ASC's per-AU output length: the frame length (1024, or 960
		// with the short-frame flag), doubled when SBR decode is active.
		if d.setup.aacFrameLength > 0 {
			return int64(d.setup.aacFrameLength)
		}
		return 1024
	case codec.PCM:
		if d.setup.pcmBytesPerFrame <= 0 {
			return 0
		}
		return int64(len(data) / d.setup.pcmBytesPerFrame)
	case codec.FLAC:
		fi, err := flac.ParseFrameHeader(data)
		if err != nil {
			return 0
		}
		return int64(fi.BlockSize)
	case codec.MP3:
		h, err := mp3.ParseHeader(data)
		if err != nil {
			return 0
		}
		return int64(h.SamplesPerFrame())
	case codec.Vorbis:
		if !d.setup.haveVorbis {
			return 0
		}
		block, ok := vorbis.PacketBlockSize(d.setup.vorbisCfg, d.setup.vorbisModeBits, data)
		if !ok {
			return 0
		}
		dur := int64(0)
		if d.vorbisPrevBlock != 0 {
			dur = int64(d.vorbisPrevBlock+block) / 4
		}
		d.vorbisPrevBlock = block
		return dur
	default:
		return 0
	}
}

// rank orders tracks for selection: one the file marks usable (FlagEnabled)
// ahead of one it does not, then a default track (FlagDefault) ahead of one
// that is not. The first of equals wins.
func (t *trackEntry) rank() int {
	r := 0
	if t.enabled {
		r += 2
	}
	if t.def {
		r++
	}
	return r
}
