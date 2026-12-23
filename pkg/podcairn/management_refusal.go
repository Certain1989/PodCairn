package podcairn

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

// Refusals are read-only documents: no preview capability, submitted fields,
// remote evidence or automatic retry is carried into the response. Callers
// supply only fixed application messages and known local recovery links.
type managementRefusalView struct {
	Title, Reason, Back string
	Page                bool // a page was opened, nothing was changed
}

func (app *App) managementRefusal(w http.ResponseWriter, r *http.Request, reason string, status int, back string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Add("Vary", "Accept")
	page := r.Method == http.MethodGet || r.Method == http.MethodHead
	if status == http.StatusConflict || status >= 500 {
		// The reason is the same fixed text the page shows.
		if page {
			slog.Warn("management page not shown", "reason", reason)
		} else {
			slog.Warn("management action not completed", "reason", reason)
		}
	}
	// Script-enhanced actions retain their established plain-text error contract.
	if inlineAction(r) || app.Tmpl["management_refusal.html"] == nil {
		http.Error(w, reason, status)
		return
	}
	title := "Action not accepted"
	if page {
		title = "This page can’t be shown"
	}
	switch status {
	case http.StatusConflict:
		if !page {
			title = "Action not completed"
		}
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		title = "Management temporarily unavailable"
	}
	app.renderStatus(w, r, status, "management_refusal.html", managementRefusalView{Title: title, Reason: reason, Back: back, Page: page})
}

// A page of a list whose starting point is gone. The themed page links back to
// the start of the same view.
func (app *App) changedPage(w http.ResponseWriter, r *http.Request, reason string) {
	app.managementRefusal(w, r, reason+".", http.StatusConflict, sameViewBack(r, "after"))
}

// A page that cannot be assembled because the catalogue stayed busy or
// unavailable after the bounded wait. The status stays 503 and the response
// is the themed refusal with a link back to the same page, not plain text.
func (app *App) unavailablePage(w http.ResponseWriter, r *http.Request, reason string) {
	w.Header().Set("Retry-After", "5")
	back := sameViewBack(r)
	reason = strings.TrimSuffix(reason, "; retry")
	app.managementRefusal(w, r, strings.ToUpper(reason[:1])+reason[1:]+". The archive was busy or unavailable; retry shortly.", http.StatusServiceUnavailable, back)
}

// sameViewBack links to the view that was opened, with its filters but without
// the parameters in drop.
func sameViewBack(r *http.Request, drop ...string) string {
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/") || strings.HasPrefix(r.URL.Path, "//") {
		return "/"
	}
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		return r.URL.Path
	}
	for _, k := range drop {
		q.Del(k)
	}
	return (&url.URL{Path: r.URL.Path, RawQuery: q.Encode()}).String()
}
