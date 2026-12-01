package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/transform"
)

// A publisher-declared charset or a Unicode BOM is positive encoding evidence.
// Never guess an unlabelled legacy encoding from arbitrary binary bytes.
func transcriptEncoding(prefix []byte, typ string) (string, int, error) {
	_, params, _ := mime.ParseMediaType(typ)
	charset := canonicalTranscriptCharset(params["charset"])
	bom, skip := "", 0
	switch {
	case bytes.HasPrefix(prefix, []byte{0xef, 0xbb, 0xbf}):
		bom, skip = "utf-8", 3
	case bytes.HasPrefix(prefix, []byte{0xff, 0xfe}):
		bom, skip = "utf-16le", 2
	case bytes.HasPrefix(prefix, []byte{0xfe, 0xff}):
		bom, skip = "utf-16be", 2
	}
	if bom != "" {
		if charset != "" && charset != bom && !(charset == "utf-16" && skip == 2) {
			return "", 0, errMediaHeld
		}
		return bom, skip, nil
	}
	switch charset {
	case "", "utf-8":
		return "utf-8", 0, nil
	case "utf-16le", "utf-16be", "us-ascii", "iso-8859-1", "windows-1252":
		return charset, 0, nil
	default:
		if charset != "utf-16" && supportedTranscriptCharset(charset) {
			return charset, 0, nil
		}
		return "", 0, errMediaHeld
	}
}

// Validate a non-UTF-8 stream in fixed-size windows. Reject malformed UTF-16
// (including a high surrogate split across two windows followed by EOF), NUL,
// and undefined Windows-1252 bytes. A nil output validates retention without
// creating a second body. A consumer derivative has its own existing bound.
func walkEncodedTranscript(ctx context.Context, input io.Reader, encoding string, output io.Writer) error {
	var order binary.ByteOrder
	if encoding == "utf-16le" {
		order = binary.LittleEndian
	} else if encoding == "utf-16be" {
		order = binary.BigEndian
	}
	var mapping *charmap.Charmap
	if order == nil && encoding != "us-ascii" {
		codec, e := ianaindex.MIME.Encoding(encoding)
		if e != nil || codec == nil || encoding == "utf-16" || encoding == "utf-8" {
			return errMediaHeld
		}
		mapping, _ = codec.(*charmap.Charmap)
		if mapping == nil {
			return walkRegisteredTranscript(ctx, transform.NewReader(backupContextReader{ctx, input}, codec.NewDecoder()), output)
		}
	}
	var high uint16
	var count int64
	buf := make([]byte, 64<<10)
	encoded := make([]byte, 0, len(buf)*3)
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		n, e := io.ReadFull(input, buf)
		if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
			return e
		}
		if order != nil && n%2 != 0 {
			return errMediaHeld
		}
		encoded = encoded[:0]
		for i := 0; i < n; {
			var r rune
			if order != nil {
				u := order.Uint16(buf[i : i+2])
				i += 2
				switch {
				case high != 0:
					if u < 0xdc00 || u > 0xdfff {
						return errMediaHeld
					}
					r = utf16.DecodeRune(rune(high), rune(u))
					high = 0
				case u >= 0xd800 && u <= 0xdbff:
					high = u
					continue
				case u >= 0xdc00 && u <= 0xdfff:
					return errMediaHeld
				default:
					r = rune(u)
				}
			} else {
				v := buf[i]
				i++
				if mapping != nil {
					r = mapping.DecodeByte(v)
					if r == utf8.RuneError {
						return errMediaHeld
					}
				} else {
					if v >= utf8.RuneSelf {
						return errMediaHeld
					}
					r = rune(v)
				}
			}
			if r == 0 {
				return errMediaHeld
			}
			count++
			if output != nil {
				encoded = utf8.AppendRune(encoded, r)
			}
		}
		if output != nil {
			n, e := output.Write(encoded)
			if e != nil {
				return e
			}
			if n != len(encoded) {
				return io.ErrShortWrite
			}
		}
		if e != nil {
			if high != 0 || count == 0 {
				return errMediaHeld
			}
			return ctx.Err()
		}
	}
}

// The registry's multibyte decoders carry incomplete sequences across input
// windows. They may substitute U+FFFD for malformed input; never treat such
// substitution as proof of the original text. Emit complete UTF-8 codepoints.
func walkRegisteredTranscript(ctx context.Context, input io.Reader, output io.Writer) error {
	r := bufio.NewReaderSize(input, 64<<10)
	buf := make([]byte, 0, 64<<10)
	seen := false
	flush := func() error {
		if output != nil && len(buf) != 0 {
			n, e := output.Write(buf)
			if e != nil {
				return e
			}
			if n != len(buf) {
				return io.ErrShortWrite
			}
		}
		buf = buf[:0]
		return ctx.Err()
	}
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		v, _, e := r.ReadRune()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		if v == utf8.RuneError || v == 0 {
			return errMediaHeld
		}
		seen = true
		if output != nil {
			buf = utf8.AppendRune(buf, v)
			if len(buf) >= (64<<10)-utf8.UTFMax {
				if e := flush(); e != nil {
					return e
				}
			}
		}
	}
	if !seen {
		return errMediaHeld
	}
	return flush()
}

func smallTranscript(ctx context.Context, raw []byte, typ string, render bool) ([]byte, error) {
	encoding, skip, e := transcriptEncoding(raw, typ)
	if e != nil || len(raw) <= skip {
		return nil, errMediaHeld
	}
	body := raw[skip:]
	if encoding == "utf-8" {
		if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
			return nil, errMediaHeld
		}
		return body, ctx.Err()
	}
	var out bytes.Buffer
	var dst io.Writer
	if render {
		dst = &limitWriter{w: &out, remaining: maxCompanionBytes}
	}
	if e = walkEncodedTranscript(ctx, bytes.NewReader(body), encoding, dst); e != nil {
		if errors.Is(e, errBodyLimit) {
			e = errMediaHeld
		}
		return nil, e
	}
	return out.Bytes(), nil
}

func largeTranscriptEncoding(f *intentFile, typ string) (string, int, error) {
	var b [3]byte
	n, e := f.file.ReadAt(b[:], 0)
	if e != nil && e != io.EOF {
		return "", 0, e
	}
	return transcriptEncoding(b[:n], typ)
}

func validateLargeTranscript(ctx context.Context, f *intentFile, typ string) error {
	encoding, skip, e := largeTranscriptEncoding(f, typ)
	if e != nil || f.size <= int64(skip) {
		return errMediaHeld
	}
	if encoding == "utf-8" {
		return validateCompanionUTF8(ctx, f)
	}
	return walkEncodedTranscript(ctx, io.NewSectionReader(f.file, int64(skip), f.size-int64(skip)), encoding, nil)
}

func canonicalTranscriptCharset(value string) string {
	charset := strings.ToLower(strings.TrimSpace(value))
	switch charset {
	case "utf8":
		return "utf-8"
	case "ascii":
		return "us-ascii"
	case "latin1", "latin-1", "iso8859-1":
		return "iso-8859-1"
	case "cp1252":
		return "windows-1252"
	case "utf-8", "utf-16", "utf-16le", "utf-16be", "us-ascii", "iso-8859-1", "windows-1252", "":
		return charset
	}
	if codec, e := ianaindex.MIME.Encoding(charset); e == nil && codec != nil {
		if name, e := ianaindex.MIME.Name(codec); e == nil {
			return strings.ToLower(name)
		}
	}
	return charset
}

func supportedTranscriptCharset(charset string) bool {
	switch charset {
	case "utf-8", "utf-16", "utf-16le", "utf-16be", "us-ascii", "iso-8859-1", "windows-1252":
		return true
	}
	codec, e := ianaindex.MIME.Encoding(charset)
	return e == nil && codec != nil
}

func supportedTranscriptMIME(typ string) bool {
	return typ == "text/plain" || subtitleMIME(typ) || htmlTranscriptMIME(typ) || typ == "application/json" || typ == "application/json+transcript"
}

func validTranscriptRepresentation(value string) bool {
	typ, params, e := mime.ParseMediaType(value)
	if e != nil || !supportedTranscriptMIME(typ) {
		return false
	}
	if len(params) == 0 {
		return value == typ
	}
	charset := params["charset"]
	return len(params) == 1 && charset != "" && supportedTranscriptCharset(charset) &&
		charset == canonicalTranscriptCharset(charset) && value == mime.FormatMediaType(typ, params)
}

func equivalentTranscriptMIME(a, b string) bool {
	return a == b || (a == "text/srt" && b == "application/x-subrip") || (a == "application/x-subrip" && b == "text/srt") ||
		(a == "application/json" && b == "application/json+transcript") || (a == "application/json+transcript" && b == "application/json")
}

// Keep the declaration unchanged and record only qualified supplementary
// representation evidence. An absent charset does not negate an explicit
// compatible HTTP media type. Ignore unrelated header parameters.
func transcriptResponseMIME(declared, response string) (string, error) {
	dt, dp, _ := mime.ParseMediaType(declared)
	rt, rp, e := mime.ParseMediaType(response)
	if e != nil || !supportedTranscriptMIME(rt) {
		return "", nil
	}
	dc, rc := canonicalTranscriptCharset(dp["charset"]), canonicalTranscriptCharset(rp["charset"])
	generic := dt == "" || dt == "application/octet-stream"
	if !generic && !equivalentTranscriptMIME(dt, rt) {
		// Preserve a specific declaration in the face of generic HTTP text.
		// Contradictory structured types cannot establish a representation.
		if rt != "text/plain" && dt != "text/plain" {
			return "", errMediaHeld
		}
		return "", nil
	}
	if rc != "" && !supportedTranscriptCharset(rc) {
		return "", errMediaHeld
	}
	if dc != "" && rc != "" {
		if dc == rc || rc == "utf-16" && (dc == "utf-16le" || dc == "utf-16be") {
			rc = dc
		} else if dc != "utf-16" || (rc != "utf-16le" && rc != "utf-16be") {
			return "", errMediaHeld
		}
	}
	if !generic && (rc == "" || rc == dc) {
		return "", nil
	}
	if rc == "" {
		rc = dc
	}
	if rc == "" {
		return rt, nil
	}
	if !supportedTranscriptCharset(rc) {
		return "", errMediaHeld
	}
	return mime.FormatMediaType(rt, map[string]string{"charset": rc}), nil
}

func companionRepresentationSQL(version int, alias string) string {
	if version < 11 {
		return alias + ".mime"
	}
	return `coalesce((SELECT m.mime FROM companion_representation_mimes m WHERE m.asset_id=` + alias + `.asset_id),` + alias + `.mime)`
}
func companionRepresentationMatch(version int, alias string) string {
	if version < 11 {
		return ` AND ?=''`
	}
	return ` AND coalesce((SELECT m.mime FROM companion_representation_mimes m WHERE m.asset_id=` + alias + `.asset_id),'')=?`
}
func (a companionAsset) representationMIME() string {
	if a.representation != "" {
		return a.representation
	}
	return a.mime
}
func companionVersionID(a companionAsset, hash, effective string) string {
	key := "companion-version\x00" + a.id + "\x00" + hash + "\x00" + effective
	if a.representation != "" {
		key += "\x00" + a.representation
	}
	return catalogueDigest([]byte(key))
}
