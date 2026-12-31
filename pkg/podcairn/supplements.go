package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"mime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Supplements are the publisher's further images, photos of people, trailers
// and other versions of an episode. Each place in the feed is one role; the
// file behind it is an ordinary companion with its own history. Images belong
// to the show even when an episode names them, so that a photo repeated in
// every episode is fetched and kept once.
const (
	imageRole     = "image"
	personRole    = "person"
	trailerRole   = "trailer"
	alternateRole = "alternate"
	// A newer recording of the episode the operator chose to keep. The feed
	// does not name this role, so accepting a feed leaves it in place.
	replacementRole = "replacement"
)

type supplement struct {
	role, locator string
	attributes    supplementAttributes
}

// Only these publisher attributes can be repeated in the private feed, each
// after its own check. Sizes and addresses always describe our own file.
type supplementAttributes struct {
	Photo    string `json:",omitempty"` // names the person element, see personPhotoKey
	Type     string `json:",omitempty"` // declared media type of another version
	Title    string `json:",omitempty"`
	Alt      string `json:",omitempty"`
	Ratio    string `json:",omitempty"`
	Purpose  string `json:",omitempty"`
	Date     string `json:",omitempty"`
	Season   string `json:",omitempty"`
	Language string `json:",omitempty"`
	Relation string `json:",omitempty"`
	Bitrate  string `json:",omitempty"`
	Codecs   string `json:",omitempty"`
	Default  string `json:",omitempty"`
}

const maxSupplementAttribute = 1024

func (a *supplementAttributes) bound() {
	for _, v := range []*string{&a.Title, &a.Alt, &a.Ratio, &a.Purpose, &a.Date, &a.Season, &a.Language, &a.Relation, &a.Bitrate, &a.Codecs, &a.Default} {
		if *v = strings.TrimSpace(*v); len(*v) > maxSupplementAttribute {
			*v = "" // the complete original stays in the retained publisher metadata
		}
	}
}

func personPhotoKey(el publisherElement) string {
	img := unqualifiedAttribute(el.Attr, "img")
	if img == "" {
		return ""
	}
	return catalogueDigest([]byte(el.ReferenceBase + "\x00" + img))
}

func supplementURL(el publisherElement, base, raw string) string {
	if el.ReferenceBase != "" {
		base = el.ReferenceBase
	}
	loc := companionURL(base, strings.TrimSpace(raw))
	if len(loc) > maxLocatorBytes {
		return ""
	}
	return loc
}

// audioDeclaration tells whether a declared media type can be a recording. A
// missing type is decided by the downloaded bytes.
func audioDeclaration(raw string) bool {
	if raw == "" {
		return true
	}
	typ, _, e := mime.ParseMediaType(raw)
	return e == nil && strings.HasPrefix(typ, "audio/") && !isWavPackCorrection(typ) && !strings.Contains(typ, "mpegurl")
}

// publisherSupplements reads the retained publisher metadata of one scope.
func publisherSupplements(raw, base string, show bool, enclosure string) ([]supplement, error) {
	if raw == "" {
		return nil, nil
	}
	var elements []publisherElement
	if len(raw) > maxPublisherMetadata || json.Unmarshal([]byte(raw), &elements) != nil {
		return nil, errXMLBounds
	}
	var out []supplement
	for _, el := range elements {
		name := canonicalFeedName(el.Name)
		if name.Space != podcastNamespace {
			continue
		}
		at := func(key string) string { return unqualifiedAttribute(el.Attr, key) }
		var v supplement
		switch {
		case name.Local == "image":
			if typ := at("type"); typ != "" && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(typ)), "image/") {
				continue
			}
			v = supplement{role: imageRole, locator: supplementURL(el, base, at("href")), attributes: supplementAttributes{Alt: at("alt"), Ratio: at("aspect-ratio"), Purpose: at("purpose")}}
		case name.Local == "person":
			v = supplement{role: personRole, locator: supplementURL(el, base, at("img")), attributes: supplementAttributes{Photo: personPhotoKey(el)}}
		case name.Local == "trailer" && show:
			if !audioDeclaration(strings.TrimSpace(at("type"))) {
				continue
			}
			title, _ := publisherLiteral(publisherElement{Parts: el.Parts})
			v = supplement{role: trailerRole, locator: supplementURL(el, base, at("url")), attributes: supplementAttributes{Title: title, Date: at("pubdate"), Season: at("season")}}
		case name.Local == "alternateEnclosure" && !show:
			typ := strings.TrimSpace(at("type"))
			if typ == "" || !audioDeclaration(typ) || len(typ) > 128 {
				continue
			}
			v = supplement{role: alternateRole, attributes: supplementAttributes{Type: typ, Title: at("title"), Language: at("lang"), Relation: at("rel"), Bitrate: at("bitrate"), Codecs: at("codecs"), Default: at("default")}}
			for _, part := range el.Parts {
				if part.Element == nil || canonicalFeedName(part.Element.Name) != (xml.Name{Space: podcastNamespace, Local: "source"}) {
					continue
				}
				src := *part.Element
				if !audioDeclaration(strings.TrimSpace(unqualifiedAttribute(src.Attr, "contentType"))) {
					continue
				}
				if src.ReferenceBase == "" {
					src.ReferenceBase = el.ReferenceBase
				}
				loc := supplementURL(src, base, unqualifiedAttribute(src.Attr, "uri"))
				if loc != "" && loc == companionURL(base, enclosure) {
					v.locator = "" // another name for the episode's own recording
					break
				}
				if v.locator == "" {
					v.locator = loc
				}
			}
		}
		if v.locator == "" {
			continue
		}
		v.attributes.bound()
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}

type supplementRow struct {
	role                    string
	position                int
	locator, attributes, id string
}

func readSupplementRows(ctx context.Context, q catalogueQuery, podcast, episode string) (out []supplementRow, e error) {
	rows, e := q.QueryContext(ctx, `SELECT role,position,locator,attributes,coalesce(declaration_id,'') FROM supplement_roles WHERE podcast_id=? AND episode_key=? ORDER BY role,position`, podcast, episode)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var v supplementRow
		if e = rows.Scan(&v.role, &v.position, &v.locator, &v.attributes, &v.id); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// recordSupplements replaces the roles of one scope with those of the accepted
// feed. Withdrawn material stays archived; it only loses its place.
func recordSupplements(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, base, raw, enclosure string, notes []publisherNote) error {
	found, e := publisherSupplements(raw, base, episode == "", enclosure)
	if e != nil {
		return e
	}
	if len(found) > maxEpisodeCompanionDeclarations {
		found = found[:maxEpisodeCompanionDeclarations]
		if e = markCompanionLimit(ctx, tx, podcast); e != nil {
			return e
		}
	}
	images, more, e := noteImageSupplements(ctx, notes)
	if e != nil {
		return e
	}
	if more {
		if e = markCompanionLimit(ctx, tx, podcast); e != nil {
			return e
		}
	}
	found = append(found, images...)
	var extra bool
	for _, v := range found {
		if v.role == alternateRole {
			if e = scanCatalogueRow(ctx, tx, `SELECT extra_audio FROM podcasts WHERE podcast_id=?`, []any{podcast}, &extra); e != nil {
				return e
			}
			break
		}
	}
	positions := map[string]int{}
	var next []supplementRow
	for _, v := range found {
		attributes, e := json.Marshal(v.attributes)
		if e != nil {
			return e
		}
		row := supplementRow{role: v.role, position: positions[v.role], locator: v.locator, attributes: string(attributes)}
		positions[v.role]++
		declare := extra
		if v.role == alternateRole && !extra {
			// Versions kept while the choice was on stay part of the episode.
			key := companionRecognitionKey(podcast, episode, audioKind, v.locator, v.attributes.Type, "", "")
			if e = scanCatalogueRow(ctx, tx, `SELECT EXISTS(SELECT 1 FROM companion_declarations WHERE recognition_key=?)`, []any{key}, &declare); e != nil {
				return e
			}
		}
		if v.role != alternateRole || declare {
			if row.id, e = declareSupplement(ctx, tx, batch, podcast, episode, source, generation, v); e != nil {
				return e
			}
		}
		if v.role != noteImageRole {
			batch.locators[v.locator] = true
		}
		next = append(next, row)
	}
	old, e := readSupplementRows(ctx, tx, podcast, episode)
	if e != nil {
		return e
	}
	for _, v := range old {
		if v.role == replacementRole {
			if v.id, e = declareSupplement(ctx, tx, batch, podcast, episode, source, generation, supplement{role: v.role, locator: v.locator}); e != nil {
				return e
			}
			next = append(next, v)
		}
	}
	slices.SortFunc(next, func(a, b supplementRow) int {
		return strings.Compare(a.role+"\x00"+strconv.Itoa(100000+a.position), b.role+"\x00"+strconv.Itoa(100000+b.position))
	})
	if slices.Equal(old, next) {
		return nil
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM supplement_roles WHERE podcast_id=? AND episode_key=?`, podcast, episode); e != nil {
		return e
	}
	for _, v := range next {
		if _, e = tx.ExecContext(ctx, `INSERT INTO supplement_roles(podcast_id,episode_key,role,position,locator,attributes,declaration_id) VALUES(?,?,?,?,?,?,?)`, podcast, episode, v.role, v.position, v.locator, v.attributes, dbText(v.id)); e != nil {
			return e
		}
	}
	return nil
}

func declareSupplement(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, v supplement) (string, error) {
	kind := audioKind
	if v.role == imageRole || v.role == personRole {
		kind, episode = artworkKind, ""
	} else if v.role == noteImageRole {
		kind, episode = noteImageKind, ""
	}
	key := companionRecognitionKey(podcast, episode, kind, v.locator, v.attributes.Type, "", "")
	// The same photo can be named by every episode of one feed.
	var id string
	e := scanCatalogueRow(ctx, tx, `SELECT declaration_id FROM companion_declarations WHERE recognition_key=? AND source_generation=? AND generation=?`, []any{key, source, generation}, &id)
	if e == nil || !errors.Is(e, sql.ErrNoRows) {
		return id, e
	}
	hint := batch.hint
	batch.hint = catalogueDigest([]byte(v.locator))
	defer func() { batch.hint = hint }()
	if e = recordCompanion(ctx, tx, batch, podcast, episode, source, generation, "", companionDeclaration{Kind: kind, URL: v.locator, MIME: v.attributes.Type}, "", nil); e != nil {
		return "", e
	}
	return companionDeclarationID(ctx, tx, key)
}

// rssSupplements holds what one episode, or the show, can offer in a feed.
type rssSupplements struct {
	photos     map[string]string // personPhotoKey to our address
	noteImages map[string]string // digest of the published address to ours
	images     []rssSupplementImage
	trailers   []rssTrailer
	alternates []rssAlternate
}
type rssSupplementImage struct {
	URL     string `xml:"href,attr"`
	Alt     string `xml:"alt,attr,omitempty"`
	Ratio   string `xml:"aspect-ratio,attr,omitempty"`
	MIME    string `xml:"type,attr,omitempty"`
	Purpose string `xml:"purpose,attr,omitempty"`
}
type rssTrailer struct {
	Date   string `xml:"pubdate,attr,omitempty"`
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	MIME   string `xml:"type,attr"`
	Season string `xml:"season,attr,omitempty"`
	Title  string `xml:",chardata"`
}
type rssAlternate struct {
	MIME     string `xml:"type,attr"`
	Length   int64  `xml:"length,attr"`
	Bitrate  string `xml:"bitrate,attr,omitempty"`
	Language string `xml:"lang,attr,omitempty"`
	Title    string `xml:"title,attr,omitempty"`
	Relation string `xml:"rel,attr,omitempty"`
	Codecs   string `xml:"codecs,attr,omitempty"`
	Default  string `xml:"default,attr,omitempty"`
	Source   struct {
		URL string `xml:"uri,attr"`
	} `xml:"podcast:source"`
}

func plainNumber(s string) string {
	if n, e := strconv.ParseFloat(s, 64); e != nil || n < 0 || len(s) > 20 || strings.Trim(s, "0123456789.") != "" {
		return ""
	}
	return s
}

func trailerDate(raw string) string {
	t := ParsePubDate(raw)
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC1123Z)
}

// supplements resolves and proves the material of a batch of episodes; the
// empty key stands for the show. The caller holds podcast exclusion.
func (d *rssDelivery) supplements(ctx context.Context, podcast, base string, episodes []string, meta *PodcastMeta, contextKey string) (map[string]*rssSupplements, error) {
	type item struct {
		episode, role, asset, hash, attributes, locator string
	}
	var items []item
	keys := make([]any, 0, len(episodes)+1)
	keys = append(keys, podcast)
	for _, v := range episodes {
		keys = append(keys, v)
	}
	e := d.roots.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT r.episode_key,r.role,a.asset_id,a.sha256,r.attributes,r.locator FROM supplement_roles r JOIN companion_declarations c ON c.declaration_id=r.declaration_id JOIN companion_assets a ON a.asset_id=c.current_id WHERE r.podcast_id=? AND r.episode_key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(episodes)), ",")+`) AND a.state='retained' AND a.storage_kind='file' AND `+deliverableCompanionSQL("a")+` ORDER BY r.episode_key,r.role,r.position`, keys...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v item
			if e = rows.Scan(&v.episode, &v.role, &v.asset, &v.hash, &v.attributes, &v.locator); e != nil {
				return e
			}
			items = append(items, v)
		}
		return rows.Err()
	})
	if e != nil {
		return nil, e
	}
	p := passthroughMetadata{ctx: ctx, meta: meta}
	text := func(s string) string {
		if meta.MetadataContextRestricted || !p.notes(s) {
			return ""
		}
		return s
	}
	images := map[string]companionProof{}
	out := map[string]*rssSupplements{}
	for _, v := range items {
		var a supplementAttributes
		if json.Unmarshal([]byte(v.attributes), &a) != nil {
			return nil, errCatalogue
		}
		link := base + "/asset/" + v.asset
		s := out[v.episode]
		if s == nil {
			s = &rssSupplements{photos: map[string]string{}, noteImages: map[string]string{}}
			out[v.episode] = s
		}
		if v.role == imageRole || v.role == personRole || v.role == noteImageRole {
			kind := artworkKind
			if v.role == noteImageRole {
				kind = noteImageKind
			}
			proof, known := images[v.asset]
			if !known {
				if proof, e = d.companionProof(ctx, podcast, base, companionRSSRef{id: v.asset, kind: kind, hash: v.hash, file: true}, meta, contextKey, nil); e != nil {
					return nil, e
				}
				images[v.asset] = proof
			}
			if !proof.allowed {
				continue
			}
			switch v.role {
			case personRole:
				s.photos[a.Photo] = link
			case noteImageRole:
				s.noteImages[catalogueDigest([]byte(v.locator))] = link
			default:
				s.images = append(s.images, rssSupplementImage{URL: link, Alt: text(a.Alt), Ratio: text(a.Ratio), MIME: proof.mime, Purpose: text(a.Purpose)})
			}
			continue
		}
		f, withheld, e := d.companionRecordingAllowed(ctx, podcast, v.asset, meta, contextKey)
		if e != nil {
			return nil, e
		}
		if withheld != nil {
			if !unseen(withheld) && !errors.Is(withheld, sql.ErrNoRows) {
				d.noteWithheld(podcast, v.role, "", withheld)
			}
			continue
		}
		switch v.role {
		case trailerRole:
			title := text(a.Title)
			if title == "" {
				title = "Trailer"
			}
			s.trailers = append(s.trailers, rssTrailer{Date: trailerDate(a.Date), URL: link, Length: f.size, MIME: f.mime, Season: plainNumber(a.Season), Title: title})
		case alternateRole:
			r := rssAlternate{MIME: f.mime, Length: f.size, Bitrate: plainNumber(a.Bitrate), Title: text(a.Title), Relation: text(a.Relation), Codecs: text(a.Codecs)}
			if validCompanionLanguage(a.Language) {
				r.Language = text(a.Language)
			}
			if a.Default == "true" {
				r.Default = a.Default
			}
			r.Source.URL = link
			s.alternates = append(s.alternates, r)
		case replacementRole:
			r := rssAlternate{MIME: f.mime, Length: f.size, Title: "Newer version from the publisher"}
			r.Source.URL = link
			s.alternates = append(s.alternates, r)
		}
	}
	return out, nil
}

func (s *rssSupplements) encode(enc *xml.Encoder) error {
	if s == nil {
		return nil
	}
	for _, v := range s.images {
		if e := rssEncodeValue(enc, "podcast:image", v); e != nil {
			return e
		}
	}
	for _, v := range s.trailers {
		if e := rssEncodeValue(enc, "podcast:trailer", v); e != nil {
			return e
		}
	}
	for _, v := range s.alternates {
		if e := rssEncodeValue(enc, "podcast:alternateEnclosure", v); e != nil {
			return e
		}
	}
	return nil
}

func (s *rssSupplements) linkedImages() map[string]string {
	if s == nil {
		return nil
	}
	return s.noteImages
}

func (s *rssSupplements) photo(key string) string {
	if s == nil {
		return ""
	}
	return s.photos[key]
}
