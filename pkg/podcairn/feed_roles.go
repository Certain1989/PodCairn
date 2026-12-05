package podcairn

import (
	"encoding/xml"
	"reflect"
)

const legacyITunesNS = "http://www.itunes.com/DTDs/Podcast-1.0.dtd"
const legacyPodcastNS = "https://github.com/Podcastindex-org/podcast-namespace/blob/main/docs/1.0.md"

// Only these documented historical URI aliases have the same meaning.
// Never infer a namespace from the prefix or case-fold an arbitrary URI.
func canonicalFeedName(n xml.Name) xml.Name {
	switch n.Space {
	case legacyITunesNS:
		n.Space = itunesNS
	case legacyPodcastNS:
		n.Space = podcastNamespace
	}
	return n
}

type feedRole struct {
	value    string
	noteBase string
	conflict bool
	keep     bool
	raw      []publisherElement
}

// Typed singleton roles may be observed repeatedly. Retain the declarations
// privately, but do not choose a value from a contradictory set. The raw
// names (including historical namespaces) are not rewritten.
type feedRoles struct {
	roles map[xml.Name]*feedRole
	order []xml.Name
}

func (r *feedRoles) add(dst *string, value string, el publisherElement, keep bool) error {
	if r.roles == nil {
		r.roles = make(map[xml.Name]*feedRole)
	}
	key := canonicalFeedName(el.Name)
	role := r.roles[key]
	if role == nil {
		role = &feedRole{value: value}
		r.roles[key] = role
		r.order = append(r.order, key)
	} else if role.value != value {
		role.conflict = true
	}
	role.keep = role.keep || keep || key != el.Name
	*dst = role.value
	if role.conflict {
		*dst = ""
	}
	for _, prior := range role.raw {
		if reflect.DeepEqual(prior, el) {
			return nil
		}
	}
	if len(role.raw) >= 64 {
		return errXMLBounds
	}
	role.raw = append(role.raw, el)
	return nil
}

func (r *feedRoles) metadata(out []publisherElement) []publisherElement {
	for _, key := range r.order {
		role := r.roles[key]
		if role.keep || role.conflict || len(role.raw) > 1 {
			out = append(out, role.raw...)
		}
	}
	return out
}

func (r *feedRoles) scalar(d *xml.Decoder, start xml.StartElement, scope feedBase, dst *string, keep, link bool) error {
	el, e := readPublisherElement(d, start, 1)
	if e != nil {
		return e
	}
	literal := el
	literal.Attr = nil
	value, ok := publisherLiteral(literal)
	keep = keep || !ok || len(el.Attr) > 0
	if link {
		resolved := scope.link(value)
		if resolved != value || len(scope.declared) > 0 {
			if e := scope.evidence(&el); e != nil {
				return e
			}
			keep = true
		}
		value = resolved
	}
	return r.add(dst, value, el, keep)
}

func (r *feedRoles) note(d *xml.Decoder, start xml.StartElement, scope feedBase, dst, baseDst *string) error {
	var value string
	if e := decodePublisherNote(d, &start, &value); e != nil {
		return e
	}
	// The same decoded text or literal mixed-markup string is already the
	// ordinary note body. Retain the full declaration when it is disputed,
	// uses an alias or supplies additional lexical scope/attributes.
	el := publisherElement{Name: start.Name, Attr: publisherAttributes(start.Attr), Parts: []publisherPart{{Text: value}}}
	if len(scope.declared) > 0 {
		if e := scope.evidence(&el); e != nil {
			return e
		}
	}
	var base string
	if !scope.invalid && scope.url != nil && noteNeedsBase(value) {
		base = scope.value()
		if e := scope.charge(len(base)); e != nil {
			return e
		}
	}
	key := canonicalFeedName(start.Name)
	prior := r.roles[key]
	if e := r.add(dst, value, el, len(el.Attr) > 0 || len(scope.declared) > 0); e != nil {
		return e
	}
	role := r.roles[key]
	if prior != nil && role.noteBase != base {
		role.conflict = true
		*dst = ""
	}
	role.noteBase = base
	*baseDst = base
	if role.conflict {
		*baseDst = ""
	}
	return nil
}

func (r *feedRoles) image(d *xml.Decoder, start xml.StartElement, scope feedBase, dst *string) error {
	raw := unqualifiedAttribute(start.Attr, "href")
	loc, e := scope.acquisition(raw)
	if e != nil {
		return e
	}
	el, e := readPublisherElement(d, start, 1)
	if e != nil {
		return e
	}
	keep := raw != loc || len(scope.declared) > 0
	if keep {
		if e := scope.evidence(&el); e != nil {
			return e
		}
	}
	return r.add(dst, loc, el, keep || len(el.Attr) > 1 || len(el.Parts) > 0)
}

// Keep scoped evidence for generic publisher metadata which may later be
// qualified for presentation. Unknown elements never become fetch authority.
func preservePublisherScope(el *publisherElement, scope feedBase) error {
	keep := len(scope.declared) > 0
	for _, a := range el.Attr {
		switch a.Name.Local {
		case "url", "href", "domain":
			keep = keep || scope.link(a.Value) != a.Value
		}
	}
	if el.Name.Local == "link" || el.Name.Local == "comments" {
		literal := *el
		literal.Attr = nil
		if value, ok := publisherLiteral(literal); ok {
			keep = keep || scope.link(value) != value
		}
	}
	if keep {
		return scope.evidence(el)
	}
	return nil
}
