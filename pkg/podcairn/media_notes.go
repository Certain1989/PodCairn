package podcairn

import (
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxMediaNoteBytes bounds show notes that are rendered or delivered as text.
const maxMediaNoteBytes = 1 << 20

// maxMediaTextBytes bounds one text inside an audio file that is searched for
// private values. Publishers store complete transcripts in such fields. A
// longer one is still archived, but its episode is not delivered.
const maxMediaTextBytes = 8 << 20

var noteLink = regexp.MustCompile(`(?i)https?://[^\s<>"'()]+`)

func noteURLKey(u *url.URL) string {
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), ".") + u.Path)
}

// Text intended as a publisher description is not a display label. Preserve
// ordinary multiline prose and simple web references without authorizing raw
// source URLs, credential-bearing URLs, active markup or outbound requests.
// This is an intentionally bounded disclosure test, not a secret detector.
func (p *passthroughMetadata) notes(s string) bool { return p.notesBounded(s, maxMediaTextBytes) }
func (p *passthroughMetadata) notesBounded(s string, limit int) bool {
	if p.strictNotes(s, limit) {
		return true
	}
	return len(s) <= limit && utf8.ValidString(s) && p.disclosableText(s)
}
func (p *passthroughMetadata) strictNotes(s string, limit int) bool {
	m := p.meta
	if m.retentionOnly {
		return utf8.ValidString(s) // the original is bounded as a whole
	}
	if s == "" {
		return true
	}
	if !m.metadataClassified || !m.descriptiveMetadata || !utf8.ValidString(s) || len(s) > limit {
		return false
	}
	for _, form := range noteDecodedForms(s) {
		if !utf8.ValidString(form) {
			return false
		}
		for _, r := range form {
			if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t' || r == '<' || r == '>' {
				return false
			}
		}
		lower := strings.ToLower(form)
		if metadataContainsSecret(p.ctx, m, lower) {
			return false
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
				if !strings.Contains(host, ".") || net.ParseIP(host) != nil || strings.HasSuffix(host, ".local") || metadataKnownURL(p.ctx, m, noteURLKey(u)) {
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

// A literal percentage sign in prose must not suppress inspection of valid
// escapes elsewhere in that prose. Decode valid triplets independently;
// preserve malformed literal text, and let URL parsing reject malformed URLs.
func noteDecodedForms(s string) []string {
	forms := []string{s}
	hex := func(b byte) (byte, bool) {
		switch {
		case b >= '0' && b <= '9':
			return b - '0', true
		case b >= 'a' && b <= 'f':
			return b - 'a' + 10, true
		case b >= 'A' && b <= 'F':
			return b - 'A' + 10, true
		}
		return 0, false
	}
	for range 2 {
		if !strings.Contains(s, "%") {
			break
		}
		var b strings.Builder
		b.Grow(len(s))
		for i := 0; i < len(s); i++ {
			if s[i] == '%' && i+2 < len(s) {
				x, xok := hex(s[i+1])
				y, yok := hex(s[i+2])
				if xok && yok {
					b.WriteByte(x<<4 | y)
					i += 2
					continue
				}
			}
			b.WriteByte(s[i])
		}
		next := b.String()
		if next == s {
			break
		}
		forms = append(forms, next)
		s = next
	}
	return forms
}
