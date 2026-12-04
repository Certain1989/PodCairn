package podcairn

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestManagementThemePreference(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	get := func(path string, cookies ...*http.Cookie) string {
		r := protectedRequest("GET", path, nil)
		r.AddCookie(s.cookie)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := request(h, r)
		if w.Code != 200 {
			t.Fatalf("management page status %d", w.Code)
		}
		return w.Body.String()
	}
	if !strings.Contains(get("/add"), `data-theme="system"`) {
		t.Fatal("system default missing")
	}
	for _, mode := range []string{"light", "dark", "system"} {
		r := postRequest("/theme", s, url.Values{"theme": {mode}})
		// Use the canonical query vocabulary; malformed return is independently refused.
		r.Header.Set("Referer", g.origin+"/storage?sort=audio")
		w := request(h, r)
		cookies := w.Result().Cookies()
		if w.Code != 303 || w.Header().Get("Location") != "/storage?sort=audio" || len(cookies) != 1 {
			t.Fatal("theme redirect or cookie missing")
		}
		c := cookies[0]
		if c.Name != themeCookie || c.Value != mode || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge <= 0 {
			t.Fatal("theme cookie contract")
		}
		for _, path := range []string{"/", "/add", "/storage", "/problems", "/backup"} {
			doc := get(path, c)
			if !strings.Contains(doc, `data-theme="`+mode+`"`) || !strings.Contains(doc, `value="`+mode+`" selected`) {
				t.Fatal("theme not persisted across navigation")
			}
		}
		if !strings.Contains(get("/add", c), `href="/add" aria-current="page"`) {
			t.Fatal("active navigation missing")
		}
	}
	for _, referer := range []string{"https://other.invalid/storage", "https://podcairn.invalid//other.invalid", "https://podcairn.invalid/auth/oidc/logout", "https://podcairn.invalid/storage?unexpected=1"} {
		r := postRequest("/theme", s, url.Values{"theme": {"dark"}})
		r.Header.Set("Referer", referer)
		if w := request(h, r); w.Code != 303 || w.Header().Get("Location") != "/" {
			t.Fatal("unsafe return admitted")
		}
	}
	for _, mode := range []string{"", "invalid", "<script>"} {
		if w := request(h, postRequest("/theme", s, url.Values{"theme": {mode}})); w.Code != 400 || len(w.Result().Cookies()) != 0 {
			t.Fatal("invalid theme admitted")
		}
	}
	if w := request(h, postRequest("/theme", testSession{s.cookie, "wrong"}, url.Values{"theme": {"dark"}})); w.Code != 403 || len(w.Result().Cookies()) != 0 {
		t.Fatal("theme CSRF denied incorrectly")
	}
	if !strings.Contains(get("/add", &http.Cookie{Name: themeCookie, Value: "bad"}), `data-theme="system"`) || !strings.Contains(get("/add", &http.Cookie{Name: themeCookie, Value: "light"}, &http.Cookie{Name: themeCookie, Value: "dark"}), `data-theme="system"`) {
		t.Fatal("bad preference fallback")
	}
	catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
	if len(app.scheduler.queue) != 0 {
		t.Fatal("theme change scheduled work")
	}
}
