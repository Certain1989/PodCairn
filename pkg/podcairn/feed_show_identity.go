package podcairn

import "strings"

// showIdentity is the channel's podcast:guid declaration. It is retained
// privately as corroboration (duplicate hints, relocation previews) and
// never decides identity, relocation or delivery. A literal canonical UUID
// is the only admitted form; a malformed or contradictory declaration
// leaves no value.
type showIdentity struct {
	value   string
	refused bool
}

func (s *showIdentity) observe(el publisherElement) {
	raw, ok := publisherLiteral(el)
	v := strings.ToLower(strings.TrimSpace(raw))
	if !ok || !canonicalShowGUID(v) || s.value != "" && s.value != v {
		s.value, s.refused = "", true
	}
	if !s.refused {
		s.value = v
	}
}

func (s showIdentity) guid() string {
	if s.refused {
		return ""
	}
	return s.value
}

func canonicalShowGUID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

func compareShowIdentity(accepted, prospective string) string {
	switch {
	case accepted == "" || prospective == "":
		return "undeclared"
	case accepted == prospective:
		return "same"
	default:
		return "different"
	}
}
