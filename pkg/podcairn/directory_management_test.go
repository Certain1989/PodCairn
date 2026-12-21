package podcairn

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDirectoryManagementConfirmation(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	other := sessionFor(t, g)
	app.directory = newDirectoryLookup(Config{DirectoryApple: "true"})
	directoryCalls, feedCalls := 0, 0
	app.directory.client.Transport = directoryTestTransport(func(r *http.Request) (*http.Response, error) {
		directoryCalls++
		if r.URL.Host != "itunes.apple.com" || r.URL.Query().Get("term") != "Field Notes" || strings.Contains(r.URL.String(), "synthetic-secret") {
			t.Fatal("directory request contains archive data")
		}
		return directoryTestResponse(r, 200, `{"results":[{"kind":"podcast","trackName":"Directory label","artistName":"<script>unsafe</script>","feedUrl":"https://publisher.example/rss"},{"kind":"podcast","trackName":"Private feed","feedUrl":"https://example.invalid/feed?token=synthetic-secret"},{"kind":"podcast","trackName":"No feed"},{"kind":"podcast","trackName":"Other show","feedUrl":"https://another.example/rss"}]}`), nil
	})
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		feedCalls++
		if req.URL.String() != "https://publisher.example/rss" || req.Header.Get("Authorization") != "" || req.Header.Get("X-Auth-Key") != "" {
			t.Fatal("unselected feed or directory credentials sent")
		}
		return syntheticResponse(req, []byte(`<rss><channel><title>Original publisher title</title><item><guid>new-guid</guid><title>Episode</title><enclosure url="https://publisher.example/audio.mp3" type="audio/mpeg"/></item></channel></rss>`), "application/rss+xml"), nil
	})
	form := func() url.Values { return url.Values{"query": {"Field Notes"}, "country": {"DE"}, "provider": {"all"}} }
	w := request(h, protectedRequest("GET", "/add", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Search public directories") {
		t.Fatal("missing enabled search form")
	}
	r := postRequest("/add/search", s, form())
	r.Header.Del("Authorization")
	if w = request(h, r); w.Code != 401 {
		t.Fatal("unauthenticated search admitted")
	}
	r = postRequest("/add/search", testSession{s.cookie, "wrong"}, form())
	if w = request(h, r); w.Code != 403 {
		t.Fatal("invalid CSRF admitted")
	}
	if directoryCalls != 0 || feedCalls != 0 {
		t.Fatal("background search or fetch")
	}
	w = request(h, postRequest("/add/search", s, form()))
	if w.Code != 200 {
		t.Fatalf("search status %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "Directory label") || strings.Contains(body, "<script>unsafe") || strings.Contains(body, "publisher.example/rss") || strings.Contains(body, "synthetic-secret") || !strings.Contains(body, "Original public RSS unavailable") {
		t.Fatal("unsafe or incomplete search presentation")
	}
	token := managementHidden(t, body, "choice")
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
	if directoryCalls != 1 || feedCalls != 0 || len(app.scheduler.queue) != 0 {
		t.Fatal("search changed archive or fetched a feed")
	}
	confirm := func(v string) url.Values { return url.Values{"choice": {v}, "confirm": {"yes"}} }
	preview := func(v string) url.Values { return url.Values{"choice": {v}} }
	if w = request(h, postRequest("/add/confirm", s, confirm(token))); w.Code != 409 {
		t.Fatal("confirmation bypassed preview")
	}
	if w = request(h, postRequest("/add/preview", other, preview(token))); w.Code != 409 {
		t.Fatal("cross-session choice admitted")
	}
	w = request(h, postRequest("/add/preview", s, preview(token)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Original publisher title") || strings.Contains(w.Body.String(), "publisher.example/rss") {
		t.Fatalf("bad original feed preview status %d", w.Code)
	}
	token = managementHidden(t, w.Body.String(), "choice")
	if directoryCalls != 1 || feedCalls != 1 || len(app.scheduler.queue) != 0 {
		t.Fatal("preview mutated or used directory")
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
	if w = request(h, postRequest("/add/confirm", s, confirm(token))); w.Code != 202 || len(app.scheduler.queue) != 1 {
		t.Fatalf("confirmation not queued status %d", w.Code)
	}
	if w = request(h, postRequest("/add/confirm", s, confirm(token))); w.Code != 409 {
		t.Fatal("replay admitted")
	}
	job := app.scheduler.queue[0]
	if job.kind != "add" || job.locator != "https://publisher.example/rss" {
		t.Fatal("did not reuse subscription path")
	}
	app.scheduler.runJob(job)
	catalogueCount(t, app.Roots.catalogue, "podcasts", 2)
	if directoryCalls != 1 || feedCalls != 2 {
		t.Fatal("subscription depended on directory")
	}
	// Search again once the rate interval has passed, using the test clock seam
	// only to advance this provider's local rate admission.
	app.directory.next["Apple Podcasts"] = time.Time{}
	w = request(h, postRequest("/add/search", s, form()))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Already subscribed") {
		t.Fatal("exact existing source not marked")
	}
	app.directory = nil
	if w = request(h, protectedRequest("GET", "/add", nil)); w.Code != 200 || strings.Contains(w.Body.String(), "Search public directories") || !strings.Contains(w.Body.String(), "Add by RSS URL") || !strings.Contains(w.Body.String(), "Import OPML") {
		t.Fatal("disabled directory affected manual add")
	}
}

func TestDirectoryCredentialAndChoiceBounds(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	secret := filepath.Join(dir, "secret")
	catMust(t, os.WriteFile(key, []byte("synthetic-key\n"), 0600))
	catMust(t, os.WriteFile(secret, []byte("synthetic-secret\n"), 0600))
	cfg := Config{DirectoryIndexKeyFile: key, DirectoryIndexSecretFile: secret}
	d := newDirectoryLookup(cfg)
	if d == nil || len(d.providers) != 1 {
		t.Fatal("valid external credentials unavailable")
	}
	if cfg2 := cfg; newDirectoryLookup(Config{DirectoryIndexKeyFile: cfg2.DirectoryIndexKeyFile, DirectoryIndexSecretFile: cfg2.DirectoryIndexSecretFile, ConfigDir: dir}) != nil {
		t.Fatal("archive-contained credential accepted")
	}
	catMust(t, os.Chmod(secret, 0644))
	if newDirectoryLookup(cfg) != nil {
		t.Fatal("public secret accepted")
	}
	catMust(t, os.Chmod(secret, 0600))
	link := filepath.Join(dir, "link")
	catMust(t, os.Symlink(secret, link))
	cfg.DirectoryIndexSecretFile = link
	if newDirectoryLookup(cfg) != nil {
		t.Fatal("symlink credential accepted")
	}
	var choices feedChoices
	for i := 0; i < directoryChoiceLimit+1; i++ {
		_, e := choices.putChoice("session", "https://publisher.example/rss", false, subscriptionOptions{})
		catMust(t, e)
	}
	if len(choices.choices) != directoryChoiceLimit {
		t.Fatal("unbounded transient choices")
	}
	token, e := choices.putChoice("other", "https://publisher.example/rss", true, subscriptionOptions{})
	catMust(t, e)
	p := choices.choices[token]
	p.expires = time.Now().Add(-time.Second)
	choices.choices[token] = p
	if _, ok := choices.takeChoice("other", token, true); ok {
		t.Fatal("expired choice admitted")
	}
	if _, e = d.search(t.Context(), "Field Notes", "DE", "unconfigured"); e == nil {
		t.Fatal("unknown provider admitted")
	}
}
