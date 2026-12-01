package podcairn

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"sync"
)

var errCover = errors.New("cover image invalid or exceeds limits")

// Re-encode the bounded decoded image to a JPEG, omitting source EXIF,
// comments and other metadata. The legacy cover.jpg name remains accurate.
var coverDecode sync.Mutex

func safeCover(data []byte) ([]byte, error) {
	return safeCoverBounded(data, maxCoverBytes)
}

func safeCoverBounded(data []byte, inputLimit int64) ([]byte, error) {
	if !coverDecode.TryLock() {
		return nil, errBudget
	}
	defer coverDecode.Unlock()
	im, err := decodeCover(data, inputLimit)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := &limitWriter{w: &buf, remaining: maxCoverBytes}
	if jpeg.Encode(w, im, &jpeg.Options{Quality: 85}) != nil {
		return nil, errCover
	}
	return buf.Bytes(), nil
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
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return inspectWebPStill(data)
	}
	_, err := decodeCoverReader(context.Background(), bytes.NewReader(data), int64(len(data)))
	return err
}

func coverDimensions(w, h int) bool {
	return w > 0 && h > 0 && w <= 4096 && h <= 4096 && int64(w)*int64(h) <= 16_000_000
}

func decodeCover(data []byte, inputLimit int64) (image.Image, error) {
	if int64(len(data)) > inputLimit {
		return nil, errCover
	}
	return decodeCoverReader(context.Background(), bytes.NewReader(data), int64(len(data)))
}

// Identical complete-original qualification for small and file-backed raster
// assets. The consumer still gets only a separately encoded safe thumbnail.
func decodeCoverReader(ctx context.Context, source io.ReaderAt, size int64) (image.Image, error) {
	reader := func() io.Reader { return backupContextReader{ctx, io.NewSectionReader(source, 0, size)} }
	cfg, kind, err := image.DecodeConfig(reader())
	if err != nil || !coverDimensions(cfg.Width, cfg.Height) {
		return nil, errCover
	}
	if kind == "gif" {
		return decodeCompleteGIF(ctx, reader, cfg)
	}
	var suffix []byte
	switch kind {
	case "jpeg":
		suffix = []byte{0xff, 0xd9}
	case "png":
		suffix = []byte{0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82}
	default:
		return nil, errCover
	}
	if size < int64(len(suffix)) {
		return nil, errCover
	}
	end := make([]byte, len(suffix))
	if _, err = source.ReadAt(end, size-int64(len(end))); err != nil || !bytes.Equal(end, suffix) {
		return nil, errCover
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
