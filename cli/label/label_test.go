package label_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	waxlabel "github.com/colespringer/waxlabel"
	wlerr "github.com/colespringer/waxlabel/waxerr"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/cli/label"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/internal/meta"
	"github.com/colespringer/waxflow/waxerr"
)

// writeFragmentedMP4 builds the shape both cells need: our own fragmented
// (CMAF) MP4, which is the aac row's default container. The tag library reads
// it and refuses to rewrite it, so it is the one source that exercises the
// note and the refusal at once. Built through the engine because a CLI file
// output is the flat form.
func writeFragmentedMP4(t *testing.T, path string, tags []container.Tag) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := waxflow.New().Transcode(t.Context(), container.BytesSource(raw), "wav", out,
		waxflow.TranscodeOptions{Format: "aac"}, waxflow.WithTags(tags)); err != nil {
		t.Fatal(err)
	}
}

// TestFragmentedIsANoteNotAWarning pins the sourceLint classification at its
// source, which is the switch behind both surfaces that show a mapper warning
// to a user: logMetaNote (transcode and split) and a job's client-visible
// Warnings. Probe's human line and the /probe envelope are not among them,
// though they look like they should be: both iterate format.Info.Warnings off
// the probe itself, and ProbeMetadata carries no warnings at all.
//
// A fragmented source reads its tags exactly, so it must not spend a warning
// saying so.
func TestFragmentedIsANoteNotAWarning(t *testing.T) {
	frag := filepath.Join(t.TempDir(), "frag.m4a")
	writeFragmentedMP4(t, frag, []container.Tag{{Key: "TITLE", Value: "A Title"}})

	raw, err := os.ReadFile(frag)
	if err != nil {
		t.Fatal(err)
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(raw), "m4a", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The premise: the mapper really did read this file, so the note is
	// describing a source it parsed rather than one it gave up on.
	if vs := info.Tags["TITLE"]; len(vs) != 1 || vs[0] != "A Title" {
		t.Fatalf("the mapper read TITLE = %v off a fragmented source, want [%q]", vs, "A Title")
	}
	if !slices.ContainsFunc(info.Notes, func(n string) bool { return strings.Contains(n, "fragmented") }) {
		t.Errorf("no fragmented note: %v", info.Notes)
	}
	// The muxer's own iTunSMPB freeform draws the tag library's
	// invalid-tag-key code, and it is machine state WaxFlow rewrites itself,
	// so it must land beside the fragmented note rather than spend a warning
	// on every MP4 source. The fixture carries the atom because it is an AAC
	// encode onto a seekable *os.File; the fragmented muxer writes no
	// iTunSMPB on a pure stream, so this cell would go vacuous if the helper
	// ever switched to a pipe.
	if !slices.ContainsFunc(info.Notes, func(n string) bool { return strings.Contains(n, "iTunSMPB") }) {
		t.Errorf("no iTunSMPB machine-key note: %v", info.Notes)
	}
	if len(info.Warnings) != 0 {
		t.Errorf("a readable fragmented source warned: %v", info.Warnings)
	}
}

// TestFragmentedApplyIsUnsupportedNotInternal pins the code on the write
// refusal. The tag library moved that refusal from parse to plan time, which
// routed it through the blanket Prepare mapping and relabelled a file it
// simply cannot rewrite an internal error (exit 1) instead of an unsupported
// one (exit 5).
//
// The edit has to be real. The refusal sits behind the unchanged-file fast
// path, so applying a tag set the file already carries returns a no-op plan
// and no error, and a cell built from a tagged fixture would pass on the
// unfixed mapping. Hence the untagged fixture.
//
// The production Apply sites route MP4 outputs to the muxer instead
// (internal/tofile/tofile.go, cli/split.go), so this pins the seam's contract
// rather than a live route.
func TestFragmentedApplyIsUnsupportedNotInternal(t *testing.T) {
	frag := filepath.Join(t.TempDir(), "frag.m4a")
	writeFragmentedMP4(t, frag, nil)

	err := label.New().Apply(t.Context(), frag,
		&meta.Info{Tags: map[string][]string{"TITLE": {"A Title"}}}, nil)
	if err == nil {
		t.Fatal("Apply accepted a fragmented MP4; the fixture is not exercising the refusal")
	}
	if got := waxerr.CodeOf(err); got != waxerr.CodeUnsupportedFormat {
		t.Errorf("code = %q, want %q (%v)", got, waxerr.CodeUnsupportedFormat, err)
	}
}

// TestCanceledApplyIsCanceled keeps the format mapping from swallowing the one
// thing it must not: an abandoned operation is not a statement about the
// output, which would otherwise report exit 5 "unsupported" for a file nothing
// is wrong with.
//
// Scope, precisely: ParseFile checks the context first thing, so a ctx canceled
// up front always stops there and this covers that branch alone. The matching
// check on plan.Execute is for a cancel that lands mid-write, which has no
// deterministic seam to drive from a test; it is symmetric code, not code this
// pins. No fixture is built for the same reason: ParseFile returns before it
// opens anything, so any path answers identically.
func TestCanceledApplyIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := label.New().Apply(ctx, filepath.Join("..", "..", "testdata", "sine-s16.flac"),
		&meta.Info{Tags: map[string][]string{"TITLE": {"A Title"}}}, nil)
	if err == nil {
		t.Fatal("a canceled Apply succeeded, so this cell covers nothing")
	}
	if got := waxerr.CodeOf(err); got != waxerr.CodeCanceled {
		t.Errorf("code = %q, want %q (%v)", got, waxerr.CodeCanceled, err)
	}
}

// TestUnwritableTextIsRepairedNotFailed pins the per-item half of the
// best-effort contract. Prepare refuses a whole edit over one value holding a
// NUL or invalid UTF-8, and such a value comes straight off the source (a
// Vorbis comment stores either), so the refusal cost a finished transcode all
// of its metadata: tags, art and chapters alike. The library's own copy drops
// the one item and writes the rest; Apply repairs it the way a reader shows
// it and says so in the log.
func TestUnwritableTextIsRepairedNotFailed(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "out.flac")
	writeFLAC(t, raw, path)

	var buf bytes.Buffer
	m := label.NewLogged(slog.New(slog.NewTextHandler(&buf, nil)))
	if err := m.Apply(t.Context(), path, &meta.Info{
		Tags: map[string][]string{
			"TITLE":   {"survives"},
			"ARTIST":  {"cut\x00here", "whole"},
			"COMMENT": {"bad\xff\xfevalue"},
			"ALBUM":   {"\x00nothing left"},
		},
		Chapters: []container.Chapter{{Start: 0, Title: "one\x00two"}},
	}, []container.Tag{{Key: "GENRE", Value: "\x00"}}); err != nil {
		t.Fatalf("Apply failed over text it can repair: %v", err)
	}
	info := readBack(t, path, "flac")
	for key, want := range map[string][]string{
		"TITLE":   {"survives"},
		"ARTIST":  {"cut", "whole"},
		"COMMENT": {"bad\uFFFDvalue"},
		"ALBUM":   nil, // a value the cut leaves empty is no value
		"GENRE":   nil,
	} {
		if got := info.Tags[key]; !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if len(info.Chapters) != 1 || info.Chapters[0].Title != "one" {
		t.Errorf("chapters = %+v, want the one chapter titled %q", info.Chapters, "one")
	}
	if got := buf.String(); !strings.Contains(got, "metadata text repaired") || !strings.Contains(got, "field=ARTIST") {
		t.Errorf("the repair was not logged; got %q", got)
	}
}

// TestMachineCommentDoesNotFailTheWrite: a comment described as iTunNORM is
// SoundCheck state, which no writer stores as a comment. It used to fail the
// whole metadata pass; the COMMENT edit is dropped and logged, the rest lands.
func TestMachineCommentDoesNotFailTheWrite(t *testing.T) {
	path := writeEncoded(t, "mp3", "out.mp3")
	var buf bytes.Buffer
	m := label.NewLogged(slog.New(slog.NewTextHandler(&buf, nil)))
	if err := m.Apply(t.Context(), path, &meta.Info{
		Tags:         map[string][]string{"TITLE": {"survives"}, "COMMENT": {" 00000A2C 00000A2C"}},
		CommentItems: []meta.TextItem{{Text: " 00000A2C 00000A2C", Description: "iTunNORM"}},
	}, nil); err != nil {
		t.Fatalf("Apply failed over a machine comment: %v", err)
	}
	info := readBack(t, path, "mp3")
	if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"survives"}) {
		t.Errorf("TITLE = %q, want [survives]", got)
	}
	if got := info.Tags["COMMENT"]; len(got) != 0 {
		t.Errorf("COMMENT = %q, want the machine comment left out", got)
	}
	if !strings.Contains(buf.String(), "metadata dropped") {
		t.Errorf("the drop was not logged; got %q", buf.String())
	}
}

// TestOversizedItemIsDroppedNotFailed: one value or one picture past what
// FLAC stores for one (a 16 MiB metadata block) is an item no writer stores
// as given, so it is dropped and logged and the rest of the edit lands. It
// used to fail the whole metadata pass.
func TestOversizedItemIsDroppedNotFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		info *meta.Info
	}{
		{"a value", &meta.Info{Tags: map[string][]string{"COMMENT": {strings.Repeat("x", 17<<20)}}}},
		{"a picture", &meta.Info{Pictures: []meta.Picture{{MIME: "image/png", Front: true, Data: oversizedPNG()}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeEncoded(t, "flac", "out.flac")
			tc.info.Tags = maps.Clone(tc.info.Tags)
			if tc.info.Tags == nil {
				tc.info.Tags = map[string][]string{}
			}
			tc.info.Tags["TITLE"] = []string{"survives"}
			var buf bytes.Buffer
			m := label.NewLogged(slog.New(slog.NewTextHandler(&buf, nil)))
			if err := m.Apply(t.Context(), path, tc.info, nil); err != nil {
				t.Fatalf("Apply failed over one item FLAC cannot store: %v", err)
			}
			info := readBack(t, path, "flac")
			if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"survives"}) {
				t.Errorf("TITLE = %q, want [survives]", got)
			}
			if len(info.Tags["COMMENT"]) != 0 || len(info.Pictures) != 0 {
				t.Errorf("the oversized item was written: %d comments, %d pictures", len(info.Tags["COMMENT"]), len(info.Pictures))
			}
			if !strings.Contains(buf.String(), "metadata dropped") {
				t.Errorf("the drop was not logged; got %q", buf.String())
			}
		})
	}
}

// TestOversizedTagBlockIsARefusalNotBadMetadata pins the bucket for tag
// content past a limit its items share. Two values of 9 MiB each fit a FLAC
// metadata block alone and not together, which no single drop answers, so
// the library still refuses the edit: well-formed metadata this output
// cannot take, not metadata wrong in itself.
func TestOversizedTagBlockIsARefusalNotBadMetadata(t *testing.T) {
	path := writeEncoded(t, "flac", "out.flac")
	big := strings.Repeat("x", 9<<20)
	err := label.New().Apply(t.Context(), path,
		&meta.Info{Tags: map[string][]string{"COMMENT": {big}, "DESCRIPTION": {big}}}, nil)
	if err == nil {
		t.Fatal("Apply wrote a comment block past FLAC's limit; this cell covers nothing")
	}
	if got := waxerr.CodeOf(err); got != waxerr.CodeUnsupportedFormat {
		t.Errorf("code = %q, want %q (%v)", got, waxerr.CodeUnsupportedFormat, err)
	}
}

// TestPrepareRefusalBuckets pins the code of each refusal Prepare keeps under
// the drop options. A refusal of pictures past a limit they share (covers that
// fit an Ogg comment packet alone and not together, past 256 MiB) and of a
// part of the file the read limits cut short have no fixture of a sane size,
// so the classifier is held to the sentinels directly.
func TestPrepareRefusalBuckets(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want waxerr.Code
	}{
		{wlerr.ErrFragmented, waxerr.CodeUnsupportedFormat},
		{wlerr.ErrUnsupportedFormat, waxerr.CodeUnsupportedFormat},
		{wlerr.ErrUnsupportedTag, waxerr.CodeUnsupportedFormat},
		{wlerr.ErrPictureTooLarge, waxerr.CodeUnsupportedFormat},
		{wlerr.ErrContentTooLarge, waxerr.CodeUnsupportedFormat},
		{wlerr.ErrSizeTooLarge, waxerr.CodeUnsupportedFormat},
		{wlerr.ErrInvalidData, waxerr.CodeInvalidRequest},
	} {
		err := label.PrepareError(fmt.Errorf("%w: detail", tc.err))
		if got := waxerr.CodeOf(err); got != tc.want {
			t.Errorf("%v: code = %q, want %q", tc.err, got, tc.want)
		}
		if !errors.Is(err, tc.err) {
			t.Errorf("%v: the cause is lost: %v", tc.err, err)
		}
	}
}

// TestMachineKeyLintReadsNativeNames pins the demotion of the iTunes machine
// tags to the names the warning carries as data, never its prose.
func TestMachineKeyLintReadsNativeNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		w    waxlabel.Warning
		note bool
	}{
		{"a machine name, any wording", waxlabel.Warning{Code: waxlabel.WarnInvalidTagKey,
			Message: "reworded: no key", NativeNames: []string{"iTunSMPB"}}, true},
		{"two machine names", waxlabel.Warning{Code: waxlabel.WarnInvalidTagKey,
			NativeNames: []string{"iTunNORM", "iTunes_CDDB_1"}}, true},
		{"a machine name beside another", waxlabel.Warning{Code: waxlabel.WarnInvalidTagKey,
			NativeNames: []string{"iTunSMPB", "my tag"}}, false},
		{"iTun in the message alone", waxlabel.Warning{Code: waxlabel.WarnInvalidTagKey,
			Message: `invalid tag key: "iTunSMPB"`}, false},
		{"another code", waxlabel.Warning{Code: waxlabel.WarnValueDropped,
			NativeNames: []string{"iTunSMPB"}}, false},
	} {
		if got := label.MachineKeyLint(tc.w); got != tc.note {
			t.Errorf("%s: a note = %v, want %v", tc.name, got, tc.note)
		}
	}
}

// oversizedPNG is a real PNG signature and IHDR on a body past FLAC's 16 MiB
// block limit: the picture sniff accepts it, only the FLAC write refuses it.
func oversizedPNG() []byte {
	data := make([]byte, 17<<20)
	copy(data, "\x89PNG\r\n\x1a\n")        // signature
	copy(data[8:], "\x00\x00\x00\x0dIHDR") // IHDR length + type
	copy(data[16:], "\x00\x00\x00\x10"+    // width 16
		"\x00\x00\x00\x10"+ // height 16
		"\x08\x02\x00\x00\x00") // 8-bit RGB
	return data
}

// TestUnreadableMetadataIsAWarningNotAnError pins the fallback Read promises:
// a source whose metadata cannot be parsed yields an empty Info carrying a
// warning, never an error, because audio must still flow. The tag library
// reads every format WaxFlow decodes, so only damage or junk reaches this
// branch, which is why the fixture is plain garbage rather than any real
// container.
func TestUnreadableMetadataIsAWarningNotAnError(t *testing.T) {
	info, err := label.New().Read(t.Context(),
		container.BytesSource([]byte("no signature any codec claims")), "bin", meta.ReadOptions{})
	if err != nil {
		t.Fatalf("an unreadable source errored: %v", err)
	}
	if len(info.Warnings) != 1 || !strings.Contains(info.Warnings[0], "metadata unread") {
		t.Errorf("warnings = %v, want one saying metadata unread", info.Warnings)
	}
	if len(info.Tags) != 0 {
		t.Errorf("tags = %v off an unreadable source, want none", info.Tags)
	}
}

// writeFLAC builds a taggable output: an ordinary flat file the mapper
// rewrites without complaint, so a refusal is about the metadata.
func writeFLAC(t *testing.T, wav []byte, path string) {
	t.Helper()
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := waxflow.New().Transcode(t.Context(), container.BytesSource(wav), "wav", out,
		waxflow.TranscodeOptions{Format: "flac"}); err != nil {
		t.Fatal(err)
	}
}

// writeWavPack builds an output whose metadata store is APEv2: no chapter or
// synced-lyrics store at all, and a Cover Art convention of one item name per
// role. It is the destination that exercises every unstorable-field branch.
func writeWavPack(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := waxflow.New().Transcode(t.Context(), container.BytesSource(raw), "wav", out,
		waxflow.TranscodeOptions{Format: "wavpack"}); err != nil {
		t.Fatal(err)
	}
}

// smallPNG is a real signature and IHDR on a body every format can store, the
// complement of oversizedPNG: here the picture is fine and only the
// destination's slot count is at issue.
func smallPNG() []byte {
	data := make([]byte, 64)
	copy(data, "\x89PNG\r\n\x1a\n")
	copy(data[8:], "\x00\x00\x00\x0dIHDR")
	copy(data[16:], "\x00\x00\x00\x10"+
		"\x00\x00\x00\x10"+
		"\x08\x02\x00\x00\x00")
	return data
}

// TestUnstorableFieldIsDroppedNotFailed pins Apply's best-effort contract
// against the fields an output has no store for. A source carrying chapters,
// synced lyrics, or two covers of one role, where APE has one Cover Art item
// name a role, must not fail a finished transcode: the storable part applies
// and the rest is a plan warning, which is the answer a cross-format copy
// gives.
//
// waxlabel v1.6.1 made the cover with no name left a hard refusal (before it,
// the APE writer's backstop dropped it), so without the drop option such a
// source silently became a failed metadata pass on every .wv/.ape output. The
// chapter and lyric branches were refusals before that release too. Since
// v1.9.0 every role has a name of its own, so it takes a second picture of
// one role to run out.
func TestUnstorableFieldIsDroppedNotFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		info *meta.Info
	}{
		{"chapters", &meta.Info{Chapters: []container.Chapter{{Start: 0, End: time.Second, Title: "one"}}}},
		{"synced lyrics", &meta.Info{Synced: []meta.SyncedLyrics{{
			Language: "eng", Lines: []meta.SyncedLine{{Time: 0, Text: "la"}},
		}}}},
		{"a cover past the slots", &meta.Info{Pictures: []meta.Picture{
			{MIME: "image/png", Front: true, Data: smallPNG()},
			{MIME: "image/png", Data: smallPNG()},
			{MIME: "image/png", Data: smallPNG()},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out.wv")
			writeWavPack(t, path)
			tc.info.Tags = map[string][]string{"TITLE": {"survives"}}
			if err := label.New().Apply(t.Context(), path, tc.info, nil); err != nil {
				t.Fatalf("Apply failed on a field WavPack cannot store: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := label.New().Read(t.Context(), container.BytesSource(raw), "wv",
				meta.ReadOptions{Pictures: true})
			if err != nil {
				t.Fatal(err)
			}
			// The storable part of the same edit has to land, or "dropped the
			// unstorable field" would be indistinguishable from writing nothing.
			if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"survives"}) {
				t.Errorf("TITLE = %v, want [survives]", got)
			}
			if tc.name == "a cover past the slots" && len(info.Pictures) != 2 {
				t.Errorf("pictures = %d, want 2 (the front cover and one Other)", len(info.Pictures))
			}
		})
	}
}

// TestUnstorableDropIsLogged pins the drop's visibility. Apply returns only an
// error, so a field it drops is invisible to the caller; the log is the one
// channel left, and NewLogged is documented to carry exactly these notes.
func TestUnstorableDropIsLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.wv")
	writeWavPack(t, path)

	var buf bytes.Buffer
	m := label.NewLogged(slog.New(slog.NewTextHandler(&buf, nil)))
	if err := m.Apply(t.Context(), path, &meta.Info{
		Chapters: []container.Chapter{{Start: 0, End: time.Second, Title: "one"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "metadata dropped") ||
		!strings.Contains(got, "chapters") {
		t.Errorf("dropped chapters were not logged; got %q", got)
	}
}

// TestUnrecognizedCoverIsCarriedNotRefused pins the carry contract for a
// cover whose bytes no image sniffer names. waxlabel v1.7.0 validates every
// added picture at Prepare and refuses one it cannot recognize, which is the
// right default for a tagger authoring an edit: the caller almost certainly
// handed it the wrong file. Apply is not authoring, it is carrying what the
// source already held, so it opts out the way waxlabel's own transfer engine
// does. Without the opt-out a source with an exotic or mislabeled cover fails
// the metadata pass of a transcode that otherwise succeeded.
func TestUnrecognizedCoverIsCarriedNotRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.flac")
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	writeFLAC(t, raw, path)

	junk := []byte("this is not an image, and no sniffer will say it is")
	if err := label.New().Apply(t.Context(), path, &meta.Info{
		Tags:     map[string][]string{"TITLE": {"survives"}},
		Pictures: []meta.Picture{{MIME: "image/jpeg", Front: true, Data: junk}},
	}, nil); err != nil {
		t.Fatalf("Apply refused a cover the source already carried: %v", err)
	}

	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(out), "flac",
		meta.ReadOptions{Pictures: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"survives"}) {
		t.Errorf("TITLE = %v, want [survives]", got)
	}
	if len(info.Pictures) != 1 || !bytes.Equal(info.Pictures[0].Data, junk) {
		t.Fatalf("pictures = %d, want the one carried cover back", len(info.Pictures))
	}
	// The declared MIME does not survive: the bytes are the authority, and
	// they say nothing, so the cover is stored as raw binary.
	if got := info.Pictures[0].MIME; got != "application/octet-stream" {
		t.Errorf("cover MIME = %q, want application/octet-stream", got)
	}
}

// readBack is the mapper's own reading of a file Apply wrote.
func readBack(t *testing.T, path, hint string) *meta.Info {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(raw), hint, meta.ReadOptions{Pictures: true})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// encode is the engine's output in a format, untagged, as bytes.
func encode(t testing.TB, format string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := waxflow.New().Transcode(t.Context(), container.BytesSource(raw), "wav", &out,
		waxflow.TranscodeOptions{Format: format}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// writeEncoded writes the engine's untagged output in a format to a file.
func writeEncoded(t *testing.T, format, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, encode(t, format), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// id3v1 is a 128-byte ID3v1 tag.
func id3v1(title, artist string) []byte {
	tag := make([]byte, 128)
	copy(tag, "TAG")
	copy(tag[3:33], title)
	copy(tag[33:63], artist)
	tag[127] = 255 // no genre
	return tag
}

// apeItem is one APEv2 item; binary marks it as binary data.
type apeItem struct {
	key, value string
	binary     bool
}

// apev2 is an APEv2 tag with a header and a footer.
func apev2(items ...apeItem) []byte {
	var body []byte
	for _, it := range items {
		var flags uint32
		if it.binary {
			flags = 1 << 1
		}
		body = binary.LittleEndian.AppendUint32(body, uint32(len(it.value)))
		body = binary.LittleEndian.AppendUint32(body, flags)
		body = append(append(append(body, it.key...), 0), it.value...)
	}
	frame := func(flags uint32) []byte {
		b := []byte("APETAGEX")
		b = binary.LittleEndian.AppendUint32(b, 2000)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(body)+32))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(items)))
		b = binary.LittleEndian.AppendUint32(b, flags)
		return append(b, make([]byte, 8)...)
	}
	return slices.Concat(frame(0xA0000000), body, frame(0x80000000))
}

// TestLegacyOnlyValuesAreCarried pins the floor under the canonical tags. The
// tag library keeps a value only a legacy block holds out of its canonical
// view, because a tagger editing in place keeps the block. A transcode keeps
// nothing, so an MP3 whose one tag is ID3v1 came out with no tags at all and
// only a debug note calling the tag "preserved". waxlabel v1.9.0 reads such
// blocks after ADTS, FLAC and Ogg streams too, where it used to warn of
// trailing bytes, so the same silence spread to them.
func TestLegacyOnlyValuesAreCarried(t *testing.T) {
	t.Run("an MP3 with ID3v1 alone", func(t *testing.T) {
		src := append(encode(t, "mp3"), id3v1("Old Title", "Old Artist")...)
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "mp3", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"Old Title"}) {
			t.Errorf("TITLE = %q, want the ID3v1 title", got)
		}
		if got := info.Tags["ARTIST"]; !slices.Equal(got, []string{"Old Artist"}) {
			t.Errorf("ARTIST = %q, want the ID3v1 artist", got)
		}
		if len(info.Warnings) != 0 {
			t.Errorf("a tag whose values were all carried warned: %v", info.Warnings)
		}
	})
	// Files joined end to end keep a tag between them, and a reader takes the
	// one at the end: neither the others' values nor a word of where they lie.
	t.Run("the last APEv2 tag of files joined", func(t *testing.T) {
		chapter := func(title, gain string, more ...apeItem) []byte {
			return append(encode(t, "mp3"), apev2(append([]apeItem{{key: "Title", value: title}, {key: "MP3GAIN_UNDO", value: "-010,-010,N"},
				{key: "REPLAYGAIN_TRACK_GAIN", value: gain}, {key: "Cover Art (Front)", value: "c.png\x00" + string(smallPNG()) + title, binary: true}}, more...)...)...)
		}
		src := slices.Concat(chapter("One", "+0.230000 dB", apeItem{key: "Composer", value: "Not Theirs"}), chapter("Two", "+0.130000 dB"),
			chapter("Three", "+0.110000 dB"))
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "mp3", meta.ReadOptions{Pictures: true})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{"TITLE": {"Three"}, "MP3GAIN_UNDO": {"-010,-010,N"}, "REPLAYGAIN_TRACK_GAIN": {"+0.110000 dB"}}
		if !reflect.DeepEqual(info.Tags, want) {
			t.Errorf("tags %q, want the last tag's %q", info.Tags, want)
		}
		if len(info.Pictures) != 1 || !bytes.HasSuffix(info.Pictures[0].Data, []byte("Three")) {
			t.Errorf("%d pictures, want the last tag's one", len(info.Pictures))
		}
		if len(info.Warnings) != 0 {
			t.Errorf("tags between joined files warned: %v", info.Warnings)
		}
		// Nor does what stands behind that tag change it, or a tag behind the
		// one of a file that was never joined, which nothing reads.
		padded, err := label.New().Read(t.Context(), container.BytesSource(append(slices.Clip(src), make([]byte, 160)...)), "mp3", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(padded.Tags, want) || len(padded.Warnings) != 1 || !strings.Contains(padded.Warnings[0], "160 byte") {
			t.Errorf("zeros behind them: tags %q, warnings %v; want %q and one of the zeros", padded.Tags, padded.Warnings, want)
		}
		one, err := label.New().Read(t.Context(), container.BytesSource(append(chapter("One", "+0.230000 dB"), "ID3\x04\x00\x00\x00\x00\x00\x0fTIT2\x00\x00\x00\x05\x00\x00\x03late"...)), "mp3", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := one.Tags["TITLE"]; !slices.Equal(got, []string{"One"}) || len(one.Warnings) != 1 {
			t.Errorf("an ID3v2 tag behind the APEv2 one of one file: TITLE %q, warnings %v; want its own and one of the other", got, one.Warnings)
		}
		// With none at the end there is none to read.
		info, err = label.New().Read(t.Context(), container.BytesSource(append(src, encode(t, "mp3")...)), "mp3", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(info.Tags) != 0 || len(info.Warnings) != 0 {
			t.Errorf("with an untagged file joined on: tags %q, warnings %v; want none", info.Tags, info.Warnings)
		}
	})
	// An ADTS stream's last, where it is short: the library lists the audio in
	// front of it as bytes.
	t.Run("the last APEv2 tag of ADTS files joined", func(t *testing.T) {
		adts, err := os.ReadFile(filepath.Join("..", "..", "container", "adts", "testdata", "stereo.aac"))
		if err != nil {
			t.Fatal(err)
		}
		chapter := func(title string) []byte {
			return slices.Concat(adts, apev2(apeItem{key: "Title", value: title}))
		}
		src := slices.Concat(chapter("One"), chapter("Two"), chapter("Three"))
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "aac", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"Three"}) || len(info.Warnings) != 0 {
			t.Errorf("TITLE %q, warnings %v; want the last file's and none", got, info.Warnings)
		}
	})
	// The bytes id3v2 leaves of a title past Latin-1 are a tag to the engine,
	// which passes them, and none to the library.
	t.Run("an ID3v1 tag the library does not know", func(t *testing.T) {
		src := slices.Concat(encode(t, "mp3"), []byte("TAG\x13;020 1"), make([]byte, 118))
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "mp3", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(info.Warnings) != 0 {
			t.Errorf("a tag at the end of an MP3 warned: %v", info.Warnings)
		}
	})
	// What nothing reads and nothing else tells of still warns.
	t.Run("bytes behind an MP3 that are lost", func(t *testing.T) {
		mp3, page := encode(t, "mp3"), []byte(strings.Repeat("<p>502 Bad Gateway</p>", 40))
		ape := apev2(apeItem{key: "Title", value: "One"})
		for name, raw := range map[string][]byte{
			"a tag cut short":                slices.Concat(mp3, ape[:len(ape)-10]),
			"an ID3v2 tag cut short":         slices.Concat(mp3, []byte("ID3\x04\x00\x00\x00\x00\x02\x0fTIT2\x00\x00\x00\x05\x00\x00\x03late")),
			"a page behind an ID3v1 tag":     slices.Concat(mp3, ape, id3v1("One", "Author"), page),
			"bytes in the middle of the run": slices.Concat(mp3[:len(mp3)/2], page, mp3[len(mp3)/2:]),
		} {
			info, err := label.New().Read(t.Context(), container.BytesSource(raw), "mp3", meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(info.Warnings, func(w string) bool { return strings.Contains(w, "[trailing-bytes]") }) {
				t.Errorf("%s: warnings %v, want one of the bytes", name, info.Warnings)
			}
		}
	})
	t.Run("an APEv2 tag behind a FLAC stream", func(t *testing.T) {
		path := writeEncoded(t, "flac", "native.flac")
		if err := label.New().Apply(t.Context(), path,
			&meta.Info{Tags: map[string][]string{"TITLE": {"Native"}}}, nil); err != nil {
			t.Fatal(err)
		}
		flac, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		src := append(flac, apev2(apeItem{key: "Title", value: "Legacy"}, apeItem{key: "Composer", value: "Only Here"})...)
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "flac", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Tags["COMPOSER"]; !slices.Equal(got, []string{"Only Here"}) {
			t.Errorf("COMPOSER = %q, want the value only the APEv2 tag holds", got)
		}
		// The floor is a floor: the stream's own tags win the key both hold.
		if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"Native"}) {
			t.Errorf("TITLE = %q, want the Vorbis comment's", got)
		}
		if len(info.Warnings) != 0 {
			t.Errorf("a tag whose values were all carried warned: %v", info.Warnings)
		}
	})
	// The library lists a legacy block's values one entry each, so taking a
	// key's first entry would keep the first of two composers.
	t.Run("every value of a multi-valued key", func(t *testing.T) {
		src := append(encode(t, "flac"), apev2(
			apeItem{key: "Composer", value: "C1\x00C2"},
			apeItem{key: "Artist", value: "A1"}, apeItem{key: "Artist", value: "A2"}, apeItem{key: "Artist", value: "A1"})...)
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "flac", meta.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Tags["COMPOSER"]; !slices.Equal(got, []string{"C1", "C2"}) {
			t.Errorf("COMPOSER = %q, want [C1 C2]", got)
		}
		if got := info.Tags["ARTIST"]; !slices.Equal(got, []string{"A1", "A2"}) {
			t.Errorf("ARTIST = %q, want [A1 A2], a repeat once", got)
		}
	})
	// A total counts the numbering of the block that states it.
	t.Run("a total rides only with its number", func(t *testing.T) {
		tagged := func(number string) []byte {
			path := writeEncoded(t, "flac", "numbered.flac")
			if err := label.New().Apply(t.Context(), path,
				&meta.Info{Tags: map[string][]string{"TRACKNUMBER": {number}}}, nil); err != nil {
				t.Fatal(err)
			}
			flac, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return append(flac, apev2(apeItem{key: "Track", value: "5/12"})...)
		}
		for number, want := range map[string][]string{"05": {"12"}, "3": nil} {
			info, err := label.New().Read(t.Context(), container.BytesSource(tagged(number)), "flac", meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Tags["TRACKNUMBER"]; !slices.Equal(got, []string{number}) {
				t.Errorf("TRACKNUMBER = %q, want the Vorbis comment's %q", got, number)
			}
			if got := info.Tags["TRACKTOTAL"]; !slices.Equal(got, want) {
				t.Errorf("beside track %s the legacy 5/12 gave TRACKTOTAL = %q, want %q", number, got, want)
			}
		}
	})
	// Two legacy blocks that number the track differently: the pair carried
	// is one of theirs, never one block's number beside the other's total.
	t.Run("a total and its number come from one block", func(t *testing.T) {
		v1 := id3v1("Old Title", "Old Artist")
		v1[125], v1[126] = 0, 5            // ID3v1.1: track 5
		trck := func(text string) []byte { // a stray ID3v2.3 tag of one TRCK frame
			frame := append([]byte("TRCK"), 0, 0, 0, byte(1+len(text)), 0, 0, 0)
			frame = append(frame, text...)
			return append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, byte(len(frame))}, frame...)
		}
		for name, tc := range map[string]struct {
			src   []byte
			hint  string
			pairs [][2]string // number and total; "" for none
		}{
			"an MP3 with APEv2 3/12 and ID3v1 track 5": {
				append(append(encode(t, "mp3"), apev2(apeItem{key: "Track", value: "3/12"})...), v1...),
				"mp3", [][2]string{{"3", "12"}, {"5", ""}}},
			"a FLAC with ID3v2 5/9 ahead and APEv2 track 3 behind": {
				append(append(trck("5/9"), encode(t, "flac")...), apev2(apeItem{key: "Track", value: "3"})...),
				"flac", [][2]string{{"3", ""}, {"5", "9"}}},
			// A block that states a total and no number counts no numbering
			// another block's number is known to be in.
			"an MP3 with an APEv2 total alone and ID3v1 track 5": {
				append(append(encode(t, "mp3"), apev2(apeItem{key: "TRACKTOTAL", value: "12"})...), v1...),
				"mp3", [][2]string{{"5", ""}}},
		} {
			info, err := label.New().Read(t.Context(), container.BytesSource(tc.src), tc.hint, meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got := [2]string{strings.Join(info.Tags["TRACKNUMBER"], "+"), strings.Join(info.Tags["TRACKTOTAL"], "+")}
			if !slices.Contains(tc.pairs, got) {
				t.Errorf("%s: number %q with total %q, want one block's pair of %q", name, got[0], got[1], tc.pairs)
			}
		}
	})
}

// TestFillerLanguageIsNotAQualifier: an ID3 frame holds "eng" for a comment
// given no language, so every MP3 with a comment reads one back. Carried on
// as a qualifier it made a WAV output need an ID3 chunk for the language's
// sake, and the tag library then writes no LIST/INFO chunk beside it, the
// one place most WAV readers look.
func TestFillerLanguageIsNotAQualifier(t *testing.T) {
	mp3 := writeEncoded(t, "mp3", "src.mp3")
	if err := label.New().Apply(t.Context(), mp3,
		&meta.Info{Tags: map[string][]string{"COMMENT": {"a plain comment"}}}, nil); err != nil {
		t.Fatal(err)
	}
	src := readBack(t, mp3, "mp3")
	if !slices.Equal(src.Tags["COMMENT"], []string{"a plain comment"}) {
		t.Fatalf("COMMENT = %q, want the comment back", src.Tags["COMMENT"])
	}
	if src.CommentItems != nil {
		t.Errorf("a comment with no description and the filler language reads qualified: %+v", src.CommentItems)
	}
	wav := writeEncoded(t, "wav", "out.wav")
	if err := label.New().Apply(t.Context(), wav, src, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(wav)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("LIST")) || !bytes.Contains(raw, []byte("INFO")) {
		t.Error("the WAV output holds no LIST/INFO chunk")
	}
}

// id3Frame is one ID3v2.3 frame.
func id3Frame(id string, body ...[]byte) []byte {
	b := slices.Concat(body...)
	return slices.Concat([]byte(id), binary.BigEndian.AppendUint32(nil, uint32(len(b))), []byte{0, 0}, b)
}

// id3v23 is an ID3v2.3 tag holding frames.
func id3v23(frames ...[]byte) []byte {
	body := slices.Concat(frames...)
	n := len(body)
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}, body)
}

// id3Text is a frame of a language, a description and a text, as COMM and
// USLT are.
func id3Text(id, lang, desc, text string) []byte {
	return id3Frame(id, []byte{0}, []byte(lang+desc+"\x00"+text))
}

// id3Pic is an APIC frame of a PNG in the role typ.
func id3Pic(typ byte, body string) []byte {
	return id3Frame("APIC", []byte("\x00image/png\x00"), []byte{typ}, []byte("legacy\x00"), smallPNG(), []byte(body))
}

// id3Chap is a CHAP frame from start to end ms holding a TIT2 title.
func id3Chap(id string, start, end uint32, title string) []byte {
	times := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, start), end)
	return id3Frame("CHAP", []byte(id+"\x00"), times, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		id3Frame("TIT2", []byte{0}, []byte(title)))
}

// strayRich is a FLAC stream behind a stray ID3v2 tag holding a cover,
// chapters, synced lyrics and qualified comments and lyrics, each frame one
// a reader carries, then the frames more.
func strayRich(flac []byte, more ...[]byte) []byte {
	sylt := id3Frame("SYLT", []byte("\x00eng\x02\x01desc\x00"),
		[]byte("la\x00"), binary.BigEndian.AppendUint32(nil, 0), []byte("li\x00"), binary.BigEndian.AppendUint32(nil, 100))
	toc := id3Frame("CTOC", []byte("toc\x00\x03\x02c1\x00c2\x00"))
	frames := [][]byte{
		id3Frame("TIT2", []byte{0}, []byte("legacy title")),
		id3Pic(3, "front"),
		id3Text("COMM", "deu", "cdesc", "legacy comment"),
		id3Text("USLT", "fra", "ldesc", "legacy lyrics"),
		id3Text("USLT", "eng", "", "plain lyrics"),
		toc, id3Chap("c2", 100, 300, "two"), id3Chap("c1", 0, 100, "one"),
		sylt,
	}
	return append(id3v23(append(frames, more...)...), flac...)
}

// warnsUncarried reports whether info carries the warning for legacy
// content no accessor returns.
func warnsUncarried(info *meta.Info) bool {
	return slices.Contains(info.Warnings, label.LegacyUncarried)
}

// TestLegacyContentIsCarried: what a legacy block holds beside its values
// (a stray ID3v2 tag's cover, chapters and lyrics, an APEv2 tag's covers)
// came out of a transcode lost, with a warning. Carried, it draws none. The
// source's own tags win each kind they hold, and the legacy copy is left out
// unreported, as a legacy value is beside the source's own.
func TestLegacyContentIsCarried(t *testing.T) {
	read := func(t *testing.T, src []byte, pictures bool) *meta.Info {
		t.Helper()
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "flac", meta.ReadOptions{Pictures: pictures})
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	types := func(pics []meta.Picture) []uint8 {
		var out []uint8
		for _, p := range pics {
			out = append(out, p.Type)
		}
		return out
	}
	t.Run("an APEv2 cover behind a FLAC stream", func(t *testing.T) {
		src := append(encode(t, "flac"), apev2(
			apeItem{key: "Cover Art (Front)", value: "c.png\x00" + string(smallPNG()), binary: true},
			apeItem{key: "Cover Art (Back)", value: "b.png\x00" + string(smallPNG()) + "b", binary: true})...)
		info := read(t, src, true)
		if got := types(info.Pictures); !slices.Equal(got, []uint8{3, 4}) {
			t.Fatalf("picture types = %v, want the front and back covers", got)
		}
		if !info.Pictures[0].Front || !bytes.Equal(info.Pictures[0].Data, smallPNG()) {
			t.Errorf("front cover = %+v, want the APEv2 front cover", info.Pictures[0])
		}
		if !read(t, src, false).HasPictures {
			t.Error("without payloads, HasPictures is false over a carried cover")
		}
		if warnsUncarried(info) {
			t.Errorf("carried covers warned: %v", info.Warnings)
		}
	})
	t.Run("the source's own cover wins its role", func(t *testing.T) {
		path := writeEncoded(t, "flac", "own.flac")
		own := append(smallPNG(), "own"...)
		if err := label.New().Apply(t.Context(), path, &meta.Info{
			Pictures: []meta.Picture{{MIME: "image/png", Type: 3, Front: true, Data: own}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		flac, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		src := append(id3v23(id3Pic(3, "front"), id3Pic(4, "back")), flac...)
		info := read(t, src, true)
		if got := types(info.Pictures); !slices.Equal(got, []uint8{3, 4}) {
			t.Fatalf("picture types = %v, want the FLAC front cover and the legacy back cover", got)
		}
		if !bytes.Equal(info.Pictures[0].Data, own) {
			t.Error("the legacy front cover replaced the source's own")
		}
		if warnsUncarried(info) {
			t.Errorf("a legacy cover the source's own outranks warned: %v", info.Warnings)
		}
	})
	t.Run("a stray ID3v2 tag's content", func(t *testing.T) {
		info := read(t, strayRich(encode(t, "flac")), true)
		if got := types(info.Pictures); !slices.Equal(got, []uint8{3}) {
			t.Errorf("picture types = %v, want the legacy front cover", got)
		}
		want := []container.Chapter{{Start: 0, End: 100 * time.Millisecond, Title: "one"},
			{Start: 100 * time.Millisecond, End: 300 * time.Millisecond, Title: "two"}}
		if !slices.Equal(info.Chapters, want) {
			t.Errorf("chapters = %+v, want %+v in start order", info.Chapters, want)
		}
		if len(info.Synced) != 1 || len(info.Synced[0].Lines) != 2 || info.Synced[0].Lines[1].Text != "li" {
			t.Errorf("synced = %+v, want the one set of two lines", info.Synced)
		}
		if got := info.Tags["COMMENT"]; !slices.Equal(got, []string{"legacy comment"}) {
			t.Errorf("COMMENT = %q, want the legacy comment", got)
		}
		if want := []meta.TextItem{{Text: "legacy comment", Description: "cdesc", Language: "deu"}}; !slices.Equal(info.CommentItems, want) {
			t.Errorf("comments = %+v, want %+v", info.CommentItems, want)
		}
		if warnsUncarried(info) {
			t.Errorf("a stray tag whose every frame is carried warned: %v", info.Warnings)
		}
		// "eng" is ID3's filler for a text given no language: it reads as none.
		if want := []meta.TextItem{{Text: "legacy lyrics", Description: "ldesc", Language: "fra"}, {Text: "plain lyrics"}}; !slices.Equal(info.LyricsItems, want) {
			t.Errorf("lyrics = %+v, want %+v", info.LyricsItems, want)
		}
		// Carried onto a fresh MP3, the content lands.
		out := writeEncoded(t, "mp3", "out.mp3")
		if err := label.New().Apply(t.Context(), out, info, nil); err != nil {
			t.Fatal(err)
		}
		back := readBack(t, out, "mp3")
		if len(back.Pictures) != 1 || len(back.Chapters) != 2 || len(back.Synced) != 1 ||
			!slices.Equal(back.CommentItems, info.CommentItems) {
			t.Errorf("the MP3 holds %d pictures, %d chapters, %d synced sets and comments %+v",
				len(back.Pictures), len(back.Chapters), len(back.Synced), back.CommentItems)
		}
	})
	// An iTunes machine comment is no comment to carry, from a legacy block
	// as from the source's own tags.
	t.Run("a machine comment in a stray tag", func(t *testing.T) {
		info := read(t, strayRich(encode(t, "flac"), id3Text("COMM", "eng", "iTunNORM", " 00000A2C 00000A2C")), false)
		if got := info.Tags["COMMENT"]; !slices.Equal(got, []string{"legacy comment"}) {
			t.Errorf("COMMENT = %q, want the legacy comment and no machine one", got)
		}
		if want := []meta.TextItem{{Text: "legacy comment", Description: "cdesc", Language: "deu"}}; !slices.Equal(info.CommentItems, want) {
			t.Errorf("comments = %+v, want %+v", info.CommentItems, want)
		}
	})
	t.Run("the source's own chapters win", func(t *testing.T) {
		path := writeEncoded(t, "flac", "own.flac")
		if err := label.New().Apply(t.Context(), path, &meta.Info{
			Chapters: []container.Chapter{{Start: 0, Title: "own"}},
		}, nil); err != nil {
			t.Fatal(err)
		}
		flac, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info := read(t, strayRich(flac), false)
		if len(info.Chapters) != 1 || info.Chapters[0].Title != "own" {
			t.Errorf("chapters = %+v, want the FLAC's own one", info.Chapters)
		}
		if !info.HasPictures {
			t.Error("without payloads, HasPictures is false over a legacy cover")
		}
		if warnsUncarried(info) {
			t.Errorf("legacy chapters the source's own outrank warned: %v", info.Warnings)
		}
	})
	// A stray tag of a cover alone holds no value, so the family view lists
	// nothing legacy and only the opaque flag says the block is there.
	t.Run("a stray ID3v2 tag of a cover alone", func(t *testing.T) {
		src := append(id3v23(id3Pic(3, "front")), encode(t, "flac")...)
		doc, err := waxlabel.Parse(t.Context(), container.BytesSource(src))
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(doc.Families(), func(f waxlabel.FamilyValue) bool { return f.Legacy }) {
			t.Fatal("the fixture lists a legacy value; this cell covers nothing")
		}
		info := read(t, src, true)
		if got := types(info.Pictures); !slices.Equal(got, []uint8{3}) {
			t.Errorf("picture types = %v, want the legacy front cover", got)
		}
		if !read(t, src, false).HasPictures {
			t.Error("without payloads, HasPictures is false over a legacy cover")
		}
		if warnsUncarried(info) {
			t.Errorf("a carried cover warned: %v", info.Warnings)
		}
	})
}

// TestUncarriedLegacyContentWarns: legacy content no accessor returns is
// lost on every output, and a note saying the block is "preserved" would be
// the only word on it. What the accessors return is carried and draws no
// warning, the stray cover alone that drew one among it.
func TestUncarriedLegacyContentWarns(t *testing.T) {
	flac, mp3 := encode(t, "flac"), encode(t, "mp3")
	title := id3Frame("TIT2", []byte{0}, []byte("stray title"))
	priv := id3Frame("PRIV", []byte("owner\x00data"))
	lyrics := "LYRICSBEGIN" + "IND0000210" + "LYR00005hello"
	lyrics3 := []byte(lyrics + fmt.Sprintf("%06d", len(lyrics)) + "LYRICS200")
	cover := apeItem{key: "Cover Art (Front)", value: "c.png\x00" + string(smallPNG()), binary: true}
	// A chapter whose TIT3 subframe no reader carries, though its times and
	// title are.
	described := id3Frame("CHAP", []byte("c1\x00"), binary.BigEndian.AppendUint32(nil, 0), binary.BigEndian.AppendUint32(nil, 100),
		[]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		id3Frame("TIT2", []byte{0}, []byte("one")), id3Frame("TIT3", []byte{0}, []byte("about one")))
	type cell struct {
		name, hint string
		src        []byte
		warns      bool
		noPictures bool // the source holds no picture a reader returns
	}
	cells := []cell{
		{"a binary APEv2 item that is no cover", "flac", slices.Concat(flac, apev2(apeItem{key: "Title", value: "ape title"},
			apeItem{key: "Blob", value: "\x00\x01\x02binary", binary: true})), true, true},
		{"an APEv2 item whose name no key takes", "flac", slices.Concat(flac, apev2(apeItem{key: "Odd~Name", value: "odd"})), true, true},
		{"a Lyrics3 block", "mp3", slices.Concat(mp3, lyrics3, id3v1("Old Title", "Old Artist")), true, true},
		{"an ID3v2 frame no reader maps", "flac", slices.Concat(id3v23(title, priv), flac), true, true},
		{"a chapter holding a frame beside its title", "flac", slices.Concat(id3v23(id3Frame("CTOC", []byte("toc\x00\x03\x01c1\x00")), described), flac), true, true},
		// A legacy strip loses it, and nothing tells it from any other frame
		// no reader carries whole, though the source's own tags drop the same
		// frame without a word.
		{"an iTunes machine comment in a stray tag", "flac", slices.Concat(id3v23(title, id3Text("COMM", "eng", "iTunNORM", " 00000A2C")), flac), true, true},
		{"a tag chained behind a stray one", "flac", slices.Concat(id3v23(title), id3v23(id3Frame("TIT2", []byte{0}, []byte("chained"))), flac), true, true},
		{"a stray cover alone", "flac", slices.Concat(id3v23(id3Pic(3, "front")), flac), false, false},
		{"a stray tag's values", "flac", slices.Concat(id3v23(title, id3Text("COMM", "deu", "d", "qualified")), flac), false, true},
		{"an APEv2 cover behind a FLAC stream", "flac", slices.Concat(flac, apev2(cover)), false, false},
		{"an APEv2 cover behind an MP3 stream", "mp3", slices.Concat(mp3, apev2(cover)), false, false},
		{"an ID3v1 tag", "mp3", slices.Concat(mp3, id3v1("Old Title", "Old Artist")), false, true},
	}
	// Every host a stray tag can lead. Monkey's Audio and Musepack streams
	// are committed fixtures: the engine writes the one only to a seekable
	// destination and the other not at all.
	fixture := func(path ...string) []byte {
		raw, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, path...)...))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, host := range []struct {
		hint   string
		stream []byte
	}{
		{"wv", encode(t, "wavpack")},
		{"ape", fixture("container", "apen", "testdata", "seek.ape")},
		{"ogg", encode(t, "vorbis")},
		{"mpc", fixture("container", "mpc", "testdata", "seek-sv7.mpc")},
	} {
		cells = append(cells,
			cell{"a stray cover alone ahead of " + host.hint, host.hint, slices.Concat(id3v23(id3Pic(3, "front")), host.stream), false, false},
			cell{"a stray frame no reader maps ahead of " + host.hint, host.hint, slices.Concat(id3v23(title, priv), host.stream), true, true})
	}
	for _, tc := range cells {
		t.Run(tc.name, func(t *testing.T) {
			info, err := label.New().Read(t.Context(), container.BytesSource(tc.src), tc.hint, meta.ReadOptions{Pictures: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := warnsUncarried(info); got != tc.warns {
				t.Errorf("warned %v, want %v: warnings %v, notes %v", got, tc.warns, info.Warnings, info.Notes)
			}
			if got := len(info.Pictures) > 0 || info.HasPictures; got == tc.noPictures {
				t.Errorf("%d pictures, HasPictures %v; want pictures %v", len(info.Pictures), info.HasPictures, !tc.noPictures)
			}
		})
	}
}

// TestLegacyBlocksRankInFileOrder: where two legacy blocks hold a key, the
// one ahead in the file speaks for it, as it does for the pictures. The
// library lists the families behind the stream first, so a FLAC stream
// behind a stray ID3v2 tag and ahead of an APEv2 tag took its values and
// comment from the APEv2 tag and its cover from the ID3v2 tag, and one ahead
// of an ID3v1 tag took the ID3v1 tag's title, cut to 30 bytes.
func TestLegacyBlocksRankInFileOrder(t *testing.T) {
	read := func(t *testing.T, src []byte) *meta.Info {
		t.Helper()
		info, err := label.New().Read(t.Context(), container.BytesSource(src), "flac", meta.ReadOptions{Pictures: true})
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	flac := encode(t, "flac")
	t.Run("a stray ID3v2 tag ahead of an APEv2 tag", func(t *testing.T) {
		src := slices.Concat(id3v23(
			id3Frame("TPE1", []byte{0}, []byte("Stray Artist")),
			id3Text("COMM", "deu", "cdesc", "stray comment"),
			id3Pic(3, "stray front"),
		), flac, apev2(
			apeItem{key: "Artist", value: "Ape Artist"},
			apeItem{key: "Comment", value: "ape comment"},
			apeItem{key: "Cover Art (Front)", value: "c.png\x00" + string(smallPNG()) + "ape front", binary: true},
		))
		info := read(t, src)
		if got := info.Tags["ARTIST"]; !slices.Equal(got, []string{"Stray Artist"}) {
			t.Errorf("ARTIST = %q, want the stray tag's", got)
		}
		if got := info.Tags["COMMENT"]; !slices.Equal(got, []string{"stray comment"}) {
			t.Errorf("COMMENT = %q, want the stray tag's", got)
		}
		if want := []meta.TextItem{{Text: "stray comment", Description: "cdesc", Language: "deu"}}; !slices.Equal(info.CommentItems, want) {
			t.Errorf("comments = %+v, want %+v", info.CommentItems, want)
		}
		if len(info.Pictures) != 1 || !bytes.HasSuffix(info.Pictures[0].Data, []byte("stray front")) {
			t.Errorf("pictures = %d, want the stray tag's front cover alone", len(info.Pictures))
		}
	})
	t.Run("a stray ID3v2 tag ahead of an ID3v1 tag", func(t *testing.T) {
		const title = "A Rather Long Song Title That Runs Past Thirty Bytes"
		src := slices.Concat(id3v23(id3Frame("TIT2", []byte{0}, []byte(title))), flac, id3v1(title, "Old Artist"))
		if got := read(t, src).Tags["TITLE"]; !slices.Equal(got, []string{title}) {
			t.Errorf("TITLE = %q, want the stray tag's whole title", got)
		}
	})
}

// TestEncoderStampsAreNotes: ffmpeg's Matroska muxer stamps ENCODER at segment
// and at track scope, Lavf beside Lavc, on every file it makes. The source
// reads one ENCODER value and its stamps are notes, not warnings: a file
// output drops the stamp anyway (meta.WithoutFileStamps).
func TestEncoderStampsAreNotes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "container", "mka", "testdata", "seed-flac.mka"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(raw), "mka", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Warnings) != 0 || !slices.ContainsFunc(info.Notes, func(s string) bool { return strings.Contains(s, "inherited-encoder") }) {
		t.Errorf("warnings %v, notes %v; want the stamps as notes alone", info.Warnings, info.Notes)
	}
	if got := info.Tags["ENCODER"]; len(got) != 1 {
		t.Errorf("ENCODER = %q, want the one stamp", got)
	}
}

// TestAChainIsANote: liquidsoap opens a file with a link of headers alone, which
// is the chain an unmeasured parse still sees. The engine says which links'
// tags go unread, and here none holds any.
func TestAChainIsANote(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "container", "ogg", "testdata", "liquidsoap-chain.opus"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := label.New().Read(t.Context(), container.BytesSource(raw), "opus", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Warnings) != 0 || !slices.ContainsFunc(info.Notes, func(s string) bool { return strings.Contains(s, "chained-stream") }) {
		t.Errorf("warnings %v, notes %v; want the chain as a note alone", info.Warnings, info.Notes)
	}
}

// TestLyricsTerminatorIsTrimmed: every USLT frame mutagen writes (Picard,
// beets, mid3v2) ends its text with the encoding's terminator, which the
// lyrics read without; the /lyrics endpoint once served it.
func TestLyricsTerminatorIsTrimmed(t *testing.T) {
	mp3 := encode(t, "mp3")
	for _, tc := range []struct {
		name, lang, desc string
	}{{"plain", "eng", ""}, {"qualified", "fra", "ldesc"}} {
		t.Run(tc.name, func(t *testing.T) {
			src := slices.Concat(id3v23(id3Frame("USLT", []byte{0}, []byte(tc.lang+tc.desc+"\x00la la\nline two\x00"))), mp3)
			info, err := label.New().Read(t.Context(), container.BytesSource(src), "mp3", meta.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Tags["LYRICS"]; !slices.Equal(got, []string{"la la\nline two"}) {
				t.Errorf("LYRICS = %q, want the text without its terminator", got)
			}
			for _, it := range info.LyricsItems {
				if strings.HasSuffix(it.Text, "\x00") {
					t.Errorf("lyrics item %q keeps its terminator", it.Text)
				}
			}
			if tc.desc != "" && len(info.LyricsItems) != 1 {
				t.Errorf("lyrics items = %+v, want the qualified one", info.LyricsItems)
			}
		})
	}
}

// TestUnwritableTimesAndCountsDoNotFailTheWrite pins what each of these
// costs, which used to be the whole edit: a chapter time no writer stores is
// moved to one it does, and a chapter list past a one-byte count or more
// synced lyrics sets than the output's one are dropped whole, the rest
// written.
func TestUnwritableTimesAndCountsDoNotFailTheWrite(t *testing.T) {
	title := map[string][]string{"TITLE": {"survives"}}
	t.Run("chapter times", func(t *testing.T) {
		path := writeEncoded(t, "flac", "out.flac")
		if err := label.New().Apply(t.Context(), path, &meta.Info{Tags: title, Chapters: []container.Chapter{
			{Start: -time.Second, End: time.Second, Title: "before zero"},
			{Start: 2 * time.Second, End: time.Second, Title: "ends early"},
		}}, nil); err != nil {
			t.Fatalf("Apply failed over a chapter time: %v", err)
		}
		info := readBack(t, path, "flac")
		if len(info.Chapters) != 2 || info.Chapters[0].Start != 0 || info.Chapters[1].Start != 2*time.Second {
			t.Errorf("chapters = %+v, want starts at 0 and 2s", info.Chapters)
		}
		if got := info.Tags["TITLE"]; !slices.Equal(got, title["TITLE"]) {
			t.Errorf("TITLE = %q, want %q", got, title["TITLE"])
		}
	})
	t.Run("a chapter list past the limit", func(t *testing.T) {
		path := writeEncoded(t, "mp3", "out.mp3")
		chs := make([]container.Chapter, 256) // one past ID3's CTOC count
		for i := range chs {
			chs[i] = container.Chapter{Start: time.Duration(i) * time.Millisecond, Title: "c"}
		}
		var buf bytes.Buffer
		m := label.NewLogged(slog.New(slog.NewTextHandler(&buf, nil)))
		if err := m.Apply(t.Context(), path, &meta.Info{Tags: title, Chapters: chs}, nil); err != nil {
			t.Fatalf("Apply failed over a chapter list the output cannot hold: %v", err)
		}
		info := readBack(t, path, "mp3")
		if got := info.Tags["TITLE"]; !slices.Equal(got, title["TITLE"]) || len(info.Chapters) != 0 {
			t.Errorf("TITLE = %q with %d chapters, want the title and no chapters", got, len(info.Chapters))
		}
		// The library drops the whole list with a discard warning, which Apply logs.
		if got := buf.String(); !strings.Contains(got, "metadata dropped") || !strings.Contains(got, "256 chapters") {
			t.Errorf("the dropped list was not logged; got %q", got)
		}
	})
	t.Run("synced lyrics sets past the limit", func(t *testing.T) {
		path := writeEncoded(t, "flac", "out.flac")
		set := func(lang string) meta.SyncedLyrics {
			return meta.SyncedLyrics{Language: lang, Lines: []meta.SyncedLine{{Time: 0, Text: "la"}}}
		}
		if err := label.New().Apply(t.Context(), path,
			&meta.Info{Tags: title, Synced: []meta.SyncedLyrics{set("eng"), set("deu")}}, nil); err != nil {
			t.Fatalf("Apply failed over a second synced lyrics set: %v", err)
		}
		if got := readBack(t, path, "flac").Tags["TITLE"]; !slices.Equal(got, title["TITLE"]) {
			t.Errorf("TITLE = %q, want %q", got, title["TITLE"])
		}
	})
}

// TestPictureRolesSurvive pins the role each picture is written under. Every
// picture but the front cover used to go in as Other, which lost a back
// cover's role everywhere and, on APEv2, whose item names are one per role,
// lost every picture past the first.
func TestPictureRolesSurvive(t *testing.T) {
	pic := func(typ uint8, body string) meta.Picture {
		return meta.Picture{MIME: "image/png", Type: typ, Front: typ == meta.PictureFrontCover,
			Data: append(smallPNG(), body...)}
	}
	for _, tc := range []struct {
		format, name string
		in           []meta.Picture
		want         []uint8
	}{
		// Two file icons: the role holds one, so the second is Other.
		{"flac", "out.flac", []meta.Picture{pic(3, "a"), pic(4, "b"), pic(8, "c"), pic(1, "d"), pic(1, "e"), pic(200, "f")},
			[]uint8{3, 4, 8, 1, 0, 0}},
		{"wavpack", "out.wv", []meta.Picture{pic(3, "a"), pic(4, "b"), pic(8, "c")}, []uint8{3, 4, 8}},
	} {
		t.Run(tc.format, func(t *testing.T) {
			path := writeEncoded(t, tc.format, tc.name)
			if err := label.New().Apply(t.Context(), path, &meta.Info{Pictures: tc.in}, nil); err != nil {
				t.Fatal(err)
			}
			var got []uint8
			for _, p := range readBack(t, path, filepath.Ext(tc.name)[1:]).Pictures {
				got = append(got, p.Type)
				if p.Front != (p.Type == meta.PictureFrontCover) {
					t.Errorf("a picture of type %d reads Front = %v", p.Type, p.Front)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("picture types = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestTextQualifiersSurvive pins the description and language of a comment
// and of unsynced lyrics, which waxlabel v1.9.0 models and ID3 stores. Set
// as bare values, two lyrics told apart only by language are one frame's
// worth: the writer keeps the first and drops the second.
func TestTextQualifiersSurvive(t *testing.T) {
	path := writeEncoded(t, "mp3", "out.mp3")
	comments := []meta.TextItem{{Text: "a note", Description: "review", Language: "deu"}}
	lyrics := []meta.TextItem{{Text: "words", Language: "eng"}, {Text: "Worte", Language: "deu"}}
	if err := label.New().Apply(t.Context(), path, &meta.Info{
		Tags:         map[string][]string{"COMMENT": {"a note"}, "LYRICS": {"words", "Worte"}},
		CommentItems: comments,
		LyricsItems:  lyrics,
	}, nil); err != nil {
		t.Fatal(err)
	}
	info := readBack(t, path, "mp3")
	if !slices.Equal(info.CommentItems, comments) {
		t.Errorf("comments = %+v, want %+v", info.CommentItems, comments)
	}
	// "eng" is what an ID3 frame holds for a text given no language, so it
	// reads back as none; the frame still tells the two lyrics apart.
	want := []meta.TextItem{{Text: "words"}, {Text: "Worte", Language: "deu"}}
	if !slices.Equal(info.LyricsItems, want) {
		t.Errorf("lyrics = %+v, want %+v", info.LyricsItems, want)
	}
	if got := info.Tags["LYRICS"]; !slices.Equal(got, []string{"words", "Worte"}) {
		t.Errorf("LYRICS = %q, want both values", got)
	}
}

// TestStaleTextQualifiersDescribeNothing pins the authority of Tags: a caller
// that replaced or removed the comment leaves items naming a text that is no
// longer a value, and they must neither bring the old text back nor land on
// the new one's frame as its description.
func TestStaleTextQualifiersDescribeNothing(t *testing.T) {
	stale := []meta.TextItem{{Text: "the old comment", Description: "review", Language: "deu"}}
	t.Run("removed", func(t *testing.T) {
		path := writeEncoded(t, "mp3", "out.mp3")
		if err := label.New().Apply(t.Context(), path, &meta.Info{
			Tags: map[string][]string{"TITLE": {"t"}}, CommentItems: stale,
		}, nil); err != nil {
			t.Fatal(err)
		}
		if got := readBack(t, path, "mp3").Tags["COMMENT"]; len(got) != 0 {
			t.Errorf("COMMENT = %q, want none: the items brought a removed comment back", got)
		}
	})
	t.Run("replaced", func(t *testing.T) {
		path := writeEncoded(t, "mp3", "out.mp3")
		if err := label.New().Apply(t.Context(), path, &meta.Info{
			Tags: map[string][]string{"COMMENT": {"the old comment"}}, CommentItems: stale,
		}, []container.Tag{{Key: "COMMENT", Value: "a new comment"}}); err != nil {
			t.Fatal(err)
		}
		info := readBack(t, path, "mp3")
		if got := info.Tags["COMMENT"]; !slices.Equal(got, []string{"a new comment"}) {
			t.Fatalf("COMMENT = %q, want the replacement alone", got)
		}
		for _, it := range info.CommentItems {
			if it.Description != "" || it.Language == "deu" {
				t.Errorf("the replacement inherited the old comment's qualifiers: %+v", it)
			}
		}
	})
}

// TestRepeatedExtraKeyIsMultiValued pins the extras against container.Tag's
// own rule, a multi-valued field repeating its key. A split hands the album's
// tags over this way, so setting each in turn left a piece only the last of
// an album's artists.
func TestRepeatedExtraKeyIsMultiValued(t *testing.T) {
	path := writeEncoded(t, "flac", "out.flac")
	if err := label.New().Apply(t.Context(), path,
		&meta.Info{Tags: map[string][]string{"ARTIST": {"replaced"}, "TITLE": {"kept"}}},
		[]container.Tag{{Key: "ARTIST", Value: "one"}, {Key: "GENRE", Value: "g"}, {Key: "ARTIST", Value: "two"}}); err != nil {
		t.Fatal(err)
	}
	info := readBack(t, path, "flac")
	if got := info.Tags["ARTIST"]; !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("ARTIST = %q, want [one two]", got)
	}
	if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"kept"}) {
		t.Errorf("TITLE = %q, want [kept]", got)
	}
}

// oggPage frames one Ogg page holding a single packet of under 255 bytes.
func oggPage(headerType byte, serial, seq uint32, packet []byte) []byte {
	p := []byte("OggS\x00")
	p = append(p, headerType)
	p = binary.LittleEndian.AppendUint64(p, 0)
	p = binary.LittleEndian.AppendUint32(p, serial)
	p = binary.LittleEndian.AppendUint32(p, seq)
	p = append(p, 0, 0, 0, 0, 1, byte(len(packet)))
	p = append(p, packet...)
	var crc uint32
	for _, b := range p {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(p[22:], crc)
	return p
}

// TestMultiplexedStreamIsANoteNotAWarning: an Ogg file whose audio shares its
// pages with a second logical stream (a Skeleton index, here) reads its tags
// exactly, so the shape must not spend a warning.
func TestMultiplexedStreamIsANoteNotAWarning(t *testing.T) {
	path := writeEncoded(t, "vorbis", "tagged.ogg")
	if err := label.New().Apply(t.Context(), path,
		&meta.Info{Tags: map[string][]string{"TITLE": {"A Title"}}}, nil); err != nil {
		t.Fatal(err)
	}
	ogg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A second stream that begins beside the first: its beginning-of-stream
	// page goes right behind the audio's, which is one page of 27 bytes, a
	// one-entry segment table and its packet.
	first := 27 + 1 + int(ogg[27])
	skeleton := append([]byte("fishead\x00"), make([]byte, 56)...)
	const serial = 0x5eed
	src := slices.Concat(ogg[:first],
		oggPage(0x02, serial, 0, skeleton), ogg[first:], oggPage(0x04, serial, 1, nil))

	info, err := label.New().Read(t.Context(), container.BytesSource(src), "ogg", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Tags["TITLE"]; !slices.Equal(got, []string{"A Title"}) {
		t.Fatalf("TITLE = %q off a multiplexed source, want [A Title]", got)
	}
	if !slices.ContainsFunc(info.Notes, func(n string) bool { return strings.Contains(n, "multiplexed-stream") }) {
		t.Errorf("no multiplexed-stream note; this cell covers nothing: notes %v, warnings %v", info.Notes, info.Warnings)
	}
	if len(info.Warnings) != 0 {
		t.Errorf("a readable multiplexed source warned: %v", info.Warnings)
	}
}

// TestChaptersComeBackInStartOrder: a Nero chapter list may be stored out of
// order, and the tag library returns it as stored. A demuxer's chapters come
// sorted (container.Chapterer), and the mapper's replace them, so a caller
// taking chapter n's end from chapter n+1's start needs the same order here.
func TestChaptersComeBackInStartOrder(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sine-s16.wav"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := waxflow.New().Transcode(t.Context(), container.BytesSource(raw), "wav", &out,
		waxflow.TranscodeOptions{Format: "aac"}, waxflow.WithChapters([]container.Chapter{
			{Start: 0, Title: "first"}, {Start: 20 * time.Millisecond, Title: "later"},
		})); err != nil {
		t.Fatal(err)
	}
	// Swap the two entries' start times in the chpl: each is an 8-byte start
	// in 100 ns units, a length byte and a five-letter title.
	src := out.Bytes()
	a, b := bytes.Index(src, []byte("\x05first")), bytes.Index(src, []byte("\x05later"))
	if a < 8 || b < 8 {
		t.Fatal("the fixture holds no chpl entries to swap")
	}
	var start [8]byte
	copy(start[:], src[a-8:a])
	copy(src[a-8:a], src[b-8:b])
	copy(src[b-8:b], start[:])

	info, err := label.New().Read(t.Context(), container.BytesSource(src), "m4a", meta.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Chapters) != 2 || info.Chapters[0].Title != "later" || info.Chapters[1].Title != "first" ||
		info.Chapters[0].Start != 0 || info.Chapters[1].Start != 20*time.Millisecond {
		t.Errorf("chapters = %+v, want later at 0 then first at 20ms", info.Chapters)
	}
}
