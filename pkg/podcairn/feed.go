package podcairn

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// encoding/xml implements XML 1.0. Normalize only the version digit in a
// leading declaration; a literal XML example in publisher metadata is data.
var xmlDeclRe = regexp.MustCompile(`^<\?xml[ \t\r\n]+version[ \t\r\n]*=[ \t\r\n]*(?:"1\.(1)"|'1\.(1)')(?:[ \t\r\n]|\?>)`)

func sanitizeXML(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if match := xmlDeclRe.FindSubmatchIndex(data); match != nil {
		digit := match[2]
		if digit < 0 {
			digit = match[4]
		}
		data = bytes.Clone(data)
		data[digit] = '0'
	}
	return data
}

// HTTPClient abstracts HTTP fetching for testability. Do is needed alongside
// Get so feed requests can carry conditional headers; *http.Client satisfies
// both.
type HTTPClient interface {
	Get(url string) (*http.Response, error)
	Do(req *http.Request) (*http.Response, error)
}

// ErrFeedNotModified reports a not-modified response that cannot be accepted
// against the current catalogue generation.
var ErrFeedNotModified = errors.New("feed not modified")

// FeedValidators are the HTTP cache validators a server gave us for a feed.
// Sending them back lets the server answer 304 instead of the whole document.
type FeedValidators struct {
	ETag         string
	LastModified string
}

// maxValidatorLen bounds a stored validator. Real ones are tens of bytes (an
// ETag is a hash, Last-Modified a fixed-width date), but response headers may
// be far larger, and these are persisted to disk and resent on every poll.
const maxValidatorLen = 512

// usableLastModified drops a Last-Modified we must not send back.
//
// A future date is the dangerous one: an origin that honours If-Modified-Since
// answers 304 for everything until that date arrives, so a feed stamped years
// ahead by a skewed clock would stop delivering episodes with no way back.
// Dropping it costs one unconditional fetch per poll for that feed.
func usableLastModified(v, url string) string {
	v = boundedValidator(v)
	if v == "" {
		return ""
	}
	t, err := http.ParseTime(v)
	if err != nil {
		// Unparseable to us, but the origin may still recognise the exact
		// bytes it sent, so keep it.
		return v
	}
	if t.After(time.Now()) {
		// Dropping it costs a full fetch every poll for this feed, so say so:
		// a stuck clock would otherwise degrade quietly and forever.
		slog.Warn("ignoring future Last-Modified from feed server")
		return ""
	}
	return v
}

// boundedValidator drops a validator too long to be genuine. Dropping one costs
// a full fetch on the next poll, which is what would happen without it anyway.
func boundedValidator(v string) string {
	if len(v) > maxValidatorLen {
		return ""
	}
	return v
}

// RSS XML structures

type RSSFeed struct {
	XMLName      xml.Name   `xml:"rss"`
	Channel      RSSChannel `xml:"channel"`
	privateRefs  *feedReferenceEvidence
	redirectRefs *feedReferenceEvidence
	encoding     feedEncodingEvidence
	documentURL  string
	inputBudget  resourceBudgets
	expansion    feedExpansionBudget
	releaseInput func()
	pages        int               // documents read for this snapshot
	morePages    bool              // a limited read left further pages unread
	partial      bool              // further pages could not be read, or entries were left out
	omitted      int               // damaged entries that were left out
	left         []feedDeclaration // what those declare
	notes        []feedNote        // for the log, which names the podcast
}

type feedNote struct {
	text string
	args []any
}

func (f *RSSFeed) note(text string, args ...any) {
	f.notes = append(f.notes, feedNote{text, args})
}

func (f *RSSFeed) logNotes(podcast string) {
	if f == nil {
		return
	}
	for _, n := range f.notes {
		slog.Warn(n.text, append(n.args, "podcast", publicID(podcast))...)
	}
}

const contentNS = "http://purl.org/rss/1.0/modules/content/"

const itunesNS = "http://www.itunes.com/dtds/podcast-1.0.dtd"

type RSSChannel struct {
	relocation        relocationHint
	show              showIdentity
	next              string             // address of the next, older page
	MediaImage        string             `xml:"-" json:",omitempty"`
	PublisherMetadata string             `xml:"-" json:",omitempty"`
	NoteBases         publisherNoteBases `xml:"-" json:",omitzero"`
	Title             string             `xml:"title"`
	Link              string             `xml:"link"`
	Description       string             `xml:"description"`
	ContentEncoded    string             `xml:"-" json:",omitempty"`
	ITunesSummary     string             `xml:"-" json:",omitempty"`
	Language          string             `xml:"language"`
	LastBuildDate     string             `xml:"lastBuildDate"`
	Image             RSSImage           `xml:"-"`
	ITunesAuthor      string             `xml:"-"`
	ITunesImage       string             `xml:"-"`
	Items             []RSSItem          `xml:"-"`
}

// RSS publishers normally escape HTML or put it in CDATA, but some supply
// actual child markup. Decoding the latter into a string silently drops
// all nested text and attributes. Preserve that mixed content privately;
// plain/CDATA fields keep their existing decoded-text semantics.
func decodePublisherNote(d *xml.Decoder, start *xml.StartElement, dst *string) error {
	var note struct {
		Text     string     `xml:",chardata"`
		Inner    string     `xml:",innerxml"`
		Children []struct{} `xml:",any"`
	}
	if e := d.DecodeElement(&note, start); e != nil {
		return e
	}
	*dst = note.Text
	if len(note.Children) != 0 {
		*dst = note.Inner
	}
	return nil
}

// UnmarshalXML handles the itunes:image vs image namespace conflict.
func (ch *RSSChannel) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return ch.decodeScoped(d, start, feedBase{})
}

func (ch *RSSChannel) decodeScoped(d *xml.Decoder, start xml.StartElement, parent feedBase) error {
	base := parent.child(start.Attr)
	var metadata []publisherElement
	var roles feedRoles
	var mediaArt mediaRSSArtwork
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			scope := base.child(t.Attr)
			name := canonicalFeedName(t.Name)
			switch {
			case name.Space == itunesNS && t.Name.Local == "new-feed-url":
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				if e = scope.evidence(&el); e != nil {
					return e
				}
				ch.relocation.observe(el, scope)
				metadata = append(metadata, el)
			case name.Space == itunesNS && t.Name.Local == "image":
				if e := roles.image(d, t, scope, &ch.ITunesImage); e != nil {
					return e
				}
			case name.Space == itunesNS && t.Name.Local == "author":
				if e := roles.scalar(d, t, scope, &ch.ITunesAuthor, true, false); e != nil {
					return e
				}
			case t.Name.Local == "image" && t.Name.Space == "":
				// The URL is the acquisition declaration; the entire
				// standard image element is also private publisher evidence.
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				var imageURL string
				var imageSeen, imageConflict bool
				for _, part := range el.Parts {
					if part.Element != nil && part.Element.Name == (xml.Name{Local: "url"}) {
						// Attributes are retained in the private element, but do
						// not change the standard acquisition URL text.
						url := *part.Element
						url.Attr = nil
						if value, ok := publisherLiteral(url); ok {
							childScope := scope.child(part.Element.Attr)
							loc, e := childScope.acquisition(value)
							if e != nil {
								return e
							}
							if imageSeen && imageURL != loc {
								imageConflict = true
							}
							imageURL, imageSeen = loc, true
							if value != loc || len(childScope.declared) > 0 {
								if e := childScope.evidence(part.Element); e != nil {
									return e
								}
							}
						} else {
							imageConflict = true
						}
					}
				}
				if imageConflict {
					imageURL = ""
				}
				if e := roles.add(&ch.Image.URL, imageURL, el, true); e != nil {
					return e
				}
			case t.Name.Space == "" && t.Name.Local == "item":
				var item RSSItem
				if err := item.decodeScoped(d, t, base); err != nil {
					return err
				}
				ch.Items = append(ch.Items, item)
			case t.Name.Space == "" && t.Name.Local == "title":
				if e := roles.scalar(d, t, scope, &ch.Title, false, false); e != nil {
					return e
				}
			case t.Name.Local == "link" && t.Name.Space == "":
				if e := roles.scalar(d, t, scope, &ch.Link, true, true); e != nil {
					return e
				}
			case t.Name.Space == contentNS && t.Name.Local == "encoded":
				if err := roles.note(d, t, scope, &ch.ContentEncoded, &ch.NoteBases.Encoded); err != nil {
					return err
				}
			case name.Space == itunesNS && t.Name.Local == "summary":
				if err := roles.note(d, t, scope, &ch.ITunesSummary, &ch.NoteBases.Summary); err != nil {
					return err
				}
			case t.Name.Space == "" && t.Name.Local == "description":
				if err := roles.note(d, t, scope, &ch.Description, &ch.NoteBases.Description); err != nil {
					return err
				}
			case t.Name.Space == "" && t.Name.Local == "language":
				if e := roles.scalar(d, t, scope, &ch.Language, true, false); e != nil {
					return e
				}
			case t.Name.Space == "" && t.Name.Local == "lastBuildDate":
				if err := d.DecodeElement(&ch.LastBuildDate, &t); err != nil {
					return err
				}
			default:
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				if e := preservePublisherScope(&el, scope); e != nil {
					return e
				}
				if e := mediaArt.observe(el, scope); e != nil {
					return e
				}
				if name == (xml.Name{Space: podcastNamespace, Local: "guid"}) {
					ch.show.observe(el)
				}
				if link := nextPageLink(el); link != "" && ch.next == "" {
					if ch.next, e = scope.acquisition(link); e != nil {
						ch.next = link // unusable; reported when it is followed
					}
				}
				metadata = append(metadata, el)
			}
		case xml.EndElement:
			var e error
			ch.MediaImage = mediaArt.value()
			ch.PublisherMetadata, e = publisherMetadataJSON(roles.metadata(metadata))
			return e
		}
	}
}

type RSSImage struct {
	URL string `xml:"url"`
}

type RSSITunesImage struct {
	Href string `xml:"href,attr"`
}

type RSSItem struct {
	MediaImage               string             `xml:"-" json:",omitempty"`
	PublisherMetadata        string             `xml:"-" json:",omitempty"`
	NoteBases                publisherNoteBases `xml:"-" json:",omitzero"`
	AlternateJSON            string             `xml:"-" json:",omitempty"`
	AlternateOverflow        bool               `xml:"-" json:",omitempty"`
	CompanionOverflow        bool               `xml:"-" json:",omitempty"`
	CompanionOverflowUnknown bool               `xml:"-" json:",omitempty"`
	CompanionOmitted         string             `xml:"-" json:",omitempty"`
	CompanionJSON            string             `xml:"-" json:",omitempty"`
	Title                    string             `xml:"title"`
	Description              string             `xml:"description"`
	ContentEncoded           string             `xml:"-" json:",omitempty"`
	ITunesSummary            string             `xml:"-" json:",omitempty"`
	Enclosure                RSSEnclosure       `xml:"enclosure"`
	StandardEnclosuresJSON   string             `xml:"-" json:",omitempty"`
	AudioFormat              string             `xml:"-" json:",omitempty"`
	FallbackEnclosuresJSON   string             `xml:"-" json:",omitempty"`
	GUID                     string             `xml:"guid"`
	RawBlankGUID             string             `xml:"-" json:",omitempty"`
	SharedGUID               string             `xml:"-" json:",omitempty"` // as published, if it is not unique in the feed
	PubDate                  string             `xml:"pubDate"`
	ITunesDuration           string             `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
	ITunesImage              RSSITunesImage     `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`

	// Whether the feed calls the ID an address: only just read, so not part
	// of the stored item, of its digest or of any comparison.
	guidPermalink string
}

type RSSEnclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

// A repeated identical standard enclosure is benign, but selecting one of
// several different enclosures would acknowledge an ambiguous observation.
// Extension namespaces must not masquerade as the standard enclosure.
var errAmbiguousEnclosure = errors.New("conflicting RSS enclosures")

// An item can supply only one identity witness. A contradictory scalar
// cannot safely be assigned to any of its possible identities.
var errAmbiguousIdentity = errors.New("conflicting RSS identity declarations")

func decodeIdentityField(d *xml.Decoder, start xml.StartElement, dst *string, seen map[string]publisherElement) error {
	el, e := readPublisherElement(d, start, 1)
	if e != nil {
		return e
	}
	if prior, exists := seen[start.Name.Local]; exists {
		if !reflect.DeepEqual(prior, el) {
			return errAmbiguousIdentity
		}
		return nil
	}
	var text strings.Builder
	for _, part := range el.Parts {
		if part.Element != nil {
			return errAmbiguousIdentity
		}
		text.WriteString(part.Text)
	}
	seen[start.Name.Local] = el
	*dst = text.String()
	return nil
}

func (item *RSSItem) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return item.decodeScoped(d, start, feedBase{})
}

func (item *RSSItem) decodeScoped(d *xml.Decoder, start xml.StartElement, parent feedBase) error {
	base := parent.child(start.Attr)
	var standardSeen bool
	identityFields := make(map[string]publisherElement, 3)
	var metadata []publisherElement
	var roles feedRoles
	var mediaArt mediaRSSArtwork
	var companions []companionDeclaration
	companionSeen := make(map[companionDeclaration]int)
	omitted := make(map[string]bool)
	var omittedList []string
	// Collect transport identities separately from relationship metadata and
	// keep bounded evidence when the companion list overflows.
	addCompanion := func(v companionDeclaration) {
		// A relationship is not a second transport identity. Contradictory
		// descriptions of one declaration cannot assert a caption role.
		key := v
		key.Relation = ""
		if i, exists := companionSeen[key]; exists {
			if companions[i].Relation != v.Relation {
				companions[i].Relation = ""
			}
			return
		}
		if len(companions) >= maxEpisodeCompanionDeclarations {
			item.CompanionOverflow = true
			fingerprint := companionFingerprint(v)
			if !omitted[fingerprint] {
				if len(omitted) < maxCompanionOverflowEvidence {
					omitted[fingerprint] = true
					omittedList = append(omittedList, fingerprint)
				} else {
					item.CompanionOverflowUnknown = true
				}
			}
			return
		}
		companionSeen[key] = len(companions)
		companions = append(companions, v)
	}
	var alternates, standard []RSSEnclosure
	var mediaAudio mediaRSSAudio
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			scope := base.child(t.Attr)
			name := canonicalFeedName(t.Name)
			switch {
			case t.Name.Space == "" && t.Name.Local == "enclosure":
				v, e := decodeStandardEnclosure(t)
				if e != nil {
					return e
				}
				raw := v.URL
				v.URL, e = scope.acquisition(raw)
				if e != nil {
					return e
				}
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				preserve := raw != v.URL || len(scope.declared) > 0
				// Non-advisory extension evidence must not disappear before
				// comparing repeated observations of this enclosure.
				for _, a := range el.Attr {
					preserve = preserve || a.Name.Space != "" || a.Name.Local != "url" && a.Name.Local != "type" && a.Name.Local != "length"
				}
				for _, part := range el.Parts {
					preserve = preserve || part.Element != nil || strings.TrimSpace(part.Text) != ""
				}
				if preserve {
					if raw != v.URL || len(scope.declared) > 0 {
						if e := scope.evidence(&el); e != nil {
							return e
						}
					}
					metadata = append(metadata, el)
				}
				if !standardSeen {
					item.Enclosure, standardSeen = v, true
				}
				if !slices.Contains(standard, v) {
					if len(standard) >= maxStandardEnclosureDeclarations {
						return errXMLBounds
					}
					standard = append(standard, v)
				}
				continue
			case name.Space == podcastNamespace && t.Name.Local == "alternateEnclosure":
				// A unique audio alternative is usable when no standard
				// enclosure was declared. Retain every bounded source
				// privately; never fetch multiple editions speculatively.
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				typ, length := unqualifiedAttribute(el.Attr, "type"), unqualifiedAttribute(el.Attr, "length")
				// The typed locators below are acquisition evidence only. Keep the
				// complete bounded declaration, including publisher attributes and
				// nested extension content, in the private metadata representation.
				if e := preservePublisherScope(&el, scope); e != nil {
					return e
				}
				for _, part := range el.Parts {
					src := part.Element
					if src == nil || canonicalFeedName(src.Name) != (xml.Name{Space: podcastNamespace, Local: "source"}) {
						continue
					}
					uri := unqualifiedAttribute(src.Attr, "uri")
					childScope := scope.child(src.Attr)
					loc, e := childScope.acquisition(uri)
					if e != nil {
						return e
					}
					if uri != loc || len(childScope.declared) > 0 {
						if e := childScope.evidence(src); e != nil {
							return e
						}
					}
					if len(alternates) >= 64 || len(loc) > maxLocatorBytes || len(typ) > 128 || len(length) > 32 {
						item.AlternateOverflow = true
						continue
					}
					alternates = append(alternates, RSSEnclosure{URL: loc, Type: typ, Length: length})
				}
				metadata = append(metadata, el)
				continue
			case t.Name.Space == simpleChaptersNamespace && t.Name.Local == "chapters":
				v, err := decodeSimpleChapterSource(d, t, scope)
				if err != nil {
					return err
				}
				b, err := json.Marshal(v)
				if err != nil {
					return err
				}
				if len(v.Chapters) > 10000 || int64(len(b)) > maxInlineCompanionBytes {
					item.CompanionOverflow = true
					item.CompanionOverflowUnknown = true
				} else {
					addCompanion(companionDeclaration{Kind: "chapters", MIME: simpleChaptersMIME, Inline: string(b)})
				}
				continue
			case name.Space == podcastNamespace && (t.Name.Local == "chapters" || t.Name.Local == "transcript"):
				var v companionDeclaration
				v.Kind = t.Name.Local
				preserve, relationSeen := name != t.Name, false
				var href string
				for _, a := range t.Attr {
					if a.Name.Space != "" {
						if a.Name.Space != "xmlns" {
							preserve = true
						}
						continue
					}
					switch a.Name.Local {
					case "url":
						v.URL = a.Value
					case "href":
						// Some hosts write href instead of the specified url;
						// an explicit url always wins.
						if v.Kind == "chapters" {
							href = a.Value
						}
						preserve = true
					case "type":
						v.MIME = a.Value
					case "language":
						v.Language = a.Value
					case "rel":
						if v.Kind == "transcript" && !relationSeen && a.Value == "captions" {
							v.Relation = a.Value
						} else {
							v.Relation = ""
						}
						relationSeen = true
						preserve = true
					default:
						preserve = true
					}
				}
				if v.URL == "" {
					v.URL = href
				}
				rawURL := v.URL
				loc, e := scope.acquisition(rawURL)
				if e != nil {
					return e
				}
				v.URL = loc
				if len(v.URL) > maxLocatorBytes || len(v.MIME) > 128 || len(v.Language) > 64 {
					item.CompanionOverflow = true
					item.CompanionOverflowUnknown = true
				} else {
					addCompanion(v)
				}
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				for _, part := range el.Parts {
					preserve = preserve || part.Element != nil || strings.TrimSpace(part.Text) != ""
				}
				if rawURL != v.URL || len(scope.declared) > 0 {
					if e := scope.evidence(&el); e != nil {
						return e
					}
					preserve = true
				}
				if preserve {
					metadata = append(metadata, el)
				}
				continue
			case name.Space == itunesNS && t.Name.Local == "duration":
				if e := roles.scalar(d, t, scope, &item.ITunesDuration, true, false); e != nil {
					return e
				}
				continue
			case name.Space == itunesNS && t.Name.Local == "image":
				if e := roles.image(d, t, scope, &item.ITunesImage.Href); e != nil {
					return e
				}
				continue
			case t.Name.Space == "" && t.Name.Local == "title":
				if e := decodeIdentityField(d, t, &item.Title, identityFields); e != nil {
					return e
				}
				continue
			case t.Name.Space == contentNS && t.Name.Local == "encoded":
				if e := roles.note(d, t, scope, &item.ContentEncoded, &item.NoteBases.Encoded); e != nil {
					return e
				}
				continue
			case name.Space == itunesNS && t.Name.Local == "summary":
				if e := roles.note(d, t, scope, &item.ITunesSummary, &item.NoteBases.Summary); e != nil {
					return e
				}
				continue
			case t.Name.Space == "" && t.Name.Local == "description":
				if e := roles.note(d, t, scope, &item.Description, &item.NoteBases.Description); e != nil {
					return e
				}
				continue
			case t.Name.Space == "" && t.Name.Local == "guid":
				if e := decodeIdentityField(d, t, &item.GUID, identityFields); e != nil {
					return e
				}
				for _, a := range t.Attr {
					if a.Name.Space == "" && a.Name.Local == "isPermaLink" {
						item.guidPermalink = declaredPermalink(a.Value)
					}
				}
				continue
			case t.Name.Space == "" && t.Name.Local == "pubDate":
				if e := decodeIdentityField(d, t, &item.PubDate, identityFields); e != nil {
					return e
				}
				if _, exact := parsePublication(item.PubDate); !exact && strings.TrimSpace(item.PubDate) != "" {
					metadata = append(metadata, publisherElement{Name: t.Name, Parts: []publisherPart{{Text: item.PubDate}}})
				}
				continue
			default:
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				if e := preservePublisherScope(&el, scope); e != nil {
					return e
				}
				if e := mediaAudio.observe(&el, scope); e != nil {
					return e
				}
				if e := mediaArt.observe(el, scope); e != nil {
					return e
				}
				metadata = append(metadata, el)
				continue
			}
		case xml.EndElement:
			// Finalize publisher evidence before selecting the usable audio locator.
			var e error
			if item.guidPermalink == "" {
				item.guidPermalink = permalinkAbsent
			}
			item.MediaImage = mediaArt.value()
			item.PublisherMetadata, e = publisherMetadataJSON(roles.metadata(metadata))
			if e != nil {
				return e
			}
			if len(standard) > 1 {
				item.Enclosure, _, e = primaryStandardEnclosure(standard)
				if e != nil {
					return e
				}
				b, e := json.Marshal(standard)
				if e != nil || len(b) > maxPrivateObservation {
					return errXMLBounds
				}
				item.StandardEnclosuresJSON = string(b)
			}
			if len(alternates) > 0 {
				b, e := json.Marshal(alternates)
				if e != nil {
					return e
				}
				item.AlternateJSON = string(b)
			}
			// Standard enclosures have authority. Only otherwise consider a
			// Media RSS fallback or a unique bounded alternate.
			if !standardSeen && mediaAudio.seen {
				if e := mediaAudio.selectFallback(item, alternates); e != nil {
					return e
				}
			} else if !standardSeen && !item.AlternateOverflow {
				var candidate RSSEnclosure
				ambiguous := false
				for _, v := range alternates {
					typ, _, e := mime.ParseMediaType(v.Type)
					if e != nil || !strings.HasPrefix(typ, "audio/") || isWavPackCorrection(typ) || v.URL == "" {
						continue
					}
					if candidate.URL != "" && candidate != v {
						ambiguous = true
						break
					}
					candidate = v
				}
				if !ambiguous {
					item.Enclosure = candidate
				}
			}
			if len(omittedList) > 0 {
				b, e := json.Marshal(omittedList)
				if e != nil {
					return e
				}
				item.CompanionOmitted = string(b)
			}
			if len(companions) > 0 {
				b, e := json.Marshal(companions)
				if e != nil {
					return e
				}
				item.CompanionJSON = string(b)
			}
			return nil
		}
	}
}

func parseWholeFeed(data []byte, header http.Header, effective string, budget resourceBudgets) (_ *RSSFeed, fault error) {
	defer contained("feed", errXMLBounds, &fault)
	checking("feed")
	charset, headerXML, err := feedHTTPCharset(header)
	if err != nil {
		return nil, err
	}
	data, evidence, err := normalizeFeedXML(data, charset, headerXML, budget.FeedBytes)
	if err != nil {
		return nil, err
	}
	expansion := boundedFeedExpansion(len(data), budget.FeedBytes)
	refs := &feedReferenceEvidence{
		documentBase: documentFeedBase(effective), byteLimit: expansion.limit,
		byteLimitError: expansion.refusal, entryLimit: max(maxFeedContextEntries, 8*budget.FeedItems),
		markup: feedMarkupBudget{limit: expansion.limit, refusal: expansion.refusal},
	}
	if err := validateXMLWithReferences(data, "rss", "item", budget.FeedItems, max(maxXMLTokens, budget.FeedBytes/8), refs); err != nil {
		return nil, err
	}
	if refs.refusal != nil {
		return nil, refs.refusal
	}
	feed := RSSFeed{documentURL: effective, inputBudget: budget, expansion: expansion}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Entity = xml.HTMLEntity
	if err := d.Decode(&feed); err != nil {
		if errors.Is(err, errFeedCapacity) {
			return nil, errFeedCapacity
		}
		if errors.Is(err, errAmbiguousEnclosure) {
			return nil, errAmbiguousEnclosure
		}
		if errors.Is(err, errAmbiguousIdentity) {
			return nil, errAmbiguousIdentity
		}
		return nil, errXMLBounds
	}
	if len(feed.Channel.ImageURL()) > maxLocatorBytes || len(feed.Channel.Link) > maxLocatorBytes {
		return nil, errXMLBounds
	}
	feed.privateRefs = refs
	feed.encoding = evidence
	return &feed, nil
}

// Author returns the best available author string from the feed.
func (ch *RSSChannel) Author() string {
	return ch.ITunesAuthor
}

// ImageURL returns the best available image URL from the feed.
func (ch *RSSChannel) ImageURL() string {
	if ch.ITunesImage != "" {
		return ch.ITunesImage
	}
	if ch.Image.URL != "" {
		return ch.Image.URL
	}
	return ch.MediaImage
}

// Named zones that publishers use with one customary meaning, in minutes east
// of UTC. Abbreviations with several meanings, such as IST, are left out.
var publicationZones = map[string]int{
	"UT": 0, "UTC": 0, "GMT": 0, "Z": 0, "WET": 0,
	"EST": -300, "EDT": -240, "CST": -360, "CDT": -300, "MST": -420, "MDT": -360, "PST": -480, "PDT": -420,
	"BST": 60, "WEST": 60, "CET": 60, "MEZ": 60, "CEST": 120, "MESZ": 120, "EET": 120, "EEST": 180, "MSK": 180,
	"JST": 540, "KST": 540, "AWST": 480, "ACST": 570, "ACDT": 630, "AEST": 600, "AEDT": 660, "NZST": 720, "NZDT": 780,
}

var publicationOffset = regexp.MustCompile(`^([+-])([01][0-9]|2[0-3]):?([0-5][0-9])$`)

// publicationZone never lets time.Parse invent a location or use the host zone.
func publicationZone(zone string) (*time.Location, bool) {
	minutes, ok := publicationZones[strings.ToUpper(zone)]
	if m := publicationOffset.FindStringSubmatch(zone); m != nil {
		h, _ := strconv.Atoi(m[2])
		n, _ := strconv.Atoi(m[3])
		minutes, ok = h*60+n, true
		if m[1] == "-" {
			minutes = -minutes
		}
	}
	return time.FixedZone("", minutes*60), ok
}

// time.Parse alone accepts surplus fractional digits, truncating them.
var publicationISO = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2})(?:[T ]([0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]{1,9})?)?) ?([A-Za-z]{1,5}|[+-][0-9:]{2,5})?)?$`)
var publicationRFC = regexp.MustCompile(`^(?:(\pL+)[.,]*[ ,]\s*|(\pL+),)?([0-9]{1,2})[ -]([A-Za-z]+)[.,]?[ -]([0-9]{4}|[0-9]{2})(?:,? +([0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]{1,9})?)?)(?: ?([A-Za-z]{1,5}|[+-][0-9:]{2,5}))?(?: \([A-Za-z]+\))?)?$`)

func publicationMonth(raw string) string {
	for m := time.January; m <= time.December; m++ {
		name := m.String()
		if strings.EqualFold(raw, name) || strings.EqualFold(raw, name[:3]) {
			return name[:3]
		}
	}
	if strings.EqualFold(raw, "Sept") {
		return "Sep"
	}
	return ""
}

func ParsePubDate(s string) time.Time {
	t, _ := parsePublication(s)
	return t
}

// parsePublication reads the instant a publisher declared. An episode name
// keeps its date for good, so a date that leaves details open is read rather
// than dropped: the weekday is ignored, a missing or unknown zone counts as
// UTC and a missing time as midnight. The second result is false when such a
// detail was assumed or nothing could be read; the declaration itself is then
// worth keeping.
func parsePublication(s string) (time.Time, bool) {
	s = strings.Join(strings.Fields(s), " ")
	var weekday, day, clock, zone string
	if m := publicationISO.FindStringSubmatch(s); m != nil {
		day, clock, zone = m[1], m[2], m[3]
	} else if m := publicationRFC.FindStringSubmatch(s); m != nil {
		weekday, clock, zone = m[1]+m[2], m[6], m[7]
		year := m[5]
		// RFC 5322 obsolete two-digit years use 1950–2049, not Go's pivot.
		if len(year) == 2 && year >= "50" {
			year = "19" + year
		} else if len(year) == 2 {
			year = "20" + year
		}
		t, e := time.Parse("2 Jan 2006", m[3]+" "+publicationMonth(m[4])+" "+year)
		if e != nil {
			return time.Time{}, false
		}
		day = t.Format(time.DateOnly)
	} else {
		return time.Time{}, false
	}
	exact := clock != ""
	if clock == "" {
		clock = "00:00"
	}
	if strings.Count(clock, ":") == 1 {
		clock += ":00"
	}
	location, known := publicationZone(zone)
	t, e := time.ParseInLocation("2006-01-02 15:04:05", day+" "+clock, location)
	if e != nil {
		return time.Time{}, false
	}
	if weekday != "" {
		name := t.Weekday().String()
		exact = exact && (strings.EqualFold(weekday, name) || strings.EqualFold(weekday, name[:3]))
	}
	t = t.UTC()
	if t.Year() < 0 || t.Year() > 9999 {
		return time.Time{}, false
	}
	return t, exact && known
}

// RSS enclosure lengths are advisory. Preserve the raw declaration in the
// accepted item and distinguish malformed evidence from an absent or valid
// zero declaration, so a malformed refresh cannot erase a positive witness.
func advisoryEnclosureLength(raw string) (int64, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func observe(item RSSItem) (EpisodeEntry, error) {
	length, _, e := itemAdvisoryLength(item)
	if e != nil {
		return EpisodeEntry{}, e
	}
	guid, kind := item.GUID, "guid"
	if guid == "" {
		guid, kind = item.Enclosure.URL, "locator"
	}
	ep := EpisodeEntry{GUID: guid, IdentityKind: kind, Title: item.Title, PubDate: ParsePubDate(item.PubDate), EnclosureURL: item.Enclosure.URL, EnclosureLength: length, EnclosureType: item.Enclosure.Type, Description: item.Description}
	if kind == "guid" && item.StandardEnclosuresJSON != "" {
		var ds []RSSEnclosure
		if json.Unmarshal([]byte(item.StandardEnclosuresJSON), &ds) != nil {
			return EpisodeEntry{}, errXMLBounds
		}
		for _, d := range ds {
			if validNewLocator(d.URL) && !slices.Contains(ep.editions, d.URL) {
				ep.editions = append(ep.editions, d.URL)
			}
		}
	}
	return ep, nil
}

// Historical fallback GUIDs are indistinguishable from real URL-shaped GUIDs.
// Never assert their provenance just because a new observation resembles them.
func identityKey(e EpisodeEntry) string {
	kind := e.IdentityKind
	if kind == "" {
		if e.GUID == e.EnclosureURL || strings.Contains(e.GUID, "://") {
			kind = "legacy"
		} else {
			kind = "guid"
		}
	}
	return kind + "\x00" + e.GUID
}
