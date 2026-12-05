package podcairn

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The full browser forms scenario submits two distinct RSS locators and the
// same OPML file twice. Its targeted worker must leave these unrelated jobs
// queued, with the duplicate import coalesced into the original admission.
func browserSubscriptionLocators() []string {
	return []string{
		"https://add.invalid/feed?token=" + strings.Repeat("x", 400),
		"https://import.invalid/feed",
		"https://inline.invalid/feed?token=synthetic-secret",
	}
}

func assertBrowserSubscriptionAdmissions(t *testing.T, s *archiveScheduler) {
	t.Helper()
	want := browserSubscriptionLocators()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) != len(want) {
		t.Fatalf("unexpected subscription queue length: got %d, want %d", len(s.queue), len(want))
	}
	seen := make(map[string]bool, len(want))
	for i, job := range s.queue {
		if job.kind != "add" || job.locator != want[i] || job.strictMetadata || !validRootBinding(job.id) || seen[job.id] || s.status[job.id] != "queued" || s.keys[job.key()] != job.id {
			t.Fatalf("subscription admission %d missing, duplicated, reordered or not queued", i+1)
		}
		seen[job.id] = true
	}
}

func TestBrowserSubscriptionAdmissions(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	app.Client = fixtureHTTP(func(r *http.Request) (*http.Response, error) {
		t.Fatal("queued subscription contacted upstream")
		return nil, nil
	})
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	want := browserSubscriptionLocators()
	if w := request(h, postRequest("/podcasts", s, url.Values{"url": {want[0]}})); w.Code != http.StatusAccepted {
		t.Fatalf("native subscription admission: %d", w.Code)
	}
	importRequest := func(inline bool) *http.Request {
		t.Helper()
		var b bytes.Buffer
		m := multipart.NewWriter(&b)
		catMust(t, m.WriteField("csrf", s.token))
		f, e := m.CreateFormFile("opml", "synthetic.opml")
		catMust(t, e)
		_, e = io.WriteString(f, `<opml><body><outline xmlUrl="`+want[1]+`"/></body></opml>`)
		catMust(t, e)
		catMust(t, m.Close())
		r := protectedRequest("POST", "/opml/import", &b)
		r.Header.Set("Content-Type", m.FormDataContentType())
		r.AddCookie(s.cookie)
		if inline {
			r.Header.Set("Accept", "application/json")
		}
		return r
	}
	if w := request(h, importRequest(false)); w.Code != http.StatusAccepted || len(app.scheduler.queue) != 2 {
		t.Fatalf("native OPML admission: %d", w.Code)
	}
	originalImport := app.scheduler.queue[1].id
	p := inlineReply(t, inlinePost(h, "/podcasts", s, url.Values{"url": {want[2]}}), http.StatusAccepted)
	if p.Kind != "add" || len(p.Jobs) != 1 {
		t.Fatal("inline subscription admission missing")
	}
	p = inlineReply(t, request(h, importRequest(true)), http.StatusAccepted)
	if p.Kind != "add" || len(p.Jobs) != 1 || p.Jobs[0] != originalImport {
		t.Fatal("repeated OPML import did not coalesce")
	}
	assertBrowserSubscriptionAdmissions(t, app.scheduler)
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
}
