package podcairn

import (
	"encoding/json"
	"encoding/xml"
	"strconv"
)

const maxStandardEnclosureDeclarations = 64

// encoding/xml's default attribute matcher accepts any namespace when no
// namespace was specified in the tag. Core RSS acquisition attributes must
// instead be unqualified and unique; extensions are never authority.
func decodeStandardEnclosure(start xml.StartElement) (RSSEnclosure, error) {
	var v RSSEnclosure
	seen := make(map[xml.Name]bool, len(start.Attr))
	for _, a := range start.Attr {
		if seen[a.Name] {
			return RSSEnclosure{}, errXMLBounds
		}
		seen[a.Name] = true
		if a.Name.Space != "" {
			continue
		}
		switch a.Name.Local {
		case "url":
			v.URL = a.Value
		case "length":
			v.Length = a.Value
		case "type":
			v.Type = a.Value
		}
	}
	return v, nil
}

// Only exact, checked absolute locators can be identified as one resource
// without the effective document scope. Relative equivalence requires scoped
// resolution first; distinct or unqualified candidates must not choose an
// edition. The raw declarations are retained separately from authority.
func equivalentStandardEnclosures(ds []RSSEnclosure) (RSSEnclosure, bool, error) {
	if len(ds) < 2 || len(ds) > maxStandardEnclosureDeclarations {
		return RSSEnclosure{}, false, errXMLBounds
	}
	out := ds[0]
	if !validNewLocator(out.URL) {
		return RSSEnclosure{}, false, errAmbiguousEnclosure
	}
	length, valid := advisoryEnclosureLength(out.Length)
	for _, d := range ds {
		if d.URL != out.URL {
			return RSSEnclosure{}, false, errAmbiguousEnclosure
		}
		if len(d.URL) > maxLocatorBytes || len(d.Length)+len(d.Type)+len(d.URL) > maxXMLField {
			return RSSEnclosure{}, false, errXMLBounds
		}
		n, ok := advisoryEnclosureLength(d.Length)
		if !ok || n != length {
			valid = false
		}
		if d.Type != out.Type {
			out.Type = ""
		}
	}
	// Contradictory or malformed lengths have no positive witness, and cannot
	// erase one already retained by the catalogue. MIME disagreement never
	// supplies a declaration of our choosing. Response and decoder checks
	// remain independent of these advisory publisher fields.
	if !valid {
		out.Length = ""
	} else {
		out.Length = strconv.FormatInt(length, 10)
	}
	return out, valid, nil
}

func itemAdvisoryLength(item RSSItem) (int64, bool, error) {
	raw := item.StandardEnclosuresJSON
	if item.FallbackEnclosuresJSON != "" {
		if raw != "" {
			return 0, false, errXMLBounds
		}
		raw = item.FallbackEnclosuresJSON
	}
	if raw == "" {
		n, ok := advisoryEnclosureLength(item.Enclosure.Length)
		return n, ok, nil
	}
	var ds []RSSEnclosure
	if len(raw) > maxPrivateObservation || json.Unmarshal([]byte(raw), &ds) != nil {
		return 0, false, errXMLBounds
	}
	enc, ok, e := equivalentStandardEnclosures(ds)
	if e != nil {
		return 0, false, e
	}
	if enc != item.Enclosure {
		return 0, false, errAmbiguousEnclosure
	}
	n, _ := advisoryEnclosureLength(enc.Length)
	return n, ok, nil
}
