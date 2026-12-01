package podcairn

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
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
	_, err := decodeCover(data, inputLimit)
	return err
}

func decodeCover(data []byte, inputLimit int64) (image.Image, error) {
	if int64(len(data)) > inputLimit {
		return nil, errCover
	}
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (kind != "jpeg" && kind != "png" && kind != "gif") || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return nil, errCover
	}
	im, actual, err := image.Decode(bytes.NewReader(data))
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
