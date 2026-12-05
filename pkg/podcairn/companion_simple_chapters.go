package podcairn

import (
	"encoding/json"
	"encoding/xml"
	"math"
	"strconv"
	"strings"
)

const simpleChaptersNamespace = "http://podlove.org/simple-chapters"
const simpleChaptersMIME = "application/vnd.podlove.simple-chapters+json"

// Keep the publisher's inline declaration (including extension attributes
// and the original timestamp spelling) separately from the consumer view.
// This is a private representation of an inline RSS element, not a downloaded
// JSON chapter document. Raw inner XML is never served to consumers.
type simpleChapterSource struct {
	Version    string                     `xml:"version,attr"`
	Attributes []xml.Attr                 `xml:",any,attr"`
	InnerXML   string                     `xml:",innerxml"`
	Chapters   []simpleChapterDeclaration `xml:"http://podlove.org/simple-chapters chapter"`
}

type simpleChapterDeclaration struct {
	Start            string   `xml:"start,attr"`
	Title            string   `xml:"title,attr"`
	Href             string   `xml:"href,attr"`
	Image            string   `xml:"image,attr"`
	ReferenceBase    string   `json:",omitempty"`
	BaseDeclarations []string `json:",omitempty"`
}

// Keep original inline XML and extension attributes, but do not let an
// extension attribute masquerade as the unqualified chapter declaration.
func decodeSimpleChapterSource(d *xml.Decoder, start xml.StartElement, base feedBase) (simpleChapterSource, error) {
	var raw struct {
		Attributes []xml.Attr `xml:",any,attr"`
		InnerXML   string     `xml:",innerxml"`
		Chapters   []struct {
			Attributes []xml.Attr `xml:",any,attr"`
		} `xml:"http://podlove.org/simple-chapters chapter"`
	}
	var out simpleChapterSource
	if e := d.DecodeElement(&raw, &start); e != nil {
		return out, e
	}
	out.InnerXML = raw.InnerXML
	out.Version = unqualifiedAttribute(raw.Attributes, "version")
	for _, a := range raw.Attributes {
		if a.Name != (xml.Name{Local: "version"}) {
			out.Attributes = append(out.Attributes, a)
		}
	}
	for _, c := range raw.Chapters {
		child := base.child(c.Attributes)
		href, image := unqualifiedAttribute(c.Attributes, "href"), unqualifiedAttribute(c.Attributes, "image")
		loc, e := child.acquisition(image)
		if e != nil {
			return out, e
		}
		decl := simpleChapterDeclaration{Start: unqualifiedAttribute(c.Attributes, "start"), Title: unqualifiedAttribute(c.Attributes, "title"), Href: child.link(href), Image: loc}
		if href != decl.Href || image != loc || len(child.declared) > 0 {
			if e := child.chargeEvidence(); e != nil {
				return out, e
			}
			if e := child.charge(len(decl.Href)); e != nil {
				return out, e
			}
			decl.ReferenceBase = child.value()
			decl.BaseDeclarations = child.declared
		}
		out.Chapters = append(out.Chapters, decl)
	}
	return out, nil
}

func simpleChapterTime(s string) (float64, bool) {
	if s == "" || len(s) > 32 {
		return 0, false
	}
	parts := strings.Split(s, ":")
	if len(parts) > 3 {
		return 0, false
	}
	var total float64
	for i, part := range parts {
		if part == "" {
			return 0, false
		}
		last := i == len(parts)-1
		dots := 0
		for _, c := range part {
			if c == '.' && last {
				dots++
				if dots > 1 {
					return 0, false
				}
				continue
			}
			if c < '0' || c > '9' {
				return 0, false
			}
		}
		if part[0] == '.' || part[len(part)-1] == '.' {
			return 0, false
		}
		n, err := strconv.ParseFloat(part, 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) || i > 0 && n >= 60 {
			return 0, false
		}
		total = total*60 + n
	}
	return total, true
}

func parseSimpleChapterSource(body []byte) (podcastChapters, error) {
	var source simpleChapterSource
	var out podcastChapters
	if int64(len(body)) > maxCompanionBytes || json.Unmarshal(body, &source) != nil || len(source.Chapters) == 0 || len(source.Chapters) > 10000 {
		return out, errMediaHeld
	}
	out.Version = "1.2.0"
	last := -1.0
	for _, c := range source.Chapters {
		start, ok := simpleChapterTime(c.Start)
		if !ok || start <= last || len(c.Title) > maxMediaNoteBytes || len(c.Href) > maxLocatorBytes || len(c.Image) > maxLocatorBytes {
			return podcastChapters{}, errMediaHeld
		}
		out.Chapters = append(out.Chapters, podcastChapter{Start: start, Title: c.Title, URL: c.Href, Image: c.Image})
		last = start
	}
	return out, nil
}

func inlineChapterLocator(base string, body []byte) string {
	// Relative image references have meaning only under their original base.
	// Do not rebind the same inline bytes to a later redirected feed location.
	return "inline:" + catalogueDigest([]byte(base+"\x00"+catalogueDigest(body)))
}

// The original inline timing strings carry publisher semantics independently
// of the JSON compatibility view. Only the already qualified title, links and
// local image references are copied into the inline consumer representation.
type rssSimpleChapters struct {
	Version  string             `xml:"version,attr,omitempty"`
	Chapters []rssSimpleChapter `xml:"psc:chapter"`
}
type rssSimpleChapter struct {
	Start string `xml:"start,attr"`
	Title string `xml:"title,attr,omitempty"`
	Href  string `xml:"href,attr,omitempty"`
	Image string `xml:"image,attr,omitempty"`
}

func projectSimpleChapters(raw []byte, doc podcastChapters, p *passthroughMetadata) (rssSimpleChapters, error) {
	var source simpleChapterSource
	var out rssSimpleChapters
	if json.Unmarshal(raw, &source) != nil || len(source.Chapters) != len(doc.Chapters) {
		return out, errMediaHeld
	}
	if p.notes(source.Version) {
		out.Version = source.Version
	}
	for i, ch := range doc.Chapters {
		if p.ctx.Err() != nil {
			return out, p.ctx.Err()
		}
		start, ok := simpleChapterTime(source.Chapters[i].Start)
		if !ok || start != ch.Start {
			return out, errMediaHeld
		}
		out.Chapters = append(out.Chapters, rssSimpleChapter{Start: source.Chapters[i].Start, Title: ch.Title, Href: ch.URL, Image: ch.Image})
	}
	return out, nil
}
