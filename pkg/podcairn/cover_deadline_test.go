package podcairn

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

// stoppingReader cancels its context once a number of reads were served.
type stoppingReader struct {
	*bytes.Reader
	left int
	stop func()
}

func (r *stoppingReader) ReadAt(p []byte, off int64) (int, error) {
	if r.left--; r.left == 0 {
		r.stop()
	}
	return r.Reader.ReadAt(p, off)
}

func TestPictureDecodingStops(t *testing.T) {
	// Noise, so that the encoded picture takes several reads.
	im := image.NewRGBA(image.Rect(0, 0, 400, 400))
	palette := image.NewPaletted(im.Rect, nil)
	for i, v := 0, uint32(1); i < len(im.Pix); i++ {
		v = v*1664525 + 1013904223
		im.Pix[i] = byte(v>>24) | byte(i%4/3*255)
	}
	for i := range 256 {
		palette.Palette = append(palette.Palette, im.At(i, 0))
	}
	for i := range palette.Pix {
		palette.Pix[i] = im.Pix[i*4]
	}
	var asPNG, asJPEG, asGIF bytes.Buffer
	catMust(t, png.Encode(&asPNG, im))
	catMust(t, jpeg.Encode(&asJPEG, im, nil))
	catMust(t, gif.Encode(&asGIF, palette, nil))
	for name, data := range map[string][]byte{"png": asPNG.Bytes(), "jpeg": asJPEG.Bytes(), "gif": asGIF.Bytes(), "webp": webpFixture(t, "lossy")} {
		if b, e := coverCopy(t.Context(), data, maxCoverBytes); e != nil || len(b) == 0 {
			t.Errorf("%s: %v", name, e)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if b, e := coverCopy(ctx, data, maxCoverBytes); !errors.Is(e, context.Canceled) || len(b) != 0 {
			t.Errorf("%s, stopped before: %d bytes, %v", name, len(b), e)
		}
		// Stop at every read a complete decoding makes.
		count := &stoppingReader{Reader: bytes.NewReader(data), stop: func() {}}
		if _, e := decodeCoverReader(t.Context(), count, int64(len(data))); e != nil {
			t.Errorf("%s: %v", name, e)
		}
		for n := 1; n <= -count.left; n++ {
			ctx, cancel := context.WithCancel(t.Context())
			r := &stoppingReader{Reader: bytes.NewReader(data), left: n, stop: cancel}
			if im, e := decodeCoverReader(ctx, r, int64(len(data))); !errors.Is(e, context.Canceled) || im != nil {
				t.Errorf("%s, stopped at read %d of %d: %v", name, n, -count.left, e)
			}
			cancel()
		}
	}
}
