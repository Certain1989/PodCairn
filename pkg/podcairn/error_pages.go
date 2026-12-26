package podcairn

import (
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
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

// Messages that more than one handler needs. Every message that is meant for a
// person is a complete sentence.
const (
	badRequestText = "PodCairn could not use this request. Reload the page and try again."
	busyText       = "PodCairn is busy or can’t read its data at the moment. Try again shortly."
)

// errorSentence keeps the complete sentences that PodCairn itself wrote. Any
// other text, such as one from a library, is replaced by a sentence for its
// status.
func errorSentence(status int, text string) string {
	text = strings.TrimSpace(text)
	if first, _ := utf8.DecodeRuneInString(text); unicode.IsUpper(first) && strings.HasSuffix(text, ".") {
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
