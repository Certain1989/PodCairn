package podcairn

import (
	"encoding/json"
	"mime"
	"slices"
	"strings"
)

const mediaRSSNamespace = "http://search.yahoo.com/mrss/"

// Only direct item content and direct content in a media group are edition
// declarations. Other Media RSS material remains private source evidence.
// A default flag is a player preference, not original-archive authority.
type mediaRSSAudio struct {
	seen, potential, contrary bool
	variants                  []RSSEnclosure
}

func mediaAudioType(raw string) bool {
	typ, _, e := mime.ParseMediaType(raw)
	return e == nil && strings.HasPrefix(typ, "audio/") && typ != "audio/*" && !isWavPackCorrection(typ)
}

func (m *mediaRSSAudio) content(el *publisherElement, scope feedBase) error {
	m.seen = true
	typ := unqualifiedAttribute(el.Attr, "type")
	medium := unqualifiedAttribute(el.Attr, "medium")
	audio := mediaAudioType(typ)
	m.potential = m.potential || medium == "audio" || audio
	if medium != "" && medium != "audio" || typ != "" && !audio || medium != "audio" && !audio {
		m.contrary = true
		return preservePublisherScope(el, scope)
	}
	// Never treat nested editions as ordinary metadata of this edition.
	for _, part := range el.Parts {
		if part.Element != nil && part.Element.Name.Space == mediaRSSNamespace && (part.Element.Name.Local == "content" || part.Element.Name.Local == "group") {
			m.contrary = true
		}
	}
	raw := unqualifiedAttribute(el.Attr, "url")
	loc := scope.link(raw)
	if e := preservePublisherScope(el, scope); e != nil {
		return e
	}
	if !validNewLocator(loc) {
		m.contrary = true
		return nil
	}
	v := RSSEnclosure{URL: loc, Type: typ, Length: unqualifiedAttribute(el.Attr, "fileSize")}
	if !slices.Contains(m.variants, v) {
		if len(m.variants) >= maxStandardEnclosureDeclarations {
			return errXMLBounds
		}
		if e := scope.charge(len(loc)); e != nil {
			return e
		}
		m.variants = append(m.variants, v)
	}
	return nil
}

func (m *mediaRSSAudio) observe(el *publisherElement, scope feedBase) error {
	if el.Name.Space != mediaRSSNamespace {
		return nil
	}
	switch el.Name.Local {
	case "content":
		return m.content(el, scope)
	case "group":
		for _, part := range el.Parts {
			child := part.Element
			if child == nil || child.Name.Space != mediaRSSNamespace {
				continue
			}
			if child.Name.Local == "content" {
				if e := m.content(child, scope.child(child.Attr)); e != nil {
					return e
				}
			} else if child.Name.Local == "group" {
				// Nested groups have no admitted association semantics.
				m.seen, m.contrary = true, true
			}
		}
	}
	return nil
}

// Combine explicit audio candidates before assigning a locator identity. A
// standard enclosure, including an explicit empty one, retains precedence.
// With no standard authority we reject competing candidate sets instead of
// choosing an edition or claiming a potentially incomplete snapshot.
func (m *mediaRSSAudio) selectFallback(item *RSSItem, alternates []RSSEnclosure) error {
	if !m.seen {
		return nil
	}
	for _, v := range alternates {
		typ, _, e := mime.ParseMediaType(v.Type)
		if e == nil && isWavPackCorrection(typ) {
			continue // a correction resource is not a second audio edition
		}
		audio := mediaAudioType(v.Type)
		m.potential = m.potential || audio
		if !audio || !validNewLocator(v.URL) {
			m.contrary = true
			continue
		}
		m.potential = true
		if !slices.Contains(m.variants, v) {
			if len(m.variants) >= maxStandardEnclosureDeclarations {
				return errXMLBounds
			}
			m.variants = append(m.variants, v)
		}
	}
	if !m.potential && len(m.variants) == 0 {
		return nil // no explicit audio declaration
	}
	if m.contrary || item.AlternateOverflow || len(m.variants) == 0 {
		return errAmbiguousEnclosure
	}
	if len(m.variants) == 1 {
		item.Enclosure = m.variants[0]
		return nil
	}
	enc, _, e := equivalentStandardEnclosures(m.variants)
	if e != nil {
		return e
	}
	b, e := json.Marshal(m.variants)
	if e != nil || len(b) > maxPrivateObservation {
		return errXMLBounds
	}
	item.Enclosure = enc
	item.FallbackEnclosuresJSON = string(b)
	return nil
}

// Only a directly declared untimed thumbnail has show/episode cover scope.
// A group/content thumbnail may describe a different edition; a timed
// thumbnail belongs to a position. Preserve both in private XML instead.
type mediaRSSArtwork struct {
	seen, conflict bool
	locator        string
}

func (m *mediaRSSArtwork) observe(el publisherElement, scope feedBase) error {
	if el.Name.Space != mediaRSSNamespace || el.Name.Local != "thumbnail" {
		return nil
	}
	for _, a := range el.Attr {
		if a.Name.Space == "" && a.Name.Local == "time" {
			return nil
		}
	}
	loc := scope.link(unqualifiedAttribute(el.Attr, "url"))
	if !validNewLocator(loc) {
		m.conflict = true
		return nil
	}
	if e := scope.charge(len(loc)); e != nil {
		return e
	}
	if m.seen && loc != m.locator {
		m.conflict = true
	}
	m.seen, m.locator = true, loc
	return nil
}

func (m mediaRSSArtwork) value() string {
	if m.conflict {
		return ""
	}
	return m.locator
}
