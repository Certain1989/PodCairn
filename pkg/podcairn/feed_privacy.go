package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"html"
	"io"
	"net/url"
	"regexp"
	"strings"
)

// Feed disclosure evidence is independent of episode allocation and fetch
// authority. Bound both the number of entries and their total decoded size.
// A bound hit never qualifies partial evidence for descriptive output.
const maxFeedContextBytes = 4 * maxFeedSize
const maxFeedContextEntries = 200000

type feedReferenceKind uint8

const (
	feedLink          feedReferenceKind = 1 << iota // a potentially sensitive link
	feedLocator                                     // explicit resource declaration
	feedGUID                                        // publisher identity declaration
	feedKnownLink                                   // an understood presentation reference
	feedPublishedLink                               // an ordinary publisher link with a query or fragment
	feedAddress                                     // the subscription's own address or a hop towards it
)

// The durable role of a retained address. A value that holds any locator
// or identity role is a locator; only a value that is nothing but an
// ordinary published link is stored as a link. The subscription's own address
// keeps its role whatever else mentions it.
func (k feedReferenceKind) role() string {
	if k&feedAddress != 0 {
		return locatorRoleFeed
	}
	if k&^feedPublishedLink == 0 && k != 0 {
		return locatorRoleLink
	}
	return locatorRoleLocator
}

// The presentation rules identify understood reference fields; the broader
// evidence-only names also protect unprojected resource and extension roles.
// None of this inventory grants acquisition authority.
func feedAttributeReferenceKind(element, attribute xml.Name) feedReferenceKind {
	kind := feedLink
	switch strings.ToLower(attribute.Local) {
	case "url", "href", "uri", "src", "img", "image", "poster", "link":
		switch element.Local {
		case "enclosure", "alternateEnclosure", "source", "image", "thumbnail", "transcript", "chapters", "content":
			kind = feedLocator
		case "chapter":
			if attribute.Local == "image" || attribute.Local == "img" {
				kind = feedLocator
			}
		}
	default:
		kind = 0
	}
	if attribute.Space == "" && publisherLinkAttribute(attribute.Local) {
		_, attributes, _, _ := publisherMetadataRule(element, false)
		for _, name := range attributes {
			if name == attribute.Local {
				kind |= feedLink | feedKnownLink
				break
			}
		}
	}
	return kind
}

func feedTextReferenceKind(name xml.Name) feedReferenceKind {
	if canonicalFeedName(name) == (xml.Name{Space: itunesNS, Local: "new-feed-url"}) {
		return feedLocator
	}
	if name == (xml.Name{Local: "guid"}) {
		return feedGUID
	}
	if _, _, _, link := publisherMetadataRule(name, false); link {
		return feedLink | feedKnownLink
	}
	switch name.Local {
	case "url":
		return feedLocator
	case "link", "uri":
		return feedLink
	}
	return 0
}

type feedReferenceEvidence struct {
	redirectPermanent, redirectTemporary bool
	documentBase                         feedBase
	scopedWork                           int
	byteLimit, entryLimit                int
	scopedExhausted                      bool
	byteLimitError, refusal              error
	refs                                 map[string]feedReferenceKind
	bytes                                int
	incomplete                           bool
	markup                               feedMarkupBudget
}

func (r *feedReferenceEvidence) maxBytes() int {
	if r.byteLimit > 0 {
		return r.byteLimit
	}
	return maxFeedContextBytes
}
func (r *feedReferenceEvidence) maxEntries() int {
	if r.entryLimit > 0 {
		return r.entryLimit
	}
	return maxFeedContextEntries
}

// Incoming evidence exhaustion must refuse the entire snapshot, not restrict
// previously accepted history. Legacy contexts without an input budget retain
// the existing conservative incomplete-evidence behavior.
func (r *feedReferenceEvidence) refuseCapacity(bytesExceeded bool) {
	r.incomplete = true
	if r.refusal != nil || r.byteLimit == 0 && r.entryLimit == 0 {
		return
	}
	r.refusal = errFeedCapacity
	if bytesExceeded && r.byteLimitError != nil {
		r.refusal = r.byteLimitError
	}
}

func (r *feedReferenceEvidence) add(raw string, kind feedReferenceKind) {
	// Content that is embedded in the feed itself has no address.
	if raw == "" || len(raw) >= 5 && strings.EqualFold(raw[:5], "data:") {
		return
	}
	if previous, exists := r.refs[raw]; exists {
		r.refs[raw] = previous | kind
		return
	}
	if len(raw) > maxLocatorBytes {
		r.incomplete = true
		return
	}
	bytesExceeded := len(raw) > r.maxBytes()-r.bytes
	if len(r.refs) >= r.maxEntries() || bytesExceeded {
		r.refuseCapacity(bytesExceeded)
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
		if n > r.maxBytes()-r.scopedWork {
			r.scopedExhausted = true
			r.refuseCapacity(true)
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
		if a.Name.Space == xmlNamespaceURI && a.Name.Local == "base" {
			r.add(a.Value, feedLocator)
			if base.invalid {
				r.incomplete = true
			} else {
				r.add(base.value(), feedLocator)
			}
			continue
		}
		if kind := feedAttributeReferenceKind(start.Name, a.Name); kind != 0 {
			r.scopedReference(base, a.Value, kind)
		}
		r.links(a.Value)
	}
}

func (r *feedReferenceEvidence) text(name xml.Name, text string, base feedBase) {
	if kind := feedTextReferenceKind(name); kind == feedGUID {
		r.add(text, kind)
	} else if kind != 0 {
		r.scopedReference(base, text, kind)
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
	r.lenientMarkupLinks(text, base)
}

var (
	lenientTag       = regexp.MustCompile(`<([A-Za-z][-\w:.]*)`)
	lenientAttribute = regexp.MustCompile(`([A-Za-z_:][-\w:.]*)\s*=\s*("[^"]*"|'[^']*'|[^\s"'<>]+)`)
)

// Publisher notes are often malformed HTML (stray or mis-nested end tags,
// unescaped markup in attributes) that the XML tokenizer cannot finish.
// Rather than abandon the whole context, collect a superset: every
// name=value pair after each tag opening is treated as an attribute of that
// tag, resolved against the note's own base. Absolute links in the text are
// already collected by links. A base override inside unparsable markup
// cannot be scoped, so it still leaves the evidence incomplete.
func (r *feedReferenceEvidence) lenientMarkupLinks(text string, base feedBase) {
	tags := lenientTag.FindAllStringSubmatchIndex(text, -1)
	for i, tag := range tags {
		end := len(text)
		if i+1 < len(tags) {
			end = tags[i+1][0]
		}
		name := strings.ToLower(text[tag[2]:tag[3]])
		var start xml.StartElement
		if space, local, ok := strings.Cut(name, ":"); ok {
			start.Name = xml.Name{Space: space, Local: local}
		} else {
			start.Name = xml.Name{Local: name}
		}
		if start.Name.Local == "base" {
			r.incomplete = true
			return
		}
		for _, a := range lenientAttribute.FindAllStringSubmatch(text[tag[1]:end], -1) {
			key := strings.ToLower(a[1])
			if strings.HasSuffix(key, "base") || strings.HasPrefix(key, "xmlns") {
				r.incomplete = true
				return
			}
			value := a[2]
			if value[0] == '"' || value[0] == '\'' {
				value = value[1 : len(value)-1]
			}
			attr := xml.Attr{Value: html.UnescapeString(value)}
			if space, local, ok := strings.Cut(key, ":"); ok {
				attr.Name = xml.Name{Space: space, Local: local}
			} else {
				attr.Name = xml.Name{Local: key}
			}
			start.Attr = append(start.Attr, attr)
		}
		r.element(start, base)
	}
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
		// A malformed understood link is incomplete evidence even if it
		// lacks the usual URL punctuation. A syntactically valid non-web
		// identifier (for example a taxonomy URN) is not a web reference.
		unresolved := false
		if kind&feedKnownLink != 0 {
			parsed, err := url.Parse(strings.TrimSpace(raw))
			unresolved = err != nil || !parsed.IsAbs() || parsed.Scheme == "http" || parsed.Scheme == "https"
		}
		if kind&feedLocator != 0 || unresolved || strings.ContainsAny(raw, "?#") || strings.Contains(raw, "://") {
			r.add(raw, feedLocator|kind&feedAddress)
			// A value that names its own scheme is not resolved against a
			// base, so the retained raw form is the complete evidence even
			// when it is not a usable web address (for example typing
			// errors such as "hhttps://", "mailto:https://" or spaces in
			// the host).
			if !schemeQualified(raw) && !r.embeddedAddresses(base, raw, kind) {
				r.incomplete = true
			}
		}
		return
	}
	switch {
	case kind&feedLocator != 0 || credentialPublisherLink(u):
		r.add(raw, feedLocator|kind&feedAddress)
		r.add(u.String(), feedLocator|kind&feedAddress)
	case sensitivePublisherLink(u):
		r.add(raw, feedPublishedLink)
		r.add(u.String(), feedPublishedLink)
	}
}

// An absolute reference (RFC 3986 scheme followed by ':') is never resolved
// against a base.
var embeddedAddress = regexp.MustCompile(`https?://[^\s"'<>()\[\]]+`)

// A malformed value that only wraps complete absolute addresses (for example
// Markdown pasted into a link: "://[https://a.example](https://a.example)")
// is retained in raw form and each embedded address is protected in full,
// so the evidence is complete although the value itself does not resolve.
func (r *feedReferenceEvidence) embeddedAddresses(base, raw string, kind feedReferenceKind) bool {
	if !strings.Contains(raw, "://") {
		return false
	}
	found := embeddedAddress.FindAllString(raw, 17)
	if len(found) == 0 || len(found) > 16 {
		return false
	}
	for _, a := range found {
		r.protect(base, a, kind)
	}
	return true
}

func schemeQualified(raw string) bool {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || scheme == "" || rest == "" {
		return false
	}
	for i, c := range scheme {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.')) {
			return false
		}
	}
	return true
}

// A publisher link is retained as a locator when it carries something only
// this subscription should know: user information, a credential-named path
// segment, query or fragment value, an address of a person, or a nested
// address with any of these. An opaque-looking value alone (a channel, post
// or recording identifier, or an identifier the publisher ran together with
// the next word) is what the publisher printed for every reader. A private
// value of the subscription's own addresses stays protected wherever it
// appears, because those addresses are locators themselves.
func credentialPublisherLink(u *url.URL) bool { return credentialLinkDepth(u, 0) }

func credentialLinkDepth(u *url.URL, depth int) bool {
	if u.User != nil || u.Opaque != "" {
		return true
	}
	for _, form := range decodedForms(u.EscapedPath()) {
		for _, seg := range strings.Split(form, "/") {
			key, _, _ := strings.Cut(seg, "=")
			if credentialKey(key) {
				return true
			}
		}
	}
	ordinary := func(key, value string) bool {
		if credentialKey(key) {
			return false
		}
		if strings.Contains(value, "://") {
			nested, err := url.Parse(value)
			return depth < 2 && err == nil && (nested.Scheme == "https" || nested.Scheme == "http") && nested.Host != "" && !credentialLinkDepth(nested, depth+1)
		}
		return !strings.ContainsAny(value, "=&;?#@%")
	}
	return !visitQueryValues(u.RawQuery, ordinary) || !visitQueryValues(u.EscapedFragment(), ordinary)
}

// Typed callers without the XML preflight must collect the same evidence
// before any name or accepted generation is allocated. The private metadata
// JSON is bounded and retains expanded names and inherited scope evidence.
func (r *feedReferenceEvidence) publisherMetadata(raw string) {
	if raw == "" {
		return
	}
	var elements []publisherElement
	if len(raw) > maxPublisherMetadata || json.Unmarshal([]byte(raw), &elements) != nil {
		r.incomplete = true
		return
	}
	var visit func(publisherElement, feedBase, int)
	visit = func(el publisherElement, parent feedBase, depth int) {
		if depth > maxXMLDepth || len(el.Attr) > maxXMLAttributes {
			r.incomplete = true
			return
		}
		scope := parent.child(el.Attr)
		if el.ReferenceBase != "" || len(el.BaseDeclarations) > 0 {
			scope = documentFeedBase(el.ReferenceBase)
			if el.ReferenceBase == "" {
				scope.invalid = true
			}
			for _, declaration := range el.BaseDeclarations {
				r.add(declaration, feedLocator)
			}
			r.add(scope.value(), feedLocator)
		}
		if scope.invalid {
			r.incomplete = true
		}
		r.element(xml.StartElement{Name: el.Name, Attr: el.Attr}, scope)
		var text strings.Builder
		for _, part := range el.Parts {
			if part.Element != nil {
				if feedTextReferenceKind(el.Name)&feedKnownLink != 0 {
					r.incomplete = true
				}
				visit(*part.Element, scope, depth+1)
			} else {
				r.links(part.Text)
				text.WriteString(part.Text)
			}
		}
		r.text(el.Name, text.String(), scope)
	}
	for _, el := range elements {
		visit(el, r.documentBase, 1)
	}
}

func collectFeedPrivacy(feed *RSSFeed, requested, effective string) *feedReferenceEvidence {
	refs := feed.privateRefs
	if refs == nil {
		refs = &feedReferenceEvidence{documentBase: documentFeedBase(effective), byteLimit: maxAcceptedFeedBytes, entryLimit: 8 * maxSupportedFeedItems}
		refs.scopedReference(refs.documentBase, feed.Channel.Link, feedLink|feedKnownLink)
		refs.publisherMetadata(feed.Channel.PublisherMetadata)
		for _, item := range feed.Channel.Items {
			refs.publisherMetadata(item.PublisherMetadata)
		}
	}
	r := &feedReferenceEvidence{
		incomplete: refs.incomplete, refusal: refs.refusal,
		byteLimit: refs.maxBytes(), byteLimitError: refs.byteLimitError, entryLimit: refs.maxEntries(),
	}
	// Redirect references are already resolved against their own hop, not
	// the final XML document. Keep their exact raw and resolved forms.
	if redirects := feed.redirectRefs; redirects != nil {
		r.incomplete = r.incomplete || redirects.incomplete
		for raw, kind := range redirects.refs {
			r.add(raw, kind)
		}
	}
	for raw, kind := range refs.refs {
		r.protect(effective, raw, kind)
	}
	// The typed representation supplies current resolved primary locators,
	// including callers constructing a synthetic feed without an XML pass.
	for _, raw := range []string{requested, effective, feed.Channel.relocation.target} {
		r.protect(effective, raw, feedLocator|feedAddress)
	}
	for _, raw := range []string{feed.Channel.Image.URL, feed.Channel.ITunesImage, feed.Channel.MediaImage} {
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
		r.protect(effective, item.SharedGUID, feedGUID)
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
		switch role := kind.role(); {
		case role == locatorRoleLink:
			idx.links = append(idx.links, raw)
		case role == locatorRoleFeed:
			idx.addresses = append(idx.addresses, raw)
		case kind&feedGUID != 0:
			idx.Episodes = append(idx.Episodes, EpisodeEntry{GUID: raw, IdentityKind: "guid"})
		default:
			idx.Episodes = append(idx.Episodes, EpisodeEntry{EnclosureURL: raw})
		}
	}
	classifyMetadata(meta, idx)
}

func retainFeedPrivacy(ctx context.Context, tx *sql.Tx, podcast string, r *feedReferenceEvidence, previous feedControl) error {
	if r.refusal != nil {
		return r.refusal
	}
	roles := map[string]map[string]bool{
		locatorRoleFeed:    {previous.locator: true},
		locatorRoleLocator: {previous.image: true},
		locatorRoleLink:    {},
	}
	for raw, kind := range r.refs {
		roles[kind.role()][raw] = true
	}
	// Storing the strictest role first keeps it when a value has several.
	for _, role := range []string{locatorRoleFeed, locatorRoleLocator, locatorRoleLink} {
		if e := retainLocatorRole(ctx, tx, podcast, roles[role], role); e != nil {
			return e
		}
	}
	if r.incomplete {
		return restrictMediaContext(ctx, tx, podcast, "locator-capacity")
	}
	return nil
}
