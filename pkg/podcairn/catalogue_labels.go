package podcairn

import (
	"context"
	"strings"
)

// A management overview and OPML outline need only the two display labels.
// Compare those fixed candidates against all retained evidence, instead of
// materializing an index for each archive on the page. Never mark the source
// metadata generally classified: the result qualifies only these two values.
func cataloguePublicMeta(ctx context.Context, q catalogueQuery, podcast string, m *PodcastMeta) (PodcastMeta, error) {
	version, e := catalogueMetadataPolicy(ctx, q, podcast, m)
	out := publicMeta(*m) // unclassified, so both labels start at their fallbacks
	if e != nil || version == 0 {
		return out, e
	}
	if version < 4 {
		if e = classifyCatalogue(ctx, q, podcast, m); e != nil {
			return out, e
		}
		return publicMeta(*m), nil
	}
	return nativePublicMeta(ctx, m, func(add func(string, bool) bool) (bool, error) {
		return visitNativeEvidence(ctx, q, podcast, m, add)
	})
}

// The same label proof can consume a private immutable evidence snapshot.
func nativePublicMeta(ctx context.Context, m *PodcastMeta, visit func(func(string, bool) bool) (bool, error)) (PodcastMeta, error) {
	out := publicMeta(*m)
	type label struct {
		text  string
		forms []string
		ok    bool
	}
	labels := [2]label{{text: m.Title}, {text: m.Author}}
	for i := range labels {
		l := &labels[i]
		l.forms, l.ok = publicLabelForms(l.text)
		l.ok = l.ok && (m.descriptiveMetadata || m.SourceGeneration == 0)
	}
	add := func(secret string) bool {
		return visitMetadataSecretForms(secret, func(v string) bool {
			for i := range labels {
				l := &labels[i]
				if !l.ok {
					continue
				}
				for _, form := range l.forms {
					if strings.Contains(form, v) {
						l.ok = false
						break
					}
				}
			}
			return ctx.Err() == nil
		})
	}
	complete, e := visit(func(raw string, guid bool) bool {
		return ctx.Err() == nil && collectMetadataLocator(m, raw, guid, add, func(string) bool { return true })
	})
	if e != nil || !complete {
		m.MetadataContextRestricted = true
		return out, e
	}
	if labels[0].ok {
		out.Title = strings.TrimSpace(labels[0].text)
	}
	if labels[1].ok {
		out.Author = strings.TrimSpace(labels[1].text)
	}
	return out, nil
}
