package mp4

import "bytes"

// dataElsewhere reports whether the track whose minf body is minf and stbl
// body is stbl keeps its samples in another file, as the tag library reads
// it: every entry of the stsd names a data reference (dref entry) that is a
// whole reference to another file. A dinf, dref or stsd that is missing or
// cannot be read says this file, as does a description naming an entry the
// dref lacks.
func dataElsewhere(minf, stbl []byte) bool {
	self, ok := dataRefs(firstChild(minf, "dinf"))
	if !ok {
		return false
	}
	external := false
	for _, s := range self {
		external = external || !s
	}
	_, _, rest, ok := fullBox(firstChild(stbl, "stsd"))
	if !external || !ok || len(rest) < 4 || be32(rest) == 0 {
		return false
	}
	n, entries := be32(rest), rest[4:]
	for range n {
		if len(entries) < 16 {
			return false
		}
		size, ref := int64(be32(entries)), int(be16(entries[14:]))
		if size < 16 || size > int64(len(entries)) || ref == 0 || ref > len(self) || self[ref-1] {
			return false
		}
		entries = entries[size:]
	}
	return true
}

// dataRefs reads the dref of a dinf's body: for each entry, whether it is
// this file, as every entry but a whole reference to another file is. ok is
// false for a dinf with no dref, or one whose entries are not the ones it
// declares.
func dataRefs(dinf []byte) (self []bool, ok bool) {
	for len(dinf) >= 8 && string(dinf[4:8]) != "dref" {
		size := int64(be32(dinf))
		if size < 8 || size > int64(len(dinf)) {
			return nil, false
		}
		dinf = dinf[size:]
	}
	if len(dinf) < 16 {
		return nil, false
	}
	size := int64(be32(dinf))
	if size < 16 || size > int64(len(dinf)) {
		return nil, false
	}
	n, entries := int64(be32(dinf[12:])), dinf[16:size]
	if n == 0 || n > int64(len(entries))/12 {
		return nil, false
	}
	for range n {
		if len(entries) < 12 {
			return nil, false
		}
		size := int64(be32(entries))
		if size < 12 || size > int64(len(entries)) {
			return nil, false
		}
		self = append(self, !refersElsewhere(string(entries[4:8]), entries[11], entries[12:size]))
		entries = entries[size:]
	}
	if len(entries) > 0 {
		return nil, false
	}
	return self, true
}

// refersElsewhere reports whether a dref entry of a kind, flags and data is a
// whole reference to another file: a url or urn without the self-contained
// flag whose strings, the first not empty, each end inside the entry, or an
// alis without the flag that holds its alias.
func refersElsewhere(kind string, flags byte, data []byte) bool {
	if flags&1 != 0 {
		return false
	}
	switch kind {
	case "url ", "urn ":
		return bytes.IndexByte(data, 0) > 0 && data[len(data)-1] == 0
	case "alis":
		return len(data) > 0
	}
	return false
}
