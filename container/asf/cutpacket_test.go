package asf_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/asf"
	"github.com/colespringer/waxflow/format"
)

// An interrupted download ends inside a data packet. Each payload whose bytes
// are all in the file is played, as ffmpeg and Windows play them, and a
// payload the cut runs through is not: a partial payload decodes to wrong
// audio.

// cutFixtures are real files of every payload layout: ffmpeg's several
// payloads to a packet, written to a file and to a pipe, objects fragmented
// across packets, and Windows' one payload to a packet with padding behind
// it, for WMA v2, Pro, Lossless and Voice.
var cutFixtures = []string{
	"sine-wmav2.wma", "pipe-wmav2-stereo.wma", "frag.wma", windowsFixture,
	"pro-s16.wma", "lossless-s16.wma", "voice-mono.wma",
}

// objectEnds walks raw's data packets with a parser of its own and returns,
// for each media object in order, the file offset just past its last byte.
func objectEnds(t *testing.T, raw []byte) []int {
	t.Helper()
	start, plen, _ := packetGeometry(t, raw)
	vlen := func(b []byte, p *int, typ byte) int {
		n := [4]int{0, 1, 2, 4}[typ]
		v := 0
		for i := n - 1; i >= 0; i-- {
			v = v<<8 | int(b[*p+i])
		}
		*p += n
		return v
	}
	var ends []int
	for off := int(start); off+int(plen) <= len(raw); off += int(plen) {
		b := raw[off : off+int(plen)]
		p := 0
		if b[0]&0x80 != 0 {
			p = 1 + int(b[0]&0x0f)
		}
		lf, pf := b[p], b[p+1]
		p += 2
		vlen(b, &p, lf>>5&3)
		vlen(b, &p, lf>>1&3)
		pad := vlen(b, &p, lf>>3&3)
		p += 6
		n, lt := 1, byte(0)
		if lf&1 != 0 {
			n, lt = int(b[p]&0x3f), b[p]>>6
			p++
		}
		end := len(b) - pad
		for range n {
			p++ // stream number
			vlen(b, &p, pf>>4&3)
			objOff := vlen(b, &p, pf>>2&3)
			rep := vlen(b, &p, pf&3)
			size := int(le.Uint32(b[p:]))
			p += rep
			k := end - p
			if lf&1 != 0 {
				k = vlen(b, &p, lt)
			}
			p += k
			if objOff+k == size {
				ends = append(ends, off+p)
			}
		}
	}
	return ends
}

// objectsOf reads every object a tolerant open of raw delivers.
func objectsOf(t *testing.T, raw []byte) []container.Packet {
	t.Helper()
	d := open(t, raw)
	var out []container.Packet
	for {
		var pkt container.Packet
		err := d.ReadPacket(&pkt)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		pkt.Data = bytes.Clone(pkt.Data)
		out = append(out, pkt)
	}
}

// TestACutPacketKeepsItsWholePayloads cuts each fixture at points across its
// last two packets: the read delivers exactly the objects whose bytes are
// all before the cut, each as the whole file delivers it.
func TestACutPacketKeepsItsWholePayloads(t *testing.T) {
	for _, name := range cutFixtures {
		t.Run(name, func(t *testing.T) {
			raw := readFixture(t, name)
			full := objectsOf(t, raw)
			ends := objectEnds(t, raw)
			if len(ends) != len(full) {
				t.Fatalf("the test's walk finds %d objects, the demuxer %d", len(ends), len(full))
			}
			start, plen, _ := packetGeometry(t, raw)
			packets := (int64(len(raw)) - start) / plen
			for pk := max(0, packets-2); pk < packets; pk++ {
				at := start + pk*plen
				for _, cut := range []int64{at + 1, at + plen/7, at + plen/3, at + plen/2, at + 3*plen/4, at + plen - 1} {
					want := 0
					for _, e := range ends {
						if int64(e) <= cut {
							want++
						}
					}
					got := objectsOf(t, raw[:cut])
					if len(got) != want {
						t.Errorf("cut at %d (packet %d + %d): %d objects, want the %d whose bytes are all present",
							cut, pk, cut-at, len(got), want)
						continue
					}
					for j := range got {
						if got[j].PTS != full[j].PTS || !bytes.Equal(got[j].Data, full[j].Data) {
							t.Errorf("cut at %d: object %d is not the whole file's", cut, j)
							break
						}
					}
				}
			}
		})
	}
}

// decodeAllOf is what a tolerant read of raw delivers from a seek to at, and
// where the seek landed.
func decodeAllOf(t *testing.T, raw []byte, at int64) ([][]float32, int64) {
	t.Helper()
	med, err := format.Open(container.BytesSource(raw), "wma", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	landed := int64(0)
	if at > 0 {
		if landed, err = med.SeekSample(context.Background(), at); err != nil {
			t.Fatal(err)
		}
	}
	f := med.Info().Default().Fmt
	buf := audio.Get(f, audio.StandardChunk)
	defer audio.Put(buf)
	out := make([][]float32, f.Channels)
	for {
		err := med.ReadChunk(buf)
		for c := range out {
			if buf.F == nil {
				for _, v := range buf.ChanI(c)[:buf.N] {
					out[c] = append(out[c], float32(v))
				}
				continue
			}
			out[c] = append(out[c], buf.ChanF(c)[:buf.N]...)
		}
		if errors.Is(err, io.EOF) {
			return out, landed
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestACutInThePaddingPlaysTheWholeFile: Windows' Lossless and Voice files
// put one payload in a packet and pad behind it, so a cut in the last
// packet's padding loses no audio. It decoded the whole file less the last
// packet, and ended in an error.
func TestACutInThePaddingPlaysTheWholeFile(t *testing.T) {
	for _, name := range []string{"lossless-s16.wma", "voice-mono.wma"} {
		t.Run(name, func(t *testing.T) {
			raw := readFixture(t, name)
			start, plen, _ := packetGeometry(t, raw)
			end := start + (int64(len(raw))-start)/plen*plen
			want, _ := decodeAllOf(t, raw, 0)
			got, _ := decodeAllOf(t, raw[:end-1], 0)
			for c := range want {
				if len(got[c]) != len(want[c]) || !equalF(got[c], want[c]) {
					t.Fatalf("channel %d: %d samples, the whole file %d, or other samples", c, len(got[c]), len(want[c]))
				}
			}
		})
	}
}

func equalF(a, b []float32) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestACutPacketCountsAsItPlays: the WMA v1/v2 frame count walks the cut
// packet as a read does, so the length a walk settles is what a decode
// delivers, and a seek into the cut packet lands on the same audio.
func TestACutPacketCountsAsItPlays(t *testing.T) {
	for _, name := range []string{"sine-wmav2.wma", "pipe-wmav2-mono.wma"} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			raw := readFixture(t, name)
			start, plen, _ := packetGeometry(t, raw)
			packets := (int64(len(raw)) - start) / plen
			cut := raw[:start+(packets-1)*plen+plen/2]
			lin, _ := decodeAllOf(t, cut, 0)
			n := int64(len(lin[0]))
			if n <= decodedLength(t, raw[:start+(packets-1)*plen]) {
				t.Fatalf("the cut packet's whole payloads added nothing: %d samples", n)
			}
			d, err := asf.NewDemuxer(container.BytesSource(cut), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Walk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tr := d.Tracks()[0]; !tr.SamplesExact || tr.Samples != n {
				t.Errorf("the walk settled %d (exact %v), a decode delivers %d", tr.Samples, tr.SamplesExact, n)
			}
			at := n - 300
			got, landed := decodeAllOf(t, cut, at)
			if landed != at || int64(len(got[0])) != n-at {
				t.Fatalf("a seek to %d landed at %d and read %d samples, want %d", at, landed, len(got[0]), n-at)
			}
			for c := range got {
				if !equalF(got[c], lin[c][at:]) {
					t.Errorf("channel %d: a seek into the cut packet reads other audio than a linear decode", c)
				}
			}
		})
	}
}
