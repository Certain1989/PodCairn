package podcairn

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
)

const (
	maxFeedSize  = 10 << 20
	maxOPMLSize  = 2 << 20
	maxXMLDepth  = 64
	maxXMLTokens = 1 << 20
	maxXMLField  = 64 << 10
	// Names, and in OPML also attributes and other markup. The text and the
	// attributes of a feed are bounded by the document as a whole: one large
	// show note or link must never cost the archive the entire feed.
	maxXMLAttributes = 1024
	maxFeedItems     = 10000
	// These are supported per-snapshot representation ceilings, independent
	// of a deployment lowering the admission policy. Never bound total history.
	maxSupportedFeedBytes = 128 << 20
	maxSupportedFeedItems = 200000
	maxAcceptedFeedBytes  = 4 * maxSupportedFeedBytes
	maxOPMLFeeds          = 200
)

var errXMLBounds = errors.New("invalid or excessive XML document")

// Validate the complete document, not a successfully parsed prefix. The
// preflight shares encoding/xml's strict token parser with the typed decode;
// input bytes have already been capped before either parser allocates.
func validateXML(data []byte, root string, countElement string, maxCount int) error {
	return validateXMLWithReferences(data, root, countElement, maxCount, maxXMLTokens, nil)
}

func validateXMLWithReferences(data []byte, root string, countElement string, maxCount, tokenLimit int, refs *feedReferenceEvidence) error {
	d := xml.NewDecoder(bytes.NewReader(data))
	if root == "rss" {
		// Publishers write HTML's names for characters, such as &nbsp;, without
		// declaring them. The table is fixed; a document cannot add to it.
		d.Entity = xml.HTMLEntity
	}
	var namespaces feedNamespaceStack
	var scopes [maxXMLDepth]feedBase
	var names [maxXMLDepth]xml.Name
	var texts [maxXMLDepth]strings.Builder
	depth, roots, count, channels := 0, 0, 0, 0
	inItem := false
	for n := 0; ; n++ {
		var tok xml.Token
		var err error
		if root == "rss" {
			tok, err = d.RawToken()
		} else {
			tok, err = d.Token()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return errXMLBounds
		}
		// There is no accepted prefix. Stop as soon as the evidence pass
		// proves a refusal, rather than doing the rest of the expansion work.
		if refs != nil && refs.refusal != nil {
			return refs.refusal
		}
		if n >= tokenLimit {
			if root == "rss" && refs != nil {
				return errFeedCapacity
			}
			return errXMLBounds
		}
		switch v := tok.(type) {
		case xml.StartElement:
			if depth == maxXMLDepth || len(v.Name.Local)+len(v.Name.Space) > maxXMLField || len(v.Attr) > maxXMLAttributes {
				return errXMLBounds
			}
			if root == "rss" {
				v, err = namespaces.start(v, depth)
				if err != nil || len(v.Name.Local)+len(v.Name.Space) > maxXMLField {
					return errXMLBounds
				}
			}
			if depth == 0 {
				roots++
				if roots != 1 || v.Name.Local != root || root == "rss" && v.Name.Space != "" {
					return errXMLBounds
				}
				if root == "rss" {
					for _, a := range v.Attr {
						if a.Name == (xml.Name{Local: "version"}) && a.Value != "2.0" && a.Value != "0.91" && a.Value != "0.92" {
							return errXMLBounds
						}
					}
				}
			}
			isChannel := v.Name == (xml.Name{Local: "channel"})
			isItem := v.Name == (xml.Name{Local: "item"})
			inChannel := depth == 2 && names[1] == (xml.Name{Local: "channel"})
			if root == "rss" {
				if depth == 1 && v.Name.Local == "channel" {
					channels++
					if channels != 1 || !isChannel {
						return errXMLBounds
					}
				}
				if inChannel && isChannel || depth == 1 && isItem || depth == 3 && names[1] == (xml.Name{Local: "channel"}) && names[2] == (xml.Name{Local: "item"}) && (isItem || isChannel) {
					return errXMLBounds
				}
			}
			names[depth] = v.Name
			texts[depth].Reset()
			depth++
			if root == "rss" && inChannel && isItem || root != "rss" && v.Name.Local == countElement {
				count++
				if count > maxCount {
					if root == "rss" && refs != nil {
						return errFeedCapacity
					}
					return errXMLBounds
				}
			}
			attrSize := 0
			for _, a := range v.Attr {
				attrSize += len(a.Name.Local) + len(a.Name.Space) + len(a.Value)
				if root != "rss" && (attrSize > maxXMLField || (a.Name.Local == "url" || a.Name.Local == "href" || a.Name.Local == "xmlUrl" || a.Name.Local == "htmlUrl") && len(a.Value) > maxLocatorBytes) {
					return errXMLBounds
				}
			}
			if refs != nil {
				inItem = inItem || inChannel && isItem
				if inChannel && isItem {
					refs.markup.entry = 0
				}
				if err := refs.markup.element(v, inItem); err != nil {
					return err
				}
				parent := refs.documentBase
				if depth > 1 {
					parent = scopes[depth-2]
					// An understood scalar reference with nested markup is not
					// complete link evidence. Never qualify descriptive names
					// from the remaining text alone.
					if feedTextReferenceKind(names[depth-2])&feedKnownLink != 0 {
						refs.incomplete = true
					}
				}
				scopes[depth-1] = parent.child(v.Attr)
				refs.element(v, scopes[depth-1])
			}
		case xml.EndElement:
			depth--
			if depth < 0 || root == "rss" && namespaces.end(v.Name, depth) != nil {
				return errXMLBounds
			}
			if refs != nil {
				inItem = inItem && depth > 2
				refs.text(names[depth], texts[depth].String(), scopes[depth])
				texts[depth].Reset()
			}
		case xml.CharData:
			if depth == 0 {
				if strings.TrimSpace(string(v)) != "" {
					return errXMLBounds
				}
			} else {
				if refs != nil {
					if err := refs.markup.text(v, inItem); err != nil {
						return err
					}
					// Preserve links in individual mixed-content parts as well as
					// complete scalar values assembled at the closing element.
					refs.links(string(v))
					texts[depth-1].Write(v)
				}
			}
		case xml.Directive:
			// Old feeds name the RSS 0.91 document type. It is never fetched;
			// declarations inside the document are not supported.
			if root != "rss" || roots != 0 || !bytes.HasPrefix(v, []byte("DOCTYPE")) || bytes.ContainsRune(v, '[') {
				return errXMLBounds
			}
		case xml.ProcInst:
			if root != "rss" && len(v.Inst) > maxXMLField || strings.EqualFold(v.Target, "xml") && (root == "rss" || v.Target != "xml" || roots != 0) || root != "rss" && v.Target != "xml" {
				return errXMLBounds
			}
			// Processing instructions have no fetch or projection authority.
			// A stylesheet's pseudo-attributes and any explicit URLs in other
			// instructions are nevertheless private disclosure evidence.
			if refs != nil {
				refs.links(string(v.Inst))
				if v.Target == "xml-stylesheet" {
					refs.markupLinks("<instruction "+string(v.Inst)+"/>", refs.documentBase)
				}
			}
		case xml.Comment:
			if root != "rss" && len(v) > maxXMLField {
				return errXMLBounds
			}
		}
	}
	if roots != 1 || depth != 0 || root == "rss" && channels != 1 {
		return errXMLBounds
	}
	return nil
}
