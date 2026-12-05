package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"html"
	"io"
	"net/url"
	"strings"
)

// Feed disclosure evidence is independent of episode allocation and fetch
// authority. Bound both the number of entries and their total decoded size.
// A bound hit never qualifies partial evidence for descriptive output.
const maxFeedContextBytes = 4 * maxFeedSize
const maxFeedContextEntries = 200000

type feedReferenceKind uint8

const (
	feedLink    feedReferenceKind = 1 << iota // a potentially sensitive link
	feedLocator                               // explicit resource declaration
	feedGUID                                  // publisher identity declaration
)

type feedReferenceEvidence struct {
	documentBase    feedBase
	scopedWork      int
	scopedExhausted bool
	refs            map[string]feedReferenceKind
	bytes           int
	incomplete      bool
}

func (r *feedReferenceEvidence) add(raw string, kind feedReferenceKind) {
	if raw == "" {
		return
	}
	if previous, exists := r.refs[raw]; exists {
		r.refs[raw] = previous | kind
		return
	}
	if len(raw) > maxLocatorBytes || len(r.refs) >= maxFeedContextEntries || r.bytes+len(raw) > maxFeedContextBytes {
		r.incomplete = true
		return
	}
	if r.refs == nil {
		r.refs = make(map[string]feedReferenceKind)
	}
	r.refs[raw] = kind
	r.bytes += len(raw)
}

func (r *feedReferenceEvidence) links(text string) {
	collect := func(s string) {
		for _, v := range noteLink.FindAllString(s, -1) {
			r.add(v, feedLink)
			r.add(strings.TrimRight(v, ".,;!:"), feedLink)
		}
	}
	if strings.Contains(text, "://") {
		collect(text)
		// Escaped HTML in publisher notes is evidence, not active markup.
		if strings.Contains(text, "&") {
			if decoded := html.UnescapeString(text); decoded != text {
				collect(decoded)
			}
		}
	}
}

func (r *feedReferenceEvidence) scopedReference(base feedBase, raw string, kind feedReferenceKind) {
	r.add(raw, kind)
	if raw == "" {
		return
	}
	if base.invalid {
		r.incomplete = true
		return
	}
	if base.url != nil && !r.scopedExhausted {
		n := len(base.value()) + len(raw)
		if n > maxFeedContextBytes-r.scopedWork {
			r.scopedExhausted = true
			r.incomplete = true
			return
		}
		r.scopedWork += n
		r.protect(base.value(), raw, kind)
	}
}

func (r *feedReferenceEvidence) element(start xml.StartElement, base feedBase) {
	for _, a := range start.Attr {
		if a.Name.Space == "xmlns" || a.Name.Space == "" && a.Name.Local == "xmlns" {
			continue
		}
		kind := feedLink
		if a.Name.Space == "http://www.w3.org/XML/1998/namespace" && a.Name.Local == "base" {
			r.add(a.Value, feedLocator)
			if base.invalid {
				r.incomplete = true
			} else {
				r.add(base.value(), feedLocator)
			}
			continue
		}
		switch strings.ToLower(a.Name.Local) {
		case "url", "href", "uri", "src", "img", "image", "poster", "link":
			switch start.Name.Local {
			case "enclosure", "alternateEnclosure", "source", "image", "thumbnail", "transcript", "chapters", "content":
				kind = feedLocator
			case "chapter":
				if a.Name.Local == "image" || a.Name.Local == "img" {
					kind = feedLocator
				}
			}
			r.scopedReference(base, a.Value, kind)
		}
		r.links(a.Value)
	}
}

func (r *feedReferenceEvidence) text(name xml.Name, text string, base feedBase) {
	switch name.Local {
	case "guid":
		if name.Space == "" {
			r.add(text, feedGUID)
		}
	case "url":
		r.scopedReference(base, text, feedLocator)
	case "link", "uri":
		r.scopedReference(base, text, feedLink)
	}
	r.links(text)
	// The same bounded inert HTML token model used for note projection
	// recognizes relative links in CDATA/escaped publisher markup too.
	if strings.Contains(text, "<") && strings.Contains(text, ">") {
		r.markupLinks(text, base)
	}
}

func (r *feedReferenceEvidence) markupLinks(text string, base feedBase) {
	d := xml.NewDecoder(strings.NewReader("<note>" + text + "</note>"))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	depth := 0
	var scopes [maxXMLDepth]feedBase
	for n := 0; n <= 65536; n++ {
		tok, e := d.Token()
		if e == io.EOF && depth == 0 {
			return
		}
		if e != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXMLDepth || len(t.Attr) > 64 {
				r.incomplete = true
				return
			}
			parent := base
			if depth > 1 {
				parent = scopes[depth-2]
			}
			scopes[depth-1] = noteChildBase(parent, t.Attr)
			if scopes[depth-1].invalid {
				r.incomplete = true
			}
			r.element(t, scopes[depth-1])
		case xml.EndElement:
			depth--
			if depth < 0 {
				r.incomplete = true
				return
			}
		case xml.CharData:
			r.links(string(t))
		}
	}
	r.incomplete = true
}

// Include the otherwise unprojected references in quiet-poll equality. A
// changed reference in a discarded role must not bypass context retention.
func (r *feedReferenceEvidence) digest() string {
	if r == nil || len(r.refs) == 0 && !r.incomplete {
		return ""
	}
	b, _ := json.Marshal(struct {
		Refs       map[string]feedReferenceKind
		Incomplete bool
	}{r.refs, r.incomplete})
	return catalogueDigest(b)
}

func sensitivePublisherLink(u *url.URL) bool {
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return true
	}
	for _, form := range decodedForms(u.EscapedPath()) {
		for _, seg := range strings.Split(form, "/") {
			key, _, _ := strings.Cut(seg, "=")
			if credentialKey(key) || opaquePathComponent(seg) {
				return true
			}
		}
	}
	return false
}

// Resolve for disclosure only, including links that are ineligible for the
// checked transport. Never give these references acquisition authority.
func (r *feedReferenceEvidence) protect(base, raw string, kind feedReferenceKind) {
	if raw == "" || strings.TrimSpace(raw) == "" && kind&feedGUID == 0 {
		return
	}
	if kind&feedGUID != 0 {
		r.add(raw, feedGUID)
	}
	if kind&(feedLocator|feedLink) == 0 {
		return
	}
	u := chapterLink(base, strings.TrimSpace(raw))
	if u == nil {
		if kind&feedLocator != 0 || strings.ContainsAny(raw, "?#") || strings.Contains(raw, "://") {
			r.add(raw, feedLocator)
			r.incomplete = true
		}
		return
	}
	if kind&feedLocator != 0 || sensitivePublisherLink(u) {
		r.add(raw, feedLocator)
		r.add(u.String(), feedLocator)
	}
}

func collectFeedPrivacy(feed *RSSFeed, requested, effective string) *feedReferenceEvidence {
	r := &feedReferenceEvidence{}
	if feed.privateRefs != nil {
		r.incomplete = feed.privateRefs.incomplete
		for raw, kind := range feed.privateRefs.refs {
			r.protect(effective, raw, kind)
		}
	}
	// The typed representation supplies current resolved primary locators,
	// including callers constructing a synthetic feed without an XML pass.
	for _, raw := range []string{requested, effective, feed.Channel.Image.URL, feed.Channel.ITunesImage, feed.Channel.MediaImage} {
		r.protect(effective, raw, feedLocator)
	}
	// Synthetic typed feeds may not have the XML evidence pass. Protect
	// the same scoped note references before any descriptive path decision.
	protectNotes := func(scopes publisherNoteBases, description, summary, encoded string) {
		for _, n := range []struct{ base, body string }{{scopes.Description, description}, {scopes.Summary, summary}, {scopes.Encoded, encoded}} {
			if n.base != "" {
				r.protect(effective, n.base, feedLocator)
				r.markupLinks(n.body, documentFeedBase(n.base))
			}
		}
	}
	if feed.privateRefs == nil {
		protectNotes(feed.Channel.NoteBases, feed.Channel.Description, feed.Channel.ITunesSummary, feed.Channel.ContentEncoded)
	}
	for _, item := range feed.Channel.Items {
		if feed.privateRefs == nil {
			protectNotes(item.NoteBases, item.Description, item.ITunesSummary, item.ContentEncoded)
		}
		r.protect(effective, item.GUID, feedGUID)
		r.protect(effective, item.RawBlankGUID, feedGUID)
		r.protect(effective, item.Enclosure.URL, feedLocator)
		r.protect(effective, item.ITunesImage.Href, feedLocator)
		r.protect(effective, item.MediaImage, feedLocator)
		if item.AlternateOverflow || item.CompanionOverflow {
			r.incomplete = true
		}
		if item.AlternateJSON != "" {
			var alternatives []RSSEnclosure
			if json.Unmarshal([]byte(item.AlternateJSON), &alternatives) != nil || len(alternatives) > 64 {
				r.incomplete = true
			} else {
				for _, v := range alternatives {
					r.protect(effective, v.URL, feedLocator)
				}
			}
		}
		if item.CompanionJSON != "" {
			var ds []companionDeclaration
			if json.Unmarshal([]byte(item.CompanionJSON), &ds) != nil || len(ds) > maxEpisodeCompanionDeclarations {
				r.incomplete = true
			} else {
				for _, d := range ds {
					r.protect(effective, d.URL, feedLocator)
				}
			}
		}
	}
	return r
}

// Initial folder naming and non-mutating previews use the very same evidence
// as the catalogue transaction. The existing bounded in-memory classifier
// deliberately falls back to neutral labels if it cannot complete.
func classifyFeedPrivacy(meta *PodcastMeta, r *feedReferenceEvidence) {
	if r.incomplete {
		classifyMetadata(meta, nil)
		return
	}
	limit, byteLimit := redactionInputLimits(meta.descriptiveMetadata)
	if len(r.refs) > limit || r.bytes > byteLimit {
		classifyMetadata(meta, nil)
		return
	}
	idx := &EpisodeIndex{Episodes: make([]EpisodeEntry, 0, len(r.refs))}
	for raw, kind := range r.refs {
		if kind&feedGUID != 0 {
			idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: raw, IdentityKind: "guid"})
		} else {
			idx.Episodes = append(idx.Episodes, EpisodeEntry{EnclosureURL: raw})
		}
	}
	classifyMetadata(meta, idx)
}

func retainFeedPrivacy(ctx context.Context, tx *sql.Tx, podcast string, r *feedReferenceEvidence, previous ...string) error {
	values := make(map[string]bool, len(r.refs)+len(previous))
	for raw := range r.refs {
		values[raw] = true
	}
	for _, raw := range previous {
		values[raw] = true
	}
	if e := retainPrivateLocators(ctx, tx, podcast, values); e != nil {
		return e
	}
	if r.incomplete {
		return restrictMediaContext(ctx, tx, podcast, "locator-capacity")
	}
	return nil
}
