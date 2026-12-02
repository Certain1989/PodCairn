package podcairn

import (
	"compress/gzip"
	"context"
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

// xmlDeclRe matches XML declarations with version > 1.0.
// Go's encoding/xml only supports version="1.0".
var xmlDeclRe = regexp.MustCompile(`<\?xml\s+version="1\.[1-9]"`)

// sanitizeXML rewrites XML 1.1+ declarations to 1.0 so encoding/xml can parse them.
func sanitizeXML(data []byte) []byte {
	return xmlDeclRe.ReplaceAll(data, []byte(`<?xml version="1.0"`))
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
	XMLName xml.Name   `xml:"rss"`
	Channel RSSChannel `xml:"channel"`
}

const contentNS = "http://purl.org/rss/1.0/modules/content/"

const itunesNS = "http://www.itunes.com/dtds/podcast-1.0.dtd"

type RSSChannel struct {
	PublisherMetadata string    `xml:"-" json:",omitempty"`
	Title             string    `xml:"title"`
	Link              string    `xml:"link"`
	Description       string    `xml:"description"`
	ContentEncoded    string    `xml:"-" json:",omitempty"`
	ITunesSummary     string    `xml:"-" json:",omitempty"`
	Language          string    `xml:"language"`
	LastBuildDate     string    `xml:"lastBuildDate"`
	Image             RSSImage  `xml:"-"`
	ITunesAuthor      string    `xml:"-"`
	ITunesImage       string    `xml:"-"`
	Items             []RSSItem `xml:"-"`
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
	var metadata []publisherElement
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch {
			case t.Name.Space == itunesNS && t.Name.Local == "image":
				for _, a := range t.Attr {
					if a.Name.Local == "href" {
						ch.ITunesImage = a.Value
					}
				}
				if err := d.Skip(); err != nil {
					return err
				}
			case t.Name.Space == itunesNS && t.Name.Local == "author":
				var s string
				if err := d.DecodeElement(&s, &t); err != nil {
					return err
				}
				ch.ITunesAuthor = s
				metadata = append(metadata, publisherElement{Name: t.Name, Parts: []publisherPart{{Text: s}}})
			case t.Name.Local == "image" && t.Name.Space == "":
				// The URL is the acquisition declaration; the entire
				// standard image element is also private publisher evidence.
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				metadata = append(metadata, el)
				for _, part := range el.Parts {
					if part.Element != nil && part.Element.Name == (xml.Name{Local: "url"}) {
						// Attributes are retained in the private element, but do
						// not change the standard acquisition URL text.
						url := *part.Element
						url.Attr = nil
						if value, ok := publisherLiteral(url); ok {
							ch.Image.URL = value
						}
					}
				}
			case t.Name.Space == "" && t.Name.Local == "item":
				var item RSSItem
				if err := d.DecodeElement(&item, &t); err != nil {
					return err
				}
				ch.Items = append(ch.Items, item)
			case t.Name.Space == "" && t.Name.Local == "title":
				if err := d.DecodeElement(&ch.Title, &t); err != nil {
					return err
				}
			case t.Name.Local == "link" && t.Name.Space == "":
				if err := d.DecodeElement(&ch.Link, &t); err != nil {
					return err
				}
				metadata = append(metadata, publisherElement{Name: t.Name, Parts: []publisherPart{{Text: ch.Link}}})
			case t.Name.Space == contentNS && t.Name.Local == "encoded":
				if err := decodePublisherNote(d, &t, &ch.ContentEncoded); err != nil {
					return err
				}
			case t.Name.Space == itunesNS && t.Name.Local == "summary":
				if err := decodePublisherNote(d, &t, &ch.ITunesSummary); err != nil {
					return err
				}
			case t.Name.Space == "" && t.Name.Local == "description":
				if err := decodePublisherNote(d, &t, &ch.Description); err != nil {
					return err
				}
			case t.Name.Space == "" && t.Name.Local == "language":
				if err := d.DecodeElement(&ch.Language, &t); err != nil {
					return err
				}
				metadata = append(metadata, publisherElement{Name: t.Name, Parts: []publisherPart{{Text: ch.Language}}})
			case t.Name.Space == "" && t.Name.Local == "lastBuildDate":
				if err := d.DecodeElement(&ch.LastBuildDate, &t); err != nil {
					return err
				}
			default:
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				metadata = append(metadata, el)
			}
		case xml.EndElement:
			var e error
			ch.PublisherMetadata, e = publisherMetadataJSON(metadata)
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
	PublisherMetadata        string         `xml:"-" json:",omitempty"`
	AlternateJSON            string         `xml:"-" json:",omitempty"`
	AlternateOverflow        bool           `xml:"-" json:",omitempty"`
	CompanionOverflow        bool           `xml:"-" json:",omitempty"`
	CompanionOverflowUnknown bool           `xml:"-" json:",omitempty"`
	CompanionOmitted         string         `xml:"-" json:",omitempty"`
	CompanionJSON            string         `xml:"-" json:",omitempty"`
	Title                    string         `xml:"title"`
	Description              string         `xml:"description"`
	ContentEncoded           string         `xml:"-" json:",omitempty"`
	ITunesSummary            string         `xml:"-" json:",omitempty"`
	Enclosure                RSSEnclosure   `xml:"enclosure"`
	GUID                     string         `xml:"guid"`
	PubDate                  string         `xml:"pubDate"`
	ITunesDuration           string         `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
	ITunesImage              RSSITunesImage `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`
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

func (item *RSSItem) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var seen bool
	var metadata []publisherElement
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
	var alternates []RSSEnclosure
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var dst any
			switch {
			case t.Name.Space == "" && t.Name.Local == "enclosure":
				var v RSSEnclosure
				if err := d.DecodeElement(&v, &t); err != nil {
					return err
				}
				if seen && item.Enclosure != v {
					return errAmbiguousEnclosure
				}
				item.Enclosure, seen = v, true
				continue
			case t.Name.Space == podcastNamespace && t.Name.Local == "alternateEnclosure":
				// A unique audio alternative is usable when no standard
				// enclosure was declared. Retain every bounded source
				// privately; never fetch multiple editions speculatively.
				var v struct {
					Type    string `xml:"type,attr"`
					Length  string `xml:"length,attr"`
					Sources []struct {
						URI  string `xml:"uri,attr"`
						Name xml.Name
					} `xml:"https://podcastindex.org/namespace/1.0 source"`
				}
				if err := d.DecodeElement(&v, &t); err != nil {
					return err
				}
				for _, src := range v.Sources {
					if len(alternates) >= 64 || len(src.URI) > maxLocatorBytes || len(v.Type) > 128 || len(v.Length) > 32 {
						item.AlternateOverflow = true
						continue
					}
					alternates = append(alternates, RSSEnclosure{URL: src.URI, Type: v.Type, Length: v.Length})
				}
				continue
			case t.Name.Space == simpleChaptersNamespace && t.Name.Local == "chapters":
				var v simpleChapterSource
				if err := d.DecodeElement(&v, &t); err != nil {
					return err
				}
				b, err := json.Marshal(v)
				if err != nil {
					return err
				}
				if len(v.Chapters) > 10000 || len(b) > maxAcceptedItemV4/4 {
					item.CompanionOverflow = true
					item.CompanionOverflowUnknown = true
				} else {
					addCompanion(companionDeclaration{Kind: "chapters", MIME: simpleChaptersMIME, Inline: string(b)})
				}
				continue
			case t.Name.Space == podcastNamespace && (t.Name.Local == "chapters" || t.Name.Local == "transcript"):
				var v companionDeclaration
				v.Kind = t.Name.Local
				preserve, relationSeen := false, false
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
				if preserve {
					metadata = append(metadata, el)
				}
				continue
			case t.Name.Space == itunesNS && t.Name.Local == "duration":
				dst = &item.ITunesDuration
			case t.Name.Space == itunesNS && t.Name.Local == "image":
				dst = &item.ITunesImage
			case t.Name.Space == "" && t.Name.Local == "title":
				dst = &item.Title
			case t.Name.Space == contentNS && t.Name.Local == "encoded":
				if e := decodePublisherNote(d, &t, &item.ContentEncoded); e != nil {
					return e
				}
				continue
			case t.Name.Space == itunesNS && t.Name.Local == "summary":
				if e := decodePublisherNote(d, &t, &item.ITunesSummary); e != nil {
					return e
				}
				continue
			case t.Name.Space == "" && t.Name.Local == "description":
				if e := decodePublisherNote(d, &t, &item.Description); e != nil {
					return e
				}
				continue
			case t.Name.Space == "" && t.Name.Local == "guid":
				dst = &item.GUID
			case t.Name.Space == "" && t.Name.Local == "pubDate":
				dst = &item.PubDate
			default:
				el, e := readPublisherElement(d, t, 1)
				if e != nil {
					return e
				}
				metadata = append(metadata, el)
				continue
			}
			if err := d.DecodeElement(dst, &t); err != nil {
				return err
			}
			if t.Name.Space == itunesNS && t.Name.Local == "duration" {
				metadata = append(metadata, publisherElement{Name: t.Name, Parts: []publisherPart{{Text: item.ITunesDuration}}})
			}
		case xml.EndElement:
			var e error
			item.PublisherMetadata, e = publisherMetadataJSON(metadata)
			if e != nil {
				return e
			}
			if len(alternates) > 0 {
				b, e := json.Marshal(alternates)
				if e != nil {
					return e
				}
				item.AlternateJSON = string(b)
			}
			if !seen && !item.AlternateOverflow {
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
	if len(data) > maxFeedSize {
		return nil, errBodyLimit
	}
	data = sanitizeXML(data)
	if err := validateXML(data, "rss", "item", maxFeedItems); err != nil {
		return nil, err
	}
	var feed RSSFeed
	if err := xml.Unmarshal(data, &feed); err != nil {
		if errors.Is(err, errAmbiguousEnclosure) {
			return nil, errAmbiguousEnclosure
		}
		return nil, errXMLBounds
	}
	if len(feed.Channel.ImageURL()) > maxLocatorBytes || len(feed.Channel.Link) > maxLocatorBytes {
		return nil, errXMLBounds
	}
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
	if prev.ETag != "" {
		req.Header.Set("If-None-Match", prev.ETag)
	}
	if prev.LastModified != "" {
		req.Header.Set("If-Modified-Since", prev.LastModified)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, FeedValidators{}, errOutboundFetch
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

	var body = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" && !resp.Uncompressed {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, FeedValidators{}, errBodyRead
		}
		defer gz.Close()
		body = gz
	} else if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" && !resp.Uncompressed {
		return nil, FeedValidators{}, errBodyRead
	}
	data, err := readBounded(body, maxFeedSize)
	if err != nil {
		return nil, FeedValidators{}, err
	}
	if err := resp.Body.Close(); err != nil {
		return nil, FeedValidators{}, errBodyRead
	}
	feed, err := ParseFeed(data)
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
	return ""
}

// ParsePubDate tries multiple date formats used in RSS feeds.
func ParsePubDate(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}

	formats := []string{
		time.RFC1123Z,                           // Mon, 02 Jan 2006 15:04:05 -0700
		time.RFC1123,                            // Mon, 02 Jan 2006 15:04:05 MST
		"Mon, 2 Jan 2006 15:04:05 -0700",        // single-digit day
		"Mon, 2 Jan 2006 15:04:05 MST",          // single-digit day, named tz
		time.RFC3339,                            // 2006-01-02T15:04:05Z07:00
		"2006-01-02T15:04:05Z",                  // RFC3339 without offset
		"2006-01-02 15:04:05",                   // common alternative
		"Mon, 02 Jan 2006 15:04:05 +0000 (UTC)", // some feeds append timezone name
	}

	for _, f := range formats {
		t, err := time.Parse(f, s)
		if err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// GenerateFeed builds an RSS feed document for the locally-downloaded episodes
// of a podcast. Only episodes with a downloaded file are included. The
// enclosure URLs are constructed using baseURL so that podcast clients can
// fetch the audio directly from this server.
//
// Episodes are sorted newest-first, matching standard podcast feed conventions.
func GenerateFeed(meta *PodcastMeta, episodes []EpisodeEntry, baseURL string) ([]byte, error) {
	// Collect only downloaded episodes, sorted newest-first.
	downloaded := make([]EpisodeEntry, 0, len(episodes))
	for _, ep := range episodes {
		if ep.Filename != "" {
			downloaded = append(downloaded, ep)
		}
	}
	slices.SortFunc(downloaded, func(a, b EpisodeEntry) int {
		return b.PubDate.Compare(a.PubDate)
	})

	items := make([]rssOutputItem, 0, len(downloaded))
	for _, ep := range downloaded {
		enclosureURL := baseURL + "/podcasts/" + meta.Slug + "/episodes/" + ep.Filename
		pubDate := ""
		if !ep.PubDate.IsZero() {
			pubDate = ep.PubDate.Format(time.RFC1123Z)
		}
		items = append(items, rssOutputItem{
			Title:       ep.Title,
			Description: ep.Description,
			GUID:        ep.GUID,
			PubDate:     pubDate,
			Enclosure: RSSEnclosure{
				URL:    enclosureURL,
				Length: strconv.FormatInt(ep.FileSize, 10),
				Type:   ep.EnclosureType,
			},
		})
	}

	coverURL := baseURL + "/podcasts/" + meta.Slug + "/cover.jpg"
	feed := &rssOutput{
		Version:  "2.0",
		ITunesNS: itunesNS,
		Channel: rssOutputChannel{
			Title:       meta.Title,
			Description: meta.Description,
			Image: &rssOutputImage{
				URL:   coverURL,
				Title: meta.Title,
				Link:  baseURL,
			},
			ITunesImage: &rssOutputITunesImage{Href: coverURL},
			Items:       items,
		},
	}

	out, err := xml.MarshalIndent(feed, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("generate feed: %w", err)
	}
	return append([]byte(xml.Header), out...), nil
}

// rssOutput, rssOutputChannel, and rssOutputItem are minimal RSS 2.0 structures
// used only for marshalling (output). The existing RSSFeed/RSSChannel/RSSItem
// types carry iTunes-namespace fields with xml tags that would emit empty
// elements when marshalled with zero values, so we use separate output types.
type rssOutput struct {
	XMLName  xml.Name         `xml:"rss"`
	Version  string           `xml:"version,attr"`
	ITunesNS string           `xml:"xmlns:itunes,attr"`
	Channel  rssOutputChannel `xml:"channel"`
}

// rssOutputImage is the standard RSS 2.0 <image> element.
type rssOutputImage struct {
	URL   string `xml:"url"`
	Title string `xml:"title"`
	Link  string `xml:"link,omitempty"`
}

// rssOutputITunesImage is the iTunes <itunes:image> element.
type rssOutputITunesImage struct {
	XMLName xml.Name `xml:"itunes:image"`
	Href    string   `xml:"href,attr"`
}

type rssOutputChannel struct {
	Title       string          `xml:"title"`
	Description string          `xml:"description,omitempty"`
	Image       *rssOutputImage `xml:"image,omitempty"`
	ITunesImage *rssOutputITunesImage
	Items       []rssOutputItem `xml:"item"`
}

type rssOutputItem struct {
	Title       string       `xml:"title"`
	Description string       `xml:"description,omitempty"`
	GUID        string       `xml:"guid"`
	PubDate     string       `xml:"pubDate,omitempty"`
	Enclosure   RSSEnclosure `xml:"enclosure"`
}

// RefreshPodcast and ForceRefreshPodcast both use a full feed in legacy mode.
// The existing JSON format cannot establish a durable effective-resource
// validator scope. An unconditional request is safer than a stale 304.
func RefreshPodcast(client HTTPClient, dataDir, slug string) (int, error) {
	return refreshPodcast(context.Background(), client, dataDir, slug)
}
func ForceRefreshPodcast(client HTTPClient, dataDir, slug string) (int, error) {
	return RefreshPodcast(client, dataDir, slug)
}

func refreshPodcast(ctx context.Context, client HTTPClient, dataDir, slug string) (int, error) {
	dir := PodcastDir(dataDir, slug)
	unlock := lockPodcast(slug)
	snapshot, err := LoadMeta(dir)
	if err == nil {
		_, err = LoadIndex(dir)
	}
	unlock()
	if err != nil {
		return 0, errLegacyState
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if snapshot.Paused {
		return 0, errMediaHeld
	}
	feed, err := FetchFeed(client, snapshot.FeedURL)
	if err != nil {
		return 0, err
	}
	defer lockPodcast(slug)()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	meta, err := LoadMeta(dir)
	if err != nil {
		return 0, errLegacyState
	}
	if meta.Paused || meta.Generation != snapshot.Generation || meta.SourceGeneration != snapshot.SourceGeneration || meta.FeedURL != snapshot.FeedURL {
		return 0, errMediaHeld
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		return 0, errLegacyState
	}
	beforeMeta := *meta
	beforeIndex := *idx
	beforeIndex.Episodes = slices.Clone(idx.Episodes)
	added, err := mergeLegacyFeed(meta, idx, feed)
	if err != nil {
		return 0, err
	}
	// Persist the sticky privacy guard with observations, before metadata.
	// Even a pre-marker failure saving meta must not expose new labels with
	// incomplete private locator context. Validators remain unused.
	if !reflect.DeepEqual(beforeIndex, *idx) {
		if err := SaveIndex(dir, idx); err != nil {
			return 0, errLegacyState
		}
	}
	if !reflect.DeepEqual(beforeMeta, *meta) {
		if err := SaveMeta(dir, meta); err != nil {
			return 0, errLegacyState
		}
	}
	return added, nil
}

func sameObservation(a, b EpisodeEntry) bool {
	return a.GUID == b.GUID && a.IdentityKind == b.IdentityKind && a.EnclosureURL == b.EnclosureURL && a.Title == b.Title && a.PubDate.Equal(b.PubDate) && a.EnclosureLength == b.EnclosureLength && a.EnclosureType == b.EnclosureType && a.Description == b.Description
}

func observe(item RSSItem) (EpisodeEntry, error) {
	length := int64(0)
	if item.Enclosure.Length != "" {
		n, err := strconv.ParseInt(item.Enclosure.Length, 10, 64)
		if err != nil || n < 0 {
			return EpisodeEntry{}, errXMLBounds
		}
		length = n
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

func corroborates(old, observed EpisodeEntry, rotated bool) bool {
	if identityKey(old) != identityKey(observed) {
		return false
	}
	if !old.PubDate.IsZero() && !observed.PubDate.IsZero() && !old.PubDate.Equal(observed.PubDate) {
		return false
	}
	if old.EnclosureLength > 0 && observed.EnclosureLength > 0 && old.EnclosureLength != observed.EnclosureLength {
		return false
	}
	if observed.IdentityKind == "locator" {
		return !rotated && old.EnclosureURL != "" && old.EnclosureURL == observed.EnclosureURL && old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate)
	}
	// Rotated legacy locators lack reliable GUID provenance. Require independent
	// date, title and positive matching length; old unknown lengths stay held.
	if rotated {
		return old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate) && old.EnclosureLength > 0 && old.EnclosureLength == observed.EnclosureLength
	}
	if old.EnclosureURL == observed.EnclosureURL && old.EnclosureURL != "" {
		// A legacy unconfirmed row needs more than an exact URL, whose bytes may
		// be reused. Previously accepted same-generation rows may correct title.
		if old.ConfirmedGeneration != nil {
			return true
		}
		return old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate)
	}
	return old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate)
}

func mergeLegacyFeed(meta *PodcastMeta, idx *EpisodeIndex, feed *RSSFeed) (int, error) {
	// The legacy index and metadata are separate durable writes. If known
	// artwork context is new, replaced or not retained in metadata, preserve
	// a sticky generic-label guard in the same index write as observations.
	// New subscriptions already carry their selected artwork in meta; other
	// known artwork locators are still unrepresented. Never clear this guard.
	for _, artwork := range []string{feed.Channel.ITunesImage, feed.Channel.Image.URL} {
		if artwork != "" && artwork != meta.ImageURL {
			idx.MetadataHistoryUnknown = true
		}
	}
	for _, item := range feed.Channel.Items {
		if item.ITunesImage.Href != "" && item.ITunesImage.Href != meta.ImageURL {
			idx.MetadataHistoryUnknown = true
		}
	}
	// Hold simultaneous differing observations; never let feed order select an
	// identity. Preserve original rows/claims for migration, including conflicts.
	known := make(map[string][]int, len(idx.Episodes))
	for i, e := range idx.Episodes {
		key := identityKey(e)
		if len(known[key]) >= 8 {
			return 0, errLegacyState
		}
		known[key] = append(known[key], i)
	}
	observed := make(map[string][]EpisodeEntry, len(feed.Channel.Items))
	var order []string
	for _, item := range feed.Channel.Items {
		e, err := observe(item)
		if err != nil {
			return 0, err
		}
		if e.GUID == "" {
			continue
		}
		key := identityKey(e)
		if len(observed[key]) == 0 {
			order = append(order, key)
		}
		// Keep bounded conflict evidence; repeated identical observations are benign.
		// An adversarial single GUID cannot induce an unbounded quadratic scan.
		variants := observed[key]
		if !slices.ContainsFunc(variants, func(v EpisodeEntry) bool { return sameObservation(v, e) }) {
			if len(variants) >= 8 {
				return 0, errLegacyState
			}
			observed[key] = append(variants, e)
		}
	}
	filters := CompileSkipPatterns(meta.SkipPatterns)
	skipped := func(e EpisodeEntry) bool {
		return MatchesSkipPattern(filters, e.Title, e.Description) || (meta.DownloadAfter != nil && !e.PubDate.IsZero() && e.PubDate.Before(*meta.DownloadAfter))
	}
	added := 0
	hold := func(pos int, reason string) {
		if idx.Episodes[pos].HeldReason == "" {
			idx.Episodes[pos].HeldReason = reason
		}
	}
	overflow := false
	appendHeld := func(e EpisodeEntry, positions []int, reason string) {
		for _, pos := range positions {
			if sameObservation(idx.Episodes[pos], e) {
				return
			}
		}
		if len(positions) >= 8 {
			overflow = true
			return
		}
		e.HeldReason = reason
		idx.Episodes = append(idx.Episodes, e)
		key := identityKey(e)
		known[key] = append(known[key], len(idx.Episodes)-1)
		added++
	}
	for _, key := range order {
		variants := observed[key]
		e := variants[0]
		positions := known[key]
		generation := meta.SourceGeneration
		uncertain := known["legacy\x00"+e.GUID]
		if len(uncertain) > 0 {
			for _, pos := range uncertain {
				hold(pos, "legacy-guid-provenance-uncertain")
			}
			for _, pos := range positions {
				hold(pos, "legacy-guid-provenance-uncertain")
			}
			for _, v := range variants {
				appendHeld(v, known[key], "legacy-guid-provenance-uncertain")
			}
			continue
		}
		if len(variants) > 1 || len(positions) > 1 {
			for _, pos := range positions {
				hold(pos, "identity-conflict")
			}
			for _, v := range variants {
				appendHeld(v, known[key], "identity-conflict")
			}
			continue
		}
		if len(positions) == 1 {
			old := &idx.Episodes[positions[0]]
			rotated := meta.SourceGeneration != 0 && (old.ConfirmedGeneration == nil || *old.ConfirmedGeneration != meta.SourceGeneration)
			if !corroborates(*old, e, rotated) {
				hold(positions[0], "identity-conflict")
				appendHeld(e, positions, "identity-conflict")
				continue
			}
			// Never change any previously claimed or historically ambiguous media row.
			if old.Filename != "" || !old.DownloadedAt.IsZero() || old.FileSize != 0 {
				if e.EnclosureURL != old.EnclosureURL {
					idx.MetadataHistoryUnknown = true
				}
				continue
			}
			// Holds caused by occupied files or unqualified media must not be reset
			// automatically by a quiet feed. Identity conflicts may only be resolved
			// by explicit future reconciliation, not by a later indistinguishable row.
			if old.HeldReason != "" {
				if e.EnclosureURL != old.EnclosureURL {
					idx.MetadataHistoryUnknown = true
				}
				continue
			}
			if old.EnclosureURL != "" && old.EnclosureURL != e.EnclosureURL {
				old.LocatorHistoryUnknown = true
			}
			old.EnclosureURL = e.EnclosureURL
			old.EnclosureType = e.EnclosureType
			if e.EnclosureLength > 0 {
				old.EnclosureLength = e.EnclosureLength
			}
			old.ConfirmedGeneration = &generation
			// Preserve original title, description and date. Evaluate filters on the
			// currently observed title/description as well as the retained row.
			old.Skipped = skipped(e) || skipped(*old)
			continue
		}
		e.Skipped = skipped(e)
		if e.IdentityKind == "locator" && (e.PubDate.IsZero() || e.Title == "") {
			e.HeldReason = "ambiguous-guidless-observation"
		} else if e.EnclosureURL == "" {
			e.HeldReason = "missing-enclosure"
		} else {
			e.ConfirmedGeneration = &generation
		}
		idx.Episodes = append(idx.Episodes, e)
		added++
	}
	if overflow || len(idx.Episodes) > maxLegacyEpisodes {
		return 0, errLegacyState
	}
	changed := added > 0
	if title := feed.Channel.Title; title != meta.Title && title != "" {
		meta.Title = title
		changed = true
	}
	if a := feed.Channel.Author(); a != "" && a != meta.Author {
		meta.Author = a
		changed = true
	}
	if desc := feed.Channel.Description; desc != "" && desc != meta.Description {
		meta.Description = desc
		changed = true
	}
	if image := feed.Channel.ImageURL(); image != "" && image != meta.ImageURL {
		if meta.ImageURL != "" {
			meta.MetadataHistoryUnknown = true
		}
		meta.ImageURL = image
		changed = true
	}
	if changed {
		meta.LastChangedAt = time.Now().UTC()
	}
	return added, nil
}
