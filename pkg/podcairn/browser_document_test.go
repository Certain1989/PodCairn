package podcairn

import (
	"bytes"
	"context"
	"html/template"
	"io"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func browserDocumentApp(t *testing.T) *App {
	t.Helper()
	roots, _, _ := syntheticArchive(t)
	seedCatalogue(t, roots.catalogue)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	app := &App{Roots: roots, DataDir: anchorDir(roots.media), Client: newCheckedClient(ctx), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	return app
}

func TestManagementBrowserDocuments(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	// Ordinary assets, health requests and HEAD must never replace a form's session.
	for _, item := range []struct{ method, path string }{{"GET", "/static/favicon.svg"}, {"GET", "/static/style.css"}, {"GET", "/static/oat.min.css"}, {"GET", "/static/management.js"}, {"GET", "/healthz"}, {"GET", "/podcasts/" + publicID(testPodcastID) + "/cover.jpg"}, {"HEAD", "/add"}} {
		w := request(h, protectedRequest(item.method, item.path, nil))
		if w.Code != 200 || len(w.Result().Cookies()) != 0 {
			t.Fatalf("non-document %s %s status=%d cookies=%d", item.method, item.path, w.Code, len(w.Result().Cookies()))
		}
	}
	removed := request(h, protectedRequest("GET", "/static/oat.min.js", nil))
	if removed.Code != http.StatusNotFound || len(removed.Result().Cookies()) != 0 {
		t.Fatal("removed script served or session issued")
	}
	icon := request(h, protectedRequest("GET", "/static/favicon.svg", nil))
	if icon.Code != 200 || icon.Header().Get("Content-Type") != "image/svg+xml" || icon.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(icon.Body.String(), `<svg xmlns="http://www.w3.org/2000/svg"`) {
		t.Fatal("favicon content or policy")
	}
	home := request(h, protectedRequest("GET", "/", nil))
	cookies := home.Result().Cookies()
	if home.Code != 200 || len(cookies) != 1 {
		t.Fatal("document session unavailable")
	}
	get := func(path string) *http.Request {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(cookies[0])
		return r
	}
	add := request(h, get("/add"))
	for _, w := range []string{home.Body.String(), add.Body.String()} {
		if !strings.Contains(w, `href="/static/favicon.svg"`) || !strings.Contains(w, "<style>") || !strings.Contains(w, ".add-panels") || !strings.Contains(w, ".archive-grid") || strings.Contains(w, `rel="stylesheet"`) || strings.Contains(w, `/static/oat.min.js`) || !strings.Contains(w, `<script src="/static/management.js" defer></script>`) {
			t.Fatal("document lacks shared embedded styles")
		}
	}
	for _, doc := range []string{home.Body.String(), add.Body.String()} {
		for _, required := range []string{`<details class="header-tools" id="management-tools">`, `<summary>Tools &amp; preferences</summary>`, `method="POST" action="/opml/export"`, `aria-describedby="opml-export-warning"`, `Contains private subscription URLs`, `href="/backup"`, `href="#main-content"`} {
			if !strings.Contains(doc, required) {
				t.Fatalf("management navigation missing %s", required)
			}
		}
	}
	if !strings.Contains(home.Body.String(), `class="container app-main workspace"`) || !strings.Contains(add.Body.String(), `class="container app-main reading"`) {
		t.Fatal("document measure does not match page purpose")
	}
	if home.Header().Get("Referrer-Policy") != "same-origin" || add.Header().Get("Referrer-Policy") != "same-origin" || add.Code != 200 || len(add.Result().Cookies()) != 0 || !strings.Contains(add.Body.String(), `<textarea class="feed-url"`) {
		t.Fatal("add page policy/session/layout")
	}
	token := g.sessionToken(get("/add"), netip.MustParseAddr("192.0.2.1"), time.Now())
	if token == "" || !strings.Contains(add.Body.String(), token) {
		t.Fatal("form session missing")
	}
	s := testSession{cookies[0], token}
	// Never accept null, absent, foreign or duplicate origins even with a valid session/token.
	for _, origin := range []string{"null", "", "https://other.invalid"} {
		r := postRequest("/podcasts", s, url.Values{"url": {"https://add.invalid/feed"}})
		if origin == "" {
			r.Header.Del("Origin")
		} else {
			r.Header.Set("Origin", origin)
		}
		if w := request(h, r); w.Code != 403 {
			t.Fatal("invalid origin accepted")
		}
	}
	r := postRequest("/podcasts", s, url.Values{"url": {"https://add.invalid/feed"}})
	r.Header.Add("Origin", g.origin)
	if w := request(h, r); w.Code != 403 {
		t.Fatal("duplicate origin accepted")
	}
	if w := request(h, postRequest("/podcasts", testSession{cookies[0], "wrong"}, url.Values{"url": {"https://add.invalid/feed"}})); w.Code != 403 {
		t.Fatal("incorrect token accepted")
	}
	if len(app.scheduler.queue) != 0 {
		t.Fatal("denied form enqueued work")
	}
	r = postRequest("/podcasts", s, url.Values{"url": {"https://add.invalid/feed?token=" + strings.Repeat("x", 300)}})
	accepted := request(h, r)
	if accepted.Code != 202 || accepted.Header().Get("Referrer-Policy") != "same-origin" || !strings.Contains(accepted.Body.String(), "Jobs accepted") || strings.Contains(accepted.Body.String(), strings.Repeat("x", 300)) {
		t.Fatal("valid add or response policy failed")
	}
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	catMust(t, m.WriteField("csrf", token))
	f, e := m.CreateFormFile("opml", "synthetic.opml")
	catMust(t, e)
	_, e = io.WriteString(f, `<opml><body><outline xmlUrl="https://import.invalid/feed"/></body></opml>`)
	catMust(t, e)
	catMust(t, m.Close())
	r = protectedRequest("POST", "/opml/import", &b)
	r.Header.Set("Content-Type", m.FormDataContentType())
	r.AddCookie(cookies[0])
	if w := request(h, r); w.Code != 202 || w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatal("valid import failed")
	}
	r = postRequest("/opml/export", s, nil)
	r.Header.Del("Origin")
	r.Header.Set("Referer", g.origin+"/add")
	exported := request(h, r)
	if exported.Code != 200 || exported.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(exported.Header().Get("Content-Disposition"), "attachment") || !strings.Contains(exported.Body.String(), "https://example.invalid/feed") {
		t.Fatal("valid export failed")
	}
	jobPath := "/jobs/" + app.scheduler.queue[0].id
	plain := request(h, get(jobPath))
	if plain.Code != 200 || plain.Header().Get("Referrer-Policy") != "no-referrer" || !strings.HasPrefix(plain.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("plain job status changed")
	}
	// A fresh request must receive a cookie only with a successful HTML document.
	for _, tc := range []struct {
		path, accept    string
		status, cookies int
	}{
		{jobPath, "text/plain", 200, 0},
		{jobPath, "", 200, 0},
		{"/jobs/invalid", "text/html", 404, 0},
		{"/jobs/" + strings.Repeat("0", 32), "text/html", 404, 0},
		{"/add?unexpected=1", "text/html", 400, 0},
		{"/podcasts/invalid", "text/html", 404, 0},
		{jobPath, "text/html", 200, 1},
	} {
		r := protectedRequest("GET", tc.path, nil)
		r.Header.Set("Accept", tc.accept)
		w := request(h, r)
		issued := w.Result().Cookies()
		if w.Code != tc.status || len(issued) != tc.cookies {
			t.Fatalf("GET %s (%s): status=%d cookies=%d; want %d/%d", tc.path, tc.accept, w.Code, len(issued), tc.status, tc.cookies)
		}
		if tc.cookies == 1 {
			r.AddCookie(issued[0])
			token := g.sessionToken(r, netip.MustParseAddr("192.0.2.1"), time.Now())
			if token == "" || !strings.Contains(w.Body.String(), token) || w.Header().Get("Referrer-Policy") != "same-origin" {
				t.Fatal("new document session does not match rendered form")
			}
		} else if w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatal("non-document response referrer policy changed")
		}
	}
	jobReq := get(jobPath)
	jobReq.Header.Set("Accept", "text/html")
	job := request(h, jobReq)
	if job.Code != 200 || job.Header().Get("Referrer-Policy") != "same-origin" || !strings.Contains(job.Body.String(), "<h1>Job status</h1>") || !strings.Contains(job.Body.String(), "<style>") {
		t.Fatal("browser job status styling missing")
	}
	if len(app.scheduler.queue) != 2 {
		t.Fatal("unexpected queue state")
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
}

func TestFailedDocumentDoesNotIssueSession(t *testing.T) {
	app := browserDocumentApp(t)
	// Force a template execution error after a provisional session exists.
	app.Tmpl["add.html"] = template.Must(template.New("layout.html").Parse(`{{.MissingField}}`))
	g := testGate(t, app)
	w := request(g.middleware(app.routes()), protectedRequest("GET", "/add", nil))
	if w.Code != 500 || len(w.Result().Cookies()) != 0 || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("failed render issued a session or changed response policy")
	}
}
