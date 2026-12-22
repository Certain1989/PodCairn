package podcairn

import (
	"context"
	"log/slog"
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
	rawSeen := map[string]locatorEvidence{} // the strongest role processed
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
	addRaw := func(raw string, kind locatorEvidence) bool {
		if raw == "" {
			return true
		}
		// A value used in several roles must receive the strongest
		// protection, whichever role was encountered first.
		if previous, exists := rawSeen[raw]; exists {
			if !kind.stronger(previous) {
				return true
			}
		} else {
			rawBytes += len(raw)
			if len(rawSeen) >= inputLimit || rawBytes > byteLimit {
				return false
			}
		}
		rawSeen[raw] = kind
		return collectMetadataLocator(meta, raw, kind, add, func(v string) bool {
			noteURLs[v] = true
			return true
		})
	}
	if !addRaw(meta.FeedURL, evidenceFeed) || !addRaw(meta.ImageURL, evidenceLocator) {
		return
	}
	for _, raw := range idx.addresses {
		if !addRaw(raw, evidenceFeed) {
			return
		}
	}
	for _, raw := range idx.links {
		if !addRaw(raw, evidenceLink) {
			return
		}
	}
	for _, e := range idx.Episodes {
		if e.LocatorHistoryUnknown {
			return
		}
		// A native GUID-less identity uses the enclosure as its fallback
		// identifier; it is not an independently supplied RSS GUID.
		guid := evidenceLocator
		if e.IdentityKind != "locator" {
			guid = evidenceGUID
		}
		if !addRaw(e.EnclosureURL, evidenceLocator) || !addRaw(e.GUID, guid) {
			return
		}
	}
	for v := range seen {
		meta.privateMetadata = append(meta.privateMetadata, v)
	}
	meta.privateNoteURLs = noteURLs
	meta.metadataClassified = true
}

// The role in which a retained value was observed.
type locatorEvidence uint8

const (
	evidenceLocator locatorEvidence = iota // fetched or fetchable address
	evidenceGUID                           // publisher identity
	evidenceLink                           // ordinary published link
	evidenceFeed                           // the subscription's own address
)

// Links are the weakest role and the feed's own address the strongest.
func (k locatorEvidence) stronger(than locatorEvidence) bool {
	rank := func(v locatorEvidence) int {
		switch v {
		case evidenceLink:
			return 0
		case evidenceGUID:
			return 2
		case evidenceFeed:
			return 3
		}
		return 1
	}
	return rank(k) > rank(than)
}

// Keep locator recognition identical for bounded legacy and streamed native
// contexts. Both collectors retain the complete union of protected forms.
func collectMetadataLocator(meta *PodcastMeta, raw string, kind locatorEvidence, add, addURL func(string) bool) bool {
	if raw == "" {
		return true
	}
	guid := kind == evidenceGUID
	// What the subscription's own address carries may be its access key,
	// whatever the parameter is called and however readable it is.
	secret := descriptiveSecretValue
	if kind == evidenceFeed {
		secret = feedSecretValue
	}
	u, err := url.Parse(raw)
	// A link the publisher itself published, without anything credential-
	// like in it, is not a private value for descriptive subscriptions.
	// Anything else in a stored link keeps the full locator protection.
	if kind == evidenceLink && meta.descriptiveMetadata && err == nil && u.IsAbs() && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") && !credentialPublisherLink(u) {
		return true
	}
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
	if u.Fragment != "" && (!meta.descriptiveMetadata || secret("", u.Fragment)) && !add(u.Fragment) {
		return false
	}
	return visitQueryValues(u.RawQuery, func(key, v string) bool {
		if meta.descriptiveMetadata && !secret(key, v) {
			return true
		}
		return add(v)
	})
}

// Private values are refused by substring match. A value as short as an
// ordinary word cannot be protected that way and only suppresses unrelated
// text: a one-letter tracking parameter would hide every title containing
// that letter. For descriptive subscriptions, credential-named values are
// protected from 4 bytes and other values from the opaque-token length unless
// they are readable words, such as a show's own name in a tracking parameter,
// which would otherwise hide the show's title. Readable words are no exception
// in the subscription's own address, see feedSecretValue. Strict subscriptions protect
// every value.
func descriptiveSecretValue(key, v string) bool {
	if credentialKey(key) {
		return len(v) >= 4
	}
	return feedSecretValue(key, v) && !readableWords(v)
}

func feedSecretValue(key, v string) bool {
	if credentialKey(key) {
		return len(v) >= 4
	}
	return len(v) >= 16
}

// readableWords reports whether v is at least two separated words made only of
// letters, or short numbers next to such words. Mixed letters and digits, long
// runs, mixed case inside a word and any other punctuation are not readable.
func readableWords(v string) bool {
	words := strings.FieldsFunc(v, func(r rune) bool { return r == '-' || r == '_' || r == ' ' || r == '+' || r == '.' })
	named := 0
	for _, w := range words {
		if decimalIdentifier(w) {
			if len(w) > 4 {
				return false
			}
			continue
		}
		lower := strings.ToLower(w)
		if utf8.RuneCountInString(w) > 15 || w != lower && w[1:] != lower[1:] && w != strings.ToUpper(w) {
			return false
		}
		for _, r := range w {
			if !unicode.IsLetter(r) {
				return false
			}
		}
		if len(w) > 2 {
			named++
		}
	}
	return named >= 2
}

// Publisher links often carry a literal semicolon in the query, for example
// from a doubly escaped "&amp;" in show notes. url.ParseQuery rejects those,
// which previously abandoned classification of the whole podcast. Protect a
// superset instead: every '&'-separated value, and also every value after
// splitting on ';'. A malformed escape still abandons classification.
func visitQueryValues(raw string, visit func(key, value string) bool) bool {
	pair := func(part string) bool {
		if part == "" {
			return true
		}
		// A malformed escape still fails closed, as url.ParseQuery does.
		k, v, _ := strings.Cut(part, "=")
		key, e := url.QueryUnescape(k)
		if e != nil {
			return false
		}
		value, e := url.QueryUnescape(v)
		if e != nil {
			return false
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

// titleWithheld reports that the publisher named the podcast, but the name is
// replaced because it cannot be told apart from a private feed value.
func titleWithheld(meta *PodcastMeta) bool {
	return strings.TrimSpace(meta.Title) != "" && podcastLabel(meta) != strings.TrimSpace(meta.Title)
}

func noteWithheldTitle(podcast string) {
	slog.Warn("podcast title replaced by a general one", "podcast", publicID(podcast), "reason", "the title matches a private address or value of this podcast's feed", "action", "the original title stays archived; please report it if the title is harmless")
}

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
