package podcairn

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"io"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// A narrow, fully covered TIFF IFD profile. Unknown EXIF is retained only in
// protected originals; known ordinary image labels and orientation do not
// require losing the image or changing the enclosing audio file.
func (p *passthroughMetadata) imageEXIF(b []byte) bool {
	if len(b) < 14 || len(b) > 1<<20 {
		return false
	}
	var order binary.ByteOrder
	switch string(b[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return false
	}
	if order.Uint16(b[2:]) != 42 {
		return false
	}
	used := make([]bool, len(b))
	mark := func(at, n int) bool {
		if at < 0 || n < 0 || at > len(b)-n {
			return false
		}
		for i := at; i < at+n; i++ {
			if used[i] {
				return false
			}
			used[i] = true
		}
		return true
	}
	mark(0, 8)
	// Walk one IFD. The primary IFD may point once to an Exif sub-IFD that
	// holds only numeric colour-space and pixel-dimension fields, as image
	// services commonly write; any other Exif field remains unqualified.
	exifIFD := -1
	walk := func(at int, sub bool) bool {
		if at < 8 || at > len(b)-6 {
			return false
		}
		n := int(order.Uint16(b[at:]))
		if n > 64 || !mark(at, 2+n*12+4) {
			return false
		}
		if order.Uint32(b[at+2+n*12:]) != 0 {
			return false
		}
		seen := map[uint16]bool{}
		for i := 0; i < n; i++ {
			v := b[at+2+i*12 : at+14+i*12]
			tag, typ, c := order.Uint16(v), order.Uint16(v[2:]), uint64(order.Uint32(v[4:]))
			if seen[tag] || c == 0 || c > 4096 {
				return false
			}
			seen[tag] = true
			var width uint64
			switch typ {
			case 2:
				width = 1
			case 3:
				width = 2
			case 4:
				width = 4
			case 5:
				width = 8
			default:
				return false
			}
			size := int(c * width)
			var d []byte
			if size <= 4 {
				d = v[8 : 8+size]
				if !mp4Zero(v[8+size:]) {
					return false
				}
			} else {
				offset := int(order.Uint32(v[8:]))
				if offset < 8 || !mark(offset, size) {
					return false
				}
				d = b[offset : offset+size]
			}
			if sub {
				switch tag {
				case 0xa001: // colour space: sRGB or uncalibrated
					if typ != 3 || c != 1 || order.Uint16(d) != 1 && order.Uint16(d) != 0xffff {
						return false
					}
				case 0xa002, 0xa003: // pixel dimensions
					if c != 1 || (typ != 3 && typ != 4) {
						return false
					}
				default:
					return false
				}
				continue
			}
			switch tag {
			case 0x010e, 0x010f, 0x0110, 0x0131, 0x0132, 0x013b, 0x8298: // description, make, model, software, date, artist, copyright
				if typ != 2 || d[len(d)-1] != 0 || bytes.IndexByte(d[:len(d)-1], 0) >= 0 || !p.imageText(string(d[:len(d)-1])) {
					return false
				}
			case 0x0112:
				if typ != 3 || c != 1 || order.Uint16(d) < 1 || order.Uint16(d) > 8 {
					return false
				}
			case 0x011a, 0x011b:
				if typ != 5 || c != 1 || order.Uint32(d[4:]) == 0 {
					return false
				}
			case 0x0128:
				if typ != 3 || c != 1 || order.Uint16(d) < 1 || order.Uint16(d) > 3 {
					return false
				}
			case 0x0100, 0x0101:
				if c != 1 || (typ != 3 && typ != 4) {
					return false
				}
			case 0x8769:
				if typ != 4 || c != 1 {
					return false
				}
				exifIFD = int(order.Uint32(d))
			default:
				return false
			}
		}
		return true
	}
	if !walk(int(order.Uint32(b[4:])), false) || exifIFD >= 0 && !walk(exifIFD, true) {
		return false
	}
	for i, v := range b {
		if !used[i] && v != 0 {
			return false
		}
	}
	return true
}

// Bounded colour profiles. Numeric matrix/TRC data and fully inspected
// profile descriptions are meaningful image data, not opaque APP payloads.
func (p *passthroughMetadata) imageICC(b []byte) bool {
	if len(b) < 132 || len(b) > 2<<20 || int(mp4U32(b)) != len(b) || string(b[36:40]) != "acsp" || !mp4Zero(b[100:128]) {
		return false
	}
	if string(b[12:16]) != "mntr" && string(b[12:16]) != "scnr" {
		return false
	}
	if string(b[16:20]) != "RGB " || string(b[20:24]) != "XYZ " {
		return false
	}
	// Manufacturer/model/creator are short registered identifiers; qualify
	// them just like other publisher text rather than trusting their contents.
	for _, s := range [][]byte{b[4:8], b[40:44], b[48:52], b[52:56], b[80:84]} {
		if !p.text(string(bytes.Trim(s, "\x00"))) {
			return false
		}
	}
	if !mp4Zero(b[56:64]) || mp4U32(b[64:68]) > 3 {
		return false
	}
	n := int(mp4U32(b[128:]))
	if n < 1 || n > 128 || n > (len(b)-132)/12 {
		return false
	}
	head := 132 + n*12
	used := make([]bool, len(b))
	for i := 0; i < head; i++ {
		used[i] = true
	}
	seen := map[string]bool{}
	spans := map[[2]int]bool{}
	for i := 0; i < n; i++ {
		e := b[132+i*12 : 144+i*12]
		tag := string(e[:4])
		at, size := int(mp4U32(e[4:])), int(mp4U32(e[8:]))
		if seen[tag] || at < head || at%4 != 0 || size < 8 || at > len(b)-size {
			return false
		}
		seen[tag] = true
		key := [2]int{at, size}
		if !spans[key] {
			for j := at; j < at+size; j++ {
				if used[j] {
					return false
				}
				used[j] = true
			}
			spans[key] = true
		}
		d := b[at : at+size]
		if !mp4Zero(d[4:8]) {
			return false
		}
		kind := string(d[:4])
		v := d[8:]
		switch tag {
		case "rXYZ", "gXYZ", "bXYZ", "wtpt", "bkpt":
			if kind != "XYZ " || len(v) != 12 {
				return false
			}
		case "chad":
			if kind != "sf32" || len(v) != 36 {
				return false
			}
		case "rTRC", "gTRC", "bTRC":
			switch kind {
			case "curv":
				if len(v) < 4 || uint64(mp4U32(v))*2 != uint64(len(v)-4) {
					return false
				}
			case "para":
				if len(v) < 4 || !mp4Zero(v[2:4]) {
					return false
				}
				fn := binary.BigEndian.Uint16(v)
				if fn > 4 || len(v) != 4+4*[5]int{1, 3, 4, 5, 7}[fn] {
					return false
				}
			default:
				return false
			}
		case "desc", "cprt", "dmnd", "dmdd":
			switch kind {
			case "text":
				if len(v) == 0 || v[len(v)-1] != 0 || bytes.IndexByte(v[:len(v)-1], 0) >= 0 || !p.imageText(string(v[:len(v)-1])) {
					return false
				}
			case "mluc":
				if !p.iccUnicode(d) {
					return false
				}
			default:
				return false
			}
		case "chrm":
			if kind != "chrm" || len(v) != 28 || binary.BigEndian.Uint16(v) != 3 {
				return false
			}
		default:
			return false
		}
	}
	for i, v := range b {
		if !used[i] && v != 0 {
			return false
		}
	}
	return true
}
func (p *passthroughMetadata) iccUnicode(d []byte) bool {
	if len(d) < 16 || mp4U32(d[12:]) != 12 {
		return false
	}
	n := int(mp4U32(d[8:]))
	if n < 1 || n > 64 || n > (len(d)-16)/12 {
		return false
	}
	head := 16 + n*12
	used := make([]bool, len(d))
	for i := 0; i < head; i++ {
		used[i] = true
	}
	for i := 0; i < n; i++ {
		r := d[16+i*12 : 28+i*12]
		if !p.text(string(r[:4])) {
			return false
		}
		l, at := int(mp4U32(r[4:])), int(mp4U32(r[8:]))
		if l == 0 || l%2 != 0 || at < head || at > len(d)-l {
			return false
		}
		u := make([]uint16, l/2)
		for j := range u {
			u[j] = binary.BigEndian.Uint16(d[at+2*j:])
			used[at+2*j], used[at+2*j+1] = true, true
		}
		s := string(utf16.Decode(u))
		if !utf8.ValidString(s) || bytes.ContainsRune([]byte(s), '\ufffd') || !p.imageText(s) {
			return false
		}
	}
	for i, v := range d {
		if !used[i] && v != 0 {
			return false
		}
	}
	return true
}
func boundedImageInflate(b []byte) ([]byte, bool) {
	src := bytes.NewReader(b)
	r, e := zlib.NewReader(src)
	if e != nil {
		return nil, false
	}
	v, e := io.ReadAll(io.LimitReader(r, 2<<20+1))
	ce := r.Close()
	return v, e == nil && ce == nil && len(v) <= 2<<20 && src.Len() == 0
}

// Free-form picture metadata may contain opaque credentials unrelated to its
// visual purpose. Preserve such originals privately rather than publish it.
func (p *passthroughMetadata) imageText(s string) bool {
	if !p.notes(s) {
		return false
	}
	for _, word := range strings.FieldsFunc(s, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '=')
	}) {
		if opaquePathComponent(word) {
			return false
		}
	}
	return true
}
