package podcairn

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Images in the show notes are part of the episode. The ones a note links to
// are archived as companions of the show, because the same picture is often
// repeated in every episode. The ones a note carries inside itself are kept
// with the note. A private feed never repeats the publisher's address: each
// image is replaced by a re-encoded copy from this server or left out.
const (
	noteImageRole = "note-image"
	noteImageKind = "note-image"
	// Images one episode, or the show, may link to. More are reported as an
	// incomplete declaration.
	maxNoteImages = 4096
)

// noteImage returns the source and the description of an image element. The
// source is empty when the element shows nothing a reader could see.
func noteImage(t xml.StartElement, scoped bool, scope feedBase) (src, alt string) {
	sources := 0
	for _, a := range t.Attr {
		if a.Name.Space != "" {
			continue
		}
		switch strings.ToLower(a.Name.Local) {
		case "src":
			src = strings.TrimSpace(a.Value)
			sources++
		case "alt":
			alt = strings.TrimSpace(a.Value)
		case "width", "height":
			// A picture of one pixel only reports that the note was opened.
			switch strings.TrimSuffix(strings.ToLower(strings.TrimSpace(a.Value)), "px") {
			case "0", "1":
				return "", ""
			}
		}
	}
	if sources != 1 || publisherHiddenElement(t) {
		return "", ""
	}
	if embeddedImage(src) {
		return src, alt
	}
	if scoped {
		src = scope.link(src)
	}
	return companionURL("", src), alt
}

func embeddedImage(src string) bool {
	return len(src) > 5 && strings.EqualFold(src[:5], "data:")
}

// decodeEmbeddedImage returns the bytes of a data address, or nothing when it
// holds no picture this program can show.
func decodeEmbeddedImage(src string) []byte {
	header, data, ok := strings.Cut(src, ",")
	if !ok || !embeddedImage(src) || int64(len(data)) > maxArtworkInputBytes/3*4 {
		return nil
	}
	var b []byte
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(header)), ";base64") {
		data = strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, data)
		if v, e := url.PathUnescape(data); e == nil {
			data = v
		}
		v, e := base64.RawStdEncoding.DecodeString(strings.TrimRight(data, "="))
		if e != nil {
			return nil
		}
		b = v
	} else if v, e := url.PathUnescape(data); e == nil {
		b = []byte(v)
	}
	switch http.DetectContentType(b) {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return b
	}
	return nil
}

// visitNoteImages reports the images of a note in their order. Notes are often
// malformed; what cannot be read as elements is searched for image tags, so
// that an image is archived even when the note itself cannot be delivered.
func visitNoteImages(ctx context.Context, note, base string, visit func(src string) error) error {
	if !strings.Contains(strings.ToLower(note), "<img") {
		return nil
	}
	d := xml.NewDecoder(strings.NewReader("<note>" + note + "</note>"))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	root := documentFeedBase(base)
	var scopes []feedBase
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		tok, e := d.Token()
		if e == io.EOF && len(scopes) == 0 {
			return nil
		}
		if e != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			parent := root
			if len(scopes) > 0 {
				parent = scopes[len(scopes)-1]
			}
			var scope feedBase
			if base != "" {
				scope = noteChildBase(parent, t.Attr)
			}
			scopes = append(scopes, scope)
			if len(scopes) > maxXMLDepth {
				return lenientNoteImages(note, root, base != "", visit)
			}
			if strings.EqualFold(t.Name.Local, "img") {
				if src, _ := noteImage(t, base != "", scope); src != "" {
					if e = visit(src); e != nil {
						return e
					}
				}
			}
		case xml.EndElement:
			if len(scopes) > 0 {
				scopes = scopes[:len(scopes)-1]
			}
		}
	}
	return lenientNoteImages(note, root, base != "", visit)
}

var lenientImageTag = regexp.MustCompile(`(?i)<img\b(?:"[^"]*"|'[^']*'|[^>"'])*`)

func lenientNoteImages(note string, root feedBase, scoped bool, visit func(string) error) error {
	for _, tag := range lenientImageTag.FindAllString(note, -1) {
		el := xml.StartElement{Name: xml.Name{Local: "img"}}
		for _, m := range lenientAttribute.FindAllStringSubmatch(tag, -1) {
			el.Attr = append(el.Attr, xml.Attr{Name: xml.Name{Local: m[1]}, Value: html.UnescapeString(strings.Trim(m[2], `"'`))})
		}
		if src, _ := noteImage(el, scoped, root); src != "" {
			if e := visit(src); e != nil {
				return e
			}
		}
	}
	return nil
}

type publisherNote struct{ body, base string }

func itemNotes(v RSSItem) []publisherNote {
	return []publisherNote{{v.Description, v.NoteBases.Description}, {v.ITunesSummary, v.NoteBases.Summary}, {v.ContentEncoded, v.NoteBases.Encoded}}
}

func channelNotes(v RSSChannel) []publisherNote {
	return []publisherNote{{v.Description, v.NoteBases.Description}, {v.ITunesSummary, v.NoteBases.Summary}, {v.ContentEncoded, v.NoteBases.Encoded}}
}

// noteImageSupplements names each linked image of one scope once.
func noteImageSupplements(ctx context.Context, notes []publisherNote) (out []supplement, more bool, e error) {
	seen := map[string]bool{}
	for _, note := range notes {
		if e = visitNoteImages(ctx, note.body, note.base, func(src string) error {
			if embeddedImage(src) || seen[src] {
				return nil
			}
			if len(out) == maxNoteImages {
				more = true
				return nil
			}
			seen[src] = true
			out = append(out, supplement{role: noteImageRole, locator: src})
			return nil
		}); e != nil {
			return nil, false, e
		}
	}
	return out, more, nil
}

// privateCompanionLocator reports whether an address a companion was declared with is
// a private value. An image in the show notes is an ordinary published link
// unless it carries something like a credential.
func privateCompanionLocator(kind, locator string) bool {
	if kind != noteImageKind {
		return true
	}
	u, e := url.Parse(locator)
	return e != nil || credentialPublisherLink(u)
}

// A qualified note names its images by digest, never by address. Publisher
// text cannot forge such an element, because all of its markup is escaped or
// written anew.
const (
	linkedNoteImage   = "linked"
	embeddedNoteImage = "embedded"
)

var noteImageElement = regexp.MustCompile(`<img src="urn:podcairn:(linked|embedded)-image:([0-9a-f]{64})"( alt="[^"]*")>`)

func qualifiedNoteImage(p *passthroughMetadata, src, alt string) string {
	kind := linkedNoteImage
	if embeddedImage(src) {
		if decodeEmbeddedImage(src) == nil {
			return ""
		}
		kind = embeddedNoteImage
	}
	if !p.notes(alt) {
		alt = ""
	}
	return fmt.Sprintf(`<img src="urn:podcairn:%s-image:%s" alt="%s">`, kind, catalogueDigest([]byte(src)), html.EscapeString(alt))
}

// presentNoteImages gives each image of a qualified note its address on this
// server and leaves out the ones that are not archived or not allowed.
func presentNoteImages(note, base, asset string, linked map[string]string) string {
	if !strings.Contains(note, "urn:podcairn:") {
		return note
	}
	return noteImageElement.ReplaceAllStringFunc(note, func(el string) string {
		m := noteImageElement.FindStringSubmatch(el)
		link := linked[m[2]]
		if m[1] == embeddedNoteImage {
			link = base + "/asset/" + asset + "/" + m[2]
		}
		if link == "" {
			return ""
		}
		return `<img src="` + html.EscapeString(link) + `"` + m[3] + `>`
	})
}

// embeddedNoteImageContent returns a clean copy of an image a retained note
// carries inside itself. The note has to be one the private feed may deliver.
func embeddedNoteImageContent(ctx context.Context, r *archiveRoots, podcast, id, digest string) ([]byte, error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	a, meta, e := inlineCompanionContent(ctx, r, podcast, id)
	if e != nil {
		return nil, e
	}
	if a.kind != "notes" || a.mime == publisherMetadataMIME {
		return nil, errMediaHeld
	}
	qualified, _, e := projectSmallCompanion(ctx, nil, podcast, id, "", true, a, meta)
	if e != nil {
		return nil, e
	}
	if !strings.Contains(string(qualified), "urn:podcairn:"+embeddedNoteImage+"-image:"+digest) {
		return nil, errMediaHeld
	}
	found := errors.New("found")
	var data []byte
	e = visitNoteImages(ctx, string(a.body), a.effective, func(src string) error {
		if embeddedImage(src) && catalogueDigest([]byte(src)) == digest {
			data = decodeEmbeddedImage(src)
			return found
		}
		return nil
	})
	if data == nil {
		return nil, errors.Join(errMediaHeld, e)
	}
	if e = waitCoverDecode(ctx); e != nil {
		return nil, e
	}
	defer coverDecode.Unlock()
	return coverCopy(ctx, data, maxArtworkInputBytes)
}

// wantedNoteImageSQL holds for an image that a current note of the show, or of
// an episode that is or will be archived, still names.
func wantedNoteImageSQL(alias, id string) string {
	return `EXISTS(SELECT 1 FROM supplement_roles sr LEFT JOIN episodes se ON se.episode_id=sr.episode_id WHERE sr.podcast_id=` + alias + `.podcast_id AND sr.declaration_id=` + alias + `.` + id + ` AND (sr.episode_id IS NULL OR se.phase NOT IN ('skipped')))`
}

// missingNoteImageSQL holds for a declared image that is not to be expected:
// the publisher's server did not deliver it, or no archived episode needs it.
// Pictures in old notes often no longer exist, which is no fault of the
// archive, so they are counted on their own and never as a problem.
func missingNoteImageSQL(alias string) string {
	return `(` + alias + `.kind='` + noteImageKind + `' AND ` + alias + `.state='pending' AND (` + alias + `.failures>0 OR NOT ` + wantedNoteImageSQL(alias, "asset_id") + `))`
}

const noteImageMaxRetry = 7 * 24 * time.Hour

// noteImageRetryDelay waits as long again as an image has already been
// failing, so that a vanished picture is soon asked for only once a week.
func noteImageRetryDelay(ctx context.Context, tx *sql.Tx, id string, now time.Time) (time.Duration, error) {
	var failed sql.NullInt64
	if e := tx.QueryRowContext(ctx, `SELECT failed_at FROM companion_assets WHERE asset_id=?`, id).Scan(&failed); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return 0, e
	}
	if !failed.Valid {
		return 0, nil
	}
	return min(max(now.Sub(time.UnixMilli(failed.Int64)), 0), noteImageMaxRetry), nil
}

func isNoteAssetPath(p []string) bool {
	return len(p) == 6 && p[3] == "asset" && slices.IndexFunc(p[4:], func(v string) bool {
		return len(v) != 64 || strings.Trim(v, "0123456789abcdef") != ""
	}) < 0
}
