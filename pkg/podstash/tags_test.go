package podstash

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bogem/id3v2/v2"
)

func copyTestMP3(t *testing.T, dir string) string {
	t.Helper()
	src, err := os.ReadFile("testdata/episode.mp3")
	if err != nil {
		t.Fatalf("read test mp3: %v", err)
	}
	dst := filepath.Join(dir, "test.mp3")
	if err := os.WriteFile(dst, src, 0644); err != nil {
		t.Fatalf("write test mp3: %v", err)
	}
	return dst
}

func TestWriteID3Tags(t *testing.T) {
	dir := t.TempDir()
	mp3Path := copyTestMP3(t, dir)

	meta := &PodcastMeta{
		Title:  "My Podcast",
		Author: "Test Author",
	}
	ep := &EpisodeEntry{
		Title:       "Episode One",
		PubDate:     time.Date(2025, 3, 15, 0, 0, 0, 0, time.UTC),
		Description: "A great episode about testing.",
	}

	tagged, err := tagScratch(t, mp3Path, meta, ep)
	if err != nil {
		t.Fatalf("TagMP3: %v", err)
	}

	// Read back and verify.
	tag, err := id3v2.Open(tagged, id3v2.Options{Parse: true})
	if err != nil {
		t.Fatalf("open tagged file: %v", err)
	}
	defer tag.Close()

	if tag.Title() != "Episode One" {
		t.Errorf("Title = %q", tag.Title())
	}
	if tag.Album() != "My Podcast" {
		t.Errorf("Album = %q", tag.Album())
	}
	if tag.Artist() != "Test Author" {
		t.Errorf("Artist = %q", tag.Artist())
	}
	if tag.Genre() != "Podcast" {
		t.Errorf("Genre = %q", tag.Genre())
	}
	if tag.Year() != "2025" {
		t.Errorf("Year = %q", tag.Year())
	}

	if len(tag.GetFrames(tag.CommonID("Comments"))) != 0 {
		t.Fatal("comment propagated")
	}

}

func TestWriteID3TagsWithCover(t *testing.T) {
	dir := t.TempDir()
	mp3Path := copyTestMP3(t, dir)

	// Create a fake cover image.
	coverPath := filepath.Join(dir, "cover.jpg")
	coverData := []byte("fake jpeg data for testing")
	os.WriteFile(coverPath, coverData, 0644)

	meta := &PodcastMeta{Title: "Cover Test", Author: "Author"}
	ep := &EpisodeEntry{Title: "With Cover"}

	tagged, err := tagScratch(t, mp3Path, meta, ep)
	if err != nil {
		t.Fatalf("TagMP3: %v", err)
	}

	tag, err := id3v2.Open(tagged, id3v2.Options{Parse: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer tag.Close()

	if len(tag.GetFrames(tag.CommonID("Attached picture"))) != 0 {
		t.Fatal("unqualified image propagated")
	}

}

func TestSkipNonMP3(t *testing.T) {
	dir := t.TempDir()
	m4aPath := filepath.Join(dir, "episode.m4a")
	os.WriteFile(m4aPath, []byte("not an mp3"), 0644)

	meta := &PodcastMeta{Title: "Test"}
	ep := &EpisodeEntry{Title: "Episode"}

	_, err := tagScratch(t, m4aPath, meta, ep)
	if err == nil {
		t.Fatal("non-MP3 accepted")
	}

	// Verify file was not modified.
	data, _ := os.ReadFile(m4aPath)
	if string(data) != "not an mp3" {
		t.Error("non-MP3 file should not be modified")
	}
}

func tagScratch(t *testing.T, source string, meta *PodcastMeta, ep *EpisodeEntry) (string, error) {
	t.Helper()
	src, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return "", err
	}
	out, err := os.CreateTemp(t.TempDir(), "tagged-*.mp3")
	if err != nil {
		return "", err
	}
	defer out.Close()
	err = writeSafeMP3(context.Background(), out, src, st.Size(), meta, ep)
	return out.Name(), err
}
