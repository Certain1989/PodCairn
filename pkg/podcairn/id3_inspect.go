package podcairn

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"unicode/utf16"
	"unicode/utf8"
)

// The library's writer handles the canonical text fields. Inspect upstream
// frame envelopes ourselves before passing any metadata to a writer: versions
// have different size encodings and unsynchronisation semantics.
const maxID3Frames = 4096

type inspectedID3Frame struct {
	id      string
	data    []byte
	version byte
	opaque  bool // ignored grouping identity is not a public-text proof
}

type id3Inspector struct{ frames int }

func undoID3Unsync(data []byte) ([]byte, error) {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		out = append(out, data[i])
		if data[i] != 0xff || i+1 >= len(data) {
			continue
		}
		if data[i+1] == 0 {
			if i+2 < len(data) && data[i+2] != 0 && data[i+2] < 0xe0 {
				return nil, errMediaHeld
			}
			i++
		} else if data[i+1] >= 0xe0 {
			return nil, errMediaHeld
		}
	}
	return out, nil
}

func inspectMP3Tag(f *os.File, size int64) (start, end int64, frames []inspectedID3Frame, err error) {
	var h [10]byte
	if size < 10 || size > maxEpisodeBytes {
		return 0, 0, nil, errMediaHeld
	}
	if _, e := f.ReadAt(h[:], 0); e != nil {
		return 0, 0, nil, errMediaHeld
	}
	if string(h[:3]) == "ID3" {
		ver, flags := h[3], h[5]
		if h[4] != 0 || ver < 2 || ver > 4 || ver == 2 && flags&0x7f != 0 || ver == 3 && flags&0x3f != 0 || ver == 4 && flags&0x2f != 0 {
			return 0, 0, nil, errMediaHeld
		}
		n, ok := syncSafe(h[6:])
		if !ok || n > maxTagBytes || n+10 >= size {
			return 0, 0, nil, errMediaHeld
		}
		data := make([]byte, n)
		if _, e := f.ReadAt(data, 10); e != nil {
			return 0, 0, nil, errMediaHeld
		}
		start = n + 10
		if ver == 4 && flags&0x10 != 0 {
			var footer [10]byte
			if start+10 >= size {
				return 0, 0, nil, errMediaHeld
			}
			if _, e := f.ReadAt(footer[:], start); e != nil || string(footer[:3]) != "3DI" || !bytes.Equal(footer[3:], h[3:]) {
				return 0, 0, nil, errMediaHeld
			}
			start += 10
		}
		if ver < 4 && flags&0x80 != 0 {
			data, err = undoID3Unsync(data)
			if err != nil {
				return 0, 0, nil, err
			}
		}
		if ver >= 3 && flags&0x40 != 0 {
			data, err = inspectID3Extended(data, ver)
			if err != nil {
				return 0, 0, nil, err
			}
		}
		inspector := id3Inspector{}
		frames, err = inspector.parse(data, ver, ver == 4 && flags&0x80 != 0, true)
		if err != nil {
			return 0, 0, nil, err
		}
	}
	end = size
	if size-start >= 128 {
		var marker [3]byte
		if _, e := f.ReadAt(marker[:], size-128); e != nil {
			return 0, 0, nil, errMediaHeld
		}
		if string(marker[:]) == "TAG" {
			end -= 128
		}
	}
	if end <= start {
		return 0, 0, nil, errMediaHeld
	}
	return start, end, frames, nil
}

func inspectID3Extended(data []byte, version byte) ([]byte, error) {
	if len(data) < 6 {
		return nil, errMediaHeld
	}
	if version == 3 {
		n := int64(binary.BigEndian.Uint32(data[:4]))
		if (n != 6 && n != 10) || n+4 > int64(len(data)) {
			return nil, errMediaHeld
		}
		flags := binary.BigEndian.Uint16(data[4:6])
		if flags != 0 && flags != 0x8000 || (flags == 0x8000) != (n == 10) {
			return nil, errMediaHeld
		}
		padding := int64(binary.BigEndian.Uint32(data[6:10]))
		rest := data[4+n:]
		if padding > int64(len(rest)) || len(bytes.Trim(rest[int64(len(rest))-padding:], "\x00")) != 0 {
			return nil, errMediaHeld
		}
		rest = rest[:int64(len(rest))-padding]
		if n == 10 && crc32.ChecksumIEEE(rest) != binary.BigEndian.Uint32(data[10:14]) {
			return nil, errMediaHeld
		}
		return rest, nil
	}
	n, ok := syncSafe(data[:4])
	if !ok || n < 6 || n > int64(len(data)) || data[4] != 1 || data[5]&0x8f != 0 {
		return nil, errMediaHeld
	}
	flags := data[5]
	fields := data[6:n]
	rest := data[n:]
	// Update tags require interpreting prior tags. This implementation admits
	// a single authoritative leading tag, not a chain of incremental updates.
	if flags&0x40 != 0 {
		return nil, errMediaHeld
	}
	if flags&0x20 != 0 {
		if len(fields) < 6 || fields[0] != 5 {
			return nil, errMediaHeld
		}
		var crc uint64
		for _, b := range fields[1:6] {
			if b&0x80 != 0 {
				return nil, errMediaHeld
			}
			crc = crc<<7 | uint64(b)
		}
		if crc != uint64(crc32.ChecksumIEEE(rest)) {
			return nil, errMediaHeld
		}
		fields = fields[6:]
	}
	// Restrictions describe the old tag; the independently bounded canonical
	// output does not carry the extended header or those restrictions.
	if flags&0x10 != 0 {
		if len(fields) < 2 || fields[0] != 1 {
			return nil, errMediaHeld
		}
		fields = fields[2:]
	}
	if len(fields) != 0 {
		return nil, errMediaHeld
	}
	return rest, nil
}

func (p *id3Inspector) parse(data []byte, version byte, unsync, padding bool) ([]inspectedID3Frame, error) {
	var frames []inspectedID3Frame
	hlen, idlen := 10, 4
	if version == 2 {
		hlen, idlen = 6, 3
	}
	for len(data) > 0 {
		if data[0] == 0 {
			if !padding || len(bytes.Trim(data, "\x00")) != 0 {
				return nil, errMediaHeld
			}
			break
		}
		p.frames++
		if p.frames > maxID3Frames || len(data) < hlen {
			return nil, errMediaHeld
		}
		id := string(data[:idlen])
		for _, c := range id {
			if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
				return nil, errMediaHeld
			}
		}
		var n int64
		var ok bool
		switch version {
		case 2:
			n = int64(data[3])<<16 | int64(data[4])<<8 | int64(data[5])
		case 3:
			n = int64(binary.BigEndian.Uint32(data[4:8]))
		case 4:
			n, ok = syncSafe(data[4:8])
			if !ok {
				return nil, errMediaHeld
			}
		}
		if n <= 0 || n > int64(len(data)-hlen) {
			return nil, errMediaHeld
		}
		body := data[hlen : int64(hlen)+n]
		opaque := false
		if version == 3 {
			if data[8]&0x1f != 0 || data[9]&0xdf != 0 {
				return nil, errMediaHeld
			} // no compression/encryption/unknown flags
			if data[9]&0x20 != 0 {
				if len(body) < 2 || id == "CHAP" || id == "CTOC" || id == "APIC" {
					return nil, errMediaHeld
				}
				opaque = true
				body = body[1:]
			}
		} else if version == 4 {
			if data[8]&0x8f != 0 || data[9]&0xbc != 0 {
				return nil, errMediaHeld
			} // no compression/encryption/unknown flags
			if unsync || data[9]&2 != 0 {
				var e error
				body, e = undoID3Unsync(body)
				if e != nil {
					return nil, e
				}
			}
			if data[9]&0x40 != 0 {
				if len(body) < 2 || id == "CHAP" || id == "CTOC" || id == "APIC" {
					return nil, errMediaHeld
				}
				opaque = true
				body = body[1:]
			}
			if data[9]&1 != 0 {
				if len(body) < 5 {
					return nil, errMediaHeld
				}
				length, ok := syncSafe(body[:4])
				if !ok || length != int64(len(body)-4) {
					return nil, errMediaHeld
				}
				body = body[4:]
			}
		}
		if len(body) == 0 {
			return nil, errMediaHeld
		}
		frames = append(frames, inspectedID3Frame{id: id, data: body, version: version, opaque: opaque})
		data = data[int64(hlen)+n:]
	}
	return frames, nil
}

// Decode one terminated encoded string, or a whole text field when terminal
// is false. Do not let malformed UTF-16, invalid UTF-8 or embedded NULs hide
// credential fragments or corrupt preserved chapter titles.
func id3String(enc byte, data []byte, terminal bool) (string, []byte, error) {
	if len(data) > maxTagBytes {
		return "", nil, errMediaHeld
	}
	var text []byte
	var rest []byte
	width := 1
	if enc == 1 || enc == 2 {
		width = 2
	}
	if terminal {
		at := -1
		for i := 0; i+width <= len(data); i += width {
			if data[i] == 0 && (width == 1 || data[i+1] == 0) {
				at = i
				break
			}
		}
		if at < 0 {
			return "", nil, errMediaHeld
		}
		text, rest = data[:at], data[at+width:]
	} else {
		text = data
		for len(text) >= width && text[len(text)-1] == 0 && (width == 1 || text[len(text)-2] == 0) {
			text = text[:len(text)-width]
		}
	}
	if len(text) > 64<<10 {
		return "", nil, errMediaHeld
	}
	var s string
	switch enc {
	case 0:
		r := make([]rune, len(text))
		for i, b := range text {
			r[i] = rune(b)
		}
		s = string(r)
	case 3:
		if !utf8.Valid(text) {
			return "", nil, errMediaHeld
		}
		s = string(text)
	case 1, 2:
		var order binary.ByteOrder = binary.BigEndian
		if enc == 1 && len(text) > 0 {
			if len(text) < 2 {
				return "", nil, errMediaHeld
			}
			switch binary.BigEndian.Uint16(text) {
			case 0xfeff:
			case 0xfffe:
				order = binary.LittleEndian
			default:
				return "", nil, errMediaHeld
			}
			text = text[2:]
		}
		if len(text)%2 != 0 {
			return "", nil, errMediaHeld
		}
		r := make([]uint16, len(text)/2)
		for i := range r {
			r[i] = order.Uint16(text[2*i:])
		}
		for i := 0; i < len(r); i++ {
			if r[i] >= 0xd800 && r[i] <= 0xdbff {
				if i+1 == len(r) || r[i+1] < 0xdc00 || r[i+1] > 0xdfff {
					return "", nil, errMediaHeld
				}
				i++
			} else if r[i] >= 0xdc00 && r[i] <= 0xdfff {
				return "", nil, errMediaHeld
			}
		}
		s = string(utf16.Decode(r))
	default:
		return "", nil, errMediaHeld
	}
	if bytes.IndexByte([]byte(s), 0) >= 0 {
		return "", nil, errMediaHeld
	}
	return s, rest, nil
}

func mp3AudioRange(f *os.File, size int64) (int64, int64, error) {
	start, end, _, e := inspectMP3Tag(f, size)
	return start, end, e
}
