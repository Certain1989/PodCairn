package podcairn

import (
	"log/slog"
	"net/http"
	"strings"
)

// Refusals are read-only documents: no preview capability, submitted fields,
// remote evidence or automatic retry is carried into the response. Callers
// supply only fixed application messages and known local recovery links.
type managementRefusalView struct {
	Title, Reason, Back string
}

func (app *App) managementRefusal(w http.ResponseWriter, r *http.Request, reason string, status int, back string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Add("Vary", "Accept")
	if status == http.StatusConflict || status >= 500 {
		// The reason is the same fixed text the page shows.
		slog.Warn("management action not completed", "reason", reason)
	}
	// Script-enhanced actions retain their established plain-text error contract.
	if inlineAction(r) || app.Tmpl["management_refusal.html"] == nil {
		http.Error(w, reason, status)
		return
	}
	title := "Action not accepted"
	switch status {
	case http.StatusConflict:
		title = "Action not completed"
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		title = "Management temporarily unavailable"
	}
	app.renderStatus(w, r, status, "management_refusal.html", managementRefusalView{Title: title, Reason: reason, Back: back})
}

// Read-only page captures are repeated a few times when concurrent archive
// work invalidates them, before the request reports the change.
const managementCaptureAttempts = 3

// A multi-page read invalidated by concurrent archive work. Nothing was
// changed by the request; the themed page links back to the same view.
func (app *App) changedPage(w http.ResponseWriter, r *http.Request, reason string) {
	app.managementRefusal(w, r, reason+".", http.StatusConflict, sameViewBack(r))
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

func sameViewBack(r *http.Request) string {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/") && !strings.HasPrefix(r.URL.Path, "//") {
		return r.URL.Path
	}
	return "/"
}
