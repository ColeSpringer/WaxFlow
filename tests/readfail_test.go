package waxflow_test

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	"github.com/colespringer/waxflow/internal/testutil"
	"github.com/colespringer/waxflow/waxerr"
)

// TestAFailedReadSaysTheSourceIsUnreadable: a network mount fails a read now
// and then. Whichever read of a file it is, the open, seek, walk or read that
// made it says that the source is unreadable, not that the file is at fault, or
// the file comes out as it does with every read served, tags and chapters too.
func TestAFailedReadSaysTheSourceIsUnreadable(t *testing.T) {
	type file struct {
		name, hint string
		raw        []byte
	}
	var files []file
	fixture := func(path ...string) {
		raw, err := os.ReadFile(repoPath(path...))
		if err != nil {
			t.Fatal(err)
		}
		name := path[len(path)-1]
		files = append(files, file{name, filepath.Ext(name)[1:], raw})
	}
	// What their first frames say settles these at the open.
	fixture("container", "mka", "testdata", "ffmpeg-he-v1.mka")
	fixture("container", "mka", "testdata", "mkvmerge-he-v2.mka")
	fixture("container", "mp4", "testdata", "he2-hls.m4s")
	fixture("container", "mp4", "testdata", "he2.aac")
	fixture("container", "mp4", "testdata", "gst-opus-frag.mp4")
	for _, c := range measureSweep {
		fixture(c.path...)
	}
	// One of each kind this engine writes, with all it can say of itself.
	wav := loopedWAV(t, 3)
	for _, o := range []waxflow.TranscodeOptions{
		{Format: "wav"}, {Format: "aiff"}, {Format: "flac"}, {Format: "flac", Container: "ogg"}, {Format: "flac", Container: "mka"},
		{Format: "mp3"}, {Format: "alac"}, {Format: "alac", Container: "progressive"}, {Format: "aac"}, {Format: "aac", Container: "progressive"},
		{Format: "aac", Container: "mka"}, {Format: "opus"}, {Format: "opus", Container: "mka"}, {Format: "vorbis"},
		{Format: "vorbis", Container: "webm"}, {Format: "wavpack"}, {Format: "ape"},
	} {
		out := &testutil.MemWriteSeeker{}
		if _, err := waxflow.New().Transcode(t.Context(), container.BytesSource(wav), "wav", out, o,
			waxflow.WithTags([]container.Tag{{Key: "TITLE", Value: "A Title"}, {Key: "ALBUM", Value: "An Album"}, {Key: "TRACKNUMBER", Value: "3"}}),
			waxflow.WithChapters([]container.Chapter{{End: time.Second, Title: "One"}, {Start: time.Second, End: 2 * time.Second, Title: "Two"}}),
			waxflow.WithArt(&container.Picture{MIME: "image/png", Data: []byte("\x89PNG\r\n\x1a\n not a picture")})); err != nil {
			t.Fatalf("%+v: %v", o, err)
		}
		files = append(files, file{strings.TrimSpace("our " + o.Format + " " + o.Container), cmp.Or(map[string]string{"progressive": "m4a"}[o.Container], o.Container, o.Format), out.Buf})
	}
	for _, f := range files {
		t.Run(f.name, func(t *testing.T) {
			// pass opens, seeks, walks and reads, and tells what came out, or
			// the call that failed.
			pass := func(src container.Source) (out, call string, err error) {
				med, err := format.Open(src, f.hint, nil)
				if err != nil {
					return "", "open", err
				}
				defer med.Close()
				tr := med.Info().Default()
				landed, err := med.SeekSample(t.Context(), max(tr.Samples, 0)*3/4)
				if err != nil {
					return "", "seek", err
				}
				if err := format.WalkMedia(t.Context(), med); err != nil {
					return "", "walk", err
				}
				buf := audio.Get(tr.Fmt, audio.StandardChunk)
				defer audio.Put(buf)
				n := 0
				for {
					if err := med.ReadChunk(buf); err == io.EOF {
						break
					} else if err != nil {
						return "", "read", err
					}
					n += buf.N
				}
				info := med.Info()
				return fmt.Sprintf("%s %v of %d samples, a landing at %d, %d read, %d settled, %d findings of damage, chapters %v, tags %v",
					tr.Codec, tr.Fmt, tr.Samples, landed, n, info.Default().Samples, info.Damage, info.Chapters, info.Tags), "", nil
			}
			want, _, err := pass(container.BytesSource(f.raw))
			if err != nil {
				t.Fatal(err)
			}
			for n := 0; ; n++ {
				src := &testutil.FailingRead{Source: container.BytesSource(f.raw), N: n}
				out, call, err := pass(src)
				switch {
				case err != nil && waxerr.CodeOf(err) != waxerr.CodeSourceUnreadable:
					t.Errorf("read %d failing, the %s said %v (%s), want source-unreadable", n, call, err, waxerr.CodeOf(err))
				case err == nil && out != want:
					t.Errorf("read %d failing went unsaid: %s\nwant %s", n, out, want)
				}
				if !src.Failed {
					break
				}
			}
		})
	}
}
