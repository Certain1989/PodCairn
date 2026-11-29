package podstash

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

// ExportOPML generates an OPML document from a list of podcasts.
func ExportOPML(podcasts []PodcastMeta) ([]byte, error) {
	if len(podcasts) > maxOPMLFeeds {
		return nil, errXMLBounds
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	w := &limitWriter{w: &buf, remaining: maxOPMLSize - int64(buf.Len())}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	start := xml.StartElement{Name: xml.Name{Local: "opml"}}
	body := xml.StartElement{Name: xml.Name{Local: "body"}}
	if enc.EncodeToken(start) != nil || enc.EncodeElement(OPMLHead{Title: "podstash subscriptions"}, xml.StartElement{Name: xml.Name{Local: "head"}}) != nil || enc.EncodeToken(body) != nil {
		return nil, errXMLBounds
	}
	for _, p := range podcasts {
		if len(p.Title) > maxXMLField || len(p.FeedURL) > maxLocatorBytes {
			return nil, errXMLBounds
		}
		o := OPMLOutline{Text: p.Title, Type: "rss", XMLURL: p.FeedURL}
		if enc.EncodeElement(o, xml.StartElement{Name: xml.Name{Local: "outline"}}) != nil {
			return nil, errXMLBounds
		}
	}
	if enc.EncodeToken(body.End()) != nil || enc.EncodeToken(start.End()) != nil || enc.Close() != nil {
		return nil, errXMLBounds
	}
	return buf.Bytes(), nil
}
