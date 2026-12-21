package podcairn

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

func TestCompleteRasterRepresentation(t *testing.T) {
	for _, kind := range []string{"jpg", "png"} {
		t.Run(kind, func(t *testing.T) {
			encoded, err := os.ReadFile("testdata/media/ordinary-artwork." + kind + ".b64")
			catMust(t, err)
			original, err := base64.StdEncoding.DecodeString(string(encoded))
			catMust(t, err)
			for _, tc := range []struct {
				name  string
				data  []byte
				valid bool
			}{
				{"complete", original, true},
				{"incomplete", original[:len(original)-1], false},
				{"multiple-images", bytes.Join([][]byte{original, original}, nil), false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if err := qualifyCoverOriginal(tc.data, maxCoverBytes); (err == nil) != tc.valid {
						t.Fatalf("original qualification: %v", err)
					}
					if _, err := safeCover(tc.data); (err == nil) != tc.valid {
						t.Fatalf("thumbnail qualification: %v", err)
					}
					path := filepath.Join(t.TempDir(), "artwork")
					catMust(t, os.WriteFile(path, tc.data, 0600))
					f, err := os.Open(path)
					catMust(t, err)
					defer f.Close()
					if _, err := decodeCoverReader(t.Context(), f, int64(len(tc.data))); (err == nil) != tc.valid {
						t.Fatalf("file-backed qualification: %v", err)
					}
				})
			}
		})
	}
}

func TestEmbeddedJPEGIncompletePictureRefusal(t *testing.T) {
	var encoded bytes.Buffer
	catMust(t, jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, 8, 8)), nil))
	original := encoded.Bytes()
	// JPEG permits fill bytes before a marker. Retain the legitimate form,
	// and require every interrupted prefix to receive a controlled result.
	withFill := append([]byte{original[0], original[1], 0xff}, original[2:]...)
	// The structural refusal is the strict (conservative-redaction) route;
	// the owner rule delivers publisher artwork as disclosed, but must still
	// inspect every prefix without failing uncontrolled.
	picture := func(descriptive bool, data []byte) error {
		meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: descriptive}
		p := passthroughMetadata{ctx: t.Context(), meta: &meta}
		return p.picture("image/jpeg", data, 8, 8)
	}
	qualify := func(data []byte) error { return picture(false, data) }
	for n := range len(withFill) {
		_ = picture(true, withFill[:n])
	}
	catMust(t, qualify(original))
	catMust(t, qualify(withFill))
	for n := range len(withFill) {
		if err := qualify(withFill[:n]); err == nil {
			t.Fatalf("incomplete prefix %d qualified", n)
		}
	}
	catMust(t, qualify(original))
}
