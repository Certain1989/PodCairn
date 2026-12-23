package podcairn

import (
	"net/http"
	"path"
	"slices"
	"strings"
)

// readableErrors shows a signed-in person the ordinary page layout where a
// handler answered a browser with a plain-text error. Status and headers stay.
// Scripts, tools, feed clients and requests refused before sign-in keep the
// plain text.
func (app *App) readableErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "text/html") || rssPath(r.URL.Path) || app.Tmpl["management_refusal.html"] == nil {
			next.ServeHTTP(w, r)
			return
		}
		// The gate removes the cookies before it passes the request on.
		shown := withBrowserTheme(r)
		p := &errorPageWriter{ResponseWriter: w}
		next.ServeHTTP(p, r)
		if p.status != 0 {
			app.managementRefusal(w, shown, errorSentence(p.status, string(p.text)), p.status, errorBack(r, p.status))
		}
	})
}

// maxErrorText bounds the fixed messages that are kept for the page.
const maxErrorText = 1 << 10

type errorPageWriter struct {
	http.ResponseWriter
	signedIn, sent bool
	status         int // of a withheld plain-text error
	text           []byte
}

// noteSignedIn lets later refusals of this request use the page layout.
func noteSignedIn(w http.ResponseWriter) {
	if p, ok := w.(*errorPageWriter); ok {
		p.signedIn = true
	}
}

func (p *errorPageWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

func (p *errorPageWriter) WriteHeader(status int) {
	if p.signedIn && !p.sent && status >= 400 && strings.HasPrefix(p.Header().Get("Content-Type"), "text/plain") {
		if p.status == 0 {
			p.status = status
		}
		return
	}
	p.sent = p.sent || status >= 200
	p.ResponseWriter.WriteHeader(status)
}

func (p *errorPageWriter) Write(b []byte) (int, error) {
	if p.status != 0 {
		p.text = append(p.text, b[:min(len(b), maxErrorText-len(p.text))]...)
		return len(b), nil
	}
	p.sent = true
	return p.ResponseWriter.Write(b)
}

// errorTexts are the fixed messages that help the person on. Any other text,
// such as one that a library wrote, is replaced by a sentence for its status.
var errorTexts = []string{
	"Label change not confirmed. Check duplicate names, selection, limits or concurrent changes.",
	"New subscription not queued; original archive was paused. Review archive state.",
	"Only retired, empty, unheld subscriptions without owned paths can be removed. No media was deleted.",
	"Selection changed; reload bulk actions",
	"Selection exceeds 200 targets; no selection changes saved",
	"Selection not saved; reload or retry",
	"Subscription state changed or archive held; reload before confirming deletion",
	"Too many selected targets",
	"archive held or paused",
	"archive page unavailable; return to first page",
	"archive settings changed",
	"backup confirmation required",
	"backup policy confirmation required",
	"confirmation missing or expired; return to settings",
	"confirmation required",
	"directory search invalid or busy",
	"episode selection changed; return to podcast",
	"explicit removal confirmation required",
	"invalid HTTPS feed locator",
	"invalid HTTPS locator in OPML",
	"invalid explorer filters",
	"invalid or duplicate network rule; check the private range, exact hostname, ports and rule limit",
	"invalid theme",
	"network change not confirmed; reload settings before retrying",
	"network change requires explicit confirmation and acknowledgement of broader trust when applicable; return to Network settings",
	"network settings changed; reload before saving",
	"one OPML file required",
	"selection changed or confirmation expired",
	"use a nonsecret client name of at most 40 characters",
}

func errorSentence(status int, text string) string {
	text = strings.TrimSpace(text)
	switch text {
	case "404 page not found":
		return "This page does not exist. The podcast or episode may have been removed."
	case "busy", "archive view busy; retry":
		return "PodCairn is busy with another page. Wait a few seconds, then try again."
	case "CSRF denied":
		return "This page was opened too long ago or in an earlier session. Reload it, then try again."
	case "session expired", "session missing or expired; reload the management page":
		return "Your session has ended. Reload the page, then try again."
	case "archive unavailable":
		return "The archive is busy or unavailable at the moment. Try again shortly."
	}
	if slices.Contains(errorTexts, text) {
		text = strings.ToUpper(text[:1]) + text[1:]
		if !strings.HasSuffix(text, ".") {
			text += "."
		}
		return text
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "PodCairn did not allow this request. Reload the page, then try again."
	case status == http.StatusNotFound:
		return "This page does not exist. The podcast or episode may have been removed."
	case status == http.StatusConflict:
		return "Something has changed in the meantime. Reload the page, then try again."
	case status == http.StatusRequestEntityTooLarge:
		return "The submitted data is too large."
	case status == http.StatusTooManyRequests:
		return "PodCairn is busy at the moment. Wait a few seconds, then try again."
	case status < 500:
		return "PodCairn could not use this request. Go back, reload the page and try again."
	default:
		return "PodCairn could not complete this request. Try again shortly; the log may name the reason."
	}
}

// errorBack names a page that can be opened after the error: the same page
// when waiting helps or an action on it failed, otherwise the page above it.
func errorBack(r *http.Request, status int) string {
	clean := path.Clean("/" + r.URL.Path)
	if parts := strings.Split(clean, "/"); len(parts) > 3 && parts[1] == "podcasts" && status != http.StatusNotFound {
		if r.Method == http.MethodGet && status >= 429 {
			return clean
		}
		return "/podcasts/" + parts[2]
	}
	if managementDocument(clean) && !strings.HasPrefix(clean, "/podcasts/") && status != http.StatusNotFound {
		return clean
	}
	return "/"
}
