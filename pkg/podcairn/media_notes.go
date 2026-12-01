package podcairn

import (
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxMediaNoteBytes = 64 << 10

var noteLink = regexp.MustCompile(`(?i)https?://[^\s<>"'()]+`)

func noteURLKey(u *url.URL) string {
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), ".") + u.Path)
}

// Text intended as a publisher description is not a display label. Preserve
// ordinary multiline prose and simple web references without authorizing raw
// source URLs, credential-bearing URLs, active markup or outbound requests.
// This is an intentionally bounded disclosure test, not a secret detector.
func (p *passthroughMetadata) notes(s string) bool { return p.notesBounded(s, maxMediaNoteBytes) }
func (p *passthroughMetadata) notesBounded(s string, limit int) bool {
	m := p.meta
	if m.retentionOnly {
		return utf8.ValidString(s) && len(s) <= limit
	}
	if s == "" {
		return true
	}
	if !m.metadataClassified || !m.descriptiveMetadata || !utf8.ValidString(s) || len(s) > limit {
		return false
	}
	for _, form := range decodedForms(s) {
		if !utf8.ValidString(form) {
			return false
		}
		for _, r := range form {
			if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t' || r == '<' || r == '>' {
				return false
			}
		}
		lower := strings.ToLower(form)
		for i, secret := range m.privateMetadata {
			if i%256 == 0 && p.ctx.Err() != nil {
				return false
			}
			if strings.Contains(lower, secret) {
				return false
			}
		}
		// Every noteLink match contains the literal :// delimiter. Avoid
		// two complete regexp scans of already URL-free transcript windows.
		other := lower
		if strings.Contains(form, "://") {
			for _, link := range noteLink.FindAllString(form, -1) {
				u, e := url.Parse(strings.TrimRight(link, ".,;!:"))
				if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() != "" || u.Opaque != "" || u.RawPath != "" {
					return false
				}
				host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
				if !strings.Contains(host, ".") || net.ParseIP(host) != nil || strings.HasSuffix(host, ".local") || m.privateNoteURLs[noteURLKey(u)] {
					return false
				}
				for _, seg := range strings.Split(u.Path, "/") {
					key, _, _ := strings.Cut(seg, "=")
					if seg == "." || seg == ".." || credentialKey(key) || opaquePathComponent(seg) || strings.ContainsAny(seg, "?&#%\\") {
						return false
					}
				}
			}
			other = strings.ToLower(noteLink.ReplaceAllString(form, ""))
		}
		if strings.Contains(other, "://") || strings.Contains(other, "www.") || strings.Contains(other, "http%3a") || strings.Contains(other, "https%3a") || strings.Contains(other, "javascript:") || strings.Contains(other, "vbscript:") || strings.Contains(other, "file:") || strings.Contains(other, "data:") {
			return false
		}
	}
	return true
}
