package podcairn

import "encoding/binary"

// Inspect still-image WebP framing for private original retention only.
// This is not a VP8/VP8L decoder. The RIFF size, chunk extents, key-frame
// header and canvas are checked; compressed pixels are never served from
// this path. See https://developers.google.com/speed/webp/docs/riff_container.
func inspectWebPStill(b []byte) error {
	if len(b) < 20 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WEBP" || uint64(binary.LittleEndian.Uint32(b[4:8]))+8 != uint64(len(b)) {
		return errCover
	}
	var width, height, canvasWidth, canvasHeight uint32
	var flags byte
	var extended, image, alpha bool
	seen := map[string]bool{}
	for pos := 12; pos < len(b); {
		if len(b)-pos < 8 {
			return errCover
		}
		kind := string(b[pos : pos+4])
		n := uint64(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		if n+(n&1) > uint64(len(b)-pos-8) {
			return errCover
		}
		data := b[pos+8 : pos+8+int(n)]
		if n&1 != 0 && b[pos+8+int(n)] != 0 {
			return errCover
		}
		if seen[kind] {
			return errCover
		}
		seen[kind] = true
		switch kind {
		case "VP8X":
			if pos != 12 || len(data) != 10 || data[0]&0xc3 != 0 || data[1] != 0 || data[2] != 0 || data[3] != 0 {
				return errCover
			}
			extended = true
			flags = data[0]
			canvasWidth = 1 + uint32(data[4]) + uint32(data[5])<<8 + uint32(data[6])<<16
			canvasHeight = 1 + uint32(data[7]) + uint32(data[8])<<8 + uint32(data[9])<<16
		case "VP8 ":
			if image || len(data) <= 10 || data[0]&1 != 0 || data[0]&0x10 == 0 || data[3] != 0x9d || data[4] != 0x01 || data[5] != 0x2a {
				return errCover
			}
			tag := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16
			if tag>>5 == 0 || tag>>5 > uint32(len(data)-10) || tag>>1&7 > 3 {
				return errCover
			}
			width = uint32(binary.LittleEndian.Uint16(data[6:8]) & 0x3fff)
			height = uint32(binary.LittleEndian.Uint16(data[8:10]) & 0x3fff)
			image = true
		case "VP8L":
			if image || alpha || len(data) <= 5 || data[0] != 0x2f {
				return errCover
			}
			bits := binary.LittleEndian.Uint32(data[1:5])
			if bits>>29 != 0 {
				return errCover
			}
			width, height = 1+(bits&0x3fff), 1+(bits>>14&0x3fff)
			alpha = bits&(1<<28) != 0
			image = true
		case "ALPH":
			if !extended || image || len(data) <= 1 || data[0]&0xc3 > 1 || data[0]>>4&3 > 1 {
				return errCover
			}
			alpha = true
		case "ICCP":
			if !extended || image || len(data) == 0 {
				return errCover
			}
		case "EXIF", "XMP ":
			if !extended || len(data) == 0 {
				return errCover
			}
		default:
			return errCover
		}
		pos += 8 + int(n+(n&1))
	}
	if !image || width == 0 || height == 0 || width > 4096 || height > 4096 || uint64(width)*uint64(height) > 16_000_000 {
		return errCover
	}
	if extended && (canvasWidth != width || canvasHeight != height || (flags&0x10 != 0) != alpha || (flags&0x20 != 0) != seen["ICCP"] || (flags&0x08 != 0) != seen["EXIF"] || (flags&0x04 != 0) != seen["XMP "]) {
		return errCover
	}
	return nil
}
