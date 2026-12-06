package podcairn

import (
	"encoding/xml"
	"strings"
)

const xmlNamespaceURI = "http://www.w3.org/XML/1998/namespace"
const xmlnsNamespaceURI = "http://www.w3.org/2000/xmlns/"

// encoding/xml.Token expands declared prefixes but accepts undeclared ones
// as namespace strings. Use its strict lexical RawToken parser for preflight
// with a bounded namespace stack and exact start/end matching instead. The
// typed parser sees the same admitted namespace bindings.
type feedNamespaceUndo struct {
	prefix, value string
	present       bool
}

type feedNamespaceStack struct {
	bindings map[string]string
	undo     [maxXMLDepth][]feedNamespaceUndo
	rawNames [maxXMLDepth]xml.Name
}

func (s *feedNamespaceStack) expand(name xml.Name, attribute bool) (xml.Name, error) {
	if name.Local == "" || strings.Contains(name.Local, ":") || strings.Contains(name.Space, ":") || name.Space == "xmlns" {
		return xml.Name{}, errXMLBounds
	}
	if name.Space == "" {
		if !attribute {
			name.Space = s.bindings[""]
		}
	} else if name.Space == "xml" {
		name.Space = xmlNamespaceURI
	} else {
		uri, ok := s.bindings[name.Space]
		if !ok || uri == "" {
			return xml.Name{}, errXMLBounds
		}
		name.Space = uri
	}
	return name, nil
}

func (s *feedNamespaceStack) start(v xml.StartElement, depth int) (xml.StartElement, error) {
	if s.bindings == nil {
		s.bindings = make(map[string]string)
	}
	s.rawNames[depth] = v.Name
	s.undo[depth] = s.undo[depth][:0]
	seen := make(map[xml.Name]bool, len(v.Attr))
	for _, a := range v.Attr {
		if seen[a.Name] {
			return v, errXMLBounds
		}
		seen[a.Name] = true
		if a.Name.Space != "xmlns" && a.Name != (xml.Name{Local: "xmlns"}) {
			continue
		}
		prefix := a.Name.Local
		if a.Name.Space == "" {
			prefix = ""
		}
		if strings.Contains(prefix, ":") || prefix == "xmlns" || a.Value == xmlnsNamespaceURI || a.Value == "xmlns" || (prefix == "xml") != (a.Value == xmlNamespaceURI) || prefix != "" && a.Value == "" {
			return v, errXMLBounds
		}
		prior, ok := s.bindings[prefix]
		s.undo[depth] = append(s.undo[depth], feedNamespaceUndo{prefix, prior, ok})
		s.bindings[prefix] = a.Value
	}
	var e error
	v.Name, e = s.expand(v.Name, false)
	if e != nil {
		return v, e
	}
	clear(seen)
	for i := range v.Attr {
		a := &v.Attr[i]
		if a.Name.Space == "xmlns" || a.Name == (xml.Name{Local: "xmlns"}) {
			continue
		}
		a.Name, e = s.expand(a.Name, true)
		if e != nil || seen[a.Name] {
			return v, errXMLBounds
		}
		seen[a.Name] = true
	}
	return v, nil
}

func (s *feedNamespaceStack) end(name xml.Name, depth int) error {
	if s.rawNames[depth] != name {
		return errXMLBounds
	}
	for _, u := range s.undo[depth] {
		if u.present {
			s.bindings[u.prefix] = u.value
		} else {
			delete(s.bindings, u.prefix)
		}
	}
	return nil
}

// A namespaced attribute with the same local name never supplies an RSS
// acquisition or presentation authority intended for an unqualified field.
func unqualifiedAttribute(attrs []xml.Attr, local string) string {
	for _, a := range attrs {
		if a.Name == (xml.Name{Local: local}) {
			return a.Value
		}
	}
	return ""
}
