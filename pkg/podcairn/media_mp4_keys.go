package podcairn

import (
	"encoding/binary"
	"unicode/utf16"
	"unicode/utf8"
)

// QuickTime/ISO BMFF indexed metadata associates each ilst item with a
// one-based entry in keys. Inspect the complete association and the typed
// values rather than requiring iTunes' four-character names. Unknown bounded
// payload types can be retained privately, without claiming public safety.
func (p *mp4Inspector) indexedMetadata(keys, items []byte) error {
	if len(keys) < 8 || !mp4Full(keys, 0) {
		return errMediaMetadata
	}
	count := uint64(mp4U32(keys[4:]))
	if count == 0 || count > maxID3Frames || count > uint64((len(keys)-8)/9) {
		return errMediaMetadata
	}
	b := keys[8:]
	seen := make(map[string]bool, int(count))
	for range count {
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if len(b) < 8 {
			return errMediaMetadata
		}
		n := uint64(mp4U32(b))
		if n < 9 || n > uint64(len(b)) || string(b[4:8]) != "mdta" {
			return errMediaMetadata
		}
		key := string(b[8:n])
		if len(key) > 1024 || !utf8.ValidString(key) || !p.meta.text(key) || seen[key] {
			return errMediaMetadata
		}
		seen[key] = true
		b = b[n:]
	}
	if len(b) != 0 {
		return errMediaMetadata
	}
	boxes, e := p.boxes(items)
	if e != nil {
		return e
	}
	used := map[uint32]bool{}
	for _, a := range boxes {
		id := mp4U32([]byte(a.kind))
		if id == 0 || uint64(id) > count || used[id] {
			return errMediaMetadata
		}
		used[id] = true
		values, e := p.boxes(a.data)
		if e != nil {
			return e
		}
		if len(values) == 0 {
			return errMediaMetadata
		}
		for _, v := range values {
			if v.kind != "data" || len(v.data) < 8 {
				return errMediaMetadata
			}
			typ := mp4U32(v.data)
			d := v.data[8:]
			if !mp4Zero(v.data[4:8]) && !p.meta.meta.retentionOnly {
				return errMediaMetadata
			}
			switch typ {
			case 1:
				if !p.meta.notes(string(d)) {
					return errMediaMetadata
				}
			case 2:
				if len(d)%2 != 0 || len(d) > maxMediaNoteBytes*2 {
					return errMediaMetadata
				}
				u := make([]uint16, len(d)/2)
				for i := range u {
					u[i] = binary.BigEndian.Uint16(d[2*i:])
				}
				for i := 0; i < len(u); i++ {
					if utf16.IsSurrogate(rune(u[i])) {
						if u[i] < 0xd800 || u[i] > 0xdbff || i+1 >= len(u) || u[i+1] < 0xdc00 || u[i+1] > 0xdfff {
							return errMediaMetadata
						}
						i++
					}
				}
				if !p.meta.notes(string(utf16.Decode(u))) {
					return errMediaMetadata
				}
			case 13, 14:
				mime := "image/jpeg"
				if typ == 14 {
					mime = "image/png"
				}
				if e = p.meta.picture(mime, d, 0, 0); e != nil {
					return e
				}
			case 21, 22:
				if len(d) != 1 && len(d) != 2 && len(d) != 4 && len(d) != 8 {
					return errMediaMetadata
				}
			case 23:
				if len(d) != 4 {
					return errMediaMetadata
				}
			case 24:
				if len(d) != 8 {
					return errMediaMetadata
				}
			default:
				if !p.meta.meta.retentionOnly && !p.meta.ownerOpaque(v.data) {
					return errMediaMetadata
				}
			}
		}
	}
	return nil
}
