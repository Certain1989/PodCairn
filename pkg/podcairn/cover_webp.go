package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"io"

	"golang.org/x/image/webp"
)

func isWebP(r io.ReaderAt, size int64) bool {
	var h [12]byte
	if size < int64(len(h)) {
		return false
	}
	_, e := r.ReadAt(h[:], 0)
	return e == nil && string(h[:4]) == "RIFF" && string(h[8:]) == "WEBP"
}

// decodeWebP decodes a complete still picture. The container is inspected
// first, so the dimensions that bound the memory are the ones of the pixels.
func decodeWebP(ctx context.Context, source io.ReaderAt, size int64) (image.Image, error) {
	if e := inspectWebPStillReader(ctx, source, size); e != nil {
		return nil, e
	}
	reader := func() io.Reader { return backupContextReader{ctx, io.NewSectionReader(source, 0, size)} }
	cfg, e := webp.DecodeConfig(reader())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if e != nil || !coverDimensions(cfg.Width, cfg.Height) {
		return nil, errCover
	}
	im, e := webp.Decode(reader())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if e != nil || im.Bounds().Dx() != cfg.Width || im.Bounds().Dy() != cfg.Height {
		return nil, errCover
	}
	switch v := im.(type) {
	case *image.YCbCr:
		fullRangeVideo(v)
	case *image.NYCbCrA:
		fullRangeVideo(&v.YCbCr)
	}
	return im, nil
}

// fullRangeVideo stretches the limited video range of lossy WebP (luma 16 to
// 235, chroma 16 to 240) to the full range the image package and JPEG use.
// Without this, black and white would both come out grey.
func fullRangeVideo(im *image.YCbCr) {
	var luma, chroma [256]uint8
	for i := range 256 {
		luma[i] = uint8(min(max(((i-16)*255+109)/219, 0), 255))
		chroma[i] = uint8(min(max((i*255-128*255+128*224+112)/224, 0), 255))
	}
	for i, v := range im.Y {
		im.Y[i] = luma[v]
	}
	for i, v := range im.Cb {
		im.Cb[i] = chroma[v]
	}
	for i, v := range im.Cr {
		im.Cr[i] = chroma[v]
	}
}

// Inspect still-image WebP framing before decoding, and for the retention of
// originals that are too large to decode. The RIFF size, chunk extents,
// key-frame header and canvas are checked.
// See https://developers.google.com/speed/webp/docs/riff_container.
func inspectWebPStill(b []byte) error {
	return inspectWebPStillReader(context.Background(), bytes.NewReader(b), int64(len(b)))
}

// The same framing checks apply to ordinary and file-backed originals.
// Only fixed-size headers are read; even a large compressed image or metadata
// chunk is not materialized. File acquisition separately hashes every byte.
func inspectWebPStillReader(ctx context.Context, r io.ReaderAt, size int64) error {
	var header [12]byte
	if size < 20 {
		return errCover
	}
	if _, e := r.ReadAt(header[:], 0); e != nil {
		return errCover
	}
	if string(header[:4]) != "RIFF" || string(header[8:12]) != "WEBP" || int64(binary.LittleEndian.Uint32(header[4:8]))+8 != size {
		return errCover
	}
	var width, height, canvasWidth, canvasHeight uint32
	var flags byte
	var extended, image, alpha bool
	seen := map[string]bool{}
	for pos := int64(12); pos < size; {
		if e := ctx.Err(); e != nil {
			return e
		}
		if size-pos < 8 {
			return errCover
		}
		var chunk [8]byte
		if _, e := r.ReadAt(chunk[:], pos); e != nil {
			return errCover
		}
		kind := string(chunk[:4])
		n := int64(binary.LittleEndian.Uint32(chunk[4:]))
		if n+(n&1) > size-pos-8 {
			return errCover
		}
		var prefix [10]byte
		data := prefix[:min(n, int64(len(prefix)))]
		if len(data) > 0 {
			if _, e := r.ReadAt(data, pos+8); e != nil {
				return errCover
			}
		}
		if n&1 != 0 {
			var pad [1]byte
			if _, e := r.ReadAt(pad[:], pos+8+n); e != nil || pad[0] != 0 {
				return errCover
			}
		}
		if seen[kind] {
			return errCover
		}
		seen[kind] = true
		switch kind {
		case "VP8X":
			if pos != 12 || n != 10 || data[0]&0xc3 != 0 || data[1] != 0 || data[2] != 0 || data[3] != 0 {
				return errCover
			}
			extended = true
			flags = data[0]
			canvasWidth = 1 + uint32(data[4]) + uint32(data[5])<<8 + uint32(data[6])<<16
			canvasHeight = 1 + uint32(data[7]) + uint32(data[8])<<8 + uint32(data[9])<<16
		case "VP8 ":
			if image || n <= 10 || data[0]&1 != 0 || data[0]&0x10 == 0 || data[3] != 0x9d || data[4] != 0x01 || data[5] != 0x2a {
				return errCover
			}
			tag := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16
			if tag>>5 == 0 || tag>>5 > uint32(n-10) || tag>>1&7 > 3 {
				return errCover
			}
			width = uint32(binary.LittleEndian.Uint16(data[6:8]) & 0x3fff)
			height = uint32(binary.LittleEndian.Uint16(data[8:10]) & 0x3fff)
			image = true
		case "VP8L":
			if image || alpha || n <= 5 || data[0] != 0x2f {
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
			if !extended || image || n <= 1 || data[0]&0xc3 > 1 || data[0]>>4&3 > 1 {
				return errCover
			}
			alpha = true
		case "ICCP":
			if !extended || image || n == 0 {
				return errCover
			}
		case "EXIF", "XMP ":
			if !extended || n == 0 {
				return errCover
			}
		default:
			return errCover
		}
		pos += 8 + n + (n & 1)
	}
	if !image || width == 0 || height == 0 {
		return errCover
	}
	if extended && (canvasWidth != width || canvasHeight != height || (flags&0x10 != 0) != alpha || (flags&0x20 != 0) != seen["ICCP"] || (flags&0x08 != 0) != seen["EXIF"] || (flags&0x04 != 0) != seen["XMP "]) {
		return errCover
	}
	return nil
}
