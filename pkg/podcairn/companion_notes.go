package podcairn

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"math"
	"strings"
	"unicode/utf8"
)

// Originals remain intact. Presentation is plain text, never publisher HTML.
// This deliberately supports only well-bounded HTML-like fragments; anything
// not safely reducible to text remains privately owned rather than rendered.
func publisherNoteText(ctx context.Context, b []byte) (string, error) {
	return publisherPlainText(ctx, b, maxMediaNoteBytes, 65536)
}

func publisherPlainText(ctx context.Context, b []byte, limit, tokenLimit int) (string, error) {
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
			if hidden == 0 && publisherExcludedElement(tag) {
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
