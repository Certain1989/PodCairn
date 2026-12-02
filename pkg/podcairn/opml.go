package podcairn

import (
	"bytes"
	"encoding/xml"
	"io"
)

// OPML XML structures

type OPML struct {
	XMLName xml.Name `xml:"opml"`
	Head    OPMLHead `xml:"head"`
	Body    OPMLBody `xml:"body"`
}

type OPMLHead struct {
	Title string `xml:"title"`
}

type OPMLBody struct {
	Outlines []OPMLOutline `xml:"outline"`
}

type OPMLOutline struct {
	Text     string        `xml:"text,attr"`
	Type     string        `xml:"type,attr"`
	XMLURL   string        `xml:"xmlUrl,attr"`
	HTMLURL  string        `xml:"htmlUrl,attr"`
	Children []OPMLOutline `xml:"outline"`
}

// ParseOPML reads an OPML document and extracts all RSS feed URLs.
// It handles nested outlines (grouped feeds).
func ParseOPML(r io.Reader) ([]string, error) {
	data, err := readBounded(r, maxOPMLSize)
	if err != nil {
		return nil, err
	}

	data = sanitizeXML(data)
	if err := validateXML(data, "opml", "outline", 2*maxOPMLFeeds); err != nil {
		return nil, err
	}
	var opml OPML
	if err := xml.Unmarshal(data, &opml); err != nil {
		return nil, errXMLBounds
	}

	var urls []string
	collectURLs(opml.Body.Outlines, &urls)
	if len(urls) > maxOPMLFeeds {
		return nil, errXMLBounds
	}
	return urls, nil
}

func collectURLs(outlines []OPMLOutline, urls *[]string) {
	for _, o := range outlines {
		if o.XMLURL != "" {
			*urls = append(*urls, o.XMLURL)
		}
		if len(o.Children) > 0 {
			collectURLs(o.Children, urls)
		}
	}
}

// The native export uses the same XML representation but stages its complete
// response on private storage rather than treating an import request limit as
// a limit on the subscription registry.
func writeOPML(w io.Writer, each func(func(PodcastMeta) error) error) error {
	if _, e := io.WriteString(w, xml.Header); e != nil {
		return e
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	start := xml.StartElement{Name: xml.Name{Local: "opml"}}
	body := xml.StartElement{Name: xml.Name{Local: "body"}}
	if e := enc.EncodeToken(start); e != nil {
		return e
	}
	if e := enc.EncodeElement(OPMLHead{Title: "PodCairn subscriptions"}, xml.StartElement{Name: xml.Name{Local: "head"}}); e != nil {
		return e
	}
	if e := enc.EncodeToken(body); e != nil {
		return e
	}
	if e := each(func(p PodcastMeta) error {
		if len(p.Title) > maxXMLField || len(p.FeedURL) > maxLocatorBytes {
			return errXMLBounds
		}
		return enc.EncodeElement(OPMLOutline{Text: p.Title, Type: "rss", XMLURL: p.FeedURL}, xml.StartElement{Name: xml.Name{Local: "outline"}})
	}); e != nil {
		return e
	}
	if e := enc.EncodeToken(body.End()); e != nil {
		return e
	}
	if e := enc.EncodeToken(start.End()); e != nil {
		return e
	}
	return enc.Close()
}

// ExportOPML retains the bounded in-memory helper for legacy callers.
func ExportOPML(podcasts []PodcastMeta) ([]byte, error) {
	if len(podcasts) > maxOPMLFeeds {
		return nil, errXMLBounds
	}
	var buf bytes.Buffer
	w := &limitWriter{w: &buf, remaining: maxOPMLSize}
	e := writeOPML(w, func(add func(PodcastMeta) error) error {
		for _, p := range podcasts {
			if e := add(p); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		return nil, errXMLBounds
	}
	return buf.Bytes(), nil
}
