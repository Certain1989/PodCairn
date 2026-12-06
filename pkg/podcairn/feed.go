package podcairn

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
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

// ErrFeedNotModified reports that the server answered 304 Not Modified, so the
// feed is byte-identical to the one behind the validators we sent.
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
}

const contentNS = "http://purl.org/rss/1.0/modules/content/"

const itunesNS = "http://www.itunes.com/dtds/podcast-1.0.dtd"

type RSSChannel struct {
	relocation        relocationHint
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
	FallbackEnclosuresJSON   string             `xml:"-" json:",omitempty"`
	GUID                     string             `xml:"guid"`
	RawBlankGUID             string             `xml:"-" json:",omitempty"`
	PubDate                  string             `xml:"pubDate"`
	ITunesDuration           string             `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
	ITunesImage              RSSITunesImage     `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`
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
	var seen bool
	identityFields := make(map[string]publisherElement, 3)
	var metadata []publisherElement
	var roles feedRoles
	var mediaArt mediaRSSArtwork
	var companions []companionDeclaration
	companionSeen := make(map[companionDeclaration]int)
	omitted := make(map[string]bool)
	var omittedList []string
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
				if !seen {
					item.Enclosure, seen = v, true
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
				preserve := name != t.Name
				for _, part := range el.Parts {
					src := part.Element
					if src == nil || canonicalFeedName(src.Name) != (xml.Name{Space: podcastNamespace, Local: "source"}) {
						continue
					}
					preserve = preserve || canonicalFeedName(src.Name) != src.Name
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
						preserve = true
					}
					if len(alternates) >= 64 || len(loc) > maxLocatorBytes || len(typ) > 128 || len(length) > 32 {
						item.AlternateOverflow = true
						continue
					}
					alternates = append(alternates, RSSEnclosure{URL: loc, Type: typ, Length: length})
				}
				if preserve {
					metadata = append(metadata, el)
				}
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
				if len(v.Chapters) > 10000 || len(b) > maxAcceptedItem/4 {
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
				continue
			case t.Name.Space == "" && t.Name.Local == "pubDate":
				if e := decodeIdentityField(d, t, &item.PubDate, identityFields); e != nil {
					return e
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
			var e error
			item.MediaImage = mediaArt.value()
			item.PublisherMetadata, e = publisherMetadataJSON(roles.metadata(metadata))
			if e != nil {
				return e
			}
			if len(standard) > 1 {
				item.Enclosure, _, e = equivalentStandardEnclosures(standard)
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
			if !seen && mediaAudio.seen {
				if e := mediaAudio.selectFallback(item, alternates); e != nil {
					return e
				}
			} else if !seen && !item.AlternateOverflow {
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

// ParseFeed parses RSS XML bytes into an RSSFeed.
func ParseFeed(data []byte) (*RSSFeed, error) {
	return parseFeedEncoded(data, nil)
}

func parseFeedEncoded(data []byte, header http.Header) (*RSSFeed, error) {
	return parseFeedScoped(data, header, "")
}

func parseFeedScoped(data []byte, header http.Header, effective string) (*RSSFeed, error) {
	charset, headerXML, err := feedHTTPCharset(header)
	if err != nil {
		return nil, err
	}
	data, evidence, err := normalizeFeedXML(data, charset, headerXML)
	if err != nil {
		return nil, err
	}
	refs := &feedReferenceEvidence{documentBase: documentFeedBase(effective)}
	if err := validateXMLWithReferences(data, "rss", "item", maxFeedItems, refs); err != nil {
		return nil, err
	}
	feed := RSSFeed{documentURL: effective}
	if err := xml.NewDecoder(bytes.NewReader(data)).Decode(&feed); err != nil {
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

// FetchFeed downloads and parses an RSS feed from the given URL.
func FetchFeed(client HTTPClient, url string) (*RSSFeed, error) {
	feed, _, err := FetchFeedConditional(client, url, FeedValidators{})
	return feed, err
}

// FetchFeedConditional downloads and parses a feed, sending any validators the
// server previously gave us. A server that recognises them answers 304 with an
// empty body, which skips the download and the XML parse entirely; that is
// returned as ErrFeedNotModified.
//
// The returned validators are the ones to send next time. A 304 response need
// not repeat them, so the ones passed in are echoed back when it does not.
func FetchFeedConditional(client HTTPClient, url string, prev FeedValidators) (*RSSFeed, FeedValidators, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, FeedValidators{}, errOutboundPolicy
	}
	// Keep the original coding declarations visible to the shared reader.
	req.Header.Set("Accept-Encoding", "gzip, identity")
	if prev.ETag != "" {
		req.Header.Set("If-None-Match", prev.ETag)
	}
	if prev.LastModified != "" {
		req.Header.Set("If-Modified-Since", prev.LastModified)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, FeedValidators{}, safeFetchFailure(err)
	}
	defer resp.Body.Close()

	next := FeedValidators{
		ETag:         boundedValidator(resp.Header.Get("ETag")),
		LastModified: usableLastModified(resp.Header.Get("Last-Modified"), url),
	}

	if resp.StatusCode == http.StatusNotModified {
		if _, checked := client.(*checkedClient); checked || (prev.ETag == "" && prev.LastModified == "") {
			return nil, FeedValidators{}, errors.New("unexpected not-modified response")
		}
		// 304 bodies are empty and the response may omit the validators, so
		// keep the ones that produced the hit.
		if next.ETag == "" {
			next.ETag = prev.ETag
		}
		if next.LastModified == "" {
			next.LastModified = prev.LastModified
		}
		return nil, next, ErrFeedNotModified
	}

	if resp.StatusCode != http.StatusOK {
		return nil, FeedValidators{}, fmt.Errorf("fetch feed: status %d", resp.StatusCode)
	}

	data, err := readFeedBody(resp)
	if err != nil {
		return nil, FeedValidators{}, err
	}
	effective := url
	if resp.Request != nil && resp.Request.URL != nil {
		effective = resp.Request.URL.String()
	}
	feed, err := parseFeedScoped(data, resp.Header, effective)
	if err != nil {
		return nil, FeedValidators{}, fmt.Errorf("parse feed: %w", err)
	}
	return feed, next, nil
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

// RFC 822/5322 named zones have defined numeric offsets. Other abbreviations
// (including ambiguous obsolete military zones) cannot establish an instant.
// Never let time.Parse fabricate a zero-offset location or use the host zone.
func publicationZone(zone string) string {
	switch strings.ToUpper(zone) {
	case "UT", "UTC", "GMT", "Z":
		return "+0000"
	case "EST":
		return "-0500"
	case "EDT":
		return "-0400"
	case "CST":
		return "-0600"
	case "CDT":
		return "-0500"
	case "MST":
		return "-0700"
	case "MDT":
		return "-0600"
	case "PST":
		return "-0800"
	case "PDT":
		return "-0700"
	}
	if len(zone) == 6 && zone[3] == ':' {
		zone = zone[:3] + zone[4:]
	}
	if len(zone) != 5 || zone[0] != '+' && zone[0] != '-' {
		return ""
	}
	for _, c := range zone[1:] {
		if c < '0' || c > '9' {
			return ""
		}
	}
	if zone[1:3] > "23" || zone[3:5] > "59" {
		return ""
	}
	return zone
}

// Keep the admitted forms explicit. time.Parse alone accepts surplus fractional
// digits (truncating them) and does not check the declared weekday.
var publicationISO = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2})[T ]([0-9]{2}:[0-9]{2}:[0-9]{2}(?:[.,][0-9]{1,9})?)(Z|[+-][0-9]{2}:?[0-9]{2})?$`)
var publicationClock = regexp.MustCompile(`^[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]{1,9})?)?$`)
var publicationDay = regexp.MustCompile(`^[0-9]{1,2}$`)
var publicationYear = regexp.MustCompile(`^(?:[0-9]{2}|[0-9]{4})$`)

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

func publicationWeekday(raw string, t time.Time) bool {
	name := t.Weekday().String()
	return strings.EqualFold(raw, name+",") || strings.EqualFold(raw, name[:3]+",")
}

// ParsePubDate preserves an unambiguous publisher instant. Keep the existing
// explicit UTC convention only for the legacy space-separated ISO-like
// layout; other missing or unknown zones remain undated.
func ParsePubDate(s string) time.Time {
	s = strings.TrimSpace(s)
	if m := publicationISO.FindStringSubmatch(s); m != nil {
		zone := m[3]
		if zone == "" {
			if s[10] != ' ' {
				return time.Time{}
			}
			zone = "Z"
		}
		if zone != "Z" {
			zone = publicationZone(zone)
			if zone == "" {
				return time.Time{}
			}
			zone = zone[:3] + ":" + zone[3:]
		}
		if t, err := time.Parse(time.RFC3339, m[1]+"T"+m[2]+zone); err == nil && t.UTC().Year() >= 0 && t.UTC().Year() <= 9999 {
			return t.UTC()
		}
		return time.Time{}
	}
	// The previously accepted explicit UTC comment is redundant, not a zone
	// authority. RFC-style dates may omit the weekday or seconds.
	if strings.HasSuffix(s, " +0000 (UTC)") {
		s = strings.TrimSuffix(s, " (UTC)")
	}
	parts := strings.Fields(s)
	weekday := ""
	if len(parts) == 6 {
		weekday, parts = parts[0], parts[1:]
	}
	if len(parts) != 5 || !publicationDay.MatchString(parts[0]) || !publicationYear.MatchString(parts[2]) || !publicationClock.MatchString(parts[3]) {
		return time.Time{}
	}
	parts[1] = publicationMonth(parts[1])
	parts[4] = publicationZone(parts[4])
	if parts[1] == "" || parts[4] == "" {
		return time.Time{}
	}
	// RFC 5322 obsolete two-digit years use 1950–2049, not Go's pivot.
	if len(parts[2]) == 2 {
		if parts[2] >= "50" {
			parts[2] = "19" + parts[2]
		} else {
			parts[2] = "20" + parts[2]
		}
	}
	for _, layout := range []string{"2 Jan 2006 15:04:05 -0700", "2 Jan 2006 15:04 -0700"} {
		if t, err := time.Parse(layout, strings.Join(parts, " ")); err == nil && t.UTC().Year() >= 0 && t.UTC().Year() <= 9999 {
			if weekday != "" && !publicationWeekday(weekday, t) {
				return time.Time{}
			}
			return t.UTC()
		}
	}
	return time.Time{}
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
	return EpisodeEntry{GUID: guid, IdentityKind: kind, Title: item.Title, PubDate: ParsePubDate(item.PubDate), EnclosureURL: item.Enclosure.URL, EnclosureLength: length, EnclosureType: item.Enclosure.Type, Description: item.Description}, nil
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
