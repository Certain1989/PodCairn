package podcairn

import (
	"encoding/xml"
	"net/url"
)

// Limit expansion by the normalized input actually present, not merely the
// operator's maximum input size. Preserve the established allowance for small
// feeds while allowing larger real documents proportionately more evidence.
// A smaller deployment budget can further constrain that safety envelope.
type feedExpansionBudget struct {
	limit   int
	refusal error
}

func boundedFeedExpansion(normalizedBytes, configuredBytes int) feedExpansionBudget {
	deployment := 4 * configuredBytes
	structural := max(maxFeedContextBytes, 4*normalizedBytes)
	if structural < deployment {
		return feedExpansionBudget{structural, errXMLBounds}
	}
	return feedExpansionBudget{deployment, errFeedCapacity}
}

// A document base is interpretation context, never a request target. The
// lexical declarations stay private; only the resolved locator can acquire.
// A bad inherited base cannot be replaced with the document URL implicitly.
type feedBase struct {
	url       *url.URL
	resolved  string
	declared  []string
	invalid   bool
	budget    *int
	expansion feedExpansionBudget
}

func documentFeedBase(raw string) feedBase {
	if raw == "" {
		return feedBase{}
	}
	u, e := url.Parse(raw)
	if e != nil || !webBase(u) {
		return feedBase{invalid: true}
	}
	return feedBase{url: u, resolved: raw}
}

func webBase(u *url.URL) bool {
	return u != nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.Opaque == "" && u.User == nil && u.Fragment == "" && len(u.String()) <= maxLocatorBytes
}

func (b feedBase) child(attrs []xml.Attr) feedBase {
	for _, a := range attrs {
		if a.Name != (xml.Name{Space: xmlNamespaceURI, Local: "base"}) {
			continue
		}
		next := feedBase{declared: append(append([]string(nil), b.declared...), a.Value), budget: b.budget, expansion: b.expansion}
		u, e := url.Parse(a.Value)
		if e != nil || len(a.Value) > maxLocatorBytes {
			next.invalid = true
			return next
		}
		if !u.IsAbs() {
			if b.url == nil || b.invalid {
				next.invalid = true
				return next
			}
			u = b.url.ResolveReference(u)
		}
		if !webBase(u) {
			next.invalid = true
			return next
		}
		next.url, next.resolved = u, u.String()
		return next
	}
	return b
}

func (b feedBase) value() string {
	return b.resolved
}

// Bound expansion before constructing per-item JSON. A small repeated
// reference under a long inherited base must not amplify without limit.
func (b feedBase) charge(n int) error {
	if b.budget == nil {
		return nil
	}
	if n > b.expansion.limit-*b.budget {
		return b.expansion.refusal
	}
	*b.budget += n
	return nil
}

func (b feedBase) chargeEvidence() error {
	n := len(b.resolved)
	for _, raw := range b.declared {
		n += len(raw) + 3
	}
	// JSON escaping can expand each byte by up to six bytes.
	return b.charge(6*n + 64)
}

// Absolute references retain exact spelling (including escaped path and
// signed query). Relative acquisition references must have a qualified
// resolved URL. An unresolved scoped declaration rejects the snapshot;
// it cannot later be reinterpreted under a different base by a job.
func (b feedBase) acquisition(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, e := url.Parse(raw)
	if e == nil && u.IsAbs() {
		return raw, nil
	}
	if b.url == nil && !b.invalid && len(b.declared) == 0 {
		return raw, nil
	}
	if e != nil || b.invalid || b.url == nil {
		return "", errXMLBounds
	}
	u = b.url.ResolveReference(u)
	if validateAcquisitionLocator(httpsLocator(u)) != nil {
		return "", errXMLBounds
	}
	loc := u.String()
	if e := b.charge(len(loc)); e != nil {
		return "", e
	}
	return loc, nil
}

// Links are disclosure/presentation evidence only, not fetch authority.
func (b feedBase) link(raw string) string {
	if raw == "" {
		return ""
	}
	u, e := url.Parse(raw)
	if e != nil {
		return ""
	}
	if u.IsAbs() {
		return raw
	}
	if b.url == nil && !b.invalid && len(b.declared) == 0 {
		return raw
	}
	if b.invalid || b.url == nil {
		return ""
	}
	u = b.url.ResolveReference(u)
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Opaque != "" || len(u.String()) > maxLocatorBytes {
		return ""
	}
	return u.String()
}

func (b feedBase) evidence(el *publisherElement) error {
	if e := b.chargeEvidence(); e != nil {
		return e
	}
	el.ReferenceBase = b.value()
	el.BaseDeclarations = b.declared
	return nil
}

// The ordinary standalone XML decoder remains useful for inert parsing.
// Fetch paths initialize the root with the actual final response URI.
func (f *RSSFeed) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	f.XMLName = start.Name
	base := documentFeedBase(f.documentURL)
	base.budget = new(int)
	base.expansion = f.expansion
	if base.expansion.limit == 0 {
		// Direct standalone XML decoding has no measured source-size budget.
		base.expansion = feedExpansionBudget{maxFeedContextBytes, errXMLBounds}
	}
	base = base.child(start.Attr)
	for {
		tok, e := d.Token()
		if e != nil {
			return e
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name == (xml.Name{Local: "channel"}) {
				if e = f.Channel.decodeScoped(d, t, base); e != nil {
					return e
				}
			} else if e = d.Skip(); e != nil {
				return e
			}
		case xml.EndElement:
			return nil
		}
	}
}
