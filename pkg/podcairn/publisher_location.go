package podcairn

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Location is descriptive publisher metadata, not a map service or authority
// to fetch anything. Preserve the standard coordinates/identifiers only when
// their literal values pass the ordinary complete-context disclosure check.
func qualifiedLocationAttribute(p *passthroughMetadata, name, value string) bool {
	if len(value) > 256 || !chapterExtensionText(p, value) {
		return false
	}
	switch name {
	case "rel":
		return value == "subject" || value == "creator"
	case "geo":
		return validPublisherGeo(value)
	case "osm":
		if len(value) < 2 || !strings.ContainsRune("NWR", rune(value[0])) {
			return false
		}
		for _, c := range value[1:] {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	case "country":
		return len(value) == 2 && value[0] >= 'A' && value[0] <= 'Z' && value[1] >= 'A' && value[1] <= 'Z'
	}
	return false
}

func validPublisherGeo(value string) bool {
	if !strings.HasPrefix(value, "geo:") {
		return false
	}
	parts := strings.Split(value[4:], ";")
	coords := strings.Split(parts[0], ",")
	if len(coords) != 2 && len(coords) != 3 {
		return false
	}
	decimal := func(s string) (float64, bool) {
		if s == "" {
			return 0, false
		}
		for i, c := range s {
			if (c < '0' || c > '9') && c != '.' && !(i == 0 && c == '-') {
				return 0, false
			}
		}
		v, e := strconv.ParseFloat(s, 64)
		return v, e == nil && !math.IsNaN(v) && !math.IsInf(v, 0)
	}
	for i, c := range coords {
		v, ok := decimal(c)
		if !ok || i == 0 && math.Abs(v) > 90 || i == 1 && math.Abs(v) > 180 {
			return false
		}
	}
	seenCRS, seenUncertainty := false, false
	for _, param := range parts[1:] {
		key, v, ok := strings.Cut(param, "=")
		if !ok {
			return false
		}
		switch strings.ToLower(key) {
		case "crs":
			if seenCRS || !strings.EqualFold(v, "wgs84") {
				return false
			}
			seenCRS = true
		case "u":
			n, ok := decimal(v)
			if seenUncertainty || !ok || n < 0 {
				return false
			}
			seenUncertainty = true
		default:
			// Unknown coordinate systems or parameters remain in the private
			// original; do not reinterpret a location on a consumer's map.
			return false
		}
	}
	return true
}

func qualifyChapterLocation(p *passthroughMetadata, raw json.RawMessage) json.RawMessage {
	var source struct {
		Name string `json:"name"`
		Geo  string `json:"geo"`
		OSM  string `json:"osm,omitempty"`
	}
	if json.Unmarshal(raw, &source) != nil || strings.TrimSpace(source.Name) == "" || !chapterExtensionText(p, source.Name) || !qualifiedLocationAttribute(p, "geo", source.Geo) {
		return nil
	}
	if !qualifiedLocationAttribute(p, "osm", source.OSM) {
		source.OSM = ""
	}
	out, e := json.Marshal(source)
	if e != nil {
		return nil
	}
	return out
}
