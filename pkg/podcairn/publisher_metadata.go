package podcairn

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"strings"
)

// A private, namespace-expanded representation of publisher extension elements.
// This is semantic source evidence, not XML that may be replayed to clients.
// Keep mixed content in order, and never rely on publisher prefix bindings.
const publisherMetadataMIME = "application/vnd.podcairn.publisher-metadata+json"
const maxPublisherMetadata = maxAcceptedFeedBytes

// personPhotoName marks a qualified person whose photo the feed may add. Its
// value is a digest; no publisher address passes through the projection.
var personPhotoName = xml.Name{Space: "urn:podcairn:person-photo", Local: "img"}

const dublinCoreNS = "http://purl.org/dc/elements/1.1/"

type publisherElement struct {
	Name             xml.Name
	Attr             []xml.Attr      `json:",omitempty"`
	Parts            []publisherPart `json:",omitempty"`
	ReferenceBase    string          `json:",omitempty"`
	BaseDeclarations []string        `json:",omitempty"`
}
type publisherPart struct {
	Text    string            `json:",omitempty"`
	Element *publisherElement `json:",omitempty"`
}

func publisherAttributes(attrs []xml.Attr) []xml.Attr {
	var out []xml.Attr
	for _, a := range attrs {
		if a.Name.Space != "xmlns" && a.Name != (xml.Name{Local: "xmlns"}) {
			out = append(out, a)
		}
	}
	return out
}

func readPublisherElement(d *xml.Decoder, start xml.StartElement, depth int) (publisherElement, error) {
	el := publisherElement{Name: start.Name, Attr: publisherAttributes(start.Attr)}
	if depth > 64 {
		return el, errXMLBounds
	}
	for {
		tok, e := d.Token()
		if e != nil {
			return el, e
		}
		switch t := tok.(type) {
		case xml.StartElement:
			child, e := readPublisherElement(d, t, depth+1)
			if e != nil {
				return el, e
			}
			el.Parts = append(el.Parts, publisherPart{Element: &child})
		case xml.CharData:
			el.Parts = append(el.Parts, publisherPart{Text: string(t)})
		case xml.EndElement:
			return el, nil
		}
	}
}

func publisherMetadataJSON(elements []publisherElement) (string, error) {
	if len(elements) == 0 {
		return "", nil
	}
	b, e := json.Marshal(elements)
	if e != nil || len(b) > maxPublisherMetadata {
		return "", errXMLBounds
	}
	return string(b), nil
}

func validatePublisherMetadataDepth(ctx context.Context, el publisherElement, depth int) error {
	if depth > maxXMLDepth {
		return errXMLBounds
	}
	for _, part := range el.Parts {
		if part.Element != nil {
			if e := validatePublisherMetadataDepth(ctx, *part.Element, depth+1); e != nil {
				return e
			}
		}
	}
	return ctx.Err()
}

func recordPublisherMetadata(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, base, raw string) error {
	if raw == "" {
		return nil
	}
	var elements []publisherElement
	if len(raw) > maxPublisherMetadata || json.Unmarshal([]byte(raw), &elements) != nil {
		return errXMLBounds
	}
	for _, el := range elements {
		if e := validatePublisherMetadataDepth(ctx, el, 1); e != nil {
			return e
		}
	}
	// Disclosure evidence has already been collected before allocation and
	// retained in the enclosing accepted-snapshot transaction. Store the
	// original publisher representation independently of its public view.
	return recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, companionDeclaration{Kind: "notes", MIME: publisherMetadataMIME, NoteRole: "metadata"}, "", []byte(raw))
}

// Only attributes admitted by publisherMetadataRule may be projected.
// Keep their reference interpretation shared with pre-allocation evidence.
func publisherLinkAttribute(name string) bool {
	return name == "href" || name == "url" || name == "domain"
}

// Only understood metadata fields have a public representation. Unknown
// extensions are preserved privately. In particular an attribute named url,
// image or src is not a general permission to render a remote resource.
func publisherMetadataRule(n xml.Name, show bool) (tag string, attributes []string, nested bool, link bool) {
	n = canonicalFeedName(n)
	switch n.Space {
	case "":
		switch n.Local {
		case "category":
			return n.Local, []string{"domain"}, false, false
		case "copyright", "language", "managingEditor", "webMaster", "rating", "author", "comments", "source":
			// source is a remote feed reference, not an ordinary descriptive field.
			if n.Local == "source" {
				return "", nil, false, false
			}
			return n.Local, nil, false, n.Local == "comments"
		case "link":
			return "link", nil, false, true
		}
	case mediaRSSNamespace:
		if n.Local == "description" {
			return "media:description", []string{"type"}, false, false
		}
	case dublinCoreNS:
		// Descriptive Dublin Core literals use the same disclosure policy as
		// publisher prose. Resource identifiers/relations are not blindly
		// promoted to public links. DC date remains private provenance:
		// it may describe an event other than publication.
		switch n.Local {
		case "creator", "contributor", "publisher", "subject", "title", "description", "type", "format", "language", "coverage", "rights":
			return "dc:" + n.Local, nil, false, false
		}
	case itunesNS:
		switch n.Local {
		case "author", "title", "subtitle", "explicit", "duration", "episode", "season", "episodeType", "type", "keywords", "complete":
			return "itunes:" + n.Local, nil, false, false
		case "category":
			return "itunes:category", []string{"text"}, true, false
		}
	case podcastNamespace:
		switch n.Local {
		case "medium":
			return "podcast:medium", nil, false, false
		case "person":
			return "podcast:person", []string{"role", "group", "href"}, false, false
		case "funding":
			return "podcast:funding", []string{"url"}, false, false
		case "license":
			return "podcast:license", []string{"url"}, false, false
		case "season", "episode":
			return "podcast:" + n.Local, []string{"name", "display"}, false, false
		case "soundbite":
			return "podcast:soundbite", []string{"startTime", "duration"}, false, false
		case "location":
			return "podcast:location", []string{"rel", "geo", "osm", "country"}, false, false
		}
	}
	return "", nil, false, false
}

// A plain XML literal has no nested element semantics or attributes.
func publisherLiteral(el publisherElement) (string, bool) {
	if len(el.Attr) != 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range el.Parts {
		if part.Element != nil {
			return "", false
		}
		b.WriteString(part.Text)
	}
	return b.String(), true
}

// Keep the original standard image children privately; the URL and image
// dimensions cannot be replayed because the delivered asset is local and
// may be a thumbnail. Qualify only the descriptive fields independently.
func qualifyPublisherImage(p *passthroughMetadata, el publisherElement) (publisherElement, bool) {
	out := publisherElement{Name: el.Name}
	if len(el.Attr) != 0 {
		return out, false
	}
	values := map[string]string{}
	seen := map[string]bool{}
	for _, part := range el.Parts {
		if part.Element == nil {
			if strings.TrimSpace(part.Text) != "" {
				return out, false
			}
			continue
		}
		child := *part.Element
		if child.Name.Space != "" {
			continue
		}
		name := child.Name.Local
		if name != "title" && name != "description" && name != "link" {
			continue
		}
		if seen[name] {
			delete(values, name)
			continue
		}
		seen[name] = true
		value, ok := publisherLiteral(child)
		if !ok || value == "" || !p.notes(value) || name == "link" && !safePublisherHref(p, value) {
			continue
		}
		values[name] = value
	}
	for _, name := range []string{"title", "link", "description"} {
		if value := values[name]; value != "" {
			child := publisherElement{Name: xml.Name{Local: name}, Parts: []publisherPart{{Text: value}}}
			out.Parts = append(out.Parts, publisherPart{Element: &child})
		}
	}
	// An empty qualified image still records that the observation exists;
	// it cannot authorize an image asset or invent missing publisher prose.
	return out, true
}

// Apply only the current, independently associated standard image's
// qualified fields; never emit the private URL or a second image element.
func applyPublisherImage(raw string, image *rssImage) {
	if image == nil {
		return
	}
	var elements []publisherElement
	if json.Unmarshal([]byte(raw), &elements) != nil {
		return
	}
	var selected *publisherElement
	for i := range elements {
		if elements[i].Name == (xml.Name{Local: "image"}) {
			if selected != nil {
				return
			} // ambiguous duplicate declarations
			selected = &elements[i]
		}
	}
	if selected == nil {
		return
	}
	for _, part := range selected.Parts {
		if part.Element == nil {
			continue
		}
		child := *part.Element
		value, ok := publisherLiteral(child)
		if !ok || child.Name.Space != "" {
			continue
		}
		switch child.Name.Local {
		case "title":
			image.Title = value
		case "link":
			image.Link = value
		case "description":
			image.Description = value
		}
	}
}

// Repeatable classifications, contributors and funding are independent
// observations. A singleton has no first/last-wins meaning; decide conflicts
// on private source evidence, before dropping unsafe text or attributes.
func singletonPublisherRole(n xml.Name) bool {
	n = canonicalFeedName(n)
	switch n.Space {
	case "":
		switch n.Local {
		case "copyright", "language", "managingEditor", "webMaster", "rating", "author", "comments", "link", "image":
			return true
		}
	case itunesNS:
		switch n.Local {
		case "author", "title", "subtitle", "explicit", "duration", "episode", "season", "episodeType", "type", "keywords", "complete":
			return true
		}
	case mediaRSSNamespace:
		return n.Local == "description"
	case podcastNamespace:
		switch n.Local {
		case "medium", "license", "season", "episode":
			return true
		}
	}
	return false
}

func equivalentPublisherElement(a, b publisherElement, depth int) bool {
	if depth > maxXMLDepth || canonicalFeedName(a.Name) != canonicalFeedName(b.Name) || a.ReferenceBase != b.ReferenceBase || len(a.Attr) != len(b.Attr) {
		return false
	}
	// Expanded attribute names are unique in admitted XML. Attribute order
	// is lexical, not a second publisher value.
	attrs := make(map[xml.Name]string, len(a.Attr))
	for _, v := range a.Attr {
		attrs[v.Name] = v.Value
	}
	for _, v := range b.Attr {
		if prior, ok := attrs[v.Name]; !ok || prior != v.Value {
			return false
		}
	}
	a.Attr, b.Attr = nil, nil
	at, aLiteral := publisherLiteral(a)
	bt, bLiteral := publisherLiteral(b)
	if aLiteral && bLiteral {
		return at == bt
	}
	if len(a.Parts) != len(b.Parts) {
		return false
	}
	for i, p := range a.Parts {
		q := b.Parts[i]
		if p.Text != q.Text || (p.Element == nil) != (q.Element == nil) {
			return false
		}
		if p.Element != nil && !equivalentPublisherElement(*p.Element, *q.Element, depth+1) {
			return false
		}
	}
	return true
}

// A preserved scope may resolve a presentation link, never acquire it.
func publisherScopedLink(el publisherElement, value string) string {
	if el.ReferenceBase == "" {
		return value
	}
	return documentFeedBase(el.ReferenceBase).link(value)
}

// Project each element independently, so a private author or unsafe link does
// not suppress an unrelated valid duration, category or episode number.
func qualifyPublisherMetadata(p *passthroughMetadata, raw []byte, show bool) ([]byte, error) {
	var source []publisherElement
	if len(raw) > maxPublisherMetadata || json.Unmarshal(raw, &source) != nil {
		return nil, errMediaHeld
	}
	var project func(publisherElement, int) (publisherElement, bool)
	project = func(el publisherElement, depth int) (publisherElement, bool) {
		if show && depth == 1 && el.Name == (xml.Name{Local: "image"}) {
			return qualifyPublisherImage(p, el)
		}
		tag, attrs, nested, link := publisherMetadataRule(el.Name, show)
		if tag == "" || depth > 16 || p.ctx.Err() != nil {
			return publisherElement{}, false
		}
		if tag == "media:description" {
			if typ := unqualifiedAttribute(el.Attr, "type"); typ != "" && typ != "plain" {
				return publisherElement{}, false
			}
		}
		out := publisherElement{Name: canonicalFeedName(el.Name)}
		var text strings.Builder
		seen := map[string]bool{}
		for _, a := range el.Attr {
			if a.Name.Space != "" {
				continue
			}
			for _, name := range attrs {
				if a.Name.Local == name {
					if seen[name] {
						// Never emit duplicate XML attributes or choose between
						// contradictory publisher declarations.
						return publisherElement{}, false
					}
					seen[name] = true
					if publisherLinkAttribute(name) {
						value := publisherScopedLink(el, a.Value)
						if !safePublisherHref(p, value) {
							continue
						}
						a.Value = value
					}
					if tag == "podcast:location" && !qualifiedLocationAttribute(p, name, a.Value) {
						// An unknown relationship must not be changed into the
						// namespace's default (subject) by dropping the attribute.
						if name == "rel" {
							return publisherElement{}, false
						}
						continue
					}
					if p.notes(a.Value) {
						out.Attr = append(out.Attr, a)
					}
				}
			}
		}
		for _, part := range el.Parts {
			if part.Element == nil {
				text.WriteString(part.Text)
				continue
			}
			if !nested || canonicalFeedName(part.Element.Name) != canonicalFeedName(el.Name) {
				return publisherElement{}, false
			}
			if child, ok := project(*part.Element, depth+1); ok {
				out.Parts = append(out.Parts, publisherPart{Element: &child})
			}
		}
		value := text.String()
		if link {
			value = publisherScopedLink(el, value)
		}
		if !p.notes(value) || link && !safePublisherHref(p, value) || tag == "podcast:location" && !chapterExtensionText(p, value) || tag == "podcast:location" && strings.TrimSpace(value) == "" {
			return publisherElement{}, false
		}
		if value != "" {
			out.Parts = append([]publisherPart{{Text: value}}, out.Parts...)
		}
		if len(out.Attr) == 0 && len(out.Parts) == 0 {
			return publisherElement{}, false
		}
		// An empty required attribute would create a broken reference.
		if tag == "podcast:funding" {
			for _, a := range out.Attr {
				if a.Name.Local == "url" {
					return out, true
				}
			}
			return publisherElement{}, false
		}
		if tag == "itunes:category" {
			for _, a := range out.Attr {
				if a.Name.Local == "text" && a.Value != "" {
					return out, true
				}
			}
			return publisherElement{}, false
		}
		return out, true
	}
	first := make(map[xml.Name]int)
	conflicts := make(map[xml.Name]bool)
	for i, el := range source {
		key := canonicalFeedName(el.Name)
		if !singletonPublisherRole(key) {
			continue
		}
		if prior, ok := first[key]; ok {
			conflicts[key] = conflicts[key] || !equivalentPublisherElement(source[prior], el, 1)
		} else {
			first[key] = i
		}
	}
	var qualified []publisherElement
	seen := make(map[string]bool)
	for i, el := range source {
		if e := p.ctx.Err(); e != nil {
			return nil, e
		}
		key := canonicalFeedName(el.Name)
		if singletonPublisherRole(key) && (conflicts[key] || first[key] != i) {
			continue
		}
		if v, ok := project(el, 1); ok {
			if photo := personPhotoKey(el); photo != "" && key == (xml.Name{Space: podcastNamespace, Local: "person"}) {
				v.Attr = append(v.Attr, xml.Attr{Name: personPhotoName, Value: photo})
			}
			b, e := json.Marshal(v)
			if e != nil {
				return nil, e
			}
			if !seen[string(b)] {
				seen[string(b)] = true
				qualified = append(qualified, v)
			}
		}
	}
	if len(qualified) == 0 {
		return nil, errMediaHeld
	}
	b, e := json.Marshal(qualified)
	return b, e
}

func publisherWebsite(raw string) string {
	var elements []publisherElement
	if json.Unmarshal([]byte(raw), &elements) != nil {
		return ""
	}
	for _, el := range elements {
		if el.Name.Space == "" && el.Name.Local == "link" && len(el.Parts) == 1 && el.Parts[0].Element == nil {
			return el.Parts[0].Text
		}
	}
	return ""
}

func encodePublisherMetadata(enc *xml.Encoder, raw string, show bool, extra *rssSupplements) error {
	if raw == "" {
		return nil
	}
	var elements []publisherElement
	if len(raw) > maxPublisherMetadata || json.Unmarshal([]byte(raw), &elements) != nil {
		return errMediaHeld
	}
	var encode func(publisherElement) error
	encode = func(el publisherElement) error {
		tag, _, _, _ := publisherMetadataRule(el.Name, show)
		if tag == "" {
			return errMediaHeld
		}
		start := rssElement(tag)
		for _, a := range el.Attr {
			if a.Name == personPhotoName {
				link := extra.photo(a.Value)
				if link == "" {
					continue
				}
				a = xml.Attr{Name: xml.Name{Local: "img"}, Value: link}
			}
			start.Attr = append(start.Attr, a)
		}
		if e := enc.EncodeToken(start); e != nil {
			return e
		}
		for _, part := range el.Parts {
			if part.Element != nil {
				if e := encode(*part.Element); e != nil {
					return e
				}
			} else if e := enc.EncodeToken(xml.CharData(part.Text)); e != nil {
				return e
			}
		}
		return enc.EncodeToken(start.End())
	}
	for _, el := range elements {
		if show && el.Name.Space == "" && (el.Name.Local == "link" || el.Name.Local == "image") {
			continue
		}
		if e := encode(el); e != nil {
			return e
		}
	}
	return nil
}
