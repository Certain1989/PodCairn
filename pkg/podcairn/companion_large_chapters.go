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
	return scanCompanionReader(ctx, io.NewSectionReader(f.data(), 0, f.size), overlap, check, nil)
}

// A projection may emit validated bytes, but never repeats the overlapping
// proof window or publishes a partial success. The caller stages the output.
func scanCompanionReader(ctx context.Context, input io.Reader, overlap int, check func([]byte) bool, output io.Writer) error {
	const chunk = 64 << 10
	data := make([]byte, overlap+chunk+2*utf8.UTFMax)
	used, emitted := 0, 0
	reader := backupContextReader{ctx, input}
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
		if output != nil && end > emitted {
			n, writeErr := output.Write(data[emitted:end])
			if writeErr != nil {
				return writeErr
			}
			if n != end-emitted {
				return io.ErrShortWrite
			}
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
		emitted = end - start
	}
}

// Parse a large publisher JSON object one bounded member or array record at
// a time. The same complete-document reader is used for retention and for
// consumer projection; the latter can impose tighter per-record semantics.
func walkLargeCompanionJSON(ctx context.Context, f *intentFile, offset int64, array string, maxEntries int, record func(json.RawMessage) error, member func(string, json.RawMessage) error) (err error) {
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	if offset < 0 || offset >= f.size {
		return errMediaHeld
	}
	if e := scanCompanionReader(ctx, io.NewSectionReader(f.data(), offset, f.size-offset), 0, func(b []byte) bool { return bytes.IndexByte(b, 0) < 0 }, nil); e != nil {
		return e
	}
	return walkLargeCompanionJSONReader(ctx, io.NewSectionReader(f.data(), offset, f.size-offset), array, maxEntries, record, member)
}

func walkLargeCompanionJSONReader(ctx context.Context, src io.Reader, array string, maxEntries int, record func(json.RawMessage) error, member func(string, json.RawMessage) error) (err error) {
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	input := &io.LimitedReader{R: backupContextReader{ctx, src}, N: maxCompanionBytes + 1}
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
		return errMediaHeld
	}
	seen, count := false, 0
	for dec.More() {
		k, e := token()
		name, ok := k.(string)
		if e != nil || !ok || len(name) > maxLocatorBytes {
			return errMediaHeld
		}
		if !strings.EqualFold(name, array) {
			v, e := raw()
			if e != nil {
				return e
			}
			if member != nil {
				if e = member(name, v); e != nil {
					return e
				}
			}
			continue
		}
		if seen {
			return errMediaHeld
		}
		seen = true
		t, e := token()
		if e != nil || t != json.Delim('[') {
			return errMediaHeld
		}
		for dec.More() {
			if count >= maxEntries {
				return errMediaHeld
			}
			v, e := raw()
			if e != nil || len(v) == 0 || v[0] != '{' {
				return errMediaHeld
			}
			if e = record(v); e != nil {
				return e
			}
			count++
		}
		t, e = token()
		if e != nil || t != json.Delim(']') {
			return errMediaHeld
		}
	}
	end, e := token()
	if e != nil || end != json.Delim('}') || count == 0 {
		return errMediaHeld
	}
	// The final read must see the real EOF, not an exhausted member allowance.
	rest := io.MultiReader(dec.Buffered(), input.R)
	b := bufio.NewReaderSize(rest, 64<<10)
	for {
		c, e := b.ReadByte()
		if e == io.EOF {
			return ctx.Err()
		}
		if e != nil {
			return e
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return errMediaHeld
		}
	}
}

// Oversized reference strings remain in the original, but are recorded as
// incomplete/restricted evidence rather than truncated URLs.
func largeChapterReferences(ctx context.Context, f *intentFile) ([]chapterReferences, bool, error) {
	var refs []chapterReferences
	oversize := false
	e := walkLargeCompanionJSON(ctx, f, 0, "chapters", 10000, func(v json.RawMessage) error {
		var entry struct {
			URL   json.RawMessage `json:"url"`
			Image json.RawMessage `json:"img"`
		}
		if json.Unmarshal(v, &entry) != nil {
			return errMediaHeld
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
		return nil
	}, nil)
	if e != nil {
		return nil, false, e
	}
	return refs, oversize, nil
}
