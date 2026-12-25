package podcairn

import (
	"encoding/json"
	"encoding/xml"
	"slices"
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

// Several distinct standard enclosures in one item: RSS allows one, and
// clients play the first. The first declaration is the publisher's primary
// edition; declarations of the same resolved resource contribute advisory
// consensus, and every raw declaration is retained privately. An unusable
// first declaration is not replaced by a later one.
func primaryStandardEnclosure(ds []RSSEnclosure) (RSSEnclosure, bool, error) {
	return primaryStandardEnclosureFor(ds, "")
}

// primaryStandardEnclosureFor selects the operator's preferred format among
// several distinct standard enclosures, or the publisher's first declaration
// when the preference is empty or not offered. See applyAudioFormat.
func primaryStandardEnclosureFor(ds []RSSEnclosure, format string) (RSSEnclosure, bool, error) {
	if len(ds) < 2 || len(ds) > maxStandardEnclosureDeclarations {
		return RSSEnclosure{}, false, errXMLBounds
	}
	if format != "" && !validAudioFormat(format) {
		return RSSEnclosure{}, false, errXMLBounds
	}
	chosen := ds[preferredStandardEnclosure(ds, format)]
	same := make([]RSSEnclosure, 0, len(ds))
	for _, d := range ds {
		if d.URL == chosen.URL {
			same = append(same, d)
		}
	}
	if len(same) == 1 {
		if !validNewLocator(chosen.URL) {
			return RSSEnclosure{}, false, errAmbiguousEnclosure
		}
		for _, d := range ds {
			if len(d.URL) > maxLocatorBytes || len(d.Length)+len(d.Type)+len(d.URL) > maxXMLField {
				return RSSEnclosure{}, false, errXMLBounds
			}
		}
		_, ok := advisoryEnclosureLength(chosen.Length)
		return chosen, ok, nil
	}
	enc, ok, e := equivalentStandardEnclosures(same)
	if e != nil {
		return enc, ok, e
	}
	for _, d := range ds {
		if len(d.URL) > maxLocatorBytes || len(d.Length)+len(d.Type)+len(d.URL) > maxXMLField {
			return RSSEnclosure{}, false, errXMLBounds
		}
	}
	return enc, ok, nil
}

func itemAdvisoryLength(item RSSItem) (int64, bool, error) {
	raw := item.StandardEnclosuresJSON
	if item.FallbackEnclosuresJSON != "" {
		if raw != "" {
			return 0, false, errXMLBounds
		}
		raw = item.FallbackEnclosuresJSON
	}
	if item.AudioFormat != "" && (raw == "" || item.GUID == "") {
		return 0, false, errAmbiguousEnclosure
	}
	if raw == "" {
		n, ok := advisoryEnclosureLength(item.Enclosure.Length)
		return n, ok, nil
	}
	var ds []RSSEnclosure
	if len(raw) > maxPrivateObservation || json.Unmarshal([]byte(raw), &ds) != nil {
		return 0, false, errXMLBounds
	}
	var enc RSSEnclosure
	var ok bool
	var e error
	if item.FallbackEnclosuresJSON != "" {
		if item.AudioFormat != "" {
			return 0, false, errAmbiguousEnclosure
		}
		enc, ok, e = equivalentStandardEnclosures(ds)
	} else {
		enc, ok, e = primaryStandardEnclosureFor(ds, item.AudioFormat)
	}
	if e != nil {
		return 0, false, e
	}
	if enc != item.Enclosure {
		return 0, false, errAmbiguousEnclosure
	}
	n, _ := advisoryEnclosureLength(enc.Length)
	return n, ok, nil
}

// Collapse repeated observations only when every non-advisory field agrees.
// The accepted snapshot still contains all original items. In particular,
// differing scoped publisher metadata or alternative-source evidence is not
// permission to combine identities or select a resource.
func reconcileAdvisoryItems(vs []catalogueObservation) ([]catalogueObservation, error) {
	if len(vs) < 2 {
		return vs, nil
	}
	base := vs[0].item
	if !validNewLocator(base.Enclosure.URL) || base.AlternateJSON != "" || base.AlternateOverflow || base.FallbackEnclosuresJSON != "" || base.CompanionOverflow || base.CompanionOverflowUnknown {
		return vs, nil
	}
	withoutAdvisory := func(item RSSItem) RSSItem {
		item.Enclosure.Length, item.Enclosure.Type = "", ""
		item.StandardEnclosuresJSON, item.guidPermalink = "", ""
		return item
	}
	key := withoutAdvisory(base)
	var ds []RSSEnclosure
	for _, v := range vs {
		if withoutAdvisory(v.item) != key {
			return vs, nil
		}
		declarations := []RSSEnclosure{v.item.Enclosure}
		if v.item.StandardEnclosuresJSON != "" {
			if e := json.Unmarshal([]byte(v.item.StandardEnclosuresJSON), &declarations); e != nil {
				return nil, errXMLBounds
			}
		}
		for _, d := range declarations {
			if !slices.Contains(ds, d) {
				if len(ds) >= maxStandardEnclosureDeclarations {
					return vs, nil
				}
				ds = append(ds, d)
			}
		}
	}
	if len(ds) < 2 {
		return vs, nil
	}
	enc, _, e := equivalentStandardEnclosures(ds)
	if e != nil {
		return vs, nil
	}
	b, e := json.Marshal(ds)
	if e != nil || len(b) > maxPrivateObservation {
		return vs, nil
	}
	base.Enclosure, base.StandardEnclosuresJSON = enc, string(b)
	ep, e := observe(base)
	if e != nil {
		return nil, e
	}
	return []catalogueObservation{{ep: ep, item: base, position: vs[0].position}}, nil
}

// Bound and deduplicate raw item variants identically in polling, repair and
// requalification. Apply advisory consensus only after the complete group is
// known, never incrementally dropping a contradictory witness.
func appendCatalogueObservation(vs []catalogueObservation, item RSSItem, ep EpisodeEntry, position int) ([]catalogueObservation, error) {
	if slices.ContainsFunc(vs, func(v catalogueObservation) bool {
		v.item.guidPermalink = item.guidPermalink
		return v.item == item
	}) {
		return vs, nil
	}
	if len(vs) >= 8 {
		return nil, errXMLBounds
	}
	return append(vs, catalogueObservation{ep: ep, item: item, position: position}), nil
}
