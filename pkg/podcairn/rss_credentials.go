package podcairn

import (
	"encoding/base64"
	"net/http"
	"strings"
)

const (
	rssBasic = "basic"
	rssURL   = "url"
)

// validRSSLogin admits names that are easy to type on a phone and unambiguous
// in an HTTP Basic header. The name is not a secret; the password is.
func validRSSLogin(s string) bool {
	if len(s) < 1 || len(s) > 32 {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// A Basic credential is found by its user name within one podcast; a URL
// credential by its grant identity.
// A URL grant is an opaque 256-bit capability plus a nonsecret lookup ID.
// This type is request-local; neither its secret nor its base belongs in a
// cache, diagnostic or catalogue. URL paths are strictly canonical and never
// redirected. The same base is used for every locally generated resource.
type rssCredential struct{ kind, id, secret string }

func (c rssCredential) base(origin, podcast string) string {
	base := origin + "/archive/" + podcast
	if c.kind == rssURL {
		base += "/url/" + c.id + "." + c.secret
	}
	return base
}

func (c rssCredential) verifier(salt string) string {
	if c.kind == rssURL {
		return catalogueDigest([]byte("podcairn/archive-url/v1\x00" + salt + "\x00" + c.secret))
	}
	return rssVerifier(salt, c.secret)
}

func validRSSSecret(s string) bool {
	if len(s) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32 && base64.RawURLEncoding.EncodeToString(b) == s
}

func (c rssCredential) valid() bool {
	return c.kind == rssBasic && validRSSLogin(c.id) && len(c.secret) == 43 || c.kind == rssURL && rssID(c.id) && validRSSSecret(c.secret)
}

// Parse a URL capability only in the dedicated path segment. Keep Basic
// credentials on the canonical credential-free paths. Never accept both.
func parseRSSCredential(r *http.Request, p []string) (rssCredential, []string, bool) {
	if len(p) >= 4 && p[3] == "url" {
		c := rssCredential{kind: rssURL}
		if len(p) < 6 {
			return c, nil, false
		}
		parts := append(append([]string{}, p[:3]...), p[5:]...)
		id, secret, ok := strings.Cut(p[4], ".")
		c.id, c.secret = id, secret
		return c, parts, ok && c.valid() && len(r.Header.Values("Authorization")) == 0
	}
	c := rssCredential{kind: rssBasic}
	auth, ok := singleHeader(r.Header, "Authorization")
	id, secret, parsed := r.BasicAuth()
	c.id, c.secret = strings.TrimSpace(id), strings.TrimSpace(secret)
	return c, p, ok && len(auth) <= 512 && parsed && c.valid()
}

func (c rssCredential) deny(w http.ResponseWriter) {
	if c.kind == rssURL {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	rssDenied(w)
}
