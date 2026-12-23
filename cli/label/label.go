// Package label implements meta.Mapper over the waxlabel tag library.
// It is the one place WaxFlow touches waxlabel, kept out of the public
// tree (depcheck) and injected by the CLI: the sanctioned second runtime
// dependency does metadata mapping and nothing else.
package label

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/id3"
	"github.com/colespringer/waxflow/internal/meta"
	"github.com/colespringer/waxflow/waxerr"
)

// sourceLint names the warnings that describe the source file rather than
// this transfer: WaxFlow writes a fresh output, so an inherited encoder stamp
// costs it nothing, and neither does a legacy tag block, whose values and
// content Read carries (see legacyFloor) and whose rest it warns of by itself.
// They become meta.Info.Notes, logged at Debug.
//
// Kept small on purpose. Anything that might mean a value did not survive as
// the source held it stays a Warning, WarnNumericGenre included (it fires
// when "(17)" resolved to a name, so the output says GENRE=Rock). waxlabel's
// own LintSeverity is not used: it is calibrated for a tagger editing in
// place, and ranks four of these as warnings. An unlisted code stays a
// Warning, which is the safe direction. That rule is also why the tempting
// geometry codes stay out: trailing-bytes covers a WAV or AIFF ID3v1 trailer
// whose tags the library preserves but does not read, unknown-chunk-size
// means every chunk after the sentinel-sized one went unread, and
// trailing-lyrics3 is a block of lyrics no reader projects, so each can mean
// content this transfer will not carry.
//
// WarnFragmented clears the bar because a fragmented MP4's tags read exactly:
// what degrades is the essence digest, which Read does not consume, and the
// refused write is one WaxFlow never asks for.
// WarnLeadingBytes clears it because the engine reports the same bytes as input
// damage, and says they are dropped, where the library says they are preserved.
// A trailing-bytes warning of an MP3 or ADTS file clears it where the engine
// plays the bytes, or passes them for the tag they are (known).
// WarnChainedStream clears it because the engine counts the links whose tags go
// unread, those alone that hold any (format.Info.JoinedTags).
// WarnMultiplexedStream clears it as WarnFragmented does: the audio stream's
// tags read exactly, and what else an Ogg file multiplexes (a Skeleton index, a
// video stream) is the demuxer's track choice, as in any container of several
// tracks.
var sourceLint = map[waxlabel.WarningCode]bool{
	waxlabel.WarnInheritedEncoder:  true,
	waxlabel.WarnStrayLeadingID3:   true,
	waxlabel.WarnTrailingID3v1:     true,
	waxlabel.WarnLegacyAPE:         true,
	waxlabel.WarnFragmented:        true,
	waxlabel.WarnLeadingBytes:      true,
	waxlabel.WarnChainedStream:     true,
	waxlabel.WarnMultiplexedStream: true,
}

// legacyUncarried is the warning for legacy content no accessor returns
// (Document.HasUncarriedLegacyContent). Read carries the rest of a legacy
// block, its values, pictures, chapters, synced lyrics and qualified
// comments and lyrics, where the source's own tags lack them; where they
// hold their own, those win, as for a value, and a legacy copy is left out
// unreported. The library has no code for it outside its linter.
const legacyUncarried = "a legacy tag block holds content that is not carried: a Lyrics3 block, a frame or item " +
	"no reader carries whole, items or bytes past what was read, a tag chained behind a stray one, or bytes kept with it"

// machineKeyLint spots an invalid-tag-key warning about an iTunes machine tag
// (iTunSMPB, iTunNORM, iTunMOVI, iTunes_CDDB_*). Only MP4 freeforms draw the
// warning for these: that store keeps their mixed-case spelling, which fails
// the canonical key syntax, while every other route (a TXXX description, a
// Vorbis or APE item) uppercases the same name into a valid custom key and
// carries it without a word. As a warning it would fire on most MP4 sources
// (iTunes rips and WaxFlow's own seekable AAC outputs all carry iTunSMPB)
// about names that travel silently everywhere else, and the two that matter,
// gapless and SoundCheck state, are values WaxFlow re-derives rather than
// inherits. Any other invalid-tag-key stays a warning, as does one naming no
// field or a machine tag beside another: that value really does not survive
// onto the output.
func machineKeyLint(w waxlabel.Warning) bool {
	return w.Code == waxlabel.WarnInvalidTagKey && len(w.NativeNames) > 0 &&
		!slices.ContainsFunc(w.NativeNames, func(n string) bool { return !strings.HasPrefix(n, "iTun") })
}

// Mapper is the waxlabel-backed meta.Mapper.
type Mapper struct {
	log *slog.Logger
}

var _ meta.Mapper = Mapper{}

// New returns the waxlabel-backed mapper. Its demoted notes (see NewLogged)
// go to slog.Default.
func New() Mapper { return Mapper{} }

// NewLogged returns the mapper with log receiving the notes Apply demotes
// rather than fails on: a field the output has no store for, text it had to
// repair, and a write whose bytes landed but whose post-commit step then
// failed.
func NewLogged(log *slog.Logger) Mapper { return Mapper{log: log} }

// Read parses src's metadata. Every format WaxFlow decodes is one waxlabel
// reads, so a parse failure means damaged metadata, not a format gap; such a
// source yields an empty Info with a warning: metadata stays best-effort, the
// audio pipeline owns hard errors. The audio's length is the engine's to tell,
// and measuring it takes the library through the whole of a movie or an hour's
// mix, so the parse leaves the audio unread, and with it what only the audio
// shows: damage, and the tags of the streams joined in the file
// (format.Info.JoinedTags), both of which the engine reports.
func (Mapper) Read(ctx context.Context, src container.Source, hint string, opts meta.ReadOptions) (*meta.Info, error) {
	doc, err := waxlabel.Parse(ctx, src, waxlabel.WithUnmeasuredAudio())
	if err != nil {
		if ctx.Err() != nil {
			return nil, waxerr.Wrap(waxerr.CodeCanceled, "meta: read canceled", ctx.Err())
		}
		return &meta.Info{Warnings: []string{"metadata unread: " + err.Error()}}, nil
	}
	info := &meta.Info{Tags: map[string][]string{}}
	for k, vs := range doc.Tags().All() {
		info.Tags[string(k)] = vs
	}
	warnings := doc.Warnings()
	var stretches []stretch
	if warned(warnings, waxlabel.WarnLegacyAPE) || warned(warnings, waxlabel.WarnTrailingBytes) {
		stretches = stretchesOf(doc, src.Size())
	}
	known := knownBytes(stretches, src)
	// The legacy blocks a reader takes are those the file ends with.
	ends, joined, err := closing(ctx, doc, src, stretches)
	if err != nil {
		if ctx.Err() != nil {
			return nil, waxerr.Wrap(waxerr.CodeCanceled, "meta: read canceled", ctx.Err())
		}
		info.Warnings = append(info.Warnings, "the tags the file ends with were not read: "+err.Error())
	}
	fams := ends.Families()
	floored := legacyFloor(info.Tags, fams)
	// LegacyContent copies every legacy picture, so it is read only where a
	// legacy block holds something: content the tags do not show sets the
	// opaque flag (a block of a cover alone lists no value), and a plain
	// comment or lyric is a value.
	var legacy []waxlabel.LegacyContent
	if ends.HasOpaqueLegacyContent() || slices.ContainsFunc(fams, func(f waxlabel.FamilyValue) bool { return f.Legacy }) {
		legacy = ends.LegacyContent()
	}
	filler := doc.Capabilities().TextDefaultLanguage()
	info.CommentItems = textItems(doc.Comments(), filler)
	info.LyricsItems = textItems(doc.Lyrics(), filler)
	// A COMMENT or LYRICS floored from a legacy block takes that block's
	// descriptions and languages along.
	if fam, ok := floored[string(tag.Comment)]; ok {
		info.CommentItems = textItems(legacyItems(legacy, fam, func(l waxlabel.LegacyContent) []waxlabel.Comment { return l.Comments }), legacyFiller(fam))
	}
	if fam, ok := floored[string(tag.Lyrics)]; ok {
		info.LyricsItems = textItems(legacyItems(legacy, fam, func(l waxlabel.LegacyContent) []waxlabel.Lyrics { return l.Lyrics }), legacyFiller(fam))
	}
	chapters := doc.Chapters()
	if len(chapters) == 0 {
		chapters = firstLegacy(legacy, func(l waxlabel.LegacyContent) []waxlabel.Chapter { return l.Chapters })
	}
	for _, ch := range chapters {
		// Start, End, Title survive; per-chapter language and flags are
		// a Matroska nicety no output of ours can carry.
		info.Chapters = append(info.Chapters, container.Chapter{Start: ch.Start, End: ch.End, Title: ch.Title})
	}
	// The library returns a list as its file stores it; a Chapterer promises
	// start order, and these chapters take a demuxer's place.
	container.SortChapters(info.Chapters)
	for _, w := range warnings {
		if sourceLint[w.Code] || machineKeyLint(w) || w.Code == waxlabel.WarnTrailingBytes && known(w) ||
			joined && w.Code == waxlabel.WarnDuplicateTagBlock { // the engine counts the streams whose tags go unread
			info.Notes = append(info.Notes, w.String())
			continue
		}
		info.Warnings = append(info.Warnings, w.String())
	}
	if ends.HasUncarriedLegacyContent() {
		info.Warnings = append(info.Warnings, legacyUncarried)
	}
	synced := doc.SyncedLyrics()
	if len(synced) == 0 {
		synced = firstLegacy(legacy, func(l waxlabel.LegacyContent) []waxlabel.SyncedLyrics { return l.SyncedLyrics })
	}
	for _, sl := range synced {
		out := meta.SyncedLyrics{Language: sl.Language, Description: sl.Description}
		for _, l := range sl.Lines {
			out.Lines = append(out.Lines, meta.SyncedLine{Time: l.Time, Text: l.Text})
		}
		info.Synced = append(info.Synced, out)
	}
	if opts.Pictures {
		for _, p := range doc.Pictures() {
			info.Pictures = append(info.Pictures, picture(p))
		}
		info.Pictures = append(info.Pictures, legacyPictures(info.Pictures, legacy)...)
		info.HasPictures = len(info.Pictures) > 0
	} else {
		info.HasPictures = doc.Inspect().PictureCount > 0 ||
			slices.ContainsFunc(legacy, func(l waxlabel.LegacyContent) bool { return len(l.Pictures) > 0 })
	}
	return info, nil
}

// picture is p in WaxFlow's model.
func picture(p waxlabel.Picture) meta.Picture {
	return meta.Picture{
		MIME:        p.MIME,
		Description: p.Description,
		Type:        uint8(p.Type),
		Front:       p.Type == waxlabel.PicFrontCover,
		Data:        p.Data,
	}
}

// legacyPictures is the legacy pictures of each role the canonical set lacks,
// those of the first block in file order to hold the role.
func legacyPictures(canonical []meta.Picture, legacy []waxlabel.LegacyContent) []meta.Picture {
	held := map[uint8]bool{}
	for _, p := range canonical {
		held[p.Type] = true
	}
	var out []meta.Picture
	for _, l := range legacy {
		given := map[uint8]bool{}
		for _, p := range l.Pictures {
			if t := uint8(p.Type); !held[t] || given[t] {
				given[t] = true
				out = append(out, picture(p))
			}
		}
		for t := range given {
			held[t] = true
		}
	}
	return out
}

// firstLegacy is the list of the first legacy block in file order to hold
// one: a list read whole from one block, which two blocks' lists would not be.
func firstLegacy[T any](legacy []waxlabel.LegacyContent, list func(waxlabel.LegacyContent) []T) []T {
	for _, l := range legacy {
		if items := list(l); len(items) > 0 {
			return items
		}
	}
	return nil
}

// legacyItems is the COMMENT or LYRICS items the legacy blocks of family fam
// hold, in file order: the blocks legacyFloor took the values from.
func legacyItems[T any](legacy []waxlabel.LegacyContent, fam waxlabel.Family, list func(waxlabel.LegacyContent) []T) []T {
	var out []T
	for _, l := range legacy {
		if l.Family == fam {
			out = append(out, list(l)...)
		}
	}
	return out
}

// id3Filler is the language an ID3 frame holds for a text given none.
var id3Filler = waxlabel.CapabilitiesFor(waxlabel.FormatMP3).TextDefaultLanguage()

// legacyFiller is the filler language of a legacy block's text items (see
// textItems). Only an ID3v2 tag holds them.
func legacyFiller(fam waxlabel.Family) string {
	if fam == waxlabel.FamilyID3v2 {
		return id3Filler
	}
	return ""
}

// stretch is one of the stretches the library reads a file as, and where in the
// file it begins: a tag, the audio, or bytes it knows for neither.
type stretch struct {
	waxlabel.NativeEntry
	at int64
}

func (s stretch) end() int64  { return s.at + int64(s.Size) }
func (s stretch) ape() bool   { return strings.HasPrefix(s.Kind, "APEv") }
func (s stretch) audio() bool { return strings.HasSuffix(s.Kind, " audio") }
func (s stretch) bytes() bool { return s.Kind == "trailing bytes" }

// stretchesOf is those of an MP3 or ADTS file, size bytes long, nil for any
// other. Both are a run of frames and no more, so files of one joined end to end
// play on, and the library, which looks for one stream and its tags, tells what
// lies between two as best it can.
func stretchesOf(doc *waxlabel.Document, size int64) []stretch {
	if f := doc.Format(); f != waxlabel.FormatMP3 && f != waxlabel.FormatAAC {
		return nil
	}
	var out []stretch
	for _, e := range slices.Backward(doc.Native().Describe()) {
		if strings.HasPrefix(e.Kind, " ") {
			continue // a part of the entry above it
		}
		size -= int64(e.Size)
		out = append(out, stretch{e, size})
	}
	slices.Reverse(out)
	return out
}

// knownBytes tells the trailing-bytes warnings of bytes a transfer loses nothing
// of, by the count they open with: the audio the library finds going on behind a
// tag, and what it takes for neither tag nor audio and the engine plays or
// passes (stretch.known).
func knownBytes(all []stretch, src container.Source) func(waxlabel.Warning) bool {
	var counts []string
	for i, s := range all {
		if i > 0 && s.audio() || s.bytes() && s.known(src) {
			counts = append(counts, fmt.Sprintf("%d byte", s.Size))
		}
	}
	return func(w waxlabel.Warning) bool {
		return slices.ContainsFunc(counts, func(n string) bool { return strings.HasPrefix(w.Message, n) })
	}
}

// known reports whether s is a stream joined on, tags and then a frame, or one
// ID3v1 tag alone: id3v2 writes one with control bytes in it for a title past
// Latin-1, which the library knows for no tag. An ID3v2 tag at the end of the
// file is not, since nothing reads it, and neither is one cut short.
func (s stretch) known(src container.Source) bool {
	at := s.at
	for range 8 {
		var head [id3.HeaderLen]byte
		if at+id3.HeaderLen > s.end() || container.ReadFull(src, head[:], at) != nil {
			return false
		}
		switch n := id3.Size(head[:]); {
		case head[0] == 0xFF && head[1]&0xE0 == 0xE0:
			return true
		case n > 0:
			at += n
		case string(head[:3]) == "TAG" && at+128 <= s.end():
			if at += 128; at == s.end() {
				return true
			}
		default:
			return false
		}
	}
	return false
}

const (
	// lastFrames is how much of a joined file's audio closing reads, enough for
	// the four frames in a row the library knows a stream cut out of a file by.
	lastFrames = 8 << 10
	// maxClosings bounds the stretches closing tries for the last audio.
	maxClosings = 4
)

// closing is doc, src's, or, where files joined end to end left an APEv2 tag
// between them (joined), src's last frames and what is behind them: mp3gain and
// other taggers put one behind each file. The library lists every such tag it
// finds as one behind the audio, and does not say which a value is of, where a
// reader takes the one the file ends with. With an error it is empty.
func closing(ctx context.Context, doc *waxlabel.Document, src container.Source, all []stretch) (ends *waxlabel.Document, joined bool, err error) {
	to := src.Size()
	for i, tries := len(all)-1, 0; i > 0 && tries < maxClosings; i-- {
		s := all[i]
		if !s.audio() && !s.bytes() {
			continue
		}
		if !slices.ContainsFunc(all[:i], stretch.ape) {
			break
		}
		tries++
		at := max(s.at, s.end()-lastFrames)
		ends, err := waxlabel.Parse(ctx, io.NewSectionReader(src, at, to-at), waxlabel.WithUnmeasuredAudio())
		switch {
		case err == nil && !warned(ends.Warnings(), waxlabel.WarnNoAudioFrames):
			return ends, true, nil
		case err != nil && !errors.Is(err, wlerr.ErrUnsupportedFormat) && !errors.Is(err, wlerr.ErrInvalidData):
			return &waxlabel.Document{}, false, err
		}
		// No stream: bytes behind the tags the file ends with, or a tag the
		// library does not look for there. It knows no cut stream in front of
		// such bytes, so the next try leaves them out.
		if to == s.end() {
			to = s.at
		}
	}
	return doc, false, nil
}

func warned(ws []waxlabel.Warning, code waxlabel.WarningCode) bool {
	return slices.ContainsFunc(ws, func(w waxlabel.Warning) bool { return w.Code == code })
}

// legacyFloor adds to tags the values only a legacy block holds: an MP3 whose
// one tag is ID3v1, an APEv2 tag behind a FLAC stream, a stray ID3v2 tag ahead
// of one. The library's canonical view leaves them out, since a tagger editing
// in place keeps the block, but a transcode writes a fresh file without it. A
// key the canonical view holds wins. The library lists a block's values one
// entry each, so the first kind of block to hold a key, by legacyRank, gives
// every value it has of it, a repeat once. Totals are floored after the
// numbers, so each is held to the number it would sit beside (totalAgrees).
// It returns the family each floored key came from.
func legacyFloor(tags map[string][]string, fams []waxlabel.FamilyValue) map[string]waxlabel.Family {
	canonical := maps.Clone(tags)
	from := map[string]waxlabel.Family{}
	ranked := slices.Clone(fams)
	slices.SortStableFunc(ranked, func(a, b waxlabel.FamilyValue) int { return legacyRank(a.Family) - legacyRank(b.Family) })
	for _, totals := range [2]bool{false, true} {
		for _, f := range ranked {
			if !f.Legacy || f.Targeted || len(f.Values) == 0 || (numberOf(f.Key) != "") != totals {
				continue
			}
			k := string(f.Key)
			if fam, floored := from[k]; floored {
				if fam != f.Family {
					continue
				}
			} else {
				if _, held := canonical[k]; held || !totalAgrees(tags, from, fams, f) {
					continue
				}
				from[k] = f.Family
			}
			for _, v := range f.Values {
				if !slices.Contains(tags[k], v) {
					tags[k] = append(tags[k], v)
				}
			}
		}
	}
	return from
}

// legacyRank orders the kinds of legacy block for the floor: a stray ID3v2
// tag ahead of the stream, then an APEv2 tag behind it, then ID3v1, whose
// 30-byte fields cut what the others hold whole. That is file order in every
// layout taggers write, the order LegacyContent gives the pictures in, so a
// file's tags and pictures come from the same block. The library lists the
// families behind the stream first.
func legacyRank(f waxlabel.Family) int {
	switch f {
	case waxlabel.FamilyID3v2:
		return 0
	case waxlabel.FamilyAPEv2:
		return 1
	case waxlabel.FamilyID3v1:
		return 3
	}
	return 2
}

// numberOf is the number key a track or disc total counts, "" for any other
// key.
func numberOf(total tag.Key) tag.Key {
	switch total {
	case tag.TrackTotal:
		return tag.TrackNumber
	case tag.DiscTotal:
		return tag.DiscNumber
	}
	return ""
}

// totalAgrees reports whether a legacy block's track or disc total may sit
// beside the number tags holds. A block that states a number of its own
// counts that numbering, so one of them must be the number held. A block
// that states none may stand beside the canonical number, but not beside
// one floored from another legacy block (from), whose numbering nothing
// ties it to. Any other key agrees.
func totalAgrees(tags map[string][]string, from map[string]waxlabel.Family, fams []waxlabel.FamilyValue, f waxlabel.FamilyValue) bool {
	number := numberOf(f.Key)
	held, ok := tags[string(number)]
	if number == "" || !ok {
		return true
	}
	stated := false
	for _, g := range fams {
		if !g.Legacy || g.Family != f.Family || g.Key != number {
			continue
		}
		stated = true
		for _, v := range g.Values {
			if slices.ContainsFunc(held, func(h string) bool { return sameNumber(h, v) }) {
				return true
			}
		}
	}
	_, floored := from[string(number)]
	return !stated && !floored
}

// sameNumber compares two track or disc numbers as numbers, "03" being 3.
func sameNumber(a, b string) bool {
	x, errA := strconv.Atoi(strings.TrimSpace(a))
	y, errB := strconv.Atoi(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return a == b
	}
	return x == y
}

// textItems carries a source's COMMENT or LYRICS items, nil when none has a
// description or a language to tell. filler is the language the source's
// format writes for a text given none (ID3's "eng"): read back, it says
// nothing about the text, and carried on it would make a WAV or AIFF output
// keep the text in an ID3 chunk alone, for the language's sake.
func textItems[T ~struct{ Text, Description, Language string }](items []T, filler string) []meta.TextItem {
	var qualified bool
	out := make([]meta.TextItem, len(items))
	for i, it := range items {
		out[i] = meta.TextItem(it)
		if filler != "" && strings.EqualFold(out[i].Language, filler) {
			out[i].Language = ""
		}
		qualified = qualified || out[i].Description != "" || out[i].Language != ""
	}
	if !qualified {
		return nil
	}
	return out
}

// Apply rewrites the finished file at path with info's metadata plus the
// extra tags (which win over same-keyed info tags). Values or fields the
// output format cannot hold are waxlabel plan warnings, not errors: the
// transfer is preservation-first and best-effort by design.
func (m Mapper) Apply(ctx context.Context, path string, info *meta.Info, extra []container.Tag) error {
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		if canceled(err) {
			return waxerr.Wrap(waxerr.CodeCanceled, "meta: metadata read canceled", err)
		}
		return waxerr.Wrap(waxerr.CodeUnsupportedFormat, "meta: output not taggable", err)
	}
	// WithAllowUnsupportedDrop makes a field the output has no store for (chapters
	// or synced lyrics on WavPack, a second cover of one role on APE) a plan
	// warning instead of a hard error, which is the best-effort contract above:
	// a finished transcode should not fail because the source carried a field the
	// destination cannot hold. It is the same choice a cross-format copy makes,
	// and what waxlabel's own CLI passes for set. The refusals that survive it
	// still mean the output cannot take the metadata, so the buckets below stand.
	//
	// WithUnrecognizedPictures is the same contract for a cover whose bytes no
	// sniffer names. Since waxlabel v1.7.0 an added picture is validated at
	// Prepare, which is right for a tagger authoring an edit and wrong here:
	// every picture set below came off the source, so refusing one would fail a
	// finished transcode over art the input already carried. waxlabel's own
	// transfer engine opts out for the same reason.
	//
	// WithAllowUnwritableDrop drops an item no writer stores as given (a value
	// or picture past the format's size for one, a chapter list longer than it
	// counts) and writes the rest, as a copy does. The applier shapes what it
	// can keep first, so the option is the backstop for the rest.
	opts := []waxlabel.WriteOption{
		waxlabel.WithAllowUnsupportedDrop(), waxlabel.WithUnrecognizedPictures(), waxlabel.WithAllowUnwritableDrop(),
	}
	a := applier{m: m, path: path}
	ed := doc.Edit()
	// vals is what each key ends up holding: info's values, then the extras',
	// which replace info's of the same key, a key they repeat being
	// multi-valued as container.Tag says.
	vals := map[tag.Key][]string{}
	if info != nil {
		names := make([]string, 0, len(info.Tags))
		for k := range info.Tags {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			key, err := tag.ParseKey(k)
			if err != nil {
				continue // a key the vocabulary rejects is not worth failing a finished transcode
			}
			vals[key] = a.values(k, info.Tags[k])
		}
	}
	replaced := map[tag.Key]bool{}
	for _, t := range extra {
		key, err := tag.ParseKey(t.Key)
		if err != nil {
			continue
		}
		v := a.values(t.Key, []string{t.Value})
		if len(v) == 0 {
			continue
		}
		if !replaced[key] {
			vals[key], replaced[key] = nil, true
		}
		vals[key] = append(vals[key], v...)
	}
	keys := make([]tag.Key, 0, len(vals))
	for key := range vals {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		switch {
		case key == tag.Comment && info != nil && len(info.CommentItems) > 0:
			ed.SetComments(qualified[waxlabel.Comment](vals[key], info.CommentItems)...)
		case key == tag.Lyrics && info != nil && len(info.LyricsItems) > 0:
			ed.SetLyrics(qualified[waxlabel.Lyrics](vals[key], info.LyricsItems)...)
		default:
			ed.Set(key, vals[key]...)
		}
	}
	if info != nil {
		for _, p := range a.pictures(info.Pictures) {
			ed.AddPicture(p)
		}
		if chs := a.chapters(info.Chapters); len(chs) > 0 {
			ed.SetChapters(chs...)
		}
		if sets := a.synced(info.Synced); len(sets) > 0 {
			ed.SetSyncedLyrics(sets...)
		}
	}
	plan, err := ed.Prepare(opts...)
	if err != nil {
		// No cancellation check: Prepare takes no context and does no I/O.
		return prepareError(err)
	}
	// What the plan leaves out is a loss the caller cannot see, since Apply
	// reports only an error. A whole item dropped is logged as one (a chapter
	// list or synced lyrics past the output's count among them); a value
	// stored in reduced form is the ordinary cost of crossing formats.
	for _, w := range plan.Report().Warnings {
		if waxlabel.IsDiscardWarning(w.Code) {
			m.logger().Warn("meta: metadata dropped, the output cannot hold it",
				"path", path, "warning", w.String())
		} else {
			m.logger().Debug("meta: metadata reduced", "path", path, "warning", w.String())
		}
	}
	if _, res, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		// Committed with an error means the bytes landed and only a step after
		// the rename failed (the directory fsync; waxlabel v1.4.1 documents the
		// quadrant and spends the plan). The tags are on the file, so failing
		// here would report a write that happened as one that did not; the
		// durability caveat is worth a log line but not an error.
		//
		// Checked before canceled for the same reason canceled tests the error
		// and not ctx.Err(): the real outcome wins over the racing signal, and
		// here the real outcome is a landed write.
		if res.Committed {
			m.logger().Warn("meta: metadata write committed, a post-commit step failed", "path", path, "err", err)
			return nil
		}
		if canceled(err) {
			return waxerr.Wrap(waxerr.CodeCanceled, "meta: metadata write canceled", err)
		}
		return waxerr.Wrap(waxerr.CodeOutputUnwritable, "meta: metadata write", err)
	}
	return nil
}

// prepareError codes a Prepare refusal. Two unrelated failures land there.
// The write refusals (a fragmented MP4, an iloc or saio the codec cannot
// patch, pictures or tag content past what the format holds together, a part
// of the file the read limits cut short) mean this output cannot hold the
// metadata, the same answer ParseFile's refusal gives. Everything else is the
// metadata itself being unwritable anywhere, and calling that an unsupported
// output blames the wrong file.
func prepareError(err error) error {
	if errors.Is(err, wlerr.ErrFragmented) ||
		errors.Is(err, wlerr.ErrUnsupportedFormat) ||
		errors.Is(err, wlerr.ErrUnsupportedTag) ||
		errors.Is(err, wlerr.ErrPictureTooLarge) ||
		errors.Is(err, wlerr.ErrContentTooLarge) ||
		errors.Is(err, wlerr.ErrSizeTooLarge) {
		return waxerr.Wrap(waxerr.CodeUnsupportedFormat, "meta: output cannot take the metadata", err)
	}
	return waxerr.Wrap(waxerr.CodeInvalidRequest, "meta: metadata is not writable", err)
}

// applier shapes an Info into an edit, as WaxFlow's policy for carried
// metadata: text a writer cannot store is repaired the way a reader shows it,
// a second picture of an icon role goes in as Other, and a chapter time no
// writer stores is moved to one it does. Each keeps an item the library would
// drop whole, and each is logged.
type applier struct {
	m    Mapper
	path string
}

// text is s as a writer stores it (meta.WritableText), logged when repaired.
func (a applier) text(field, s string) string {
	clean, changed := meta.WritableText(s)
	if changed {
		a.m.logger().Warn("meta: metadata text repaired, it held a NUL or invalid UTF-8",
			"path", a.path, "field", field)
	}
	return clean
}

// values is key's values made writable. One a repair leaves empty is dropped:
// an empty value is a statement of its own, and the source made none.
func (a applier) values(key string, vals []string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if clean := a.text(key, v); clean != "" || v == "" {
			out = append(out, clean)
		}
	}
	return out
}

// pictures maps each picture to its role. The two icon roles hold one picture
// each, so a second goes in as Other rather than being dropped.
func (a applier) pictures(pics []meta.Picture) []waxlabel.Picture {
	out := make([]waxlabel.Picture, 0, len(pics))
	var icon, otherIcon bool
	for _, p := range pics {
		typ := waxlabel.PicOther
		switch t := waxlabel.PictureType(p.Type); {
		case p.Front:
			typ = waxlabel.PicFrontCover
		case t == waxlabel.PicFileIcon && !icon:
			typ, icon = t, true
		case t == waxlabel.PicOtherFileIcon && !otherIcon:
			typ, otherIcon = t, true
		case t > waxlabel.PicOtherFileIcon && t <= waxlabel.PicPublisherLogo:
			typ = t
		}
		out = append(out, waxlabel.Picture{
			Type: typ, MIME: p.MIME, Description: a.text("picture description", p.Description), Data: p.Data,
		})
	}
	return out
}

// chapters is the list a writer takes. A start before zero and an end before
// its start are times no writer stores, and the library would drop the whole
// list over one, so they become the start of the file and the open end. A
// list longer than the output counts is left to the library, which drops it
// whole: a cut list would misplace every chapter after the cut.
func (a applier) chapters(chs []container.Chapter) []waxlabel.Chapter {
	out := make([]waxlabel.Chapter, 0, len(chs))
	for _, ch := range chs {
		c := waxlabel.Chapter{Start: max(ch.Start, 0), End: ch.End, Title: a.text("chapter title", ch.Title)}
		if c.End != 0 && c.End < c.Start {
			c.End = 0
		}
		if c.Start != ch.Start || c.End != ch.End {
			a.m.logger().Warn("meta: chapter time adjusted, no writer stores it as given",
				"path", a.path, "start", ch.Start, "end", ch.End)
		}
		out = append(out, c)
	}
	return out
}

// synced is the sets a writer takes, their text repaired. More sets than the
// output stores are left to the library, which drops them all, for the reason
// chapters gives.
func (a applier) synced(sets []meta.SyncedLyrics) []waxlabel.SyncedLyrics {
	out := make([]waxlabel.SyncedLyrics, 0, len(sets))
	for _, sl := range sets {
		lines := make([]waxlabel.SyncedLine, 0, len(sl.Lines))
		for _, l := range sl.Lines {
			lines = append(lines, waxlabel.SyncedLine{Time: l.Time, Text: a.text("synced lyrics line", l.Text)})
		}
		out = append(out, waxlabel.SyncedLyrics{
			Language:    a.text("synced lyrics language", sl.Language),
			Description: a.text("synced lyrics description", sl.Description),
			Lines:       lines,
		})
	}
	return out
}

// qualified is one item per value, in order, each with the description and
// language of the source item that held the same text, taken once. A value
// no item held goes in bare: the items describe the source's texts, and a
// text a caller replaced has no description to inherit.
func qualified[T ~struct{ Text, Description, Language string }](vals []string, items []meta.TextItem) []T {
	// The items holding each text, first to last: a file may hold a hundred
	// thousand comments, so the pairing is one pass over each list.
	holding := make(map[string][]int, len(items))
	for j, src := range items {
		text, _ := meta.WritableText(src.Text)
		holding[text] = append(holding[text], j)
	}
	out := make([]T, len(vals))
	for i, v := range vals {
		it := meta.TextItem{Text: v}
		if q := holding[v]; len(q) > 0 {
			it.Description, _ = meta.WritableText(items[q[0]].Description)
			it.Language, _ = meta.WritableText(items[q[0]].Language)
			holding[v] = q[1:]
		}
		out[i] = T(it)
	}
	return out
}

// logger resolves the mapper's log, defaulting to slog.Default.
func (m Mapper) logger() *slog.Logger {
	if m.log == nil {
		return slog.Default()
	}
	return m.log
}

// canceled reports whether err is the context giving out rather than the work
// failing. It tests the error instead of ctx.Err() so that a real failure
// racing a Ctrl-C keeps its own code and its own explanation: a disk-full
// SaveBack is output-unwritable even if the signal lands first.
func canceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
