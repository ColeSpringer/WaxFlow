package mp4

import (
	"encoding/binary"
	"math"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/codec/alac"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/container/internal/codecname"
)

// parseStsd parses the sample description box, reading the first audio
// sample entry into the track. ALAC, AAC-LC, Opus, FLAC, MP3, and
// uncompressed PCM in both families' spellings are wired; an entry of any
// other format leaves t.codec set to the format name so selectAudio can
// report it.
func (d *Demuxer) parseStsd(t *track, payload []byte, depth int) error {
	if depth > maxDepth {
		return malformed("box nesting deeper than %d", maxDepth)
	}
	_, _, rest, ok := fullBox(payload)
	if !ok || len(rest) < 4 {
		return malformed("stsd truncated")
	}
	entries := be32(rest)
	rest = rest[4:]
	if entries == 0 {
		return malformed("stsd has no sample entries")
	}
	done := false
	return walkBoxes(rest, func(format string, body []byte) error {
		if done {
			return nil // one audio sample description is enough
		}
		done = true
		return d.parseAudioSampleEntry(t, format, body)
	})
}

// parseAudioSampleEntry reads the AudioSampleEntry header and dispatches on
// the sample format to extract the codec configuration.
func (d *Demuxer) parseAudioSampleEntry(t *track, format string, body []byte) error {
	// SampleEntry: reserved(6) + data_reference_index(2). AudioSampleEntry
	// (QTFF/ISO v0): version(2) revision(2) vendor(4) channelcount(2)
	// samplesize(2) compressionID(2) packetsize(2) samplerate(4, 16.16).
	if len(body) < 28 {
		return malformed("audio sample entry %q truncated", format)
	}
	version := be16(body[8:10])
	channels := int(be16(body[16:18]))
	bitsPerSample := int(be16(body[18:20]))
	sampleRate := int(be32(body[24:28]) >> 16)

	childOff := 28
	switch version {
	case 1:
		childOff = 28 + 16 // samplesPerPacket, bytesPerPacket, bytesPerFrame, bytesPerSample
	case 2:
		rate, ch, bits, err := v2SoundFields(format, body)
		if err != nil {
			return err
		}
		sampleRate, channels, bitsPerSample = rate, ch, bits
		// The version 2 struct states its own size, which is where the
		// extensions begin: measured from the start of the sample entry, so
		// including the 8-byte box header this body no longer has. Taking the
		// fixed 64 instead would start the children mid-struct on an entry
		// that carries more than the fields above, and the codec config would
		// read as absent. Bounded both ways, since the field is the file's.
		childOff = 28 + 36
		if sz := int(be32(body[28:32])); sz-8 > childOff && sz-8 <= len(body) {
			childOff = sz - 8
		}
	}
	if childOff > len(body) {
		childOff = len(body)
	}
	raw := body[childOff:]

	// Unwrap a QuickTime 'wave' box, which nests the codec extension. The
	// list as it stands is kept too: an uncompressed entry can carry boxes
	// both inside the wrapper ('enda') and beside it ('srat').
	children := raw
	if wave := findChild(raw, "wave"); wave != nil {
		children = wave
	}

	// Uncompressed audio is taken ahead of the switch, because it is spelled
	// two ways that a switch on the fourcc cannot both express: an "ms" entry
	// names its codec with a WAVE format tag rather than a fourcc, and the
	// fourccs proper are matched case-insensitively, as the reference reader
	// matches them. Every other "ms" tag falls to the default arm below, which
	// names it. See stsdpcm.go.
	pcmEnt := pcmEntry{format: format, canon: pcmFourcc(format), body: body,
		children: children, raw: raw, version: version, channels: channels,
		samplesize: bitsPerSample, rate: sampleRate}
	tag, isMS := codecname.QuickTimeWaveTag(format)
	if pcmEnt.canon != "" || (isMS && isPCMWaveTag(tag)) {
		return d.setPCM(t, pcmEnt)
	}
	// The companded and block-coded codecs are taken here too, and for the
	// same two reasons: an "ms" entry names them with a format tag, and their
	// fourccs are matched case-insensitively. See stsdcodecs.go.
	pcmEnt.canon = codecFourcc(format)
	if pcmEnt.canon != "" || (isMS && isCodecWaveTag(tag)) {
		return d.setCodec(t, pcmEnt)
	}
	// MP3 has two spellings here too, and neither reaches setCodec: its
	// payload is self-framing rather than a run of fixed-size units, so there
	// is no geometry to read out of an "ms" entry's WAVEFORMATEX and nothing
	// for the uniform sample table to do. The fourcc form is in the switch
	// below, beside the other codecs that state everything in their own
	// bitstream.
	//
	// So the WAVEFORMATEX is not read at all, and the channel reconciliation
	// setCodec does against it is not missing here: for MP3 both of them are
	// claims that lose. mp3AdoptFrameFormat reads the first frame's own header
	// at selection and warns when the entry disagrees, which is the same
	// treatment the '.mp3' fourcc gets and a stronger cross-check than one
	// header field against another. The version 2 fields are already folded
	// in above, so a high rate reaches this as the entry's own.
	if isMS && tag == waveTagMP3 {
		return d.setMP3(t, sampleRate, channels)
	}

	switch format {
	case "alac":
		return d.setALAC(t, children)
	case "mp4a":
		return d.setMP4A(t, children, sampleRate, channels)
	case "Opus":
		return d.setOpus(t, children)
	case "fLaC":
		return d.setFLAC(t, children)
	case ".mp3":
		// The fourcc QuickTime writes for MPEG audio, in a version 1 entry
		// with no esds: what the entry says is all there is, which is enough.
		// See setMP3.
		return d.setMP3(t, sampleRate, channels)
	default:
		// An audio codec this build has no decoder for. The label names it
		// where a name is known and quotes the fourcc where none is, so the
		// "found:" list a refusal prints cannot carry a raw NUL: an "ms"
		// entry's last two bytes are a WAVE format tag, not text.
		t.codec = codec.ID(codecname.Label(format))
		return nil
	}
}

// The bounds v2SoundFields sanity-checks its fields against. They are wide
// enough that no real file is refused (the point of a version 2 entry is a
// rate the 16.16 field cannot hold) and narrow enough that the conversions
// below stay in range on a 32-bit int. What a track may actually carry is
// audio.Format's business, and it refuses with its own words.
const (
	v2MaxRate     = 1 << 24
	v2MaxChannels = 255
	v2MaxDepth    = 64
)

// v2SoundFields reads a QuickTime version 2 sound description, which puts
// constants (3 channels, 16 bits, a 1.0 rate) in the v0 field positions and
// carries the real values in its own struct: a float64 rate at 32, a 32-bit
// channel count at 40, and constBitsPerChannel at 48. The depth is meaningful
// for LPCM only and reads 0 for a compressed codec, which is the same "unknown"
// the caller already handles.
func v2SoundFields(format string, body []byte) (rate, channels, bits int, err error) {
	// The v2 struct runs to 64 bytes; an entry that declares version 2 and
	// stops inside it is damage, not a short entry with no children.
	if len(body) < 28+36 {
		return 0, 0, 0, malformed("version 2 audio sample entry %q truncated (%d bytes)", format, len(body))
	}
	hz := math.Float64frombits(be64(body[32:40]))
	if !(hz >= 1 && hz <= v2MaxRate) {
		return 0, 0, 0, malformed("version 2 audio sample entry %q declares a %v Hz rate", format, hz)
	}
	ch := be32(body[40:44])
	if ch == 0 || ch > v2MaxChannels {
		return 0, 0, 0, malformed("version 2 audio sample entry %q declares %d channels", format, ch)
	}
	depth := be32(body[48:52])
	if depth > v2MaxDepth {
		return 0, 0, 0, malformed("version 2 audio sample entry %q declares %d bits per channel", format, depth)
	}
	return int(math.Round(hz)), int(ch), int(depth), nil
}

// setOpus reads the 'dOps' box (Opus-in-ISOBMFF) and rebuilds the OpusHead
// codec config, the inverse of seg.go's opusSampleEntry. dOps is big-endian
// where OpusHead is little-endian, so the fields are byte-swapped; only channel
// mapping family 0 (mono and stereo single-stream) is read, matching the muxer.
func (d *Demuxer) setOpus(t *track, children []byte) error {
	dops := findChild(children, "dOps")
	if dops == nil {
		return malformed("Opus sample entry has no dOps box")
	}
	// Version(1) OutputChannelCount(1) PreSkip(2) InputSampleRate(4)
	// OutputGain(2) ChannelMappingFamily(1).
	if len(dops) < 11 {
		return malformed("dOps box truncated (%d bytes)", len(dops))
	}
	if family := dops[10]; family != 0 {
		return unsupported("Opus channel mapping family %d unsupported", family)
	}
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8] = 1                                              // version
	head[9] = dops[1]                                        // channel count
	binary.LittleEndian.PutUint16(head[10:], be16(dops[2:])) // pre-skip
	binary.LittleEndian.PutUint32(head[12:], be32(dops[4:])) // input sample rate
	binary.LittleEndian.PutUint16(head[16:], be16(dops[8:])) // output gain
	head[18] = 0                                             // channel mapping family 0
	cfg, err := opus.ParseOpusHead(head)
	if err != nil {
		return err
	}
	t.codec = codec.Opus
	t.codecConfig = head
	t.fmt = cfg.Format()
	t.preSkip = int64(cfg.PreSkip)
	return nil
}

// setFLAC reads the 'dfLa' box (FLAC-in-ISOBMFF) and extracts the STREAMINFO,
// the inverse of seg.go's flacSampleEntry.
func (d *Demuxer) setFLAC(t *track, children []byte) error {
	dfla := findChild(children, "dfLa")
	if dfla == nil {
		return malformed("FLAC sample entry has no dfLa box")
	}
	// FullBox(4) then a metadata block: a 4-byte block header (last-flag|type,
	// 24-bit length) and the STREAMINFO body.
	_, _, rest, ok := fullBox(dfla)
	if !ok || len(rest) < 4+flac.StreamInfoLen {
		return malformed("dfLa box truncated")
	}
	if typ := rest[0] & 0x7F; typ != 0 {
		return malformed("dfLa first metadata block is type %d, want STREAMINFO", typ)
	}
	si := append([]byte(nil), rest[4:4+flac.StreamInfoLen]...)
	parsed, err := flac.ParseStreamInfo(si)
	if err != nil {
		return err
	}
	t.codec = codec.FLAC
	t.codecConfig = si
	t.fmt = parsed.PCMFormat()
	if l := boxSpeakers(findChild(children, "chnl"), parsed.Channels); l != 0 {
		t.fmt.Layout = l
	}
	return nil
}

// setALAC extracts the ALAC magic cookie (the 'alac' extension box) and
// builds the track format from it.
func (d *Demuxer) setALAC(t *track, children []byte) error {
	ext := findChild(children, "alac")
	if ext == nil {
		return malformed("ALAC sample entry has no magic cookie")
	}
	// The extension box carries a 4-byte version/flags prefix before the
	// 24-byte ALACSpecificConfig; older tools store the bare config.
	cookie := ext
	if len(ext) >= 28 {
		cookie = ext[4:]
	}
	cfg, err := alac.ParseMagicCookie(cookie)
	if err != nil {
		return err
	}
	t.codec = codec.ALAC
	t.codecConfig = append([]byte(nil), cfg.Cookie...)
	t.fmt = cfg.Format()
	return nil
}

// setMP4A extracts the AudioSpecificConfig from the esds descriptor and
// builds the track format. A non-AAC object type is named but left
// unwired.
func (d *Demuxer) setMP4A(t *track, children []byte, rate, channels int) error {
	esds := findChild(children, "esds")
	if esds == nil {
		return malformed("mp4a sample entry has no esds")
	}
	asc, objType, err := parseESDS(esds)
	if err != nil {
		return err
	}
	if isMP3ObjectType(objType) {
		// The object type names MPEG audio and no layer; selectAudio reads
		// that off the first frame.
		return d.setMP3(t, rate, channels)
	}
	if !isAACObjectType(objType) {
		t.codec = codec.ID(objectTypeName(objType))
		return nil
	}
	if len(asc) == 0 {
		return malformed("mp4a esds carries no AudioSpecificConfig")
	}
	cfg, err := aac.ParseASC(asc)
	if err != nil {
		return err
	}
	// The ASC is authoritative for rate and channels; fall back to the
	// sample entry only when the ASC left channels implicit (config 0).
	// That fallback is why the sample entry's channelcount is read at all:
	// a multichannel mp4a conventionally writes 2 there, so for a stated
	// configuration it is a field that lies and the ASC wins.
	if cfg.Channels == 0 {
		cfg.Channels = channels
	}
	// An esds carries a full ASC, so HE-AAC signals explicitly here and the
	// band limit is knowable at open. Record it on the track rather than
	// emitting it now: this runs for every mp4a track, and a file with an
	// alternate audio track we never select would otherwise warn about audio
	// nobody decodes. selectAudio emits it for the chosen track, which is what
	// mka does.
	f, err := cfg.Format()
	if err != nil {
		return err
	}
	t.note = cfg.SBRWarning()
	t.codec = aac.TrackID(cfg)
	t.codecConfig = append([]byte(nil), asc...)
	t.fmt = f
	t.perAU = int64(cfg.OutputSamplesPerAU())
	t.implicitHE = implicitHE(cfg)
	return nil
}

// setMP3 wires an MP3 track from the sample entry alone.
//
// There is no codec configuration to read and none to carry: an MPEG audio
// frame states its own version, rate, channel mode, and bit rate in its
// four-byte header, so the decoder needs nothing from the container, and the
// esds an mp4a entry wraps this in carries no DecoderSpecificInfo either. The
// entry's rate and channel count are the container's claim about the stream,
// which is what every other codec here takes them for.
//
// The format is the one mp3.Header.PCMFormat returns rather than one built
// here, because it is the decoder's output that has to be described: Layer III
// reconstruction is floating point, so the lossy convention applies and the
// entry's samplesize (conventionally 16) is not the output depth.
func (d *Demuxer) setMP3(t *track, rate, channels int) error {
	t.codec = codec.MP3
	t.fmt = mp3.Header{Rate: rate, Channels: channels}.PCMFormat()
	return nil
}

// findChild returns the payload of the first child box of the given type,
// or nil. It walks a single level.
func findChild(body []byte, typ string) []byte {
	var found []byte
	_ = walkBoxes(body, func(t string, payload []byte) error {
		if found == nil && t == typ {
			found = payload
		}
		return nil
	})
	return found
}

// parseESDS parses an esds box into its AudioSpecificConfig and the object
// type indication (ISO 14496-1 descriptors).
func parseESDS(payload []byte) (asc []byte, objType byte, err error) {
	_, _, rest, ok := fullBox(payload)
	if !ok {
		return nil, 0, malformed("esds truncated")
	}
	tag, body, _, ok := readDescriptor(rest)
	if !ok || tag != tagES {
		return nil, 0, malformed("esds has no ES_Descriptor")
	}
	if len(body) < 3 {
		return nil, 0, malformed("ES_Descriptor truncated")
	}
	flags := body[2]
	p := body[3:]
	if flags&0x80 != 0 { // streamDependenceFlag
		if len(p) < 2 {
			return nil, 0, malformed("ES_Descriptor truncated")
		}
		p = p[2:]
	}
	if flags&0x40 != 0 { // URL_Flag
		if len(p) < 1 || len(p) < 1+int(p[0]) {
			return nil, 0, malformed("ES_Descriptor URL truncated")
		}
		p = p[1+int(p[0]):]
	}
	if flags&0x20 != 0 { // OCRstreamFlag
		if len(p) < 2 {
			return nil, 0, malformed("ES_Descriptor truncated")
		}
		p = p[2:]
	}
	for len(p) >= 2 {
		dt, dbody, drest, ok := readDescriptor(p)
		if !ok {
			break
		}
		if dt == tagDecoderConfig {
			if len(dbody) < 13 {
				return nil, 0, malformed("DecoderConfigDescriptor truncated")
			}
			objType = dbody[0]
			q := dbody[13:]
			for len(q) >= 2 {
				st, sbody, srest, ok := readDescriptor(q)
				if !ok {
					break
				}
				if st == tagDecoderSpecific {
					asc = sbody
				}
				q = srest
			}
		}
		p = drest
	}
	return asc, objType, nil
}

// MPEG-4 descriptor tags (ISO 14496-1 section 7.2.6).
const (
	tagES              = 0x03
	tagDecoderConfig   = 0x04
	tagDecoderSpecific = 0x05
)

// readDescriptor parses one MPEG-4 descriptor: a tag byte, an expandable
// length (up to four 7-bit groups), then the body. A length overrunning
// the buffer is clamped so a crafted descriptor cannot induce a panic.
func readDescriptor(b []byte) (tag byte, body, rest []byte, ok bool) {
	if len(b) < 2 {
		return 0, nil, nil, false
	}
	tag = b[0]
	i := 1
	length := 0
	for range 4 {
		if i >= len(b) {
			return 0, nil, nil, false
		}
		c := b[i]
		i++
		length = length<<7 | int(c&0x7F)
		if c&0x80 == 0 {
			break
		}
	}
	if length > maxDescriptorLen {
		length = maxDescriptorLen
	}
	if i+length > len(b) {
		length = len(b) - i
	}
	return tag, b[i : i+length], b[i+length:], true
}

// isAACObjectType reports whether an esds objectTypeIndication denotes AAC:
// MPEG-4 Audio (0x40) or MPEG-2 AAC main/LC/SSR (0x66-0x68). This mapping is
// an MP4/esds fact, so it lives here rather than in the codec layer.
func isAACObjectType(ot byte) bool {
	switch ot {
	case 0x40, 0x66, 0x67, 0x68:
		return true
	}
	return false
}

// isMP3ObjectType reports whether an object type indication names MPEG audio.
// 0x69 is MPEG-2 audio and 0x6B MPEG-1, of any layer; Layer III of both is
// the same bitstream to a decoder that reads each frame's own header, which
// is what codec/mp3 does, so they are one arm.
func isMP3ObjectType(ot byte) bool {
	switch ot {
	case 0x69, 0x6B:
		return true
	}
	return false
}

// objectTypeName names an object type indication for diagnostics: what the
// "no decodable audio track (found: ...)" refusal says it skipped.
//
// MPEG audio (0x69, 0x6B) is deliberately absent. It used to be here, and it
// is decoded now, so setMP4A takes it before this is reached; leaving the arm
// would be a name nothing can produce.
func objectTypeName(ot byte) string {
	if name, ok := objectTypeNames[ot]; ok {
		return name
	}
	return unnamedCodec
}

// objectTypeNames names the audio object type indications that carry no
// AudioSpecificConfig, as the MP4 registration authority lists them; 0xDD is
// ffmpeg's for Vorbis. The names are waxlabel's for the same bytes.
var objectTypeNames = map[byte]string{
	0xA5: "AC-3",
	0xA6: "E-AC-3",
	0xA9: "DTS",
	0xAA: "DTS-HD High Resolution",
	0xAB: "DTS-HD Master Audio",
	0xAC: "DTS Express",
	0xAD: "Opus",
	0xDD: "Vorbis",
	0xE1: "QCELP",
}

// unnamedCodec is what a track carries when nothing could name its codec: an
// esds object type with no entry above, or a sound track whose sample
// description failed to parse at all. selectAudio prints it in the "found:"
// list like any other entry but must not count it as a name, since the whole
// point of the count is whether the list says anything a caller can act on.
const unnamedCodec = "unknown"
