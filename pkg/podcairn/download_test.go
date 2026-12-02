package podcairn

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"Episode 1: The Beginning!", "episode-1-the-beginning"},
		{"What's Up? #42", "whats-up-42"},
		{"  spaces  ", "spaces"},
		{"Über Café", "uber-cafe"},
		{"", "episode"},
		{"---", "episode"},
		{"UPPERCASE", "uppercase"},
		{"a/b\\c:d", "abcd"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := SanitizeFilename(tt.input)
			if got != tt.want {
				t.Errorf("SanitizeFilename(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestFileExtFromURL(t *testing.T) {
	tests := []struct {
		url  string
		want string
	}{
		{"https://example.com/episode.mp3", ".mp3"},
		{"https://example.com/episode.m4a", ".m4a"},
		{"https://example.com/episode.ogg", ".ogg"},
		{"https://example.com/episode.mp3?token=abc", ".mp3"},
		{"https://example.com/episode", ".mp3"}, // fallback
		{"", ".mp3"},                            // fallback
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			got := FileExtFromURL(tt.url)
			if got != tt.want {
				t.Errorf("FileExtFromURL(%q) = %q, want %q", tt.url, got, tt.want)
			}
		})
	}
}

func TestEpisodeFilename(t *testing.T) {
	ep := &EpisodeEntry{
		Title:        "My Great Episode!",
		PubDate:      time.Date(2025, 3, 15, 0, 0, 0, 0, time.UTC),
		EnclosureURL: "https://example.com/ep.mp3",
	}
	got := EpisodeFilename(ep)
	want := "2025-03-15-my-great-episode.mp3"
	if got != want {
		t.Errorf("EpisodeFilename = %q, want %q", got, want)
	}
}

func TestEpisodeFilenameNoDate(t *testing.T) {
	ep := &EpisodeEntry{
		Title:        "Undated Episode",
		EnclosureURL: "https://example.com/ep.m4a",
	}
	got := EpisodeFilename(ep)
	want := "0000-00-00-undated-episode.m4a"
	if got != want {
		t.Errorf("EpisodeFilename = %q, want %q", got, want)
	}
}

func TestDownloadEpisode(t *testing.T) {
	content, err := os.ReadFile("testdata/episode.mp3")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(content)
	}))
	defer srv.Close()

	dir := t.TempDir()
	ep := &EpisodeEntry{
		GUID:         "test-001",
		Title:        "Test Episode",
		PubDate:      time.Date(2025, 3, 15, 0, 0, 0, 0, time.UTC),
		EnclosureURL: srv.URL + "/episode.mp3",
	}

	err = downloadScratchEpisode(srv.Client(), dir, ep, nil)
	if err != nil {
		t.Fatalf("DownloadEpisode: %v", err)
	}

	wantFilename := "2025-03-15-test-episode.mp3"
	if ep.Filename != wantFilename {
		t.Fatalf("Filename = %q, want %q", ep.Filename, wantFilename)
	}

	if ep.DownloadedAt.IsZero() {
		t.Error("DownloadedAt should be set")
	}

	// Verify file exists on disk.
	path := filepath.Join(dir, ep.Filename)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("file not found: %v", err)
	}
	if int64(len(data)) != ep.FileSize || len(data) == 0 {
		t.Fatal("final size mismatch")
	}

	// No temp file left behind.
	tmpPath := path + ".tmp"
	if _, err := os.Stat(tmpPath); !errors.Is(err, fs.ErrNotExist) {
		t.Error("temp file should not exist after download")
	}
}

func TestDownloadEpisodeSkipsExisting(t *testing.T) {
	requestMade := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestMade = true
		w.Write([]byte("data"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	ep := &EpisodeEntry{
		GUID:         "test-002",
		Title:        "Already Downloaded",
		Filename:     "existing.mp3",
		EnclosureURL: srv.URL + "/ep.mp3",
	}

	err := downloadScratchEpisode(srv.Client(), dir, ep, nil)
	if !errors.Is(err, errMediaHeld) {
		t.Fatal("claimed missing media must be held")
	}
	if requestMade {
		t.Error("should not make HTTP request for already-downloaded episode")
	}
}

func TestDownloadEpisodeHoldsExistingFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not make HTTP request when file exists on disk")
		w.Write([]byte("data"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	ep := &EpisodeEntry{
		GUID:         "test-003",
		Title:        "Existing File",
		PubDate:      time.Date(2025, 3, 15, 0, 0, 0, 0, time.UTC),
		EnclosureURL: srv.URL + "/ep.mp3",
	}

	// Pre-create the file on disk.
	filename := EpisodeFilename(ep)
	os.WriteFile(filepath.Join(dir, filename), []byte("existing content"), 0644)

	err := downloadScratchEpisode(srv.Client(), dir, ep, nil)
	if !errors.Is(err, errOccupied) || ep.Filename != "" || ep.FileSize != 0 {
		t.Fatal("unknown file adopted")
	}
	data, _ := os.ReadFile(filepath.Join(dir, filename))
	if string(data) != "existing content" {
		t.Fatal("existing bytes changed")
	}
}

func TestDownloadCoverImage(t *testing.T) {
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 10, 10)), nil)
	content := buf.Bytes()
	requestCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(content)
	}))
	defer srv.Close()

	dir := t.TempDir()
	err := downloadScratchCover(srv.Client(), dir, srv.URL+"/cover.jpg")
	if err != nil {
		t.Fatalf("DownloadCoverImage: %v", err)
	}
	if requestCount != 1 {
		t.Fatalf("expected 1 request, got %d", requestCount)
	}

	data, err := os.ReadFile(filepath.Join(dir, coverFilename))
	if err != nil {
		t.Fatalf("cover file not found: %v", err)
	}
	if _, e := jpeg.Decode(bytes.NewReader(data)); e != nil {
		t.Fatal(e)
	}

	// Calling again should skip (file exists) without contacting the server.
	err = downloadScratchCover(srv.Client(), dir, srv.URL+"/cover.jpg")
	if !errors.Is(err, errOccupied) {
		t.Fatalf("second DownloadCoverImage: %v", err)
	}
	if requestCount != 1 {
		t.Errorf("expected no additional requests, got %d total", requestCount)
	}
}

func TestDownloadCoverImageEmpty(t *testing.T) {
	err := downloadScratchCover(http.DefaultClient, t.TempDir(), "")
	if err != nil {
		t.Errorf("expected no error for empty URL, got: %v", err)
	}
}

func TestDownloadPending(t *testing.T) {
	content, e := os.ReadFile("testdata/episode.mp3")
	if e != nil {
		t.Fatal(e)
	}
	generation := uint64(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(content)
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	os.MkdirAll(filepath.Join(dataDir, podcastsDir), 0755)

	// Create an active podcast with a pending episode.
	activeDir := filepath.Join(dataDir, podcastsDir, "active-pod")
	os.MkdirAll(activeDir, 0755)
	SaveMeta(activeDir, &PodcastMeta{
		FeedURL: "https://example.com/active",
		Title:   "active-pod",
	})
	SaveIndex(activeDir, &EpisodeIndex{
		Episodes: []EpisodeEntry{
			{
				GUID:                "ep1",
				Title:               "Pending Episode",
				ConfirmedGeneration: &generation,
				PubDate:             time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
				EnclosureURL:        srv.URL + "/ep.mp3",
			},
		},
	})

	// Create a paused podcast — its episodes should NOT be downloaded.
	pausedDir := filepath.Join(dataDir, podcastsDir, "paused-pod")
	os.MkdirAll(pausedDir, 0755)
	SaveMeta(pausedDir, &PodcastMeta{
		FeedURL: "https://example.com/paused",
		Title:   "paused-pod",
		Paused:  true,
	})
	SaveIndex(pausedDir, &EpisodeIndex{
		Episodes: []EpisodeEntry{
			{
				GUID:         "ep-paused",
				Title:        "Paused Episode",
				PubDate:      time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
				EnclosureURL: srv.URL + "/paused.mp3",
			},
		},
	})

	err := downloadPendingFixture(srv.Client(), dataDir, 2)
	if err != nil {
		t.Fatalf("DownloadPending: %v", err)
	}

	// Active podcast episode should be downloaded.
	activeIdx, err := LoadIndex(activeDir)
	if err != nil {
		t.Fatalf("LoadIndex active: %v", err)
	}
	if len(activeIdx.Episodes) != 1 {
		t.Fatalf("got %d episodes, want 1", len(activeIdx.Episodes))
	}
	if activeIdx.Episodes[0].Filename == "" {
		t.Error("active episode should have been downloaded")
	}

	// Paused podcast episode should NOT be downloaded.
	pausedIdx, err := LoadIndex(pausedDir)
	if err != nil {
		t.Fatalf("LoadIndex paused: %v", err)
	}
	if pausedIdx.Episodes[0].Filename != "" {
		t.Errorf("paused episode should not be downloaded, got Filename = %q", pausedIdx.Episodes[0].Filename)
	}
}

func TestDownloadPendingSkipsPaused(t *testing.T) {
	requestCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Write([]byte("data"))
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	os.MkdirAll(filepath.Join(dataDir, podcastsDir), 0755)

	// Only a paused podcast exists.
	dir := filepath.Join(dataDir, podcastsDir, "only-paused")
	os.MkdirAll(dir, 0755)
	SaveMeta(dir, &PodcastMeta{
		FeedURL: "https://example.com/paused",
		Title:   "only-paused",
		Paused:  true,
	})
	SaveIndex(dir, &EpisodeIndex{
		Episodes: []EpisodeEntry{
			{GUID: "ep1", Title: "Ep", EnclosureURL: srv.URL + "/ep.mp3"},
		},
	})

	err := downloadPendingFixture(srv.Client(), dataDir, 2)
	if err != nil {
		t.Fatalf("DownloadPending: %v", err)
	}
	if requestCount != 0 {
		t.Errorf("expected 0 HTTP requests for paused podcast, got %d", requestCount)
	}
}

func TestDownloadEpisodeHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "server error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ep := &EpisodeEntry{
		GUID:         "err-001",
		Title:        "Error Episode",
		EnclosureURL: srv.URL + "/ep.mp3",
	}

	err := downloadScratchEpisode(srv.Client(), t.TempDir(), ep, nil)
	if err == nil {
		t.Fatal("expected error for HTTP 500 response")
	}
	if err.Error() != "media HTTP status rejected" {
		t.Fatal("unexpected error")
	}
}

func TestDownloadEpisodeEmptyURL(t *testing.T) {
	ep := &EpisodeEntry{
		GUID:  "empty-url",
		Title: "No URL Episode",
	}

	err := downloadScratchEpisode(http.DefaultClient, t.TempDir(), ep, nil)
	if err == nil {
		t.Fatal("expected error for empty enclosure URL")
	}
	if !errors.Is(err, errMediaHeld) {
		t.Fatal("missing locator not held")
	}
}

func TestDownloadEpisodeNetworkError(t *testing.T) {
	// Create a listener, get the URL, then close it to simulate a connection refused.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadURL := "http://" + listener.Addr().String() + "/ep.mp3"
	listener.Close()

	dir := t.TempDir()
	ep := &EpisodeEntry{
		GUID:         "net-err",
		Title:        "Network Error",
		PubDate:      time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		EnclosureURL: deadURL,
	}

	err = downloadScratchEpisode(http.DefaultClient, dir, ep, nil)
	if err == nil {
		t.Fatal("expected error for network failure")
	}

	// Verify no temp file is left behind.
	filename := EpisodeFilename(ep)
	tmpPath := filepath.Join(dir, filename+".tmp")
	if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, fs.ErrNotExist) {
		t.Error("temp file should not exist after network error")
	}
}

// Synthetic scratch fixture helpers, deliberately absent from the production
// API. Runtime acquisition always records the index through commitPrepared.
func downloadScratchEpisode(client HTTPClient, dir string, ep *EpisodeEntry, meta *PodcastMeta) error {
	if meta == nil {
		meta = &PodcastMeta{Title: "Podcast"}
	}
	p, err := prepareEpisode(context.Background(), client, dir, ep, meta)
	if err != nil {
		return err
	}
	defer p.close()
	if err := p.stage.publish("final.mp3", p.filename); err != nil {
		return err
	}
	if err := p.close(); err != nil {
		return err
	}
	ep.Filename = p.filename
	ep.DownloadedAt = time.Now().UTC()
	ep.FileSize = p.size
	return nil
}
func downloadScratchCover(client HTTPClient, dir, locator string) error {
	if locator == "" {
		return nil
	}
	s, err := prepareCover(client, dir, locator)
	if err != nil {
		return err
	}
	e := s.publish("cover", coverFilename)
	cleanup := s.closeOwned("cover")
	if e != nil {
		return e
	}
	return cleanup
}
func downloadPendingFixture(client HTTPClient, dir string, workers int) error {
	list, err := ListPodcasts(dir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	// This fixture exercises pending/paused scheduling, not host disk admission.
	// Supply deterministic capacity to avoid a TryLock refusal when its two
	// workers contend for the process-wide real-device ledger.
	budget := &passBudget{space: func() (int64, int64, error) { return 16 << 30, 32 << 30, nil }}
	for _, ok := range downloadPassControlled(ctx, client, dir, workers, budget, list, func(string) (context.Context, func()) { return ctx, func() {} }) {
		if !ok {
			return errMediaHeld
		}
	}
	return nil
}
