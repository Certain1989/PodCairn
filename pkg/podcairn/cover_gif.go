package podcairn

import (
	"bufio"
	"context"
	"encoding/binary"
	"image"
	"image/draw"
	"image/gif"
	"io"
)

// A GIF's logical screen dimensions do not bound an animation's decoded
// memory. Check every frame extent and the complete block stream before
// DecodeAll. Under the serialized cover decoder, this bounds the pixel
// allocations to 64 million paletted bytes plus palette/frame overhead.
// These are per-image decoder work bounds, never archive capacity limits.
const maxGIFDecodedPixels int64 = 64_000_000
const maxGIFFrames = 4096

func gifFrameBudget(ctx context.Context, input io.Reader) (int, error) {
	r := bufio.NewReaderSize(backupContextReader{ctx, input}, 32<<10)
	var head [13]byte
	if _, e := io.ReadFull(r, head[:]); e != nil || (string(head[:6]) != "GIF87a" && string(head[:6]) != "GIF89a") {
		return 0, errCover
	}
	w, h := int(binary.LittleEndian.Uint16(head[6:8])), int(binary.LittleEndian.Uint16(head[8:10]))
	if !coverDimensions(w, h) {
		return 0, errCover
	}
	skip := func(n int) error {
		if read, e := r.Discard(n); e != nil || read != n {
			return errCover
		}
		return nil
	}
	table := func(flags byte) error {
		if flags&0x80 != 0 {
			return skip(3 * (2 << (flags & 7)))
		}
		return nil
	}
	subblocks := func() error {
		for {
			if e := ctx.Err(); e != nil {
				return e
			}
			n, e := r.ReadByte()
			if e != nil {
				return errCover
			}
			if n == 0 {
				return nil
			}
			if e = skip(int(n)); e != nil {
				return e
			}
		}
	}
	if e := table(head[10]); e != nil {
		return 0, e
	}
	frames := 0
	var pixels int64
	for {
		if e := ctx.Err(); e != nil {
			return 0, e
		}
		b, e := r.ReadByte()
		if e != nil {
			return 0, errCover
		}
		switch b {
		case 0x21: // extension label followed by data sub-blocks
			if _, e = r.ReadByte(); e != nil {
				return 0, errCover
			}
			if e = subblocks(); e != nil {
				return 0, e
			}
		case 0x2c: // image descriptor, optional palette, LZW data blocks
			var desc [9]byte
			if _, e = io.ReadFull(r, desc[:]); e != nil {
				return 0, errCover
			}
			x, y := int(binary.LittleEndian.Uint16(desc[0:2])), int(binary.LittleEndian.Uint16(desc[2:4]))
			fw, fh := int(binary.LittleEndian.Uint16(desc[4:6])), int(binary.LittleEndian.Uint16(desc[6:8]))
			if !coverDimensions(fw, fh) || x+fw > w || y+fh > h || frames >= maxGIFFrames || int64(fw)*int64(fh) > maxGIFDecodedPixels-pixels {
				return 0, errCover
			}
			frames++
			pixels += int64(fw) * int64(fh)
			if e = table(desc[8]); e != nil {
				return 0, e
			}
			if n, e := r.ReadByte(); e != nil || n < 2 || n > 8 {
				return 0, errCover
			}
			if e = subblocks(); e != nil {
				return 0, e
			}
		case 0x3b: // mandatory final trailer, not merely a first-frame success
			if frames == 0 {
				return 0, errCover
			}
			if _, e = r.ReadByte(); e != io.EOF {
				return 0, errCover
			}
			return frames, ctx.Err()
		default:
			return 0, errCover
		}
	}
}

func decodeCompleteGIF(ctx context.Context, reader func() io.Reader, cfg image.Config) (image.Image, error) {
	frames, e := gifFrameBudget(ctx, reader())
	if e != nil {
		return nil, e
	}
	g, e := gif.DecodeAll(reader())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if e != nil || len(g.Image) != frames || g.Config.Width != cfg.Width || g.Config.Height != cfg.Height {
		return nil, errCover
	}
	first := g.Image[0]
	bounds := image.Rect(0, 0, cfg.Width, cfg.Height)
	if first.Bounds() == bounds {
		return first, nil
	}
	// A legitimate first frame can occupy only part of the logical screen.
	// Keep the complete original; the separate thumbnail shows that frame.
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, first.Bounds(), first, first.Bounds().Min, draw.Src)
	return canvas, nil
}
