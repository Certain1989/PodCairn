package podcairn

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limit the redaction working set and matching cost. If a complete context
// cannot be built within these bounds, publish only generic descriptive labels.
const maxRedactionInputs = 4096
const maxRedactionBytes = 256 << 10

// Public path assertions avoid expanding ordinary complete URLs into the
// matching set. Still bound the total history inspected, separately from
// the protected-component matching budget (which is unchanged).
func redactionInputLimits(publicPaths bool) (int, int) {
	if publicPaths {
		return 3*maxFeedItems + 8, maxFeedSize
	}
	return maxRedactionInputs, maxRedactionBytes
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

// Classify the entire archive's known locators and GUIDs once, not for every
// rendered episode. Never retain an incomplete context after a bound is hit.
func classifyMetadata(meta *PodcastMeta, idx *EpisodeIndex) {
	meta.privateMetadata = nil
	meta.metadataClassified = false
	meta.metadataAttempted = true
	if idx == nil || meta.MetadataHistoryUnknown || idx.MetadataHistoryUnknown {
		return
	}
	total := 0
	seen := map[string]bool{}
	rawSeen := map[string]bool{} // true means processed with GUID protection
	rawBytes := 0
	inputLimit, byteLimit := redactionInputLimits(meta.publicPaths)
	add := func(secret string) bool {
		if secret == "" {
			return true
		}
		for _, value := range decodedForms(secret) {
			for _, v := range []string{value, url.QueryEscape(value), url.PathEscape(value)} {
				v = strings.ToLower(v)
				if v == "" || seen[v] {
					continue
				}
				total += len(v)
				if total > maxRedactionBytes || len(seen) >= maxRedactionInputs {
					return false
				}
				seen[v] = true
			}
		}
		return true
	}
	addRaw := func(raw string, guid bool) bool {
		if raw == "" {
			return true
		}
		// A value used in both roles must receive the stronger protection,
		// even if it was first encountered as an asserted-public URL.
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
		u, err := url.Parse(raw)
		// Complete plain HTTP(S) URLs, including escaped forms, are already
		// rejected structurally by publicText. Do not spend the secret budget
		// on redundant full URL variants. Still retain GUID path components,
		// and all explicit credential values and non-URL GUIDs.
		plain := err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
		if (!meta.publicPaths || !plain) && !add(raw) {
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
		// A public subscription is an explicit operator assertion, not a
		// guess based on the spelling of a path. Keep full locators, GUIDs
		// and query/userinfo values protected in both modes. A URL with
		// query or userinfo may also carry path credentials, so retain all
		// its path components even in public mode.
		if !meta.publicPaths || guid || !plain {
			for _, segment := range strings.Split(u.EscapedPath(), "/") {
				if !add(segment) {
					return false
				}
			}
		}
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return false
		}
		for _, values := range query {
			for _, v := range values {
				if !add(v) {
					return false
				}
			}
		}
		return true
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
	meta.metadataClassified = true
}

// Compare known locator/GUID components before generating any public label.
// Percent-encoded forms and private path components are also checked. This is
// intentionally conservative, not a general arbitrary-secret detector.
func publicText(meta *PodcastMeta, text, fallback string) string {
	if !meta.metadataClassified || meta.SourceGeneration != 0 || len(text) > 1024 || !utf8.ValidString(text) {
		return fallback
	}
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fallback
		}
	}
	for _, v := range decodedForms(text) {
		v = strings.ToLower(v)
		if strings.Contains(v, "://") || strings.Contains(v, "www.") || strings.Contains(v, "http%3a") || strings.Contains(v, "https%3a") {
			return fallback
		}
		for _, secret := range meta.privateMetadata {
			if strings.Contains(v, secret) {
				return fallback
			}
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
