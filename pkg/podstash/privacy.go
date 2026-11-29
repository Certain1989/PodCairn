package podstash

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Never deliberately copy a locator, its query values, or a raw GUID into
// descriptive fields. Arbitrary encoded secrets in untrusted media cannot be
// detected universally. Unqualified media must be held, not called sanitized.
func safeMetadata(text, fallback string, private ...string) string {
	if len(text) > 1024 || !utf8.ValidString(text) {
		return fallback
	}
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fallback
		}
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "://") || strings.Contains(lower, "www.") || strings.Contains(lower, "http%3a") || strings.Contains(lower, "https%3a") {
		return fallback
	}
	for _, raw := range private {
		if raw == "" {
			continue
		}
		if strings.Contains(text, raw) {
			return fallback
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		if u.User != nil {
			if v := u.User.Username(); v != "" && strings.Contains(text, v) {
				return fallback
			}
			if v, ok := u.User.Password(); ok && v != "" && strings.Contains(text, v) {
				return fallback
			}
		}
		for _, values := range u.Query() {
			for _, v := range values {
				if v != "" && (strings.Contains(text, v) || strings.Contains(text, url.QueryEscape(v)) || strings.Contains(text, url.PathEscape(v))) {
					return fallback
				}
			}
		}
	}
	return strings.TrimSpace(text)
}

func podcastLabel(meta *PodcastMeta) string {
	if meta.SourceGeneration != 0 {
		return "Podcast"
	}
	return safeMetadata(meta.Title, "Podcast", meta.FeedURL, meta.ImageURL)
}
func episodeLabel(meta *PodcastMeta, ep *EpisodeEntry) string {
	if meta.SourceGeneration != 0 {
		return "Episode"
	}
	return safeMetadata(ep.Title, "Episode", meta.FeedURL, meta.ImageURL, ep.EnclosureURL, ep.GUID)
}
