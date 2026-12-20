package podcairn

import (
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

// A page that cannot be assembled because the catalogue stayed busy or
// unavailable after the bounded wait. The status stays 503 and the response
// is the themed refusal with a link back to the same page, not plain text.
func (app *App) unavailablePage(w http.ResponseWriter, r *http.Request, reason string) {
	w.Header().Set("Retry-After", "5")
	back := "/"
	if r.Method == http.MethodGet && r.URL.RawQuery == "" && strings.HasPrefix(r.URL.Path, "/") && !strings.HasPrefix(r.URL.Path, "//") {
		back = r.URL.Path
	}
	reason = strings.TrimSuffix(reason, "; retry")
	app.managementRefusal(w, r, strings.ToUpper(reason[:1])+reason[1:]+". The archive was busy or unavailable; retry shortly.", http.StatusServiceUnavailable, back)
}
