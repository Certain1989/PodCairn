package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type fixtureHTTP func(*http.Request) (*http.Response, error)

func (f fixtureHTTP) Do(r *http.Request) (*http.Response, error) { return f(r) }
func (f fixtureHTTP) Get(s string) (*http.Response, error) {
	r, e := http.NewRequest("GET", s, nil)
	if e != nil {
		return nil, e
	}
	return f(r)
}
func TestCatalogueIngestQualifiedMP3(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	item := sampleItem("synthetic-ingest", "A synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio")
	item.Enclosure.Length = fmt.Sprint(len(raw))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": []string{"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	var name, finalHash, rawHash, phase string
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.raw_sha256,e.phase FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id`).Scan(&name, &finalHash, &rawHash, &phase)
	}))
	final, e := os.ReadFile(filepath.Join(media, "Example", name))
	catMust(t, e)
	if phase != "archived" || rawHash != catalogueDigest(raw) || finalHash != catalogueDigest(final) || bytes.Equal(raw, final) {
		t.Fatal("invalid recorded publication")
	}
	catalogueCount(t, r.catalogue, "intents", 0)
}
func TestCatalogueAdvisoryLengthIsNotTransportLength(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	item := sampleItem("synthetic-ingest", "A synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio")
	item.Enclosure.Length = "1"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": []string{"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	var name, finalHash, rawHash, phase string
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.raw_sha256,e.phase FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id`).Scan(&name, &finalHash, &rawHash, &phase)
	}))
	final, e := os.ReadFile(filepath.Join(media, "Example", name))
	catMust(t, e)
	if phase != "archived" || rawHash != catalogueDigest(raw) || finalHash != catalogueDigest(final) || bytes.Equal(raw, final) {
		t.Fatal("invalid recorded publication")
	}
	catalogueCount(t, r.catalogue, "intents", 0)
}
func TestCatalogueConditionalScopeTransport(t *testing.T) {
	sent := FeedValidators{ETag: "synthetic"}
	loc := "https://example.invalid/feed"
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != "synthetic" {
			t.Fatal("validator absent")
		}
		return &http.Response{StatusCode: 304, Request: req, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	})
	feed, effective, _, e := fetchScopedCatalogueSnapshot(client, loc, sent)
	catMust(t, e)
	if feed != nil || effective != loc {
		t.Fatal("304 scope")
	}
	redirected := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		r, _ := http.NewRequest("GET", "https://other.invalid/feed", nil)
		return &http.Response{StatusCode: 304, Request: r, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	})
	if _, _, _, e = fetchScopedCatalogueSnapshot(redirected, loc, sent); e == nil {
		t.Fatal("redirected 304 accepted")
	}
}
