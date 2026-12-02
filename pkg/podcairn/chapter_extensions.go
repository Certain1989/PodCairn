package podcairn

import (
	"encoding/json"
	"strings"
)

// Keep known descriptive extension fields without replaying arbitrary publisher
// JSON. The complete original, including unknown extensions, remains private.
// This also applies to the streamed projection of file-backed chapter documents.
func qualifiedChapterExtensions(p *passthroughMetadata, raw json.RawMessage, root bool) map[string]json.RawMessage {
	var source map[string]json.RawMessage
	if json.Unmarshal(raw, &source) != nil {
		return nil
	}
	out := make(map[string]json.RawMessage)
	for name, value := range source {
		if v := qualifiedChapterExtension(p, name, value, root); v != nil {
			out[name] = v
		}
	}
	return out
}
func qualifiedChapterExtension(p *passthroughMetadata, name string, value json.RawMessage, root bool) json.RawMessage {
	if p.ctx.Err() != nil {
		return nil
	}
	// Only semantic descriptive values; unknown keys and resource declarations
	// are not rendered, even if they happen to contain otherwise safe strings.
	text := false
	switch name {
	case "id", "name", "author", "creator", "language", "lang", "license", "group", "type", "speaker", "color":
		text = true
	case "podcastName":
		text = root
	case "location":
		if root {
			return nil
		}
		return qualifyChapterLocation(p, value)
	case "waypoints":
		if !root {
			return nil
		}
		var b *bool
		if json.Unmarshal(value, &b) == nil && b != nil {
			return value
		}
		return nil
	case "title", "description", "summary":
		text = root || name == "summary"
	case "skip", "hidden":
		if root {
			return nil
		}
		var b *bool
		if json.Unmarshal(value, &b) == nil && b != nil {
			return value
		}
		return nil
	case "tags", "keywords", "speakers", "authors":
		var values []string
		if json.Unmarshal(value, &values) != nil || len(values) > 1024 {
			return nil
		}
		for _, s := range values {
			if !chapterExtensionText(p, s) {
				return nil
			}
		}
		return value
	}
	if !text {
		return nil
	}
	var s string
	if json.Unmarshal(value, &s) != nil || s == "" || !chapterExtensionText(p, s) {
		return nil
	}
	return value
}
func chapterExtensionText(p *passthroughMetadata, s string) bool {
	// A descriptive extension is not a qualified asset or URL field. Avoid
	// creating remote resource references from ambiguous extension semantics.
	return p.notes(s) && !strings.Contains(s, "://") && !strings.ContainsAny(s, "/\\")
}
func chapterProjection(p *passthroughMetadata, ch podcastChapter, raw json.RawMessage) (any, error) {
	return encodeChapterProjection(p, ch, qualifiedChapterExtensions(p, raw, false))
}

// Decode a streamed chapter only once. The explicit pointer distinguishes
// a missing/null timestamp from a valid zero. Unknown fields are skipped by
// encoding/json; retain only bounded, understood extension values here.
func decodeProjectedChapter(p *passthroughMetadata, raw json.RawMessage, last float64) (podcastChapter, map[string]json.RawMessage, error) {
	var source struct {
		podcastChapter
		Start    *float64        `json:"startTime"`
		Id       json.RawMessage `json:"id"`
		Name     json.RawMessage `json:"name"`
		Author   json.RawMessage `json:"author"`
		Creator  json.RawMessage `json:"creator"`
		Language json.RawMessage `json:"language"`
		Lang     json.RawMessage `json:"lang"`
		License  json.RawMessage `json:"license"`
		Group    json.RawMessage `json:"group"`
		Type     json.RawMessage `json:"type"`
		Speaker  json.RawMessage `json:"speaker"`
		Color    json.RawMessage `json:"color"`
		Summary  json.RawMessage `json:"summary"`
		Location json.RawMessage `json:"location"`
		Skip     json.RawMessage `json:"skip"`
		Hidden   json.RawMessage `json:"hidden"`
		Tags     json.RawMessage `json:"tags"`
		Keywords json.RawMessage `json:"keywords"`
		Speakers json.RawMessage `json:"speakers"`
		Authors  json.RawMessage `json:"authors"`
	}
	if json.Unmarshal(raw, &source) != nil || source.Start == nil {
		return podcastChapter{}, nil, errMediaHeld
	}
	ch := source.podcastChapter
	ch.Start = *source.Start
	if !validChapterValues(ch, last) {
		return podcastChapter{}, nil, errMediaHeld
	}
	var out map[string]json.RawMessage
	for _, entry := range []struct {
		name  string
		value json.RawMessage
	}{
		{"id", source.Id},
		{"name", source.Name},
		{"author", source.Author},
		{"creator", source.Creator},
		{"language", source.Language},
		{"lang", source.Lang},
		{"license", source.License},
		{"group", source.Group},
		{"type", source.Type},
		{"speaker", source.Speaker},
		{"color", source.Color},
		{"summary", source.Summary},
		{"location", source.Location},
		{"skip", source.Skip},
		{"hidden", source.Hidden},
		{"tags", source.Tags},
		{"keywords", source.Keywords},
		{"speakers", source.Speakers},
		{"authors", source.Authors},
	} {
		if len(entry.value) == 0 {
			continue
		}
		if v := qualifiedChapterExtension(p, entry.name, entry.value, false); v != nil {
			if out == nil {
				out = make(map[string]json.RawMessage)
			}
			out[entry.name] = v
		}
	}
	return ch, out, p.ctx.Err()
}

func encodeChapterProjection(p *passthroughMetadata, ch podcastChapter, extensions map[string]json.RawMessage) (any, error) {
	if len(extensions) == 0 {
		return ch, p.ctx.Err()
	}
	b, e := json.Marshal(ch)
	if e != nil {
		return nil, e
	}
	var out map[string]json.RawMessage
	if e = json.Unmarshal(b, &out); e != nil {
		return nil, e
	}
	for k, v := range extensions {
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out, p.ctx.Err()
}
func chapterDocumentProjection(p *passthroughMetadata, doc podcastChapters, raw []byte) ([]byte, error) {
	source, e := readChapterDocument(raw)
	if e != nil || len(source.Chapters) != len(doc.Chapters) {
		return nil, errMediaHeld
	}
	out := qualifiedChapterExtensions(p, raw, true)
	chapters := make([]any, 0, len(doc.Chapters))
	for i, ch := range doc.Chapters {
		v, e := chapterProjection(p, ch, source.Chapters[i])
		if e != nil {
			return nil, e
		}
		chapters = append(chapters, v)
	}
	out["version"], e = json.Marshal(doc.Version)
	if e != nil {
		return nil, e
	}
	out["chapters"], e = json.Marshal(chapters)
	if e != nil {
		return nil, e
	}
	return json.Marshal(out)
}
