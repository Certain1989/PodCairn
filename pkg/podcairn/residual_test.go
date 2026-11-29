package podcairn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise the real refresh path. The new index fits, but the metadata
// exceeds its limit before the metadata writer can create a hold marker.
func TestSplitRefreshRedactionSurvivesRestart(t *testing.T) {
	const token = "synthetic-artwork-private-value"
	const oldArt = "https://artwork.invalid/old.jpg"
	const newArt = "https://artwork.invalid/" + token + "/cover.jpg?key=" + token
	const item = `<item><guid>unrelated-id</guid><title>` + token + `</title><enclosure url="https://audio.invalid/recording.mp3" type="audio/mpeg"/></item>`
	makeFeed := func(art, author, desc string) string {
		return `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>` + token + `</title><itunes:author>` + author + `</itunes:author><description>` + desc + `</description><itunes:image href="` + art + `"/>` + item + `</channel></rss>`
	}
	var response atomic.Value
	response.Store(makeFeed(newArt, strings.Repeat("a", maxXMLField), strings.Repeat("d", maxXMLField)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, response.Load().(string))
	}))
	defer srv.Close()
	app, root := testApp(t)
	dir := PodcastDir(root, "test")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m := &PodcastMeta{FeedURL: srv.URL + "/feed", Title: token, Author: token, ImageURL: oldArt}
	if err := SaveMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	if err := SaveIndex(dir, &EpisodeIndex{}); err != nil {
		t.Fatal(err)
	}
	originalMeta, err := os.ReadFile(filepath.Join(dir, metaFilename))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refreshPodcast(context.Background(), srv.Client(), root, "test"); !errors.Is(err, errLegacyState) {
		t.Fatal("metadata cap did not reject refresh", err)
	}
	currentMeta, err := os.ReadFile(filepath.Join(dir, metaFilename))
	if err != nil || !bytes.Equal(originalMeta, currentMeta) {
		t.Fatal("expected old durable meta")
	}
	if _, err := os.Lstat(filepath.Join(dir, metadataHoldName)); !os.IsNotExist(err) {
		t.Fatal("failure should precede the uncertainty marker")
	}
	idx, err := LoadIndex(dir)
	if err != nil || len(idx.Episodes) != 1 || idx.Episodes[0].Title != token || !idx.MetadataHistoryUnknown {
		t.Fatal("new observations not durably guarded", err)
	}
	binding, err := provisionLegacyRoot(root, false)
	if err != nil {
		t.Fatal(err)
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	for pass := range 2 {
		// Reacquire the actual writer lock and use the new root anchor.
		r, err := acquireLegacyRoot(root, false, binding)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer r.Close()
			app.DataDir = r.anchor()
			for _, path := range []string{"/", "/podcasts/" + publicID("test")} {
				w := request(h, protectedRequest("GET", path, nil))
				if w.Code != 200 || strings.Contains(w.Body.String(), token) {
					t.Fatalf("view leaks after restart %d: %d", pass, w.Code)
				}
			}
			w := request(h, postRequest("/opml/export", sessionFor(t, g), nil))
			if w.Code != 200 || strings.Contains(w.Body.String(), token) {
				t.Fatal("export label leaks")
			}
			for _, action := range []string{"list", "show", "export"} {
				var out bytes.Buffer
				req := localRequest{Action: action, Archive: publicID("test"), Confirm: true}
				if err := runLocalCommand(context.Background(), app.DataDir, srv.Client(), req, nil, &out); err != nil || strings.Contains(out.String(), token) {
					t.Fatal("offline output leaks", action, err)
				}
			}
			meta, ep, err := pendingSnapshot(app.DataDir, "test")
			if err != nil || ep == nil || podcastLabel(meta) != "Podcast" || episodeLabel(meta, ep) != "Episode" {
				t.Fatal("pending labels not guarded", err)
			}
		}()
		app.DataDir = root
		if pass == 0 {
			// The next successful feed no longer includes the new artwork
			// locator. Even a successful refresh cannot prove old context.
			response.Store(makeFeed(oldArt, "Author", "Description"))
			if _, err := refreshPodcast(context.Background(), srv.Client(), root, "test"); err != nil {
				t.Fatal("follow-up refresh failed", err)
			}
			next, err := LoadIndex(dir)
			if err != nil || !next.MetadataHistoryUnknown {
				t.Fatal("refresh cleared unknown history", err)
			}
		}
	}
}

func TestUnretainedArtworkContextIsGuarded(t *testing.T) {
	const token = "synthetic-episode-artwork-token"
	for _, art := range []string{
		`<item><guid>unrelated</guid><title>` + token + `</title><enclosure url="https://audio.invalid/recording.mp3"/><itunes:image href="https://artwork.invalid/` + token + `/image.jpg"/></item>`,
		`<image><url>https://artwork.invalid/` + token + `/image.jpg</url></image><item><guid>unrelated</guid><title>` + token + `</title><enclosure url="https://audio.invalid/recording.mp3"/></item>`,
	} {
		xml := `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>` + token + `</title><itunes:image href="https://artwork.invalid/selected.jpg"/>` + art + `</channel></rss>`
		feed, err := ParseFeed([]byte(xml))
		if err != nil {
			t.Fatal(err)
		}
		m := &PodcastMeta{FeedURL: "https://example.invalid/feed", ImageURL: feed.Channel.ImageURL(), Title: token}
		idx := &EpisodeIndex{}
		if _, err := mergeLegacyFeed(m, idx, feed); err != nil {
			t.Fatal(err)
		}
		classifyMetadata(m, idx)
		if !idx.MetadataHistoryUnknown || publicFolderName(m) != "podcast" || episodeLabel(m, &idx.Episodes[0]) != "Episode" {
			t.Fatal("unretained artwork leaked")
		}
		data, err := encodeLegacyIndex(idx)
		if err != nil {
			t.Fatal(err)
		}
		var restored EpisodeIndex
		if err := strictLegacyJSON(data, &restored); err != nil || !restored.MetadataHistoryUnknown {
			t.Fatal("guard lost on roundtrip", err)
		}
	}
}

// A wire-size cap alone would permit millions of empty typed structs. The
// preflight must reject the first excess row without allocating that slice.
func TestLegacyIndexCardinalityBeforeDecode(t *testing.T) {
	_, root := testApp(t)
	seedPodcast(t, root, "test")
	path := filepath.Join(PodcastDir(root, "test"), indexFilename)
	for _, rows := range []int{maxLegacyEpisodes + 1, 2_000_000} {
		t.Run(fmt.Sprint(rows), func(t *testing.T) {
			data := []byte(`{"episodes":[` + strings.Repeat("{},", rows-1) + `{}]}`)
			if len(data) >= maxLegacyJSON {
				t.Fatal("fixture exceeds byte cap")
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			idx, err := LoadIndex(filepath.Dir(path))
			runtime.ReadMemStats(&after)
			if err == nil || idx != nil {
				t.Fatal("oversized index accepted")
			}
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("reader allocated %d bytes for %d input bytes / %d rows", allocated, len(data), rows)
			// Allow buffer growth, token overhead and race instrumentation,
			// not a typed slice for every row. The tight cap+1 case also
			// catches premature allocation of the typed slice.
			if allocated > uint64(len(data))*4+(12<<20) {
				t.Fatal("cardinality rejection allocated excessively", allocated)
			}
			actual, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(actual, data) {
				t.Fatal("held index altered")
			}
		})
	}
	data := []byte(`{"episodes":[` + strings.Repeat("{},", maxLegacyEpisodes-1) + `{}]}`)
	if err := preflightLegacyJSON(data, true); err != nil {
		t.Fatal("exact cap rejected", err)
	}
}

func TestLegacyIndexStructuralPreflight(t *testing.T) {
	for _, input := range []string{
		`{"episodes":null}`, `{"episodes":[]}`, `{"episodes":[],"metadata_history_unknown":true}`, `{"metadata_history_unknown":true,"episodes":[]}`,
	} {
		var idx EpisodeIndex
		if err := strictLegacyJSON([]byte(input), &idx); err != nil {
			t.Fatal("valid index rejected", err)
		}
		if strings.Contains(input, "true") && !idx.MetadataHistoryUnknown {
			t.Fatal("guard not decoded")
		}
	}
	for _, input := range []string{
		`{}`, `{"episodes":{}}`, `{"episodes":[null]}`, `{"episodes":[],"Episodes":[]}`, `{"episodes":[{"guid":"a","GUID":"b"}]}`, `{"episodes":[{"skipped":true,"ſkipped":false}]}`, `{"episodes":[],"metadata_history_unknown":null}`, `{"episodes":[],"metadata_history_unknown":true,"metadata_history_unknown":false}`, `{"episodes":[]} []`, `{"episodes":[]} ` + strings.Repeat("[", 100000) + `0` + strings.Repeat("]", 100000), `{"episodes":[{"guid":` + strings.Repeat("[", 17) + `0` + strings.Repeat("]", 17) + `}]}`, `{"episodes":[{}]`,
	} {
		idx := EpisodeIndex{MetadataHistoryUnknown: true, Episodes: []EpisodeEntry{{GUID: "unchanged"}}}
		if err := strictLegacyJSON([]byte(input), &idx); err == nil || !idx.MetadataHistoryUnknown || len(idx.Episodes) != 1 || idx.Episodes[0].GUID != "unchanged" {
			t.Fatal("structural validation occurred after typed mutation")
		}
	}
}
