package podcairn

import (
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
)

// A publisher-declared charset or a Unicode BOM is positive encoding evidence.
// Never guess an unlabelled legacy encoding from arbitrary binary bytes.
func transcriptEncoding(prefix []byte, typ string) (string, int, error) {
	_, params, _ := mime.ParseMediaType(typ)
	charset := strings.ToLower(params["charset"])
	switch charset {
	case "utf8":
		charset = "utf-8"
	case "ascii":
		charset = "us-ascii"
	case "latin1", "latin-1", "iso8859-1":
		charset = "iso-8859-1"
	case "cp1252":
		charset = "windows-1252"
	}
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
	if encoding == "iso-8859-1" {
		mapping = charmap.ISO8859_1
	} else if encoding == "windows-1252" {
		mapping = charmap.Windows1252
	}
	if order == nil && mapping == nil && encoding != "us-ascii" {
		return errMediaHeld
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
