package podcairn

import (
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestReadableErrorPages(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := app.readableErrors(g.middleware(app.routes()))
	s := sessionFor(t, g)
	podcast := "/podcasts/" + publicID(id)
	const browser = "text/html,application/xhtml+xml,*/*;q=0.8"
	get := func(path string) *http.Request {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(s.cookie)
		r.AddCookie(&http.Cookie{Name: themeCookie, Value: "dark"})
		return r
	}
	for _, tc := range []struct {
		r          *http.Request
		status     int
		text, back string
	}{
		{get("/explorer?unknown=1"), 400, "Invalid explorer filters.", "/explorer"},
		{get("/podcasts/p-00000000000000000000000000000009"), 404, "This page does not exist.", "/"},
		{postRequest("/theme", s, url.Values{"theme": {"other"}}), 400, "Invalid theme.", "/"},
		{postRequest(podcast+"/requalify/"+strings.Repeat("a", 32), s, url.Values{}), 400, "Confirmation required.", podcast},
		{postRequest("/bulk", testSession{s.cookie, "bad"}, url.Values{}), 403, "opened too long ago", "/bulk"},
	} {
		w := request(h, tc.r)
		if w.Code != tc.status || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Fatal("plain-text contract changed", tc.r.URL, w.Code, w.Header())
		}
		// The body was read; repeat the request as a browser.
		r := tc.r.Clone(t.Context())
		if tc.r.Method == "POST" {
			token := s.token
			if tc.status == 403 {
				token = "bad"
			}
			form := url.Values{}
			if tc.r.URL.Path == "/theme" {
				form.Set("theme", "other")
			}
			r = postRequest(tc.r.URL.Path, testSession{s.cookie, token}, form)
		} else {
			r = get(strings.TrimPrefix(tc.r.URL.RequestURI(), "https://podcairn.invalid"))
		}
		r.Header.Set("Accept", browser)
		w = request(h, r)
		body := w.Body.String()
		if w.Code != tc.status || w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(body, tc.text) || !strings.Contains(body, `href="`+tc.back+`">Go back`) {
			t.Fatal("error without page layout", r.URL, w.Code, w.Header(), body)
		}
		if r.Method == "GET" && !strings.Contains(body, `data-theme="dark"`) {
			t.Fatal("theme lost")
		}
	}
	// Nothing is shown before sign-in, and successful pages pass unchanged.
	foreign := get("/explorer?unknown=1")
	foreign.Header.Set("Accept", browser)
	foreign.RemoteAddr = "192.0.2.77:1"
	if w := request(h, foreign); w.Code < 400 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("page layout before sign-in", w.Code)
	}
	good := get("/explorer")
	good.Header.Set("Accept", browser)
	if w := request(h, good); w.Code != 200 || !strings.Contains(w.Body.String(), "Episodes") {
		t.Fatal("ordinary page changed", w.Code)
	}
}

// Only fixed texts reach the page, and each of them is still in use.
func TestErrorSentenceFixedTexts(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 409, 413, 429, 500, 503} {
		if v := errorSentence(status, "open /config/private.example: denied"); strings.Contains(v, "private") || !strings.HasSuffix(v, ".") {
			t.Error(status, v)
		}
	}
	files, e := filepath.Glob("*.go")
	catMust(t, e)
	var source strings.Builder
	for _, f := range files {
		if f == "error_pages.go" || strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, e := os.ReadFile(f)
		catMust(t, e)
		source.Write(b)
	}
	for _, text := range errorTexts {
		if !strings.Contains(source.String(), strconv.Quote(text)) {
			t.Error("unused text", text)
		}
	}
}

func TestRequalifyRefusalExplained(t *testing.T) {
	app, id := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := app.readableErrors(g.middleware(app.routes()))
	s := sessionFor(t, g)
	j, e := nextCatalogueJob(t.Context(), app.Roots.catalogue, id)
	catMust(t, e)
	exec := func(query string, args ...any) {
		t.Helper()
		catMust(t, app.Roots.catalogue.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }))
	}
	path := "/podcasts/" + publicID(id) + "/requalify/" + j.id
	get := func() string {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(s.cookie)
		r.Header.Set("Accept", "text/html")
		w := request(h, r)
		if w.Code != 409 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
			t.Fatal("wrong refusal", w.Code)
		}
		return w.Body.String()
	}
	if body := get(); !strings.Contains(body, "no longer held back") {
		t.Fatal("state not explained", body)
	}
	exec(`UPDATE episodes SET phase='held',error_code='unqualified-media' WHERE episode_id=?`, j.id)
	unlock := lockPodcast(id)
	body := get()
	unlock()
	if !strings.Contains(body, "working on this podcast right now") || !strings.Contains(body, "complete, playable audio file") {
		t.Fatal("busy podcast not explained", body)
	}
	exec(`UPDATE podcasts SET paused=1 WHERE podcast_id=?`, id)
	if body = get(); !strings.Contains(body, "This podcast is paused") {
		t.Fatal("pause not explained", body)
	}
}
