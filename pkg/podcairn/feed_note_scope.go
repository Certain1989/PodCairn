package podcairn

import (
	"encoding/xml"
	"net/url"
	"regexp"
	"strings"
)

// A note's original bytes and its reference scope are independent evidence.
// This comparable private representation travels with the accepted snapshot.
type publisherNoteBases struct {
	Description string `json:",omitempty"`
	Summary     string `json:",omitempty"`
	Encoded     string `json:",omitempty"`
}

var noteReference = regexp.MustCompile(`(?i)\b(href|src)\s*=`)

// Scope is needed only for a relative hyperlink in potentially presentable
// markup. Plain text and absolute-only notes keep their ordinary identity.
func noteNeedsBase(value string) bool {
	if int64(len(value)) > maxInlineCompanionBytes || !strings.Contains(value, "<") || !noteReference.MatchString(value) {
		return false
	}
	d := xml.NewDecoder(strings.NewReader("<note>" + value + "</note>"))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	for n := 0; n <= 1<<20; n++ {
		tok, e := d.Token()
		if e != nil {
			return false
		}
		if el, ok := tok.(xml.StartElement); ok && el.Name.Space == "" {
			attribute := map[string]string{"a": "href", "img": "src"}[strings.ToLower(el.Name.Local)]
			for _, a := range el.Attr {
				if attribute != "" && a.Name.Space == "" && strings.EqualFold(a.Name.Local, attribute) && a.Value != "" && !embeddedImage(strings.TrimSpace(a.Value)) {
					if u, e := url.Parse(a.Value); e == nil && !u.IsAbs() {
						return true
					}
				}
			}
		}
	}
	return false
}

func scopedNoteLocator(role, hash, base string) string {
	return "inline:notes:" + role + ":scope:" + catalogueDigest([]byte(base+"\x00"+hash))
}

func validNoteScope(locator, effective, hash string) bool {
	for _, role := range []string{"description", "summary", "encoded"} {
		if strings.HasPrefix(locator, "inline:notes:"+role+":scope:") {
			return documentFeedBase(effective).url != nil && locator == scopedNoteLocator(role, hash, effective)
		}
	}
	return effective == ""
}

// The escaped HTML note parser is deliberately tolerant. Reject ambiguous
// base declarations for relative projection, never treat HTML <base> as a
// publisher's XML Base declaration, and keep absolute links independent.
func noteChildBase(parent feedBase, attrs []xml.Attr) feedBase {
	var count int
	for _, a := range attrs {
		if a.Name == (xml.Name{Space: xmlNamespaceURI, Local: "base"}) {
			count++
		}
		if a.Name == (xml.Name{Space: "xmlns", Local: "xml"}) && a.Value != xmlNamespaceURI {
			return feedBase{invalid: true}
		}
	}
	if count > 1 {
		return feedBase{invalid: true}
	}
	return parent.child(attrs)
}
