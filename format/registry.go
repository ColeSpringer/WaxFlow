package format

import (
	"fmt"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/codec/aac"
	"github.com/colespringer/waxflow/codec/adpcm"
	"github.com/colespringer/waxflow/codec/alac"
	"github.com/colespringer/waxflow/codec/ape"
	"github.com/colespringer/waxflow/codec/flac"
	"github.com/colespringer/waxflow/codec/g711"
	"github.com/colespringer/waxflow/codec/mp3"
	"github.com/colespringer/waxflow/codec/musepack"
	"github.com/colespringer/waxflow/codec/opus"
	"github.com/colespringer/waxflow/codec/pcm"
	"github.com/colespringer/waxflow/codec/vorbis"
	"github.com/colespringer/waxflow/codec/wavpack"
	"github.com/colespringer/waxflow/codec/wma"
	"github.com/colespringer/waxflow/codec/wmalossless"
	"github.com/colespringer/waxflow/codec/wmapro"
	"github.com/colespringer/waxflow/codec/wmavoice"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/adts"
	"github.com/colespringer/waxflow/container/aiff"
	"github.com/colespringer/waxflow/container/apen"
	"github.com/colespringer/waxflow/container/asf"
	"github.com/colespringer/waxflow/container/flacn"
	"github.com/colespringer/waxflow/container/mka"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/container/ogg"
	"github.com/colespringer/waxflow/container/riff"
	"github.com/colespringer/waxflow/container/wv"
	"github.com/colespringer/waxflow/waxerr"
)

// driver is one row of the ordered sniff table.
type driver struct {
	name  string
	match func(head []byte) bool
	// need is how many leading bytes match requires. The sniff read is
	// sized to the largest registered need (capped at sniffLen), so
	// probing only ever reads what the current table can use.
	need int
	exts []string
	// start finds the first stream start in a window that the format's own
	// structure confirms, for a stream behind bytes that are no tag (see
	// resolve). nil for a container whose start nothing short of opening it
	// confirms. checksummed says a checksum is what confirms it, leads that
	// the demuxer looks past leading bytes itself, and loose that match can
	// answer for a stream that does not start the head.
	start       func(window []byte) (int, bool)
	checksummed bool
	leads       bool
	loose       bool
	// opens reports whether b opens with a stream that start confirms, by
	// b's first unit alone, not searching on as start does: what is asked of
	// one position, as of every frame header of an ID3v2 tag.
	opens func(b []byte) bool
	// chain counts the frames that follow one another from a window's start
	// and the bytes they take, for a stream that is a run of frames: a long
	// run is the stream, whatever a magic in front of it began (see resolve).
	chain func(window []byte, limit int) (frames, n int)
	// units is chain for every stream of units, a WavPack stream's blocks
	// too: what the run of units ahead of a stream behind a leading tag is
	// told by (see resolveTag). head reports whether b opens with a unit's
	// header, read alone: cheaper than opens, which may search for a length.
	units func(window []byte, limit int) (frames, n int)
	head  func(b []byte) bool
	// whole reports whether bytes from a stream's start up to where the next
	// stream of the format opens hold it to its end (see wholeAhead). nil
	// for a format that does not say.
	whole func(b []byte) bool
	// begins reports whether a start of a format of units begins a stream,
	// where not every unit does. nil for a format whose every start does.
	begins func(b []byte) bool
	// meta reports whether b opens with a unit that holds a stream's
	// metadata rather than audio, as an MP3 stream's Xing or Info frame does,
	// its length, and the length it states for its stream, 0 for none (see
	// pastMeta, metaAgain). nil for a format with none.
	meta func(b []byte) (int, int64, bool)
	// behind finds the stream start behind a window whose first page is no
	// page of its stream's own, for a checksummed stream the sniff matched
	// that does not open (see resolve). nil for a driver with no such pages.
	behind func(window []byte) (int, bool)
	// mediaType is the container's HTTP media type; direct play serves it
	// from here so no handler maintains its own container-to-type switch.
	mediaType string
	open      func(src container.Source, o openOptions) (container.Demuxer, error)
}

// openOptions is what the driver table's open takes: the caller's Strict
// policy, and where the source begins in the file (container.DemuxerOptions).
// A probe and an open are the same call on every row, because no demuxer
// reads a payload at open: what a walk would confirm is deferred to Walk on
// every one of them.
type openOptions struct {
	strict bool
	base   int64
	// lead is what was left in front of the source, and front what a tag there
	// says of the recording (see resolve).
	lead  []container.Warning
	front map[string][]string
}

// demuxerOptions is o as a demuxer takes it.
func (o openOptions) demuxerOptions() *container.DemuxerOptions {
	return &container.DemuxerOptions{Strict: o.strict, Base: o.base, Lead: o.lead, Front: o.front}
}

// drivers is the explicit ordered magic table (no blank-import
// registration). The full v1.0 order is: fLaC, RIFF, FORM, OggS, ftyp,
// EBML, ADTS syncword, MPEG syncword last (it false-positives); entries
// appear here as their containers land. flac, wav, aiff, and ogg are in.
var drivers = []driver{
	{
		name:      "flac",
		match:     flacn.Match,
		start:     flacn.FindStart,
		opens:     flacn.Opens,
		whole:     flacWhole,
		need:      4,
		exts:      []string{"flac"},
		mediaType: "audio/flac",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return flacn.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "wav",
		match:     riff.Match,
		need:      12,
		exts:      []string{"wav", "wave", "rf64", "bw64"},
		mediaType: "audio/wav",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return riff.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "aiff",
		match:     aiff.Match,
		need:      12,
		exts:      []string{"aif", "aiff", "aifc", "afc"},
		mediaType: "audio/aiff",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return aiff.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:        "ogg",
		match:       ogg.Match,
		start:       ogg.FindStart,
		opens:       ogg.Opens,
		whole:       ogg.Ends,
		behind:      ogg.StartBehind,
		checksummed: true,
		need:        4,
		exts:        []string{"ogg", "oga", "opus"},
		mediaType:   "audio/ogg",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return ogg.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "mp4",
		match:     mp4.Match,
		need:      mp4.MatchNeed,
		exts:      []string{"m4a", "m4b", "mp4", "m4r", "mov"},
		mediaType: "audio/mp4",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return mp4.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "mka",
		match:     mka.Match,
		need:      mka.MatchNeed,
		exts:      []string{"mka", "mkv", "webm"},
		mediaType: "audio/x-matroska",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return mka.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "adts",
		match:     adts.Match,
		start:     adts.FindStart,
		opens:     adts.Opens,
		chain:     adts.Chain,
		units:     adts.Chain,
		head:      adts.Head,
		leads:     true,
		need:      adts.MatchNeed,
		exts:      []string{"aac", "adts"},
		mediaType: "audio/aac",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return adts.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "ape",
		match:     apen.Match,
		start:     apen.FindStart,
		opens:     apen.Opens,
		whole:     apen.Whole,
		leads:     true,
		need:      apen.MatchNeed,
		exts:      []string{"ape"},
		mediaType: "audio/x-ape",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return apen.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		name:      "wavpack",
		match:     wv.Match,
		start:     wv.FindStart,
		opens:     wv.Opens,
		units:     wvUnits,
		head:      wv.Opens,
		whole:     wvWhole,
		begins:    wvBegins,
		need:      4,
		exts:      []string{"wv"},
		mediaType: "audio/x-wavpack",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return wv.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		// ASF is the container and WMA the codec inside it, but the driver
		// name is the one users say. The magic is the 16-byte Header Object
		// GUID, so it needs no ordering care.
		name:      "wma",
		match:     asf.Match,
		need:      asf.MatchNeed,
		exts:      []string{"wma", "asf"},
		mediaType: "audio/x-ms-wma",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return asf.NewDemuxer(src, o.demuxerOptions())
		},
	},
	{
		// Above the mp3 row for a reason beyond habit: the mp3 sniff scans its
		// window for a sync pair, and a Musepack body can contain one.
		name:      "musepack",
		match:     mpc.Match,
		start:     mpc.FindStart,
		opens:     mpc.Opens,
		whole:     mpc.Whole,
		leads:     true,
		need:      mpc.MatchNeed,
		exts:      []string{"mpc", "mp+", "mpp"},
		mediaType: "audio/x-musepack",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return mpc.NewDemuxer(src, o.demuxerOptions())
		},
	},
	// The MPEG sync word stays last: it is twelve set bits anywhere in a
	// window, which false-positives on other formats' payloads.
	{
		name:      "mp3",
		match:     mpa.Match,
		start:     mpa.FindStart,
		opens:     mpa.Opens,
		chain:     mpa.Chain,
		units:     mpa.Chain,
		head:      mpa.Head,
		meta:      mpa.MetaFrame,
		leads:     true,
		loose:     true,
		need:      mpa.MatchNeed,
		exts:      []string{"mp3", "mpga"},
		mediaType: "audio/mpeg",
		open: func(src container.Source, o openOptions) (container.Demuxer, error) {
			return mpa.NewDemuxer(src, o.demuxerOptions())
		},
	},
}

// Inputs lists the registered container drivers in sniff order: the
// read-side capability surface /caps advertises. Probe and /caps never
// claim what does not work because this is the same table Probe resolves
// against.
func Inputs() []string {
	names := make([]string, len(drivers))
	for i := range drivers {
		names[i] = drivers[i].name
	}
	return names
}

// MediaTypeFor returns the HTTP media type for a registered container
// name, or application/octet-stream for anything unregistered.
func MediaTypeFor(name string) string {
	for i := range drivers {
		if drivers[i].name == name {
			return drivers[i].mediaType
		}
	}
	return "application/octet-stream"
}

// decoders is the codec registry: one table drives both wiring and the
// Decoders capability list, so the two cannot drift.
// decoders is the decoder registry. Each row carries its package's cache-key
// version constant beside its constructor, so the two cannot drift:
// the engine reads the version from here rather than from a second table of
// its own, and a codec registered without one fails to compile.
var decoders = []struct {
	id      codec.ID
	version string
	build   func(t container.Track) (codec.Decoder, error)
}{
	{codec.PCM, pcm.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := pcm.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return pcm.NewDecoder(cfg, t.Fmt)
	}},
	// The two G.711 laws take a row each, since each is a codec ID: the law
	// is the identity rather than a configuration, so a track carries no
	// config blob at all and the row's closure is where the law lives.
	{codec.ALaw, g711.ALawVersion, func(t container.Track) (codec.Decoder, error) {
		return g711.NewDecoder(g711.ALaw, t.Fmt)
	}},
	{codec.MuLaw, g711.MuLawVersion, func(t container.Track) (codec.Decoder, error) {
		return g711.NewDecoder(g711.MuLaw, t.Fmt)
	}},
	// Both IMA layouts share this row: the layout rides in the config, the
	// way WMA's version does, because no name outside the container tells the
	// WAV and QuickTime spellings apart.
	{codec.IMAADPCM, adpcm.IMAVersion, newADPCMDecoder},
	{codec.MSADPCM, adpcm.MSVersion, newADPCMDecoder},
	{codec.FLAC, flac.Version, func(t container.Track) (codec.Decoder, error) {
		si, err := flac.ParseStreamInfo(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return flac.NewDecoder(si, t.Fmt)
	}},
	{codec.MP3, mp3.Version, func(t container.Track) (codec.Decoder, error) {
		return mp3.NewDecoder(t.Fmt)
	}},
	{codec.ALAC, alac.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := alac.ParseMagicCookie(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return alac.NewDecoder(cfg, t.Fmt)
	}},
	// Both AAC identities share one constructor: the ASC alone decides
	// whether the SBR stage runs.
	{codec.AACLC, aac.Version, newAACDecoder},
	{codec.HEAAC, aac.HEVersion, newAACDecoder},
	{codec.WavPack, wavpack.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := wavpack.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return wavpack.NewDecoder(cfg, t.Fmt)
	}},
	{codec.APE, ape.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := ape.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return ape.NewDecoder(cfg, t.Fmt)
	}},
	{codec.WMA, wma.Version, func(t container.Track) (codec.Decoder, error) {
		// One decoder row for both versions: the WAVEFORMATEX the track
		// carries is what discriminates 0x0160 from 0x0161, so a second codec
		// ID would double the registry, caps and cache-key bookkeeping for
		// what the config already says.
		cfg, err := wma.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return wma.NewDecoder(cfg, t.Fmt)
	}},
	{codec.WMALossless, wmalossless.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := wmalossless.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return wmalossless.NewDecoder(cfg, t.Fmt)
	}},
	{codec.WMAPro, wmapro.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := wmapro.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return wmapro.NewDecoder(cfg, t.Fmt)
	}},
	{codec.WMAVoice, wmavoice.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := wmavoice.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return wmavoice.NewDecoder(cfg, t.Fmt)
	}},
	{codec.Musepack, musepack.Version, func(t container.Track) (codec.Decoder, error) {
		// One row for both stream versions: the config carries the version.
		cfg, err := musepack.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return musepack.NewDecoder(cfg, t.Fmt)
	}},
	{codec.Vorbis, vorbis.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := vorbis.ParseConfig(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return vorbis.NewDecoder(cfg, t.Fmt)
	}},
	{codec.Opus, opus.Version, func(t container.Track) (codec.Decoder, error) {
		cfg, err := opus.ParseOpusHead(t.CodecConfig)
		if err != nil {
			return nil, err
		}
		return opus.NewDecoder(cfg, t.Fmt)
	}},
}

// Decoders lists the codecs with registered decoders, in registry order.
// DecoderVersion is the registered decoder's cache-key version for id, or ""
// when nothing decodes it. It is the one place that mapping lives.
func DecoderVersion(id codec.ID) string {
	for i := range decoders {
		if decoders[i].id == id {
			return decoders[i].version
		}
	}
	return ""
}

func Decoders() []codec.ID {
	ids := make([]codec.ID, len(decoders))
	for i := range decoders {
		ids[i] = decoders[i].id
	}
	return ids
}

// newDecoder builds a decoder for a track, capability-gated the same way
// the driver table is.
func newDecoder(t container.Track) (codec.Decoder, error) {
	for i := range decoders {
		if decoders[i].id == t.Codec {
			return decoders[i].build(t)
		}
	}
	return nil, waxerr.New(waxerr.CodeUnsupportedFormat,
		fmt.Sprintf("format: no decoder registered for codec %q", t.Codec))
}

// newADPCMDecoder builds the decoder both ADPCM identities share. The block
// geometry in the track's config is what discriminates them, so one
// constructor serves two rows the way newAACDecoder serves two.
//
// The layout is checked against the ID the row was chosen for, which is what
// keeps the two IDs' cache keys honest: without it a track labelled MS ADPCM
// carrying an IMA config would build an IMA decoder and key its output on the
// MS revision, which is the drift per-ID versioning exists to prevent.
// No in-tree demuxer can produce that pairing; a future one, or a
// track rebuilt from a sidecar, could.
func newADPCMDecoder(t container.Track) (codec.Decoder, error) {
	cfg, err := adpcm.ParseConfig(t.CodecConfig)
	if err != nil {
		return nil, err
	}
	if want := codec.MSADPCM; (cfg.Layout == adpcm.MS) != (t.Codec == want) {
		return nil, waxerr.New(waxerr.CodeUnsupportedFormat,
			fmt.Sprintf("format: track codec %q carries a %v config", t.Codec, cfg.Layout))
	}
	return adpcm.NewDecoder(cfg, t.Fmt)
}

// newAACDecoder builds the decoder both AAC identities share: the parsed
// ASC alone decides whether the SBR stage runs.
func newAACDecoder(t container.Track) (codec.Decoder, error) {
	cfg, err := aac.ParseASC(t.CodecConfig)
	if err != nil {
		return nil, err
	}
	return aac.NewDecoder(cfg, t.Fmt)
}
