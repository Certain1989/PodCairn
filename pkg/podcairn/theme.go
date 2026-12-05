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
		http.Error(w, "invalid theme", 400)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: themeCookie, Value: r.PostForm.Get("theme"), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 60 * 60})
	// Reuse the read-only, bounded local destination allowlist used at login.
	// Do not redirect to an arbitrary Referer or replay a POST-only document.
	back := "/"
	if u, e := url.Parse(r.Referer()); e == nil && u.Scheme == "https" && u.Host == r.Host && u.User == nil {
		u.Scheme, u.Host = "", ""
		switch u.Path {
		case "/add/search", "/add/preview", "/add/confirm":
			u.Path = "/add"
			u.RawQuery = ""
		}
		back = oidcDestination(u)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
