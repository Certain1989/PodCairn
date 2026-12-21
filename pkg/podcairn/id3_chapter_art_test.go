package podcairn

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

// Chaptered episodes commonly embed one picture per chapter, which makes
// the ID3 tag larger than a single tag item bound and carries more pictures
// than an unchaptered episode. Such an original must be inspected, not held.
func TestID3ChapterArtBeyondSingleItemBounds(t *testing.T) {
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	picture := func(seed int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 640, 640))
		x := uint32(seed*2654435761 + 1)
		for i := range img.Pix {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			img.Pix[i] = byte(x)
		}
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 0xff
		}
		img.Set(0, 0, color.RGBA{A: 0xff})
		var b bytes.Buffer
		catMust(t, jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}))
		return b.Bytes()
	}
	const chapters = 40
	var body []byte
	total := 0
	for i := range chapters {
		pic := picture(i)
		total += len(pic)
		apic := id3Frame("APIC", append([]byte("\x00image/jpeg\x00\x00\x00"), pic...))
		p := append([]byte{'c', byte('A' + i/26), byte('a' + i%26), 0}, 0, 0, 0, byte(i*5), 0, 0, 0, byte(i*5+5), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
		p = append(p, id3Frame("TIT2", []byte("\x03Synthetic chapter"))...)
		body = append(body, id3Frame("CHAP", append(p, apic...))...)
	}
	if total <= maxTagBytes || chapters <= 16 {
		t.Fatalf("fixture does not exceed the single-item bounds: %d bytes", total)
	}
	path := filepath.Join(t.TempDir(), "chaptered.mp3")
	catMust(t, os.WriteFile(path, chapterTestTag(4, 0, body, audio), 0600))
	meta := PodcastMeta{FeedURL: "https://example.invalid/feed", descriptiveMetadata: true}
	classifyMetadata(&meta, &EpisodeIndex{})
	for _, retention := range []bool{false, true} {
		f, e := os.Open(path)
		catMust(t, e)
		st, e := f.Stat()
		catMust(t, e)
		j := catalogueJob{meta: meta, ep: EpisodeEntry{GUID: "synthetic-chaptered", IdentityKind: "guid"}}
		j.meta.retentionOnly = retention
		q, e := inspectCatalogueMedia(t.Context(), f, st.Size(), mediaMPEG, j)
		f.Close()
		if e != nil || q.format != "mp3" {
			t.Fatalf("chaptered original (retention %t): %q %v", retention, q.format, e)
		}
	}
}
