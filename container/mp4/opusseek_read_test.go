package mp4_test

import (
	"math"
	"testing"
)

// The seek fixtures are ffmpeg 8.0.1 over the same second of 48 kHz stereo as
// the Opus fixtures in opuslead_test.go, s.wav:
//
//	ffmpeg -i s.wav -c:a libopus -b:a 64k ffmpeg-opus.mp4
//	ffmpeg -i s.wav -c:a libopus -b:a 64k -movflags frag_keyframe+empty_moov \
//	    -frag_duration 100000 ffmpeg-opus-frag.mp4
//
// and ffmpeg-hls-opus.m4s, whose quarter-second fragments each carry a sidx.

// TestOpusSeekDecodesThePlainRead: a read from a seek anywhere in an Opus
// movie, progressive or fragmented, delivers what the plain read does from the
// target on, to within what a decoder started 80 ms early reconverges to.
// Matroska lands the same 80 ms early, and with clusters as fine as these
// fragments it delivers within 0.0035 of its plain read on this source. The
// fragmented files here come to 0.0041, and the progressive one, which can
// land on any packet, to 0.016 for a landing on its second. The landing used
// to be the target's own packet or fragment, cold, and the read differed by
// up to 0.09.
func TestOpusSeekDecodesThePlainRead(t *testing.T) {
	const tolerance = 0.02
	for _, name := range []string{"ffmpeg-opus.mp4", "ffmpeg-opus-frag.mp4", "ffmpeg-hls-opus.m4s"} {
		t.Run(name, func(t *testing.T) {
			raw := readFixture(t, name)
			plain, f := pcmOf(t, raw, false, 0)
			ch := f.Channels
			for from := int64(500); from < int64(len(plain)/ch); from += 1100 {
				got, _ := pcmOf(t, raw, false, from)
				want := plain[int(from)*ch:]
				if len(got) != len(want) {
					t.Fatalf("a read from %d delivered %d samples, want %d", from, len(got)/ch, len(want)/ch)
				}
				var worst float64
				for i := range got {
					worst = math.Max(worst, math.Abs(float64(got[i]-want[i])))
				}
				if worst > tolerance {
					t.Errorf("a read from %d is %.3g from the plain read, want at most %g", from, worst, tolerance)
				}
			}
		})
	}
}
