package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// Validate the full UTF-8 stream, including portions that JSON's decoder would
// otherwise accept by replacing malformed bytes. Keep memory independent of
// the length of the original.
func validateCompanionUTF8(ctx context.Context, f *intentFile) error {
	return scanCompanionText(ctx, f, 0, func(b []byte) bool { return bytes.IndexByte(b, 0) < 0 })
}

// Read at most one fixed chunk plus a bounded overlap. Only complete UTF-8
// windows reach check, including the final window and its exact EOF boundary.
func scanCompanionText(ctx context.Context, f *intentFile, overlap int, check func([]byte) bool) error {
	const chunk = 64 << 10
	data := make([]byte, overlap+chunk+2*utf8.UTFMax)
	used := 0
	reader := backupContextReader{ctx, io.NewSectionReader(f.file, 0, f.size)}
	for {
		n, e := io.ReadFull(reader, data[used:used+chunk])
		used += n
		end := used
		if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
			return e
		}
		if e == nil {
			// Carry only a possible partial last codepoint to the next window.
			for i := end - 1; i >= max(0, end-utf8.UTFMax); i-- {
				if utf8.RuneStart(data[i]) {
					if !utf8.FullRune(data[i:end]) {
						end = i
					}
					break
				}
			}
		}
		valid := utf8.Valid(data[:end]) && check(data[:end])
		// A disclosure check may stop at its context deadline. Do not
		// reinterpret an interrupted proof as a completed negative proof.
		if interrupted := ctx.Err(); interrupted != nil {
			return interrupted
		}
		if !valid {
			return errMediaHeld
		}
		if e != nil {
			return ctx.Err()
		}
		start := max(0, end-overlap)
		for start > 0 && start < end && !utf8.RuneStart(data[start]) {
			start--
		}
		copy(data, data[start:used])
		used -= start
	}
}

// Parse a large chapter object one bounded member or chapter at a time.
// A single record gets at most the existing BLOB-sized parse allowance; the
// total number of chapter entries is unchanged. No prefix is mistaken for a
// complete document. Oversized reference strings remain in the original, but
// are recorded as incomplete/restricted evidence rather than truncated URLs.
func largeChapterReferences(ctx context.Context, f *intentFile) ([]chapterReferences, bool, error) {
	if e := validateCompanionUTF8(ctx, f); e != nil {
		return nil, false, e
	}
	input := &io.LimitedReader{R: backupContextReader{ctx, io.NewSectionReader(f.file, 0, f.size)}, N: maxCompanionBytes + 1}
	dec := json.NewDecoder(input)
	dec.UseNumber()
	token := func() (json.Token, error) { input.N = maxCompanionBytes + 1; return dec.Token() }
	raw := func() (json.RawMessage, error) {
		input.N = maxCompanionBytes + 1
		var v json.RawMessage
		e := dec.Decode(&v)
		if e != nil || int64(len(v)) > maxCompanionBytes {
			return nil, errMediaHeld
		}
		return v, nil
	}
	start, e := token()
	if e != nil || start != json.Delim('{') {
		return nil, false, errMediaHeld
	}
	var refs []chapterReferences
	seen, oversize := false, false
	for dec.More() {
		k, e := token()
		name, ok := k.(string)
		if e != nil || !ok || len(name) > maxLocatorBytes {
			return nil, false, errMediaHeld
		}
		if !strings.EqualFold(name, "chapters") {
			if _, e = raw(); e != nil {
				return nil, false, e
			}
			continue
		}
		if seen {
			return nil, false, errMediaHeld
		}
		seen = true
		t, e := token()
		if e != nil || t != json.Delim('[') {
			return nil, false, errMediaHeld
		}
		for dec.More() {
			if len(refs) >= 10000 {
				return nil, false, errMediaHeld
			}
			v, e := raw()
			if e != nil || len(v) == 0 || v[0] != '{' {
				return nil, false, errMediaHeld
			}
			var entry struct {
				URL   json.RawMessage `json:"url"`
				Image json.RawMessage `json:"img"`
			}
			if json.Unmarshal(v, &entry) != nil {
				return nil, false, errMediaHeld
			}
			var ref chapterReferences
			_ = json.Unmarshal(entry.URL, &ref.URL)
			_ = json.Unmarshal(entry.Image, &ref.Image)
			if len(ref.URL) > maxLocatorBytes {
				oversize = true
				ref.URL = ""
			}
			if len(ref.Image) > maxLocatorBytes {
				oversize = true
				ref.Image = ""
			}
			refs = append(refs, ref)
		}
		t, e = token()
		if e != nil || t != json.Delim(']') {
			return nil, false, errMediaHeld
		}
	}
	end, e := token()
	if e != nil || end != json.Delim('}') || len(refs) == 0 {
		return nil, false, errMediaHeld
	}
	// The final read must see the real EOF, not an exhausted member allowance.
	// Drain whitespace without allocating another potentially huge token.
	rest := io.MultiReader(dec.Buffered(), input.R)
	b := bufio.NewReaderSize(rest, 64<<10)
	for {
		c, e := b.ReadByte()
		if e == io.EOF {
			return refs, oversize, ctx.Err()
		}
		if e != nil {
			return nil, false, e
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return nil, false, errMediaHeld
		}
	}
}
