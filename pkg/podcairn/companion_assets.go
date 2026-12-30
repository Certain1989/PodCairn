package podcairn

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const podcastNamespace = "https://podcastindex.org/namespace/1.0"

// Leave headroom for base64 expansion and row metadata in a 16 MiB logical
// backup record. The cover derivative has its own smaller output bound.
const maxCompanionBytes int64 = 10 << 20

// Notes and chapters that a feed carries itself are kept in the catalogue and
// may be as large as the feed.
const maxInlineCompanionBytes int64 = maxSupportedFeedBytes

const maxEpisodeCompanionDeclarations = 256

type companionDeclaration struct {
	Kind, URL, MIME, Language string
	Inline                    string `json:",omitempty"`
	NoteRole                  string `json:",omitempty"`
	NoteBase                  string `json:",omitempty"`
	Relation                  string `json:",omitempty"`
}
type companionAsset struct {
	id, podcast, episode, kind, locator, mime, language, parent, hash, effective string
	source, generation                                                           int64
	body                                                                         []byte
	current, representation                                                      string
	validators                                                                   FeedValidators
}

func companionURL(base, raw string) string {
	if len(raw) == 0 || len(raw) > maxLocatorBytes {
		return ""
	}
	u, e := url.Parse(raw)
	if e != nil {
		return ""
	}
	if u.IsAbs() {
		if validateAcquisitionLocator(httpsLocator(u)) != nil {
			return ""
		}
		return raw
	}
	b, e := url.Parse(base)
	if e != nil {
		return ""
	}
	v := b.ResolveReference(u)
	if validateAcquisitionLocator(httpsLocator(v)) != nil {
		return ""
	}
	return v.String()
}

// Chapter hyperlinks are not transport authority. Resolve only web links for
// the consumer view, and retain known sensitive URL components privately.
func chapterLink(base, raw string) *url.URL {
	if raw == "" {
		return nil
	}
	u, e := url.Parse(raw)
	if e != nil {
		return nil
	}
	if !u.IsAbs() {
		b, e := url.Parse(base)
		if e != nil {
			return nil
		}
		u = b.ResolveReference(u)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Opaque != "" {
		return nil
	}
	return u
}

func rememberChapterLink(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, base, raw string) error {
	u := chapterLink(base, raw)
	if u == nil {
		return nil
	}
	if sensitivePublisherLink(u) {
		if len(u.String()) > maxLocatorBytes {
			return restrictMediaContext(ctx, tx, podcast, "locator-capacity")
		}
		// The value records whether the address is a locator. A chapter's own
		// web link is an ordinary published link unless it carries a private
		// value or is also declared as a resource.
		batch.locators[u.String()] = batch.locators[u.String()] || credentialPublisherLink(u)
	}
	return nil
}

func companionRecognitionKey(podcast, episode, kind, locator, mime, language, parent string) string {
	return catalogueDigest([]byte(strings.Join([]string{podcast, episode, kind, locator, mime, language, parent}, "\x00")))
}

// Recognition is not identity. Retained IDs are allocated once, and the
// indexed recognition key only finds an already recorded publisher tuple.
func newCompanionID() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func companionDeclarationID(ctx context.Context, q catalogueQuery, key string) (string, error) {
	var id string
	err := scanCatalogueRow(ctx, q, `SELECT declaration_id FROM companion_declarations WHERE recognition_key=?`, []any{key}, &id)
	return id, err
}

func standaloneCompanionID(ctx context.Context, q catalogueQuery, key string) (string, error) {
	var id string
	err := scanCatalogueRow(ctx, q, `SELECT asset_id FROM companion_assets WHERE recognition_key=?`, []any{key}, &id)
	return id, err
}

type companionBatch struct {
	locators           map[string]bool // address to locator (true) or ordinary link (false)
	hint               string
	corroborated       bool
	preserveHistorical bool
	artworkHistorical  map[string]bool
	newEpisode         bool // has no earlier versions
}

func newCompanionBatch() *companionBatch {
	return &companionBatch{locators: map[string]bool{}}
}

func (b *companionBatch) retain(ctx context.Context, tx *sql.Tx, podcast string) error {
	links := map[string]bool{}
	locators := map[string]bool{}
	for raw, locator := range b.locators {
		if locator {
			locators[raw] = true
		} else {
			links[raw] = true
		}
	}
	if e := retainPrivateLocators(ctx, tx, podcast, locators); e != nil {
		return e
	}
	return retainLocatorRole(ctx, tx, podcast, links, locatorRoleLink)
}
func markCompanionLimit(ctx context.Context, tx feedMutationQuery, podcast string) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO companion_limits(podcast_id) VALUES(?) ON CONFLICT DO NOTHING`, podcast)
	return e
}
func recordCompanion(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, base string, d companionDeclaration, parent string, inline []byte) error {
	if len(d.URL) > maxLocatorBytes || len(d.MIME) > 128 || len(d.Language) > 64 || int64(len(inline)) > maxInlineCompanionBytes {
		if e := restrictMediaContext(ctx, tx, podcast, "locator-capacity"); e != nil {
			return e
		}
		return markCompanionLimit(ctx, tx, podcast)
	}
	locator := companionURL(base, d.URL)
	state := "pending"
	storage := "none"
	var body any
	var digest any
	var effective string
	if d.Kind == "notes" || d.Kind == "chapters" && d.MIME == simpleChaptersMIME && len(inline) > 0 {
		if len(inline) == 0 {
			return nil
		}
		state = "retained"
		storage = "inline"
		body = inline
		digest = catalogueDigest(inline)
		locator = "inline:" + digest.(string)
		if d.Kind == "notes" && d.NoteRole != "" {
			switch d.NoteRole {
			case "description", "summary", "encoded", "metadata":
				locator = "inline:notes:" + d.NoteRole + ":" + digest.(string)
				if d.NoteBase != "" {
					if d.NoteRole == "metadata" || documentFeedBase(d.NoteBase).url == nil {
						return errXMLBounds
					}
					locator = scopedNoteLocator(d.NoteRole, digest.(string), d.NoteBase)
					effective = d.NoteBase
				}
			default:
				return errXMLBounds
			}
		}
		if d.Kind == "chapters" {
			locator = inlineChapterLocator(base, inline)
			effective = base
		}
	} else if locator == "" {
		state = "unavailable"
		locator = d.URL
	}
	key := companionRecognitionKey(podcast, episode, d.Kind, locator, d.MIME, d.Language, parent)
	if state == "pending" {
		batch.locators[locator] = batch.locators[locator] || privateCompanionLocator(d.Kind, locator)
		return recordExternalDeclaration(ctx, tx, key, companionAsset{podcast: podcast, episode: episode, kind: d.Kind, locator: locator, mime: d.MIME, language: d.Language, parent: parent, source: source, generation: generation}, batch.hint, batch.preserveHistorical && (d.Kind != "artwork" || batch.artworkHistorical[locator]))
	}
	// Bound each accepted feed/document, not the lifetime of the archive.
	// Historical identities remain owned even when the RSS working set is full.
	id, e := standaloneCompanionID(ctx, tx, key)
	if errors.Is(e, sql.ErrNoRows) {
		id, e = newCompanionID()
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO companion_assets(asset_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,state,body,sha256,effective,storage_kind) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, key, podcast, dbText(episode),
			d.Kind, locator, d.MIME, d.Language, dbText(parent),
			source, generation,
			state, body, digest, dbText(effective), storage)
		if e == nil && storage == "inline" && !batch.preserveHistorical && !batch.newEpisode {
			e = dropSurplusInline(ctx, tx, id)
		}
	} else if e == nil {
		// Match the exact tuple as well as its key; never adopt a colliding row.
		e = exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET source_generation=?,generation=? WHERE asset_id=? AND podcast_id=? AND episode_id IS ? AND kind=? AND locator=? AND mime=? AND language=? AND parent_id IS ? AND state=? AND sha256 IS ? AND effective IS ?`,
			source, generation,
			id, podcast, dbText(episode), d.Kind, locator, d.MIME, d.Language, dbText(parent),
			state, digest, dbText(effective)))
	}
	if e != nil {
		return e
	}

	if d.Kind == "chapters" {
		if _, e := tx.ExecContext(ctx, `UPDATE companion_assets SET source_generation=?,generation=? WHERE parent_id=?`, source, generation, id); e != nil {
			return e
		}
	}
	if d.Kind != "notes" && effective == "" && locator != "" {
		batch.locators[locator] = true
	}
	return nil
}

// addressQuery finds the parameters of the addresses in an entry, also in the
// parts of it that are JSON within JSON.
var addressQuery = regexp.MustCompile(`(https?://[^\s"'<>\\?]*\?)(?:[^\s"'<>\\]|\\+u0026)*`)

// declarationHint tells whether an entry changed, which is a reason to ask for
// its files again. Many publishers sign the audio address anew for every request
// of the feed, so parameters do not count. A file with new parameters in its own
// address is another declaration anyway.
func declarationHint(entry []byte) string {
	return catalogueDigest(addressQuery.ReplaceAll(entry, []byte("$1")))
}

func recordEpisodeCompanions(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, base string, item RSSItem) error {

	raw, e := json.Marshal(item)
	if e != nil {
		return e
	}
	batch.hint = declarationHint(raw)
	batch.artworkHistorical = map[string]bool{}
	if batch.preserveHistorical {
		for _, v := range []struct{ role, url string }{{"itunes", item.ITunesImage.Href}, {"media", item.MediaImage}} {
			if e := rememberMigrationArtwork(ctx, tx, batch, podcast, episode, base, v.role, v.url); e != nil {
				return e
			}
		}
	}

	var ds []companionDeclaration
	if item.CompanionOverflow {
		if e := restrictMediaContext(ctx, tx, podcast, "locator-capacity"); e != nil {
			return e
		}
		if item.CompanionOverflowUnknown || len(item.CompanionOmitted) == 0 {
			if e := markCompanionLimit(ctx, tx, podcast); e != nil {
				return e
			}
		}
	}
	if item.CompanionJSON != "" {
		if e := json.Unmarshal([]byte(item.CompanionJSON), &ds); e != nil || len(ds) > maxEpisodeCompanionDeclarations {
			return errXMLBounds
		}
	}
	for _, loc := range []string{item.ITunesImage.Href, item.MediaImage} {
		if loc != "" {
			ds = append(ds, companionDeclaration{Kind: "artwork", URL: loc})
		}
	}
	captionRelations := map[string]bool{}
	for _, d := range ds {
		if d.Kind != "chapters" && d.Kind != "transcript" && d.Kind != "artwork" {
			return errXMLBounds
		}
		if d.Kind == "chapters" && d.MIME == simpleChaptersMIME && d.Inline != "" {
			body := []byte(d.Inline)
			if len(body) == 0 || d.URL != "" || int64(len(body)) > maxInlineCompanionBytes {
				return errXMLBounds
			}
			if e := recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, d, "", body); e != nil {
				return e
			}
			// Retain declared images and classify hyperlinks independently of
			// whether the publisher supplied a usable chapter timeline.
			// A malformed timestamp must not suppress a credential locator.
			var doc simpleChapterSource
			if e := json.Unmarshal(body, &doc); e != nil || len(doc.Chapters) > 10000 {
				return errXMLBounds
			}
			parent, e := standaloneCompanionID(ctx, tx, companionRecognitionKey(podcast, episode, d.Kind, inlineChapterLocator(base, body), d.MIME, d.Language, ""))
			if e != nil {
				return e
			}
			for _, ch := range doc.Chapters {
				if e := rememberChapterLink(ctx, tx, batch, podcast, base, ch.Href); e != nil {
					return e
				}
				if ch.Image != "" {
					if e := recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, companionDeclaration{Kind: "chapter-art", URL: ch.Image}, parent, nil); e != nil {
						return e
					}
				}
			}
		} else {
			if d.Inline != "" {
				return errXMLBounds
			}
			if e := recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, d, "", nil); e != nil {
				return e
			}
			if d.Kind == "transcript" && len(d.MIME) <= 128 && len(d.Language) <= 64 {
				if locator := companionURL(base, d.URL); locator != "" {
					id, e := companionDeclarationID(ctx, tx, companionRecognitionKey(podcast, episode, d.Kind, locator, d.MIME, d.Language, ""))
					if e != nil {
						return e
					}
					captions := d.Relation == "captions"
					if previous, exists := captionRelations[id]; exists {
						captions = previous && captions
					}
					captionRelations[id] = captions
				}
			}
		}
	}
	// The presentation role belongs to the publisher declaration, not to the
	// transcript's immutable bytes or ID. Conflicting roles cannot assert captions.
	for id, captions := range captionRelations {
		if captions {
			if _, e := tx.ExecContext(ctx, `INSERT INTO companion_caption_declarations(declaration_id) VALUES(?) ON CONFLICT DO NOTHING`, id); e != nil {
				return e
			}
		} else if _, e := tx.ExecContext(ctx, `DELETE FROM companion_caption_declarations WHERE declaration_id=?`, id); e != nil {
			return e
		}
	}

	for _, v := range []struct{ role, url string }{{"itunes", item.ITunesImage.Href}, {"media", item.MediaImage}} {
		if e := recordArtworkRole(ctx, tx, podcast, episode, source, generation, base, v.role, v.url, batch.preserveHistorical); e != nil {
			return e
		}
	}
	var omitted []string
	if item.CompanionOmitted != "" && json.Unmarshal([]byte(item.CompanionOmitted), &omitted) != nil {
		return errXMLBounds
	}
	if e := reconcileCompanionOverflow(ctx, tx, podcast, episode, source, base, ds, omitted, batch.corroborated); e != nil {
		return e
	}

	if e := recordWavPackCorrections(ctx, tx, batch, podcast, episode, source, generation, base, item); e != nil {
		return e
	}
	if e := recordPublisherMetadata(ctx, tx, batch, podcast, episode, source, generation, base, item.PublisherMetadata); e != nil {
		return e
	}
	if e := recordSupplements(ctx, tx, batch, podcast, episode, source, generation, base, item.PublisherMetadata, item.Enclosure.URL, itemNotes(item)); e != nil {
		return e
	}
	return recordPublisherNotes(ctx, tx, batch, podcast, episode, source, generation, base, item.Description, item.ITunesSummary, item.ContentEncoded, item.NoteBases)
}
func recordShowCompanions(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast string, source, generation int64, base string, ch RSSChannel) error {

	ch.Items = nil
	raw, e := json.Marshal(ch)
	if e != nil {
		return e
	}
	batch.hint = declarationHint(raw)
	batch.artworkHistorical = map[string]bool{}
	if batch.preserveHistorical {
		for _, v := range []struct{ role, url string }{{"rss", ch.Image.URL}, {"itunes", ch.ITunesImage}, {"media", ch.MediaImage}} {
			if e := rememberMigrationArtwork(ctx, tx, batch, podcast, "", base, v.role, v.url); e != nil {
				return e
			}
		}
	}

	for _, v := range []struct{ role, url string }{{"rss", ch.Image.URL}, {"itunes", ch.ITunesImage}, {"media", ch.MediaImage}} {
		if v.url != "" {
			if e := recordCompanion(ctx, tx, batch, podcast, "", source, generation, base, companionDeclaration{Kind: "artwork", URL: v.url}, "", nil); e != nil {
				return e
			}
		}
		if e := recordArtworkRole(ctx, tx, podcast, "", source, generation, base, v.role, v.url, batch.preserveHistorical); e != nil {
			return e
		}
	}

	if e := recordPublisherMetadata(ctx, tx, batch, podcast, "", source, generation, base, ch.PublisherMetadata); e != nil {
		return e
	}
	if e := recordSupplements(ctx, tx, batch, podcast, "", source, generation, base, ch.PublisherMetadata, "", channelNotes(ch)); e != nil {
		return e
	}
	return recordPublisherNotes(ctx, tx, batch, podcast, "", source, generation, base, ch.Description, ch.ITunesSummary, ch.ContentEncoded, ch.NoteBases)
}

// A retained role is selected from its independently qualified historical
// association, not from a guessed replacement locator. The exact old role
// generation is retained alongside the fallback asset.
func priorArtworkRole(ctx context.Context, tx catalogueQuery, podcast, episode, role string) (asset string, generation, source int64, e error) {
	e = scanCatalogueRow(ctx, tx, `SELECT coalesce(a.asset_id,''),`+artworkPresentationGenerationSQL+`,r.source_generation FROM (SELECT ?3 AS role) k`+currentArtworkJoin("?1", "?2"), []any{podcast, episode, role}, &asset, &generation, &source)
	if errors.Is(e, sql.ErrNoRows) {
		e = nil
	}
	return
}
func rememberMigrationArtwork(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode, base, role, raw string) error {
	if loc := companionURL(base, raw); loc != "" {
		asset, _, _, e := priorArtworkRole(ctx, tx, podcast, episode, role)
		if e != nil {
			return e
		}
		if asset != "" {
			batch.artworkHistorical[loc] = true
		}
	}
	return nil
}
func recordArtworkRole(ctx context.Context, tx feedMutationQuery, podcast, episode string, source, generation int64, base, role, raw string, preserve bool) error {
	id := ""
	var fallback string
	var fallbackGeneration any
	if loc := companionURL(base, raw); loc != "" {
		var e error
		id, e = companionDeclarationID(ctx, tx, companionRecognitionKey(podcast, episode, "artwork", loc, "", "", ""))
		if e != nil {
			return e
		}
		old, oldGen, oldSource, e := priorArtworkRole(ctx, tx, podcast, episode, role)
		if e != nil {
			return e
		}
		if old != "" && oldGen < generation && (preserve || oldSource == source) {
			fallback = old
			fallbackGeneration = oldGen
		}
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO artwork_roles(podcast_id,episode_key,role,source_generation,role_key,declaration_id,first_generation,last_generation,fallback_asset_id,fallback_generation) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(podcast_id,episode_key,role,source_generation,role_key) DO UPDATE SET last_generation=excluded.last_generation,fallback_asset_id=coalesce(excluded.fallback_asset_id,artwork_roles.fallback_asset_id),fallback_generation=coalesce(excluded.fallback_generation,artwork_roles.fallback_generation)`, podcast, episode, role, source, id, dbText(id), generation, generation, dbText(fallback), fallbackGeneration)
	return e
}

func recordPublisherNotes(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, base, description, summary, encoded string, scopes publisherNoteBases) error {
	for _, note := range []struct{ body, typ, role, scope string }{{description, "text/plain", "description", scopes.Description}, {summary, "text/plain", "summary", scopes.Summary}, {encoded, "text/html", "encoded", scopes.Encoded}} {
		if e := recordCompanion(ctx, tx, batch, podcast, episode, source, generation, base, companionDeclaration{Kind: "notes", MIME: note.typ, NoteRole: note.role, NoteBase: note.scope}, "", []byte(note.body)); e != nil {
			return e
		}
	}
	return nil
}

type podcastChapter struct {
	Start       float64  `json:"startTime"`
	End         *float64 `json:"endTime,omitempty"`
	Title       string   `json:"title,omitempty"`
	Image       string   `json:"img,omitempty"`
	URL         string   `json:"url,omitempty"`
	Notes       string   `json:"notes,omitempty"`
	Description string   `json:"description,omitempty"`
	TOC         *bool    `json:"toc,omitempty"`
}
type podcastChapters struct {
	Version  string           `json:"version"`
	Chapters []podcastChapter `json:"chapters"`
}

// Keep original chapter documents and their explicitly declared companion
// references independently of whether a consumer can use the timeline. A
// bounded JSON chapter object is evidence of the original declaration, not
// permission to expose it as qualified chapters.
type chapterDocumentSource struct {
	Version  json.RawMessage   `json:"version"`
	Chapters []json.RawMessage `json:"chapters"`
}

func readChapterDocument(body []byte) (chapterDocumentSource, error) {
	var doc chapterDocumentSource
	if int64(len(body)) > maxCompanionBytes || !utf8.Valid(body) || json.Unmarshal(body, &doc) != nil || len(doc.Chapters) == 0 || len(doc.Chapters) > 10000 {
		return doc, errMediaHeld
	}
	for _, raw := range doc.Chapters {
		if len(raw) == 0 || raw[0] != '{' {
			return doc, errMediaHeld
		}
	}
	return doc, nil
}

type chapterReferences struct{ URL, Image string }

func declaredChapterReferences(body []byte) ([]chapterReferences, error) {
	doc, e := readChapterDocument(body)
	if e != nil {
		return nil, e
	}
	refs := make([]chapterReferences, 0, len(doc.Chapters))
	for _, raw := range doc.Chapters {
		var entry struct {
			URL   json.RawMessage `json:"url"`
			Image json.RawMessage `json:"img"`
		}
		if e = json.Unmarshal(raw, &entry); e != nil {
			return nil, errMediaHeld
		}
		var ref chapterReferences
		// An invalid field is kept in the original document, but only
		// explicit string references are authority to classify or fetch.
		_ = json.Unmarshal(entry.URL, &ref.URL)
		_ = json.Unmarshal(entry.Image, &ref.Image)
		refs = append(refs, ref)
	}
	return refs, nil
}

func parsePodcastChapters(body []byte) (podcastChapters, error) {
	var doc podcastChapters
	source, e := readChapterDocument(body)
	if e != nil {
		return doc, e
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Chapters) != len(source.Chapters) {
		return doc, errMediaHeld
	}
	last := -1.0
	for i, ch := range doc.Chapters {
		if !validChapterRecord(source.Chapters[i], ch, last) {
			return doc, errMediaHeld
		}
		last = ch.Start
	}
	return doc, nil
}

func validChapterRecord(raw json.RawMessage, ch podcastChapter, last float64) bool {
	// A zero start is valid, but absent or null is not an explicit timestamp.
	var timeField struct {
		Start *float64 `json:"startTime"`
	}
	return json.Unmarshal(raw, &timeField) == nil && timeField.Start != nil && validChapterValues(ch, last)
}

func validChapterValues(ch podcastChapter, last float64) bool {
	return !math.IsNaN(ch.Start) && !math.IsInf(ch.Start, 0) && ch.Start >= 0 && ch.Start > last && (ch.End == nil || (*ch.End >= ch.Start && !math.IsNaN(*ch.End) && !math.IsInf(*ch.End, 0))) && len(ch.Image) <= maxLocatorBytes && len(ch.URL) <= maxLocatorBytes && len(ch.Title) <= maxMediaNoteBytes && len(ch.Notes) <= maxMediaNoteBytes && len(ch.Description) <= maxMediaNoteBytes
}

// Both small and streamed chapters use identical disclosure/child association
// rules. Never expose the publisher's remote image URL.
func (d *rssDelivery) projectChapter(ctx context.Context, p *passthroughMetadata, podcast, episode, parent, effective, base string, ch *podcastChapter) error {
	if !p.notes(ch.Title) {
		ch.Title = ""
	}
	// Safe formatted chapter notes remain complete. Unsafe optional content
	// is omitted without inventing a title or losing the validated timeline.
	for _, field := range []*string{&ch.Notes, &ch.Description} {
		if !p.notes(*field) {
			v, e := publisherNoteHTML(p, []byte(*field))
			if e != nil {
				*field = ""
			} else {
				*field = v
			}
		}
	}
	if ch.URL != "" {
		u := chapterLink(effective, ch.URL)
		ch.URL = ""
		if u != nil && p.notes(u.String()) {
			ch.URL = u.String()
		}
	}
	if ch.Image != "" {
		loc := companionURL(effective, ch.Image)
		ch.Image = ""
		if loc != "" {
			asset := companionRecognitionKey(podcast, episode, "chapter-art", loc, "", "", parent)
			asset, e := d.qualifiedChapterArtwork(ctx, podcast, parent, asset)
			if e != nil && !refused(e) && !unseen(e) {
				return e
			}
			if unseen(e) {
				leftOutNow(ctx)
			}
			if e == nil {
				ch.Image = base + "/asset/" + asset
			}
		}
	}
	return ctx.Err()
}

// A declaration is independent of audio publication. Its accepted source and
// episode association must still be valid, and unresolved identity conflicts
// never authorize fetching the companion. Historical same-source declarations
// remain useful when an episode disappears from the current snapshot.
func companionEpisodeEligibilitySQL() string {
	return `(a.kind!='` + noteImageKind + `' OR ` + wantedNoteImageSQL("a", "declaration_id") + `) AND (a.episode_id IS NULL OR (e.ordinal IS NOT NULL AND e.phase IN ('pending','held','archived') AND ` + publisherWorkEligibilitySQL("e") + ` AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict') AND (e.phase='archived' OR (e.locator_source_generation=p.source_generation AND ` + locatorEligibilitySQL("e", "p") + `))))`
}

// A held episode can still be selected, but a user filter must not become
// ineffective merely because audio could not be acquired. Apply it to the
// last accepted descriptive fields (also retained across withdrawal).
func companionSelected(f catalogueFilters, title, description string, published publicationDate) bool {
	date := published.Time()
	return !excludedByAcquisitionFilters(CompileSkipPatterns(f.SkipPatterns), f.DownloadAfter, title, description, date)
}

// The private catalogue owns inline and file-backed ancillary originals.
// A failed fetch never changes an audio episode's phase or deletes a prior asset.
// Initial companion failures use a five-minute retry or a bounded upstream
// Retry-After (at most one hour). A corrected clock must not strand them.
// The sparse deadline index makes the healthy probe independent of archive
// size; correction writes at most 256 records per transaction and observes
// cancellation between batches. No publisher evidence or retry history changes.
func correctPendingCompanionClock(ctx context.Context, c *catalogue, now time.Time, podcast string) error {
	limit := catalogueDeadline(now.Add(time.Hour))
	where := `state='pending' AND retry_at>0 AND retry_at>?1 AND retry_at>CASE kind WHEN '` + audioKind + `' THEN ?2 WHEN '` + noteImageKind + `' THEN ?3 ELSE ?1 END`
	args := []any{limit, catalogueDeadline(now.Add(companionAudioRejectedRetry + time.Hour)), catalogueDeadline(now.Add(noteImageMaxRetry + time.Hour))}
	if podcast != "" {
		where += ` AND podcast_id=?4`
		args = append(args, podcast)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var future bool
		if e := c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE `+where+`)`, args...).Scan(&future)
		}); e != nil || !future {
			return e
		}
		if e := c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=?1 WHERE asset_id IN (SELECT asset_id FROM companion_assets WHERE `+where+` ORDER BY retry_at,asset_id LIMIT 256)`, args...)
			return e
		}); e != nil {
			return e
		}
	}
}

func acquireCompanion(ctx context.Context, r *archiveRoots, client HTTPClient, podcast string, budget *passBudget) (bool, error) {
	if e := correctPendingCompanionClock(ctx, r.catalogue, time.Now(), podcast); e != nil {
		return false, e
	}

	release, e := reserveArchiveDisk(ctx, r, r.config, 4*maxCompanionBytes+64<<20)
	if e != nil {
		return false, e
	}
	defer release()

	releaseMedia, err := reserveSharedDisk(r.media, clientResourceBudgets(client).companionBytes()+64<<20)
	if err != nil {
		release()
		return false, recordArchiveDiskError(ctx, r, err)
	}
	defer releaseMedia()

	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()

	if e = finishCompanionFile(ctx, r, podcast, nil); e != nil {
		return false, e
	}

	var a companionAsset
	var p feedControl
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		p, e = loadFeedControl(ctx, q, podcast)
		if e != nil {
			return e
		}
		s := feedScope{requested: p.locator, effective: p.effective, source: p.source, generation: p.generation}
		if !p.current(s) || !p.accepted(s) {
			return sql.ErrNoRows
		}
		limited, e := capacityLimited(ctx, q, podcast)
		if e != nil {
			return e
		}
		if limited {
			return sql.ErrNoRows
		}
		filters := p.filters
		query := `SELECT a.declaration_id,coalesce(a.episode_id,''),a.kind,a.locator,a.mime,a.language,coalesce(a.parent_id,''),a.source_generation,a.generation,coalesce(e.title,''),coalesce(e.description,''),e.published,coalesce(e.published_subms,0),coalesce(a.current_id,''),a.etag,a.last_modified FROM ` + companionJobSource() + ` JOIN podcasts p ON p.podcast_id=a.podcast_id LEFT JOIN episodes e ON e.episode_id=a.episode_id WHERE a.podcast_id=?2 AND ` + companionDueSQL() + ` AND a.source_generation=?3 AND a.generation<=?4 AND ` + companionEpisodeEligibilitySQL() + ` AND NOT ` + refusedTodaySQL("?2", problemExtra, "a.declaration_id", "?5", "?6", "?1") + ` ORDER BY a.kind='` + audioKind + `',a.kind='` + noteImageKind + `',CASE WHEN a.current_id IS NULL THEN pending.retry_at ELSE max(a.next_at,a.retry_at) END,a.declaration_id`

		limit, day, now := accessLimits(time.Now())
		rows, e := q.QueryContext(ctx, query, now, podcast, p.source, p.generation, limit, day)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var title, description string
			var published publicationDate
			if e = rows.Scan(&a.id, &a.episode, &a.kind, &a.locator, &a.mime, &a.language, &a.parent, &a.source, &a.generation, &title, &description, &published.ms, &published.subms, &a.current, &a.validators.ETag, &a.validators.LastModified); e != nil {
				return e
			}
			if a.episode == "" || companionSelected(filters, title, description, published) {
				return nil
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		return sql.ErrNoRows
	})
	if errors.Is(e, sql.ErrNoRows) {
		return true, nil
	}
	if e != nil {
		return false, e
	}
	a.podcast = podcast
	if e = nativeRetryGate(ctx, r.catalogue, podcast, "server", time.Now()); e != nil {
		return false, e
	}
	if !budget.attempt() {
		return false, errBudget
	}
	fail := func(err error) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		retry := time.Now().Add(5 * time.Minute)
		if a.kind == audioKind {
			retry = time.Now().Add(companionAudioRetryDelay(err))
		}
		var hf *mediaHTTPFailure
		if errors.As(err, &hf) && hf.retryAt.After(retry) {
			retry = hf.retryAt
		}
		e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if a.kind == noteImageKind {
				delay, e := noteImageRetryDelay(ctx, tx, a.id, time.Now())
				if e != nil {
					return e
				}
				if next := time.Now().Add(delay); next.After(retry) {
					retry = next
				}
			}
			query := `UPDATE companion_assets SET retry_at=? WHERE asset_id=? AND state='pending' AND generation=?`
			if a.current != "" {
				query = `UPDATE companion_declarations SET retry_at=? WHERE declaration_id=? AND generation=? AND current_id IS NOT NULL`
			}
			if e := exactlyOne(tx.ExecContext(ctx, query, catalogueDeadline(retry), a.id, a.generation)); e != nil {
				return e
			}
			if notificationActualFailure(err) {
				var fresh bool
				if e := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM companion_assets WHERE asset_id=?1 AND state='pending' AND failures>0) AND NOT EXISTS(SELECT 1 FROM companion_declarations WHERE declaration_id=?1 AND failures>0)`, a.id).Scan(&fresh); e != nil {
					return e
				}
				if e := recordServerAnswer(ctx, tx, podcast, problemExtra, a.id, err, fresh, time.Now()); e != nil {
					return e
				}
				now := time.Now().UnixMilli()
				query := `UPDATE companion_assets SET failed_at=CASE WHEN failure_state='stale' OR failed_at IS NULL OR failed_at>? THEN ? ELSE failed_at END,failures=CASE WHEN failure_state='stale' OR failed_at>? THEN 1 ELSE min(failures+1,2) END,failure_state=? WHERE asset_id=? AND state='pending' AND generation=?`
				if a.current != "" {
					query = `UPDATE companion_declarations SET failed_at=CASE WHEN failure_state='stale' OR failed_at IS NULL OR failed_at>? THEN ? ELSE failed_at END,failures=CASE WHEN failure_state='stale' OR failed_at>? THEN 1 ELSE min(failures+1,2) END,failure_state=? WHERE declaration_id=? AND generation=? AND current_id IS NOT NULL`
				}
				if e := exactlyOne(tx.ExecContext(ctx, query, now, now, now, notificationFailureState(err), a.id, a.generation)); e != nil {
					return e
				}
			}
			if hf != nil && (hf.status == http.StatusTooManyRequests || hf.status == http.StatusServiceUnavailable) {
				_, shared, e := readNativeRetryPair(ctx, tx, podcast, "server")
				if e != nil {
					return e
				}
				next := advanceRetryAt(shared, err, time.Now())
				if shared.next.After(next.next) {
					next.next = shared.next
				}
				return writeRetry(ctx, tx, podcast, "server", next)
			}
			return nil
		})
		if e != nil {
			return false, e
		}
		return false, err
	}
	if !validNewLocator(a.locator) {
		return fail(errOutboundPolicy)
	}
	timeout, limit := largeCompanionTimeout, clientResourceBudgets(client).companionBytes()
	if a.kind == audioKind {
		timeout, limit = 60*time.Minute, clientResourceBudgets(client).episodeBytes()
		releaseAudio, err := reserveSharedDisk(r.media, limit+64<<20)
		if err != nil {
			return false, recordArchiveDiskError(ctx, r, err)
		}
		defer releaseAudio()
	}

	activityResource(ctx, a.kind, a.episode)
	resp, e := fetchAncillaryScoped(ctx, r.catalogue, limitAcquisitionWire(client, limit), podcast, a.locator, timeout, a.validators)
	if e != nil {
		return fail(safeFetchFailure(e))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		if e = withOwnMetadata(ctx, func(ctx context.Context) error { return acceptCompanionNotModified(ctx, r, a, p, resp) }); e != nil {
			return fail(e)
		}
		return false, nil
	}
	if resp.StatusCode != 200 {
		return fail(upstreamHTTPFailure(resp))
	}
	if resp.ContentLength > limit {
		return fail(incomingCapacityError(limit, companionFileCeiling(a.kind)))
	}
	if resp.Uncompressed || resp.Header.Get("Content-Range") != "" || resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return fail(errBodyLimit)
	}
	effective := a.locator
	if resp.Request != nil && resp.Request.URL != nil {
		effective = resp.Request.URL.String()
	}
	if !validNewLocator(effective) {
		return fail(errOutboundPolicy)
	}
	if a.kind == "transcript" {
		a.representation, e = transcriptResponseMIME(a.mime, resp.Header.Get("Content-Type"))
		if e != nil {
			return fail(e)
		}
	}
	// Every external original follows the same checked owned-file lifecycle.
	e = withOwnMetadata(ctx, func(ctx context.Context) error {
		return retainCompanionFileWithLimit(ctx, r, a, p, effective, resp.Body, resp.ContentLength, framedTransfer(resp), resp.Body.Close, FeedValidators{ETag: boundedValidator(resp.Header.Get("ETag")), LastModified: usableLastModified(resp.Header.Get("Last-Modified"), effective)}, nil, limit)
	})
	if e != nil {
		// Never reinterpret a prepared or uncertain publication as a
		// failed HTTP refresh. Reconciliation owns that outcome.
		if ctx.Err() != nil || r.catalogue.recoveryRequired() {
			return false, e
		}
		intent, ie := loadCompanionFileIntent(ctx, r.catalogue, podcast)
		if ie == nil {
			if intent.phase != "receiving" {
				return false, e
			}
			if re := finishCompanionFile(ctx, r, podcast, nil); re != nil {
				return false, errors.Join(e, re)
			}
		} else if !errors.Is(ie, sql.ErrNoRows) {
			return false, errors.Join(e, ie)
		}
		return fail(e)
	}
	return false, limitCompanionVersions(ctx, r, podcast, a.id)
}

// Use the same scoped, bounded body read for direct delivery and RSS proof.
// The recorded digest is only a baseline; verify the returned bytes after
// releasing the catalogue lock. A selected RSS ref also binds the exact hash.
func inlineCompanionQuery() string {
	return `SELECT a.kind,CASE WHEN length(a.body) BETWEEN 1 AND ?3 THEN a.body END,a.sha256,coalesce(a.effective,''),coalesce(a.episode_id,''),` + companionRepresentationSQL("a") + `,a.locator FROM companion_assets a WHERE a.asset_id=?1 AND a.podcast_id=?2 AND (?4='' OR a.sha256=?4) AND a.state='retained' AND a.storage_kind='inline' AND ` + deliverableCompanionSQL("a") + ` AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND e.podcast_id=a.podcast_id AND ` + rssRequestSQL + `))`
}

func scanInlineCompanion(row *sql.Row) (companionAsset, error) {
	var a companionAsset
	e := row.Scan(&a.kind, &a.body, &a.hash, &a.effective, &a.episode, &a.mime, &a.locator)
	return a, e
}

func readInlineCompanion(ctx context.Context, q catalogueQuery, podcast, id, expectedHash string) (companionAsset, error) {
	return scanInlineCompanion(q.QueryRowContext(ctx, inlineCompanionQuery(), id, podcast, maxInlineCompanionBytes, expectedHash))
}

func validInlineCompanionBody(a companionAsset) bool {
	return len(a.body) > 0 && int64(len(a.body)) <= maxInlineCompanionBytes && catalogueDigest(a.body) == a.hash
}

// companionContent is an extra from the database for a direct request.
func (d *rssDelivery) companionContent(ctx context.Context, podcast, id, base string) ([]byte, string, error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	a, meta, e := inlineCompanionContent(ctx, d.roots, podcast, id)
	if e != nil {
		return nil, "", e
	}
	return projectSmallCompanion(ctx, d, podcast, id, base, false, a, meta)
}

// inlineCompanionContent reads one retained inline companion together with
// what its podcast keeps private. The caller owns the metadata scope.
func inlineCompanionContent(ctx context.Context, r *archiveRoots, podcast, id string, classified ...*PodcastMeta) (a companionAsset, meta PodcastMeta, e error) {
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		if len(classified) == 1 {
			meta = *classified[0]
		} else {
			meta, e = catalogueMeta(ctx, q, podcast)
			if e != nil {
				return e
			}
			if e = r.catalogue.classify(ctx, q, podcast, &meta); e != nil {
				return e
			}
		}
		a, e = readInlineCompanion(ctx, q, podcast, id, "")
		return e
	})
	if e == nil && !validInlineCompanionBody(a) {
		e = errAcquisitionHeld
	}
	return a, meta, e
}

// Storage is independent of the bounded consumer projection. Inline source
// metadata and small owned originals share the same disclosure policy. Only
// chapters need d, for their pictures.
func projectSmallCompanion(ctx context.Context, d *rssDelivery, podcast, id, base string, formatted bool, a companionAsset, meta PodcastMeta) (_ []byte, _ string, fault error) {
	defer contained("small extra", errMediaHeld, &fault)
	checking("small extra")
	var e error
	p := passthroughMetadata{ctx: ctx, meta: &meta}
	switch a.kind {
	case "artwork", "chapter-art", noteImageKind:
		b, e := safeCoverBounded(ctx, a.body, maxCompanionBytes)
		return b, "image/jpeg", e
	case "transcript":
		// Timing arrows in plain subtitle formats are syntax, not markup.
		// Any other markup or unsafe descriptive content remains private.
		typ, _, _ := mime.ParseMediaType(a.mime)
		body, e := smallTranscript(ctx, a.body, a.mime, true)
		if e != nil {
			return nil, "", e
		}
		text := string(body)
		if subtitleMIME(typ) {
			if e = projectSubtitle(ctx, &meta, typ, bytes.NewReader(body), nil); e != nil {
				return nil, "", e
			}
			if typ != "text/vtt" {
				typ = "application/x-subrip"
			}
			return body, typ, nil
		}
		if typ == "text/html" || typ == "application/xhtml+xml" {
			text, e := publisherPlainText(ctx, body, int(maxCompanionBytes), 262144)
			if e != nil || !p.notesBounded(text, int(maxCompanionBytes)) {
				return nil, "", errMediaHeld
			}
			return []byte(text), "text/plain; charset=utf-8", nil
		}
		if typ == "application/json" || typ == "application/json+transcript" {
			return qualifyJSONTranscript(&p, body)
		}
		if !p.notesBounded(text, int(maxCompanionBytes)) {
			return nil, "", errMediaHeld
		}
		return body, "text/plain; charset=utf-8", nil
	case "notes":
		if !validNoteScope(a.locator, a.effective, a.hash) {
			return nil, "", errMediaHeld
		}
		if a.mime == publisherMetadataMIME {
			if !formatted || meta.MetadataContextRestricted {
				return nil, "", errMediaHeld
			}
			b, e := qualifyPublisherMetadata(&p, a.body, a.episode == "")
			return b, publisherMetadataMIME, e
		}
		if formatted {
			text, e := publisherNoteHTMLScoped(&p, a.body, a.effective, true)
			return []byte(text), "text/plain; charset=utf-8", e
		}
		text, e := publisherNoteText(ctx, a.body)
		if e != nil || !p.notes(text) {
			return nil, "", errMediaHeld
		}
		return []byte(text), "text/plain; charset=utf-8", nil
	case "chapters":
		var doc podcastChapters
		inline := a.mime == simpleChaptersMIME && strings.HasPrefix(a.locator, "inline:")
		if inline {
			doc, e = parseSimpleChapterSource(a.body)
		} else {
			doc, e = parsePodcastChapters(a.body)
		}
		if e != nil {
			return nil, "", e
		}
		if !meta.metadataClassified || !meta.descriptiveMetadata || meta.MetadataContextRestricted || !p.notes(doc.Version) {
			return nil, "", errMediaHeld
		}
		// Whatever else is private is left out and does not hold back the
		// document, so a stored result does not depend on it.
		meta.compared = nil
		for i := range doc.Chapters {
			if e = d.projectChapter(ctx, &p, podcast, a.episode, id, a.effective, base, &doc.Chapters[i]); e != nil {
				return nil, "", e
			}
		}
		if formatted && inline {
			inline, e := projectSimpleChapters(a.body, doc, &p)
			if e != nil {
				return nil, "", e
			}
			b, e := json.Marshal(inline)
			return b, "application/json+chapters", e
		}
		if !inline {
			b, e := chapterDocumentProjection(&p, doc, a.body)
			return b, "application/json+chapters", e
		}
		b, e := json.Marshal(doc)
		return b, "application/json+chapters", e
	}
	return nil, "", errMediaHeld
}

// companionRefused answers for an extra that is not sent. An app may ask again
// if nothing is known about it.
func companionRefused(w http.ResponseWriter, r *http.Request, e error) {
	if refused(e) {
		http.NotFound(w, r)
	} else {
		http.Error(w, "archive unavailable", 503)
	}
}

// orLate is the error e of a check, or why its time was over. A check that was
// stopped can end as if the content were wrong.
func orLate(ctx context.Context, e error) error {
	if e != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return e
}

// serveCompanion reports a file that changed meanwhile, like serveFile.
func serveCompanion(ctx context.Context, d *rssDelivery, w http.ResponseWriter, r *http.Request, podcast, id, base string, unlock func(), authorized func() bool) (changed bool) {

	_, e := companionClaim(ctx, d.roots.catalogue, podcast, id)
	if e == nil {
		v, e := d.openCompanionFilePresentation(ctx, d.roots, podcast, id, nil)
		unlock()
		if errors.Is(e, errFileChanged) {
			return true
		}
		if e != nil {
			companionRefused(w, r, e)
			return
		}
		defer v.f.close()
		proofCtx, stop := context.WithTimeout(ctx, 25*time.Second)
		var output io.Writer
		var spool *rssSpool
		hash := sha256.New()
		if v.transformed() {
			spool = &rssSpool{ctx: proofCtx, dir: d.roots.private}
			defer spool.close()
			output = io.MultiWriter(spool, hash)
		}
		data, typ, e := d.qualifyCompanionFile(proofCtx, v, output, base)
		e = orLate(proofCtx, e)
		stop()
		if errors.Is(e, errFileChanged) {
			return true
		}
		if e != nil {
			companionRefused(w, r, e)
			return
		}
		var reader io.ReadSeeker = v.f.file
		tag := v.hash
		if spool != nil {
			reader, e = spool.reader()
			if e != nil {
				http.Error(w, "archive unavailable", 503)
				return
			}
			tag = hex.EncodeToString(hash.Sum(nil))
		} else if data != nil {
			reader = bytes.NewReader(data)
			tag = catalogueDigest(data)
		}
		if !d.admitStream(w) {
			return
		}
		defer d.releaseStream()
		if !authorized() {
			return
		}
		if d.settled(v.f, nil) != nil {
			return true
		}
		w.Header().Set("Content-Type", typ)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("ETag", `"`+tag+`"`)
		sw := &rssStreamWriter{ResponseWriter: w, controller: http.NewResponseController(w), ctx: ctx}
		if sw.deadline() != nil {
			return
		}
		http.ServeContent(sw, r, "asset", time.Time{}, reader)
		return
	}
	if !errors.Is(e, sql.ErrNoRows) {
		unlock()
		companionRefused(w, r, e)
		return
	}

	b, m, e := d.companionContent(ctx, podcast, id, base)
	e = orLate(ctx, e)
	unlock()
	if e != nil {
		companionRefused(w, r, e)
		return
	}
	serveAssetBytes(ctx, d, w, r, b, m, authorized)
	return
}

func serveAssetBytes(ctx context.Context, d *rssDelivery, w http.ResponseWriter, r *http.Request, b []byte, m string, authorized func() bool) {
	if !d.admitStream(w) {
		return
	}
	defer d.releaseStream()
	if !authorized() {
		return
	}
	w.Header().Set("Content-Type", m)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Match file-backed delivery: the validator identifies the qualified
	// representation, not the private original or another grant's projection.
	w.Header().Set("ETag", `"`+catalogueDigest(b)+`"`)
	sw := &rssStreamWriter{ResponseWriter: w, controller: http.NewResponseController(w), ctx: ctx}
	if sw.deadline() != nil {
		return
	}
	http.ServeContent(sw, r, "asset", time.Time{}, bytes.NewReader(b))
}

// Limit the advertised set to qualified, retained assets. Original versions
// remain owned in the catalogue even when they are not selected for RSS.
func validCompanionLanguage(s string) bool {
	if len(s) > 35 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// A retry is independent of the next upstream feed refresh. A previously
// accepted declaration remains authoritative within its source generation,
// even after withdrawal from the feed. A source change or pause suspends it.
// Discover at most one page of candidate subscriptions at a time. The
// continuation cursor advances over all candidates, including those excluded
// by the exact selection filters. No aggregate registry slice is needed by
// the coordinator. A subsequent continuation starts again at the beginning.
func dueCompanionPodcastPage(ctx context.Context, c *catalogue, now time.Time, after string) (ids []string, next string, result error) {

	if after == "" {
		if result = correctPendingCompanionClock(ctx, c, now, ""); result != nil {
			return
		}
	}
	result = c.read(ctx, func(q *sql.Conn) error {
		// Two selections, each with its own index: files still to be fetched
		// are few, and of the kept ones only those due for a check matter.
		union := func(columns, limit string) string {
			rest := ` LEFT JOIN episodes e ON e.episode_id=a.episode_id WHERE a.migration_deferred=0 AND p.paused=0 AND p.held_reason IS NULL AND p.accepted_generation=p.generation AND p.accepted_source_generation=p.source_generation AND a.generation<=p.generation AND a.source_generation=p.source_generation AND NOT EXISTS(SELECT 1 FROM upstream_retry u WHERE u.podcast_id=p.podcast_id AND u.operation='server' AND u.retry_at>?1) AND ` + companionEpisodeEligibilitySQL() + ` AND p.podcast_id>?2` + limit
			return `SELECT ` + columns + ` FROM companion_assets pending INDEXED BY companion_operational_unretained CROSS JOIN companion_declarations a ON a.declaration_id=pending.asset_id JOIN podcasts p ON p.podcast_id=a.podcast_id` + rest + ` AND pending.state!='retained' AND ` + companionFirstDueSQL() +
				` UNION SELECT ` + columns + ` FROM podcasts p CROSS JOIN companion_declarations a INDEXED BY companion_declaration_due ON a.podcast_id=p.podcast_id` + rest + ` AND ` + companionRefreshDueSQL() + ` ORDER BY 1`
		}
		rows, e := q.QueryContext(ctx, union(`a.podcast_id`, "")+` LIMIT ?3`, now.UnixMilli(), after, subscriptionPageSize)
		if e != nil {
			return e
		}
		var last string
		var candidates []string
		n := 0
		for rows.Next() {
			if e = rows.Scan(&last); e != nil {
				rows.Close()
				return e
			}
			candidates = append(candidates, last)
			n++
		}
		e = rows.Err()
		ce := rows.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		if n == 0 {
			return nil
		}
		if n == subscriptionPageSize {
			next = last
		}
		policies := make(map[string]catalogueFilters, len(candidates))
		for _, id := range candidates {
			f, e := loadCatalogueFilters(ctx, q, id)
			if e != nil {
				return e
			}
			policies[id] = f
		}
		rows, e = q.QueryContext(ctx, union(`a.podcast_id,coalesce(a.episode_id,''),coalesce(e.title,''),coalesce(e.description,''),e.published,coalesce(e.published_subms,0)`, ` AND a.podcast_id<=?3`), now.UnixMilli(), after, last)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, episode, title, description string
			var published publicationDate
			if e = rows.Scan(&id, &episode, &title, &description, &published.ms, &published.subms); e != nil {
				return e
			}
			if len(ids) > 0 && ids[len(ids)-1] == id {
				continue
			}
			f, ok := policies[id]
			if !ok {
				return errCatalogue
			}
			if episode == "" || companionSelected(f, title, description, published) {
				ids = append(ids, id)
			}
		}
		return rows.Err()
	})
	return
}
