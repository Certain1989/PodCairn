package podcairn

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestManagementRefusalDocuments(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	base := "/podcasts/" + publicID(id)
	calls := 0
	app.Client = fixtureHTTP(func(r *http.Request) (*http.Response, error) {
		calls++
		return syntheticResponse(r, []byte(nativeManagementFeed), "application/rss+xml"), nil
	})
	before, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	check := func(w *httptest.ResponseRecorder, status int, reason, theme string) {
		t.Helper()
		body := w.Body.String()
		if w.Code != status || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("X-Frame-Options") != "DENY" || len(w.Result().Cookies()) != 0 {
			t.Fatal("refusal status or security policy changed", w.Code, w.Header())
		}
		for _, required := range []string{reason, `data-theme="` + theme + `"`, `href="/static/favicon.svg"`, `href="/problems"`, `aria-labelledby="refusal-reason"`, `href="#main-content"`} {
			if !strings.Contains(body, required) {
				t.Fatal("missing refusal presentation", required)
			}
		}
		for _, forbidden := range []string{`<form`, `synthetic-secret`, `synthetic-guid`, `https://example.invalid/`, `name="confirm"`, s.token, `tampered-marker`} {
			if strings.Contains(body, forbidden) {
				t.Fatal("refusal exposed capability or private material")
			}
		}
	}
	get := func(path, theme string) *http.Request {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(s.cookie)
		r.AddCookie(&http.Cookie{Name: themeCookie, Value: theme})
		return r
	}
	for _, theme := range []string{"system", "dark", "light"} {
		check(request(h, get(base+"/reconciliation/tampered-marker", theme)), 409, "This preview has expired. Start it again.", theme)
	}
	p := reconciliationPreview{session: s.token, podcast: id, rows: []reconciliationRow{{ID: "synthetic-entry", Distinct: true}}}
	token, e := app.reconciliations.put(p)
	catMust(t, e)
	path := base + "/reconciliation/" + token
	check(request(h, get(path+"?page=-1", "system")), 400, "This page of the preview doesn’t exist.", "system")
	check(request(h, postRequest(path, s, url.Values{"action": {"apply"}})), 400, "Tick the confirmation, then try again.", "system")
	app.reconciliations.busy.Store(true)
	check(request(h, postRequest(path, s, url.Values{"action": {"apply"}, "confirm": {"yes"}})), 429, "PodCairn is busy with another comparison. Try again shortly.", "system")
	app.reconciliations.busy.Store(false)
	check(request(h, postRequest(path, s, url.Values{"action": {"distinct"}, "confirm": {"yes"}, "entry": {"tampered-marker"}})), 400, "The selected episodes can’t be used. Start the preview again.", "system")
	check(request(h, postRequest(path, s, url.Values{"action": {"apply"}, "confirm": {"yes"}})), 409, "This preview has expired. Start it again.", "system")
	token, e = app.reconciliations.put(p)
	catMust(t, e)
	app.reconciliations.mu.Lock()
	p = app.reconciliations.entries[token]
	p.expires = time.Now().Add(-time.Second)
	app.reconciliations.entries[token] = p
	app.reconciliations.mu.Unlock()
	check(request(h, get(base+"/reconciliation/"+token, "dark")), 409, "This preview has expired. Start it again.", "dark")
	plain := get(base+"/reconciliation/tampered-marker", "dark")
	plain.Header.Set("Accept", "application/json")
	w := request(h, plain)
	if w.Code != 409 || w.Body.String() != "This preview has expired. Start it again.\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("script-facing error contract changed")
	}
	denied := postRequest(path, testSession{s.cookie, "bad"}, url.Values{"action": {"apply"}, "confirm": {"yes"}})
	if w = request(h, denied); w.Code != 403 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("CSRF refusal changed")
	}
	after, e := loadCatalogueMeta(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	if calls != 0 || before.Generation != after.Generation || before.SourceGeneration != after.SourceGeneration || before.FeedURL != after.FeedURL {
		t.Fatal("refusal contacted publisher or mutated authority")
	}
	catalogueCount(t, app.Roots.catalogue, "publisher_identity_links", 0)
}
