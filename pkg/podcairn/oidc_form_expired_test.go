package podcairn

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// A form sent after the session ended leads to sign-in and back to its page.
// Nothing of the submission is kept or repeated.
func TestOIDCFormAfterSessionEnd(t *testing.T) {
	page := "/podcasts/" + publicID(testPodcastID)
	for _, auto := range []bool{false, true} {
		f := newOIDCFixture(t, false)
		cfg := oidcConfig(t, f)
		if auto {
			cfg.OIDCAutoLogin = "true"
		}
		reached := 0
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				reached++
			}
			w.WriteHeader(204)
		})
		g := oidcGate(t, cfg, f)
		form := func(path, referer string) *http.Request {
			r := oidcRequest("POST", path, url.Values{"theme": {"light"}, "csrf": {"synthetic"}})
			r.Header.Set("Accept", "text/html,application/xhtml+xml")
			r.Header.Set("Origin", g.origin)
			r.Header.Set("Referer", referer)
			return r
		}
		for _, tc := range []struct{ path, referer, back string }{
			{"/theme", g.origin + "/storage?sort=audio", "/storage?sort=audio"},
			{page + "/pause", g.origin + page, page},
			{"/add/confirm", g.origin + "/add/preview", "/add"},
			{"/theme", "https://other.invalid/storage", "/"},
			{"/theme", g.origin + "/auth/oidc/logout", "/"},
		} {
			g = oidcGate(t, cfg, f) // its own share of the sign-in rate limit
			h := g.middleware(handler)
			w := request(h, form(tc.path, tc.referer))
			if auto {
				if w.Code != 303 || w.Header().Get("Location") != oidcLoginPath {
					t.Fatal("automatic sign-in not used", w.Code)
				}
			} else if w.Code != 401 || !strings.Contains(w.Body.String(), "nothing was changed") || !strings.Contains(w.Body.String(), oidcLoginPath) {
				t.Fatal("sign-in page not shown", w.Code)
			}
			var pending []*http.Cookie
			for _, c := range w.Result().Cookies() {
				if c.Name == sessionCookie {
					t.Fatal("session issued before sign-in")
				}
				if c.Name == oidcTransactionCookie && c.MaxAge >= 0 {
					pending = append(pending, c)
				}
			}
			flow, callback := oidcStart(t, h, f, pending...)
			w = request(h, oidcRequest("GET", callback, nil, flow))
			if w.Code != 303 || w.Header().Get("Location") != tc.back {
				t.Fatalf("return after sign-in: %d %q, want %q", w.Code, w.Header().Get("Location"), tc.back)
			}
		}
		g = oidcGate(t, cfg, f)
		h := g.middleware(handler)
		// Other sites, scripts and requests without an origin get no sign-in page.
		for name, change := range map[string]func(*http.Request){
			"other origin": func(r *http.Request) { r.Header.Set("Origin", "https://other.invalid") },
			"no origin":    func(r *http.Request) { r.Header.Del("Origin"); r.Header.Del("Referer") },
			"script":       func(r *http.Request) { r.Header.Set("Accept", "application/json") },
			"tool":         func(r *http.Request) { r.Header.Set("Accept", "*/*") },
		} {
			r := form("/theme", g.origin+"/")
			change(r)
			w := request(h, r)
			if w.Code != 401 || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
				t.Fatal(name, w.Code)
			}
		}
		if reached != 0 {
			t.Fatal("submission without a session reached a handler")
		}
	}
}
