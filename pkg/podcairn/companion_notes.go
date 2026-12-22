package podcairn

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"html"
	"io"
	"math"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Originals remain intact. Presentation is plain text, never publisher HTML.
// This deliberately supports only well-bounded HTML-like fragments; anything
// not safely reducible to text remains privately owned rather than rendered.
func publisherNoteText(ctx context.Context, b []byte) (string, error) {
	return publisherPlainText(ctx, b, int(maxInlineCompanionBytes), 1<<20)
}

func publisherPlainText(ctx context.Context, b []byte, limit, tokenLimit int) (string, error) {
	if e := ctx.Err(); e != nil {
		return "", e
	}
	if len(b) > limit || !utf8.Valid(b) {
		return "", errMediaHeld
	}
	text := string(b)
	if !strings.ContainsAny(text, "<>") {
		return text, nil
	}
	d := xml.NewDecoder(strings.NewReader("<note>" + text + "</note>"))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	var out strings.Builder
	depth, hidden := 0, 0
	// Never use attributes, links or hidden/script/style content as text.
	for count := 0; ; count++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if count > tokenLimit {
			return "", errMediaHeld
		}
		tok, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", errMediaHeld
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > 64 {
				return "", errMediaHeld
			}
			tag := strings.ToLower(t.Name.Local)
			if hidden == 0 && publisherHiddenElement(t) {
				hidden = depth
			}
			if hidden == 0 && publisherBlockElement(tag) {
				out.WriteByte('\n')
			}
		case xml.EndElement:
			if depth == hidden {
				hidden = 0
			} else if hidden == 0 && publisherBlockElement(strings.ToLower(t.Name.Local)) {
				out.WriteByte('\n')
			}
			depth--
			if depth < 0 {
				return "", errMediaHeld
			}
		case xml.CharData:
			if hidden == 0 {
				out.Write(t)
			}
		case xml.Directive:
			// A plain HTML doctype declares no entity or external resource.
			if !strings.EqualFold(strings.TrimSpace(string(t)), "doctype html") {
				return "", errMediaHeld
			}
		case xml.ProcInst:
			return "", errMediaHeld
		}
		if out.Len() > limit {
			return "", errMediaHeld
		}
	}
	if depth != 0 || hidden != 0 {
		return "", errMediaHeld
	}
	return strings.TrimSpace(out.String()), nil
}

// Use the same conservative visibility rules for all publisher HTML projections.
// Styling is not interpreted: the entire styled or explicitly hidden subtree
// remains in the private original, including unknown namespaces.
func publisherHiddenElement(t xml.StartElement) bool {
	if t.Name.Space != "" || publisherExcludedElement(strings.ToLower(t.Name.Local)) {
		return true
	}
	for _, a := range t.Attr {
		switch strings.ToLower(a.Name.Local) {
		case "hidden", "style":
			return true
		}
	}
	return false
}

func publisherExcludedElement(s string) bool {
	switch s {
	case "script", "style", "iframe", "object", "embed", "template", "noscript", "head", "svg", "math", "audio", "video":
		return true
	}
	return false
}
func publisherBlockElement(s string) bool {
	switch s {
	case "p", "div", "br", "li", "ul", "ol", "blockquote", "pre", "h1", "h2", "h3", "h4", "h5", "h6", "tr", "section", "article":
		return true
	}
	return false
}

type transcriptSegment struct {
	Start   *float64 `json:"startTime"`
	End     *float64 `json:"endTime"`
	Body    string   `json:"body"`
	Speaker string   `json:"speaker,omitempty"`
}
type podcastTranscript struct {
	Version  string              `json:"version"`
	Segments []transcriptSegment `json:"segments"`
}

func qualifyJSONTranscript(p *passthroughMetadata, raw []byte) ([]byte, string, error) {
	var doc podcastTranscript
	if int64(len(raw)) > maxCompanionBytes || !utf8.Valid(raw) || json.Unmarshal(raw, &doc) != nil || len(doc.Segments) == 0 || len(doc.Segments) > 50000 || doc.Version != "1.0.0" {
		return nil, "", errMediaHeld
	}
	previous := -1.0
	for _, s := range doc.Segments {
		if p.ctx.Err() != nil {
			return nil, "", p.ctx.Err()
		}
		if !validTranscriptSegment(p, s, previous) {
			return nil, "", errMediaHeld
		}
		previous = *s.Start
	}
	b, e := json.Marshal(doc)
	if e != nil || int64(len(b)) > maxCompanionBytes {
		return nil, "", errMediaHeld
	}
	return b, "application/json", nil
}

func validTranscriptSegment(p *passthroughMetadata, s transcriptSegment, previous float64) bool {
	return s.Start != nil && s.End != nil && !math.IsNaN(*s.Start) && !math.IsInf(*s.Start, 0) && !math.IsNaN(*s.End) && !math.IsInf(*s.End, 0) && *s.Start >= 0 && *s.Start >= previous && *s.End >= *s.Start && p.notes(s.Body) && p.notes(s.Speaker)
}

// Only emit inert, balanced markup. All other attributes, active elements,
// remote embeds, and unqualified links stay in the private original.
func publisherNoteHTML(p *passthroughMetadata, b []byte) (string, error) {
	return publisherNoteHTMLScoped(p, b, "", false)
}

// With images, each picture is named by its digest for presentNoteImages;
// without, the pictures are left out.
func publisherNoteHTMLScoped(p *passthroughMetadata, b []byte, base string, images bool) (string, error) {
	if e := p.ctx.Err(); e != nil {
		return "", e
	}
	// Embedded images make the original large and are left out below. What is
	// delivered has its own bound.
	if int64(len(b)) > maxInlineCompanionBytes || !utf8.Valid(b) {
		return "", errMediaHeld
	}
	text := string(b)
	if !strings.ContainsAny(text, "<>") {
		if !p.notes(text) {
			return "", errMediaHeld
		}
		return text, nil
	}
	d := xml.NewDecoder(strings.NewReader("<note>" + text + "</note>"))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	type frame struct {
		tag    string
		hidden bool
		scope  feedBase
	}
	rootBase := documentFeedBase(base)
	var stack []frame
	var out, visible strings.Builder
	for count := 0; ; count++ {
		if err := p.ctx.Err(); err != nil {
			return "", err
		}
		if count > 1<<20 {
			return "", errMediaHeld
		}
		tok, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", errMediaHeld
		}
		switch t := tok.(type) {
		case xml.StartElement:
			tag := strings.ToLower(t.Name.Local)
			f := frame{hidden: publisherHiddenElement(t)}
			if len(stack) > 0 && stack[len(stack)-1].hidden {
				f.hidden = true
			}
			parent := rootBase
			if len(stack) > 0 {
				parent = stack[len(stack)-1].scope
			}
			if base != "" {
				f.scope = noteChildBase(parent, t.Attr)
			}
			var href string
			var hrefCount int
			for _, a := range t.Attr {
				if a.Name.Space != "" {
					continue
				}
				switch strings.ToLower(a.Name.Local) {
				case "href":
					href = a.Value
					hrefCount++
				}
			}
			if hrefCount != 1 {
				href = ""
			} else if base != "" {
				href = f.scope.link(href)
			}
			if !f.hidden {
				switch tag {
				case "p", "div", "br", "li", "ul", "ol", "blockquote", "pre", "code", "h1", "h2", "h3", "h4", "h5", "h6", "b", "strong", "i", "em", "u", "s", "del", "span", "hr", "sub", "sup", "dl", "dt", "dd":
					f.tag = tag
				case "a":
					f.tag = tag
				case "img":
					if images {
						if src, alt := noteImage(t, base != "", f.scope); src != "" {
							out.WriteString(qualifiedNoteImage(p, src, alt))
						}
					}
				}
				if f.tag != "" {
					out.WriteString("<" + f.tag)
					if f.tag == "a" && safePublisherHref(p, href) {
						out.WriteString(` href="` + html.EscapeString(href) + `"`)
					}
					out.WriteByte('>')
				}
			}
			stack = append(stack, f)
			if len(stack) > 64 {
				return "", errMediaHeld
			}
		case xml.EndElement:
			if len(stack) == 0 {
				return "", errMediaHeld
			}
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if f.tag != "" && f.tag != "br" && f.tag != "hr" {
				out.WriteString("</" + f.tag + ">")
			}
		case xml.CharData:
			if len(stack) > 0 && !stack[len(stack)-1].hidden {
				visible.Write(t)
				out.WriteString(html.EscapeString(string(t)))
			}
		case xml.Directive:
			if !strings.EqualFold(strings.TrimSpace(string(t)), "doctype html") {
				return "", errMediaHeld
			}
		case xml.ProcInst:
			return "", errMediaHeld
		}
		if out.Len() > 6*maxMediaNoteBytes || visible.Len() > maxMediaNoteBytes {
			return "", errMediaHeld
		}
	}
	if len(stack) != 0 || !p.notes(visible.String()) {
		return "", errMediaHeld
	}
	return strings.TrimSpace(out.String()), nil
}

func safePublisherHref(p *passthroughMetadata, href string) bool {
	u, e := url.Parse(href)
	return e == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && noteLink.FindString(href) == href && p.notes(href)
}
