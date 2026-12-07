package ogg

import (
	"bytes"
	"encoding/binary"
)

// FindStart returns the offset of the first page in window that begins a
// logical stream of a codec this package names and whose checksum holds. The
// checksum is what makes a page behind stray bytes certain where the capture
// pattern alone is four letters, and the codec what makes it a stream's start
// rather than a page some other format carries.
func FindStart(window []byte) (int, bool) {
	for i := 0; ; i++ {
		j := bytes.Index(window[i:], []byte("OggS"))
		if j < 0 {
			return 0, false
		}
		if i += j; Opens(window[i:]) {
			return i, true
		}
	}
}

// Opens reports whether b opens with a stream FindStart takes: one page, its
// checksum the only one taken, and that only of a first page of a named codec.
func Opens(b []byte) bool {
	size, ok := pageLen(b)
	if !ok || b[5]&flagBOS == 0 {
		return false
	}
	if _, name := sniffMapping(b[headerLen+int(b[26]) : size]); name == "unknown" {
		return false
	}
	return checksums(b[:size])
}

// StartBehind returns where the first stream start behind the first byte of
// window lies (FindStart), for a window whose first bytes do not open as a
// stream: a broken copy of a stream's first page ahead of it, or bytes shaped
// as a page header whose lacing runs on past where the stream starts. ok is
// false where the page window opens with is its stream's own first page
// rather than such bytes: the first page behind it whose checksum holds
// continues that page's stream, from where that page ends.
func StartBehind(window []byte) (int, bool) {
	if len(window) < 2 {
		return 0, false
	}
	at, ok := FindStart(window[1:])
	if !ok {
		return 0, false
	}
	at++
	if len(window) >= headerLen && window[5]&flagBOS != 0 {
		serial := binary.LittleEndian.Uint32(window[14:])
		end := headerLen + int(window[26])
		if len(window) >= end {
			for _, lace := range window[headerLen:end] {
				end += int(lace)
			}
		}
		for i := 1; i < at; i++ {
			j := bytes.Index(window[i:at], []byte("OggS"))
			if j < 0 {
				break
			}
			i += j
			if _, ok := wholePage(window[i:]); ok {
				if window[i+5]&flagBOS == 0 && binary.LittleEndian.Uint32(window[i+14:]) == serial && i >= end {
					return 0, false
				}
				break
			}
		}
	}
	return at, true
}

// wholePage reports whether b opens with a whole page of stream structure
// version 0 whose checksum holds, and its length.
func wholePage(b []byte) (int, bool) {
	size, ok := pageLen(b)
	if !ok {
		return 0, false
	}
	return size, checksums(b[:size])
}

// pageLen reports whether b holds the whole page of stream structure version
// 0 it opens with, its checksum unread, and its length.
func pageLen(b []byte) (int, bool) {
	if len(b) < headerLen || string(b[:4]) != "OggS" || b[4] != 0 {
		return 0, false
	}
	size := headerLen + int(b[26])
	if len(b) < size {
		return 0, false
	}
	for _, lace := range b[headerLen:size] {
		size += int(lace)
	}
	if len(b) < size {
		return 0, false
	}
	return size, true
}

// checksums reports whether the page p's checksum holds, taken with its own
// field read as zero.
func checksums(p []byte) bool {
	crc := crc32(0, p[:22])
	crc = crc32(crc, []byte{0, 0, 0, 0})
	return crc32(crc, p[26:]) == binary.LittleEndian.Uint32(p[22:])
}

// Ends reports whether window, from a stream's first page on, holds a page
// of that stream flagged as its last whose checksum holds: the stream ends
// inside window. The pages checked take no more bytes than window holds.
func Ends(window []byte) bool {
	if len(window) < headerLen {
		return false
	}
	serial := binary.LittleEndian.Uint32(window[14:])
	spent := 0
	for i := 0; ; i++ {
		j := bytes.Index(window[i:], []byte("OggS"))
		if j < 0 {
			return false
		}
		i += j
		h := window[i:]
		if len(h) < headerLen || h[5]&flagEOS == 0 || binary.LittleEndian.Uint32(h[14:]) != serial {
			continue
		}
		size, ok := wholePage(h)
		if spent += size; spent > len(window) {
			return false
		}
		if ok {
			return true
		}
	}
}
