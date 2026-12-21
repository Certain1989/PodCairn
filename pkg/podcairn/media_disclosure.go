package podcairn

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Owner rule for publisher material inside a delivered original (tag frames,
// text and artwork with its metadata): a structurally valid original is the
// publisher's own disclosure, so material the structural allow-list does not
// interpret is delivered unless it contains a known private value of this
// subscription (credential, private locator or protected identifier). The
// episode's own GUID is not a disclosure of that episode. Unclassified and
// conservative-redaction subscriptions keep the strict allow-list, and
// protected retention is unaffected.
func (p *passthroughMetadata) ownerRule() bool {
	m := p.meta
	return !m.retentionOnly && m.metadataClassified && m.descriptiveMetadata
}

// activeScheme matches a scriptable or local reference, not prose such as "Data: 2020".
var activeScheme = regexp.MustCompile(`(?i)\b(?:javascript|vbscript|data|file):\S`)

// ownerOpaque applies the owner rule to bounded publisher metadata that no
// structural parser interprets (unknown tag items, attributes, user-data
// boxes, container elements, uninterpreted ID3 frames): it is delivered with
// the original when it holds no known private value and no link or reference
// that the owner rule refuses, in any of its byte forms. Callers keep every
// structural and size check, and retention keeps its own path.
func (p *passthroughMetadata) ownerOpaque(b []byte) bool {
	if !p.ownerRule() || len(b) > maxTagBytes || p.knownPrivate(b) {
		return false
	}
	for _, form := range byteForms(b) {
		if !p.linksDisclosable(form) {
			return false
		}
	}
	return p.ctx.Err() == nil
}

// byteForms renders raw publisher bytes as ASCII case-folded text and as the
// UTF-16 code units with a zero high byte, in each alignment and byte order.
// Other bytes and code units become NUL separators so matches cannot span them.
func byteForms(b []byte) []string {
	folded := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		folded[i] = c
	}
	forms := []string{string(folded)}
	for _, lowFirst := range []bool{true, false} {
		for start := 0; start < 2; start++ {
			unit := make([]byte, 0, len(b)/2)
			for i := start; i+1 < len(folded); i += 2 {
				lo, hi := folded[i], folded[i+1]
				if !lowFirst {
					lo, hi = hi, lo
				}
				if hi != 0 {
					lo = 0
				}
				unit = append(unit, lo)
			}
			forms = append(forms, string(unit))
		}
	}
	return forms
}

// knownPrivate scans raw publisher bytes for the subscription's private values
// in their byte, ASCII case-folded and UTF-16 (both byte orders and
// alignments) forms. A context error is treated as a match.
func (p *passthroughMetadata) knownPrivate(b []byte) bool {
	m := p.meta
	if g := m.episodeGUID; g != "" && strings.TrimRight(strings.TrimSpace(string(b)), "\x00") == g {
		return p.ctx.Err() != nil
	}
	if utf8.Valid(b) && metadataContainsSecret(p.ctx, m, strings.ToLower(string(b))) {
		return true
	}
	for _, form := range byteForms(b) {
		if metadataContainsSecret(p.ctx, m, form) {
			return true
		}
	}
	return p.ctx.Err() != nil
}

// linksDisclosable refuses, within one text form, a link the feed itself
// never showed that may carry a private value (user information, a
// credential query key or path marker, an unparsable link or query, or a
// known source location) and an active or local reference scheme.
func (p *passthroughMetadata) linksDisclosable(form string) bool {
	for _, link := range noteLink.FindAllString(form, -1) {
		u, e := url.Parse(strings.TrimRight(link, ".,;!:"))
		if e != nil || u.Host == "" || u.User != nil || metadataKnownURL(p.ctx, p.meta, noteURLKey(u)) {
			return false
		}
		// The same query reading as classification: every '&' and ';'
		// separated pair is visited, and a malformed escape fails closed.
		if !visitQueryValues(u.RawQuery, func(key, _ string) bool { return !credentialKey(key) }) {
			return false
		}
		for _, seg := range strings.Split(u.Path, "/") {
			if key, _, _ := strings.Cut(seg, "="); credentialKey(key) {
				return false
			}
		}
	}
	return !activeScheme.MatchString(form)
}

// disclosableText applies the owner rule to publisher text, including its
// percent- and entity-decoded forms and any link to a known source location.
func (p *passthroughMetadata) disclosableText(s string) bool {
	if !p.ownerRule() || !utf8.ValidString(s) {
		return false
	}
	if g := p.meta.episodeGUID; g != "" && strings.TrimSpace(s) == g {
		return p.ctx.Err() == nil
	}
	for _, form := range noteDecodedForms(s) {
		if metadataContainsSecret(p.ctx, p.meta, strings.ToLower(form)) || !p.linksDisclosable(form) {
			return false
		}
	}
	return !p.knownPrivate([]byte(s))
}
