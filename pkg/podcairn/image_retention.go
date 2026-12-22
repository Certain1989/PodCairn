package podcairn

import (
	"context"
	"encoding/binary"
	"encoding/xml"
	"io"
	"strings"
)

// A picture in a format this program cannot draw is still the publisher's
// original. It is kept when it is recognised and complete, and it is never
// delivered: only re-encoded copies leave the archive.
const maxRetainedSVG = 32 << 20

func retainableImage(ctx context.Context, f io.ReaderAt, size int64) bool {
	var h [32]byte
	if size < int64(len(h)) {
		return false
	}
	if _, e := f.ReadAt(h[:], 0); e != nil {
		return false
	}
	switch {
	case string(h[4:8]) == "ftyp" && strings.Contains("avif avis heic heix mif1 msf1", string(h[8:12])):
		return completeImageBoxes(ctx, f, size)
	case string(h[:2]) == "BM":
		return int64(binary.LittleEndian.Uint32(h[2:])) == size
	case string(h[:4]) == "II*\x00":
		return int64(binary.LittleEndian.Uint32(h[4:])) < size
	case string(h[:4]) == "MM\x00*":
		return int64(binary.BigEndian.Uint32(h[4:])) < size
	case string(h[:4]) == "RIFF" && string(h[8:16]) == "WEBPVP8X":
		// An animation; still pictures are inspected completely elsewhere.
		n := int64(binary.LittleEndian.Uint32(h[4:]))
		return h[20]&2 != 0 && n+n&1+8 == size
	}
	return size <= maxRetainedSVG && completeSVG(ctx, io.NewSectionReader(f, 0, size))
}

func completeImageBoxes(ctx context.Context, f io.ReaderAt, size int64) bool {
	media := false
	for at, n := int64(0), 0; at < size; n++ {
		var h [16]byte
		if n == maxID3Frames || ctx.Err() != nil || size-at < 8 {
			return false
		}
		if _, e := f.ReadAt(h[:8], at); e != nil {
			return false
		}
		length := int64(binary.BigEndian.Uint32(h[:]))
		media = media || string(h[4:8]) == "mdat"
		switch length {
		case 0:
			return media
		case 1:
			if size-at < 16 {
				return false
			}
			if _, e := f.ReadAt(h[8:], at+8); e != nil {
				return false
			}
			length = int64(binary.BigEndian.Uint64(h[8:]))
			if length < 16 {
				return false
			}
		}
		if length < 8 || length > size-at {
			return false
		}
		at += length
	}
	return media
}

func completeSVG(ctx context.Context, r io.Reader) bool {
	d := xml.NewDecoder(backupContextReader{ctx, r})
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	d.Entity = map[string]string{}
	depth, root := 0, false
	for {
		tok, e := d.Token()
		if e == io.EOF {
			return root && depth == 0
		}
		if e != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 && (root || t.Name.Local != "svg") {
				return false
			}
			root = true
			if depth++; depth > 1024 {
				return false
			}
		case xml.EndElement:
			depth--
		}
	}
}
