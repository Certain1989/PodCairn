package podcairn

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"sync"
	"time"
)

var errCover = errors.New("cover image invalid or exceeds limits")

// Re-encode the bounded decoded image to a JPEG, omitting source EXIF,
// comments and other metadata. The legacy cover.jpg name remains accurate.
var coverDecode sync.Mutex

func safeCover(data []byte) ([]byte, error) {
	return safeCoverBounded(context.Background(), data, maxCoverBytes)
}

func safeCoverBounded(ctx context.Context, data []byte, inputLimit int64) ([]byte, error) {
	if e := waitCoverDecode(ctx); e != nil {
		return nil, e
	}
	defer coverDecode.Unlock()
	return coverCopy(ctx, data, inputLimit)
}

// Pages ask for all their covers at once, but only one picture is decoded at a
// time. Finished covers are kept by the digest of the verified original, so a
// page doesn't encode the same pictures again on every visit.
const (
	coverCacheBytes = 16 << 20
	coverWait       = 8 * time.Second // For the whole request, within the write timeout
)

type coverCache struct {
	mu    sync.Mutex
	bytes int
	order []string // Oldest first
	data  map[string][]byte
}

func (c *coverCache) get(hash string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data[hash]
}

func (c *coverCache) put(hash string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(data) > coverCacheBytes/4 || c.data[hash] != nil {
		return
	}
	for c.bytes+len(data) > coverCacheBytes {
		c.bytes -= len(c.data[c.order[0]])
		delete(c.data, c.order[0])
		c.order = c.order[1:]
	}
	if c.data == nil {
		c.data = map[string][]byte{}
	}
	c.data[hash] = data
	c.order = append(c.order, hash)
	c.bytes += len(data)
}

// waitCoverDecode waits for the one decoder of pictures. The caller unlocks it.
func waitCoverDecode(ctx context.Context) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !coverDecode.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}

// coverCopy encodes a picture anew. The caller holds coverDecode.
func coverCopy(ctx context.Context, data []byte, inputLimit int64) ([]byte, error) {
	if int64(len(data)) > inputLimit {
		return nil, errCover
	}
	im, err := decodeCoverReader(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := &limitWriter{w: &buf, remaining: maxCoverBytes}
	if jpeg.Encode(w, coverDerivative(im), &jpeg.Options{Quality: 85}) != nil {
		return nil, errCover
	}
	return buf.Bytes(), ctx.Err()
}

// Retention of a qualified original does not require the derivative encoder
// to fit its output budget. Unrenderable originals remain private.
func qualifyCoverOriginal(data []byte, inputLimit int64) error {
	if !coverDecode.TryLock() {
		return errBudget
	}
	defer coverDecode.Unlock()
	if int64(len(data)) > inputLimit {
		return errCover
	}
	if isWebP(bytes.NewReader(data), int64(len(data))) {
		return inspectWebPStill(data)
	}
	_, err := decodeCoverReader(context.Background(), bytes.NewReader(data), int64(len(data)))
	return err
}

// coverDimensions bounds the memory one decoded image may take. A larger
// original is archived without a derivative.
func coverDimensions(w, h int) bool {
	return w > 0 && h > 0 && w <= 16384 && h <= 16384 && int64(w)*int64(h) <= 64_000_000
}

// maxCoverSide bounds the derivative that pages and podcast clients receive.
const maxCoverSide = 3000

// coverDerivative averages the pixels of a larger original. JPEG knows no
// transparency, so transparent parts become white, as on a page.
func coverDerivative(im image.Image) image.Image {
	b := im.Bounds()
	side := max(b.Dx(), b.Dy())
	w, h := b.Dx(), b.Dy()
	if side > maxCoverSide {
		w, h = max(1, w*maxCoverSide/side), max(1, h*maxCoverSide/side)
	} else if v, ok := im.(interface{ Opaque() bool }); !ok || v.Opaque() {
		return im
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0, y1 := b.Min.Y+y*b.Dy()/h, b.Min.Y+(y+1)*b.Dy()/h
		for x := range w {
			x0, x1 := b.Min.X+x*b.Dx()/w, b.Min.X+(x+1)*b.Dx()/w
			var sum [4]uint64
			for py := y0; py < y1; py++ {
				for px := x0; px < x1; px++ {
					r, g, bl, a := im.At(px, py).RGBA()
					sum[0], sum[1], sum[2], sum[3] = sum[0]+uint64(r), sum[1]+uint64(g), sum[2]+uint64(bl), sum[3]+uint64(a)
				}
			}
			n := uint64((y1-y0)*(x1-x0)) * 257
			white := 255*n - sum[3]
			out.SetRGBA(x, y, color.RGBA{uint8((sum[0] + white) / n), uint8((sum[1] + white) / n), uint8((sum[2] + white) / n), 255})
		}
	}
	return out
}

// Identical complete-original qualification for small and file-backed raster
// assets. The consumer still gets only a separately encoded safe thumbnail.
func decodeCoverReader(ctx context.Context, source io.ReaderAt, size int64) (image.Image, error) {
	if isWebP(source, size) {
		return decodeWebP(ctx, source, size)
	}
	reader := func() io.Reader { return backupContextReader{ctx, io.NewSectionReader(source, 0, size)} }
	cfg, kind, err := image.DecodeConfig(reader())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || !coverDimensions(cfg.Width, cfg.Height) {
		return nil, errCover
	}
	if kind == "gif" {
		return decodeCompleteGIF(ctx, reader, cfg)
	}
	if err = completeRasterExtent(ctx, reader(), kind); err != nil {
		return nil, err
	}
	im, actual, err := image.Decode(reader())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || actual != kind || im.Bounds().Dx() != cfg.Width || im.Bounds().Dy() != cfg.Height {
		return nil, errCover
	}
	return im, nil
}

type limitWriter struct {
	w         io.Writer
	remaining int64
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errBodyLimit
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	return n, err
}
