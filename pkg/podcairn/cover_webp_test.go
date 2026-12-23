package podcairn

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// Synthetic pictures: three stripes of 16 by 32 pixels in black, white and red,
// and two stripes of which the first is transparent and the second is red.
var webpFixtures = map[string]string{
	"lossy":          "UklGRlQAAABXRUJQVlA4IEgAAACQAwCdASowACAAPi0Qh0KhoQ6tmgAMAWJYwB2APwAAhtlI7K4AAP7/Dc//7qPF/jHb//8pV4LG6PP//1On9Tp/U6f/VlRyAAA=",
	"lossless":       "UklGRjoAAABXRUJQVlA4TC4AAAAvL8AHABcgEEgy2Z9yDYFAkr/ZVAsEknT2B3z+A38VCAkIJ520VozofwCoVj0H",
	"lossy alpha":    "UklGRnwAAABXRUJQVlA4WAoAAAAQAAAAHwAAHwAAQUxQSBMAAAABDzD/ERFCLJjMXzqC/oj+B/UGAFZQOCBCAAAAUAMAnQEqIAAgAD4tEIZCoaEN/qoADAFiUAOwB+AAEMw77AAA/v8Nz/9oAv//ylXgsbo8///U6f1On9Tp/9WXBkAA",
	"lossless alpha": "UklGRigAAABXRUJQVlA4TBsAAAAvH8AHEA8wHoM8KPMf8BALJvOXjqA/ov9BvQEA",
}

func webpFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, e := base64.StdEncoding.DecodeString(webpFixtures[name])
	catMust(t, e)
	return b
}

func TestWebPColours(t *testing.T) {
	black, white, red := color.RGBA{A: 255}, color.RGBA{255, 255, 255, 255}, color.RGBA{200, 30, 40, 255}
	for name, stripes := range map[string][]color.RGBA{"lossy": {black, white, red}, "lossless": {black, white, red}, "lossy alpha": {white, red}, "lossless alpha": {white, red}} {
		b, e := safeCover(webpFixture(t, name))
		if e != nil {
			t.Errorf("%s: %v", name, e)
			continue
		}
		im, e := jpeg.Decode(bytes.NewReader(b))
		catMust(t, e)
		if im.Bounds() != image.Rect(0, 0, 16*len(stripes), 32) {
			t.Errorf("%s: %v", name, im.Bounds())
		}
		for i, want := range stripes {
			got := color.RGBAModel.Convert(im.At(16*i+8, 16)).(color.RGBA)
			for _, d := range []int{int(got.R) - int(want.R), int(got.G) - int(want.G), int(got.B) - int(want.B)} {
				if d < -4 || d > 4 {
					t.Errorf("%s, stripe %d: %v, want %v", name, i, got, want)
					break
				}
			}
		}
	}
}

func TestDamagedWebP(t *testing.T) {
	decode := func(b []byte) (image.Image, error) {
		return decodeWebP(context.Background(), bytes.NewReader(b), int64(len(b)))
	}
	for name := range webpFixtures {
		good := webpFixture(t, name)
		for n := range good {
			if _, e := decode(good[:n]); e == nil {
				t.Errorf("%s: cut to %d bytes accepted", name, n)
			}
		}
		// Damage inside the picture may still give pixels, but never a panic
		// or a picture beyond the limits.
		for i := range good {
			for bit := range 8 {
				b := bytes.Clone(good)
				b[i] ^= 1 << bit
				if im, e := decode(b); e == nil && !coverDimensions(im.Bounds().Dx(), im.Bounds().Dy()) {
					t.Errorf("%s: byte %d: %v", name, i, im.Bounds())
				}
			}
		}
		if _, e := decode(append(bytes.Clone(good), "tail"...)); e == nil {
			t.Error(name, ": trailing data accepted")
		}
	}
	// A header that declares more pixels than the memory limit allows is
	// refused before decoding, and the original can still be kept.
	huge := webpFixture(t, "lossless")
	binary.LittleEndian.PutUint32(huge[21:], 16383|16383<<14)
	if _, e := decode(huge); e == nil {
		t.Error("oversized picture decoded")
	}
	if e := qualifyCoverOriginal(huge, maxCoverBytes); e != nil {
		t.Error("oversized original refused: ", e)
	}
}
