package podcairn

import (
	"context"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Legacy in-memory bounds and native classifier spill thresholds. Native
// archives keep matching complete after crossing the in-memory thresholds.
const maxRedactionInputs = 4096
const maxRedactionBytes = 256 << 10
const maxDescriptiveSecrets = 32768
const maxDescriptiveSecretBytes = 4 << 20

// Legacy snapshots bound total history independently of the protected-
// component matching budget. Native catalogues stream their history.
func redactionInputLimits(descriptive bool) (int, int) {
	if descriptive {
		return 3*maxFeedItems + 8, maxFeedSize
	}
	return maxRedactionInputs, maxRedactionBytes
}

// These are recognition rules, not proof that other path components are public.
// A provider can use an arbitrary word as a password. Strict mode remains
// available when the operator cannot accept incidental descriptive overlap.
func credentialKey(s string) bool {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(strings.ReplaceAll(s, "-", ""), "_", "")
	for _, k := range []string{"auth", "authorization", "token", "key", "apikey", "accesstoken", "accesskey", "secret", "password", "credential", "credentials", "signature", "sig", "subscriptiontoken", "subscribertoken"} {
		if s == k || strings.HasSuffix(s, k) && (strings.HasPrefix(s, "xamz") || strings.HasPrefix(s, "xgoog")) {
			return true
		}
	}
	return false
}

func decimalIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Recognize common opaque path tokens without treating ordinary hyphenated
// title slugs, dates, short episode numbers or file extensions as credentials.
func opaquePathComponent(s string) bool {
	if len(s) < 16 {
		return false
	}
	var upper, lower, digit, hexCount int
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			upper++
		case r >= 'a' && r <= 'z':
			lower++
		case r >= '0' && r <= '9':
			digit++
		case r == '-' || r == '_' || r == '=': // token separators
		default:
			return false
		}
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			hexCount++
		}
	}
	// Prefixes and UUID-style separators are common in opaque identifiers.
	last := strings.LastIndexAny(s, "-_")
	if last >= 0 && len(s[last+1:]) >= 20 {
		if opaquePathComponent(s[last+1:]) {
			return true
		}
	}
	return hexCount >= 16 && hexCount == upper+lower+digit ||
		len(s) >= 20 && upper+lower+digit == len(s) ||
		upper > 0 && lower > 0 && digit > 0
}

func decodedForms(s string) []string {
	forms := []string{s}
	for range 2 {
		next, err := url.PathUnescape(s)
		if err != nil || next == s {
			break
		}
		forms = append(forms, next)
		s = next
	}
	return forms
}

// Keep decoded/escaped secret variants identical for every projection.
func visitMetadataSecretForms(secret string, add func(string) bool) bool {
	for _, value := range decodedForms(secret) {
		for _, v := range []string{value, url.QueryEscape(value), url.PathEscape(value)} {
			if v != "" && !add(strings.ToLower(v)) {
				return false
			}
		}
	}
	return true
}

// Classify the entire archive's known locators and GUIDs once, not for every
// rendered episode. Never retain an incomplete context after a bound is hit.
func classifyMetadata(meta *PodcastMeta, idx *EpisodeIndex) {
	meta.privateMetadata = nil
	meta.metadataIndex = nil
	meta.privateNoteURLs = nil
	meta.metadataClassified = false
	meta.metadataAttempted = true
	if idx == nil || meta.MetadataHistoryUnknown || idx.MetadataHistoryUnknown {
		return
	}
	total := 0
	seen := map[string]bool{}
	noteURLs := map[string]bool{}
	rawSeen := map[string]bool{} // true means processed with GUID protection
	rawBytes := 0
	inputLimit, byteLimit := redactionInputLimits(meta.descriptiveMetadata)
	secretLimit, secretBytes := maxRedactionInputs, maxRedactionBytes
	if meta.descriptiveMetadata {
		secretLimit, secretBytes = maxDescriptiveSecrets, maxDescriptiveSecretBytes
	}
	add := func(secret string) bool {
		return visitMetadataSecretForms(secret, func(v string) bool {
			if seen[v] {
				return true
			}
			total += len(v)
			if total > secretBytes || len(seen) >= secretLimit {
				return false
			}
			seen[v] = true
			return true
		})
	}
	addRaw := func(raw string, guid bool) bool {
		if raw == "" {
			return true
		}
		// A value used in both roles must receive the stronger protection,
		// even if it was first encountered as an ordinary locator.
		if protected, exists := rawSeen[raw]; exists {
			if protected || !guid {
				return true
			}
		} else {
			rawBytes += len(raw)
			if len(rawSeen) >= inputLimit || rawBytes > byteLimit {
				return false
			}
		}
		rawSeen[raw] = guid
		return collectMetadataLocator(meta, raw, guid, add, func(v string) bool {
			noteURLs[v] = true
			return true
		})
	}
	if !addRaw(meta.FeedURL, false) || !addRaw(meta.ImageURL, false) {
		return
	}
	for _, e := range idx.Episodes {
		if e.LocatorHistoryUnknown {
			return
		}
		// A native GUID-less identity uses the enclosure as its fallback
		// identifier; it is not an independently supplied RSS GUID.
		if !addRaw(e.EnclosureURL, false) || !addRaw(e.GUID, e.IdentityKind != "locator") {
			return
		}
	}
	for v := range seen {
		meta.privateMetadata = append(meta.privateMetadata, v)
	}
	meta.privateNoteURLs = noteURLs
	meta.metadataClassified = true
}

// Keep locator recognition identical for bounded legacy and streamed native
// contexts. Both collectors retain the complete union of protected forms.
func collectMetadataLocator(meta *PodcastMeta, raw string, guid bool, add, addURL func(string) bool) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	// Complete HTTP(S) URLs are rejected structurally by publicText, even
	// when signed. Non-URL GUIDs remain protected, except ordinary numeric
	// identifiers in descriptive mode. Never deliberately copy a GUID.
	webURL := err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http")
	if webURL {
		if !addURL(noteURLKey(u)) {
			return false
		}
	}
	if (!meta.descriptiveMetadata || !webURL && !(guid && len(raw) < 16 && decimalIdentifier(raw))) && !add(raw) {
		return false
	}
	if err != nil || u.Host == "" {
		return true
	}
	if u.User != nil {
		if !add(u.User.Username()) {
			return false
		}
		if v, ok := u.User.Password(); ok && !add(v) {
			return false
		}
	}
	marked := false
	// Split after decoding too, so escaped credential markers/separators
	// do not bypass the recognizer.
	for _, path := range decodedForms(u.EscapedPath()) {
		marked = false
		for _, segment := range strings.Split(path, "/") {
			if segment == "" {
				continue
			}
			key, value, assigned := strings.Cut(segment, "=")
			if !meta.descriptiveMetadata || marked || opaquePathComponent(segment) {
				if !add(segment) {
					return false
				}
			}
			if assigned && credentialKey(key) && !add(value) {
				return false
			}
			marked = !assigned && credentialKey(segment)
		}
	}
	// A stored credential-bearing chapter reference can also carry a
	// private fragment. Do not copy it into other descriptive fields.
	if u.Fragment != "" && !add(u.Fragment) {
		return false
	}
	return visitQueryValues(u.RawQuery, func(key, v string) bool {
		if meta.descriptiveMetadata && !credentialKey(key) && len(v) < 16 && decimalIdentifier(v) {
			return true
		}
		return add(v)
	})
}

// Publisher links often carry a literal semicolon in the query, for example
// from a doubly escaped "&amp;" in show notes. url.ParseQuery rejects those,
// which previously abandoned classification of the whole podcast. Protect a
// superset instead: every '&'-separated value, and also every value after
// splitting on ';'. A component that cannot be unescaped is protected in its
// raw form, so a malformed query never narrows the protected set.
func visitQueryValues(raw string, visit func(key, value string) bool) bool {
	pair := func(part string) bool {
		if part == "" {
			return true
		}
		k, v, _ := strings.Cut(part, "=")
		key, e := url.QueryUnescape(k)
		if e != nil {
			key = k
			if !visit("", k) {
				return false
			}
		}
		value, e := url.QueryUnescape(v)
		if e != nil {
			value = v
		}
		return visit(key, value)
	}
	for _, part := range strings.Split(raw, "&") {
		if !pair(part) {
			return false
		}
		if !strings.Contains(part, ";") {
			continue
		}
		for _, sub := range strings.Split(part, ";") {
			if !pair(sub) {
				return false
			}
		}
	}
	return true
}

// Compare known locator/GUID components before generating any public label.
// Percent-encoded forms and private path components are also checked. This is
// intentionally conservative, not a general arbitrary-secret detector.
func publicText(meta *PodcastMeta, text, fallback string) string {
	ctx := context.Background()
	if meta.metadataIndex != nil {
		ctx = meta.metadataIndex.ctx
	}
	return publicTextContext(ctx, meta, text, fallback)
}

// The same structural checks and decoded variants apply to a label whether
// compared against a reusable index or a single streamed evidence traversal.
func publicLabelForms(text string) ([]string, bool) {
	if len(text) > 1024 || !utf8.ValidString(text) {
		return nil, false
	}
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return nil, false
		}
	}
	forms := decodedForms(text)
	for i, v := range forms {
		v = strings.ToLower(v)
		if strings.Contains(v, "://") || strings.Contains(v, "www.") || strings.Contains(v, "http%3a") || strings.Contains(v, "https%3a") {
			return nil, false
		}
		forms[i] = v
	}
	return forms, true
}

func publicTextContext(ctx context.Context, meta *PodcastMeta, text, fallback string) string {
	if !meta.metadataClassified || (!meta.descriptiveMetadata && meta.SourceGeneration != 0) {
		return fallback
	}
	forms, ok := publicLabelForms(text)
	if !ok {
		return fallback
	}
	for _, v := range forms {
		if metadataContainsSecret(ctx, meta, v) {
			return fallback
		}
	}
	return strings.TrimSpace(text)
}
func podcastLabel(meta *PodcastMeta) string { return publicText(meta, meta.Title, "Podcast") }
func episodeLabel(meta *PodcastMeta, ep *EpisodeEntry) string {
	return publicText(meta, ep.Title, "Episode")
}

// Also check the eventual slug (normalization can turn a phrase into a known
// private path/query component). Never use a private value as a folder name.
func publicFilenameTitle(meta *PodcastMeta, ep *EpisodeEntry) string {
	label := episodeLabel(meta, ep)
	if publicText(meta, SanitizeFilename(label), "episode") != SanitizeFilename(label) {
		return "Episode"
	}
	return label
}
func publicFolderName(meta *PodcastMeta) string {
	return publicText(meta, Slugify(podcastLabel(meta)), "podcast")
}
