package podcairn

import (
	"context"
	"net/http"
	"net/url"
)

const themeCookie = "__Host-podcairn-theme"

type themeContextKey struct{}

func validTheme(v string) bool { return v == "system" || v == "light" || v == "dark" }

func browserTheme(r *http.Request) string {
	if cookies := r.CookiesNamed(themeCookie); len(cookies) == 1 && validTheme(cookies[0].Value) {
		return cookies[0].Value
	}
	return "system"
}

func withBrowserTheme(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), themeContextKey{}, browserTheme(r)))
}

func documentTheme(r *http.Request) string {
	if v, ok := r.Context().Value(themeContextKey{}).(string); ok && validTheme(v) {
		return v
	}
	return "system"
}

// The preference is non-sensitive, local to this browser and independent of
// the administrator session, archive configuration and catalogue backups.
func (app *App) handleTheme(w http.ResponseWriter, r *http.Request) {
	if len(r.PostForm) != 2 || len(r.PostForm["theme"]) != 1 || !validTheme(r.PostForm.Get("theme")) {
		http.Error(w, "This color theme doesn’t exist.", 400)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: themeCookie, Value: r.PostForm.Get("theme"), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 60 * 60})
	http.Redirect(w, r, formPage(r), http.StatusSeeOther)
}

// formPage names the page a form was sent from, or the front page. It reuses
// the read-only, bounded local destination allowlist used at login: never an
// arbitrary Referer, never a document that exists only as an answer to a POST.
func formPage(r *http.Request) string {
	u, e := url.Parse(r.Referer())
	if e != nil || u.Scheme != "https" || u.Host != r.Host || u.User != nil {
		return "/"
	}
	u.Scheme, u.Host = "", ""
	switch u.Path {
	case "/add/search", "/add/preview", "/add/confirm":
		u.Path = "/add"
		u.RawQuery = ""
	}
	return oidcDestination(u)
}
