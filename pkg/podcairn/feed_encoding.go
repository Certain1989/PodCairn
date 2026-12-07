package podcairn

import (
	"bytes"
	"encoding/binary"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// The supported XML 1.1 profile is its XML 1.0-compatible subset. Validate
// the complete declaration before removing it from the canonical UTF-8
// stream; neither decoder may reinterpret the already decoded bytes.
var feedXMLDecl = regexp.MustCompile(`^<\?xml[ \t\r\n]+version[ \t\r\n]*=[ \t\r\n]*(?:"(1\.[01])"|'(1\.[01])')(?:[ \t\r\n]+encoding[ \t\r\n]*=[ \t\r\n]*(?:"([A-Za-z][A-Za-z0-9._-]*)"|'([A-Za-z][A-Za-z0-9._-]*)'))?(?:[ \t\r\n]+standalone[ \t\r\n]*=[ \t\r\n]*(?:"(?:yes|no)"|'(?:yes|no)'))?[ \t\r\n]*\?>`)

type feedEncodingEvidence struct {
	Declaration string
	HTTPCharset string
	Encoding    string
	BOM         bool
}

func feedCharset(label string) string {
	switch strings.ToLower(label) {
	case "utf-8", "utf-16", "utf-16le", "utf-16be", "iso-8859-1", "windows-1252":
		return strings.ToLower(label)
	}
	return ""
}

func feedHTTPCharset(h http.Header) (string, bool, error) {
	values := h.Values("Content-Type")
	if len(values) == 0 {
		return "", false, nil
	}
	if len(values) != 1 || len(values[0]) > maxXMLField {
		return "", false, errXMLBounds
	}
	typ, params, e := mime.ParseMediaType(values[0])
	if e != nil {
		return "", false, errXMLBounds
	}
	raw, present := params["charset"]
	if !present {
		return "", false, nil
	}
	label := feedCharset(raw)
	if label == "" {
		return "", false, errXMLBounds
	}
	return label, typ == "text/xml" || typ == "application/xml" || strings.HasSuffix(typ, "+xml"), nil
}

func decodeFeedUTF16(data []byte, little bool, limit int) ([]byte, error) {
	if len(data)%2 != 0 {
		return nil, errXMLBounds
	}
	var order binary.ByteOrder = binary.BigEndian
	if little {
		order = binary.LittleEndian
	}
	out := make([]byte, 0, len(data))
	for len(data) > 0 {
		a := rune(order.Uint16(data))
		data = data[2:]
		if utf16.IsSurrogate(a) {
			if a >= 0xdc00 || len(data) < 2 {
				return nil, errXMLBounds
			}
			b := rune(order.Uint16(data))
			if b < 0xdc00 || b > 0xdfff {
				return nil, errXMLBounds
			}
			data = data[2:]
			a = utf16.DecodeRune(a, b)
		}
		out = utf8.AppendRune(out, a)
		if len(out) > limit {
			return nil, errBodyLimit
		}
	}
	return out, nil
}

func decodeFeedLegacy(data []byte, label string, limit int) ([]byte, error) {
	m := charmap.ISO8859_1
	if label == "windows-1252" {
		m = charmap.Windows1252
	}
	out := make([]byte, 0, len(data))
	for _, b := range data {
		r := m.DecodeByte(b)
		if r == utf8.RuneError {
			return nil, errXMLBounds
		}
		out = utf8.AppendRune(out, r)
		if len(out) > limit {
			return nil, errBodyLimit
		}
	}
	return out, nil
}

// A BOM, explicit declaration and HTTP charset must agree. Header-only legacy
// encoding requires an XML media type; otherwise a mislabeled response is
// still admissible as self-identifying XML, not as guessed legacy text.
func normalizeFeedXML(data []byte, header string, headerXML bool, limit int) ([]byte, feedEncodingEvidence, error) {
	evidence := feedEncodingEvidence{HTTPCharset: header}
	if len(data) > limit {
		return nil, evidence, errBodyLimit
	}
	enc := ""
	switch {
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		enc, evidence.BOM, data = "utf-8", true, data[3:]
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		enc, evidence.BOM, data = "utf-16le", true, data[2:]
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		enc, evidence.BOM, data = "utf-16be", true, data[2:]
	case bytes.HasPrefix(data, []byte{'<', 0}):
		enc = "utf-16le"
	case bytes.HasPrefix(data, []byte{0, '<'}):
		enc = "utf-16be"
	case headerXML && (header == "utf-16le" || header == "utf-16be"):
		enc = header
	}
	wide := strings.HasPrefix(enc, "utf-16")
	if wide {
		var e error
		data, e = decodeFeedUTF16(data, enc == "utf-16le", limit)
		if e != nil {
			return nil, evidence, e
		}
	}
	var declared string
	var declEnd int
	if bytes.HasPrefix(data, []byte("<?xml")) && len(data) > 5 && strings.ContainsRune(" \t\r\n?", rune(data[5])) {
		// The declaration is ASCII in every supported encoding. Bound it
		// independently before matching; a malformed declaration is not PI.
		end := bytes.Index(data[:min(len(data), maxXMLField)], []byte("?>"))
		if end < 0 {
			return nil, evidence, errXMLBounds
		}
		m := feedXMLDecl.FindSubmatch(data[:end+2])
		if m == nil || len(m[0]) != end+2 {
			return nil, evidence, errXMLBounds
		}
		evidence.Declaration = string(m[0])
		declEnd = end + 2
		label := string(m[3]) + string(m[4])
		if label != "" {
			declared = feedCharset(label)
			if declared == "" {
				return nil, evidence, errXMLBounds
			}
		}
	}
	if enc == "" {
		enc = declared
		if enc == "" && headerXML {
			enc = header
		}
		if enc == "" {
			enc = "utf-8"
		}
		if strings.HasPrefix(enc, "utf-16") {
			return nil, evidence, errXMLBounds
		}
	}
	matches := func(label string) bool {
		return label == "" || label == enc || label == "utf-16" && wide && evidence.BOM
	}
	if !matches(declared) || !matches(header) || wide && !evidence.BOM && declared != enc && !(headerXML && header == enc) {
		return nil, evidence, errXMLBounds
	}
	data = data[declEnd:]
	if enc == "iso-8859-1" || enc == "windows-1252" {
		var e error
		data, e = decodeFeedLegacy(data, enc, limit)
		if e != nil {
			return nil, evidence, e
		}
	}
	if !utf8.Valid(data) {
		return nil, evidence, errXMLBounds
	}
	evidence.Encoding = enc
	return data, evidence, nil
}
