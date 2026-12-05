package podcairn

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/transform"
)

const (
	maxFeedSize  = 10 << 20
	maxOPMLSize  = 2 << 20
	maxXMLDepth  = 64
	maxXMLField  = 64 << 10
	maxFeedItems = 10000
	maxOPMLFeeds = 200
)

var errXMLBounds = errors.New("invalid or excessive XML document")

// Validate the complete document, not a successfully parsed prefix. The
// preflight shares encoding/xml's strict token parser with the typed decode;
// input bytes have already been capped before either parser allocates.
func validateXML(data []byte, root string, countElement string, maxCount int) error {
	return validateXMLWithReferences(data, root, countElement, maxCount, nil)
}

func validateXMLWithReferences(data []byte, root string, countElement string, maxCount int, refs *feedReferenceEvidence) error {
	d := xml.NewDecoder(bytes.NewReader(data))
	if root == "rss" {
		d = boundedXMLDecoder(data)
	}
	var textSizes [maxXMLDepth]int
	var names [maxXMLDepth]xml.Name
	var texts [maxXMLDepth]strings.Builder
	depth, roots, count, channels := 0, 0, 0, 0
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errXMLBounds
		}
		switch v := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots != 1 || v.Name.Local != root {
					return errXMLBounds
				}
			}
			if root == "rss" && v.Name.Local == "channel" && (depth == 1 || v.Name.Space == "") {
				channels++
				if depth != 1 || channels != 1 || v.Name.Space != "" {
					return errXMLBounds
				}
			}
			if depth == maxXMLDepth || len(v.Name.Local)+len(v.Name.Space) > maxXMLField || len(v.Attr) > 64 {
				return errXMLBounds
			}
			textSizes[depth] = 0
			names[depth] = v.Name
			texts[depth].Reset()
			depth++
			if v.Name.Local == countElement {
				count++
				if count > maxCount {
					return errXMLBounds
				}
			}
			attrSize := 0
			for _, a := range v.Attr {
				attrSize += len(a.Name.Local) + len(a.Name.Space) + len(a.Value)
				if attrSize > maxXMLField || ((a.Name.Local == "url" || a.Name.Local == "href" || a.Name.Local == "xmlUrl" || a.Name.Local == "htmlUrl") && len(a.Value) > maxLocatorBytes) {
					return errXMLBounds
				}
			}
			if refs != nil {
				refs.element(v)
			}
		case xml.EndElement:
			depth--
			if depth < 0 {
				return errXMLBounds
			}
			if refs != nil {
				refs.text(names[depth], texts[depth].String())
				texts[depth].Reset()
			}
		case xml.CharData:
			if depth == 0 {
				if strings.TrimSpace(string(v)) != "" {
					return errXMLBounds
				}
			} else {
				textSizes[depth-1] += len(v)
				if textSizes[depth-1] > maxXMLField {
					return errXMLBounds
				}
				if refs != nil {
					texts[depth-1].Write(v)
				}
			}
		case xml.Directive:
			return errXMLBounds // DTDs and entities are not supported.
		case xml.ProcInst:
			if v.Target != "xml" || roots != 0 || len(v.Inst) > maxXMLField {
				return errXMLBounds
			}
		case xml.Comment:
			if len(v) > maxXMLField {
				return errXMLBounds
			}
		}
	}
	if roots != 1 || depth != 0 || root == "rss" && channels != 1 {
		return errXMLBounds
	}
	return nil
}

// Both RSS passes must interpret the same declared character encoding. The
// bounded input can expand at most twofold for this single-byte encoding;
// existing token/field bounds apply to decoded UTF-8 bytes. No external lookup.
func boundedXMLDecoder(data []byte) *xml.Decoder {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		if strings.EqualFold(label, "ISO-8859-1") {
			return transform.NewReader(input, charmap.ISO8859_1.NewDecoder()), nil
		}
		return nil, errXMLBounds
	}
	return d
}
