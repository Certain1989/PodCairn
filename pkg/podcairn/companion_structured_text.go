package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

func subtitleMIME(typ string) bool {
	return typ == "text/vtt" || typ == "text/srt" || typ == "application/x-subrip"
}
func htmlTranscriptMIME(typ string) bool { return typ == "text/html" || typ == "application/xhtml+xml" }

// Decode a validated original without retaining another document-sized body.
// Closing the pipe and joining the decoder on every return bounds its lifetime.
func withDecodedTranscript(ctx context.Context, v companionFilePresentation, consume func(io.Reader) error) (result error) {
	defer func() {
		if ctx.Err() != nil {
			result = ctx.Err()
		}
	}()
	input := io.NewSectionReader(v.f.file, int64(v.skip), v.f.size-int64(v.skip))
	if v.encoding == "" || v.encoding == "utf-8" {
		return consume(backupContextReader{ctx, input})
	}
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		e := walkEncodedTranscript(ctx, input, v.encoding, writer)
		_ = writer.CloseWithError(e)
		done <- e
	}()
	e := consume(reader)
	_ = reader.Close()
	decodeErr := <-done
	if e != nil {
		return e
	}
	return decodeErr
}

// Batch disclosure proof input in complete UTF-8 windows. The output is
// still staged privately by the caller and never published on a late failure.
type structuredTextProof struct {
	proof   transcriptWindowWriter
	pending []byte
}

func newStructuredTextProof(ctx context.Context, meta *PodcastMeta, dst io.Writer) (*structuredTextProof, error) {
	overlap, check, e := largePlainTextPolicy(ctx, meta)
	if e != nil {
		return nil, e
	}
	return &structuredTextProof{proof: transcriptWindowWriter{ctx: ctx, overlap: overlap, check: check, dst: dst}}, nil
}
func (p *structuredTextProof) add(data []byte) error {
	if !utf8.Valid(data) {
		return errMediaHeld
	}
	for len(data) > 0 {
		n := min(len(data), 64<<10-len(p.pending))
		for n > 0 && n < len(data) && !utf8.RuneStart(data[n]) {
			n--
		}
		if n == 0 {
			if e := p.flush(); e != nil {
				return e
			}
			continue
		}
		p.pending = append(p.pending, data[:n]...)
		data = data[n:]
		if len(p.pending) >= 64<<10-utf8.UTFMax {
			if e := p.flush(); e != nil {
				return e
			}
		}
	}
	return nil
}
func (p *structuredTextProof) flush() error {
	if len(p.pending) == 0 {
		return nil
	}
	_, e := p.proof.Write(p.pending)
	p.pending = p.pending[:0]
	return e
}

// The only exempted angle bracket in a subtitle is the literal cue timing
// arrow in a bounded, syntactically valid timing line. Preserve line endings
// and complete cue payloads. Active markup and unsupported syntax stay private.
var subtitleTiming = regexp.MustCompile(`^(?:[0-9]{2,}:)?[0-5][0-9]:[0-5][0-9][.,][0-9]{3} --> (?:[0-9]{2,}:)?[0-5][0-9]:[0-5][0-9][.,][0-9]{3}(?:[ \t][^<>]*)?$`)

func projectLargeSubtitle(ctx context.Context, v companionFilePresentation, dst io.Writer) error {
	proof, e := newStructuredTextProof(ctx, &v.meta, nil)
	if e != nil {
		return e
	}
	// The proof checks a filtered timing syntax, but also check private
	// substrings across raw window boundaries before removing the arrow.
	overlap, _, e := largePlainTextPolicy(ctx, &v.meta)
	if e != nil {
		return e
	}
	raw := structuredTextProof{proof: transcriptWindowWriter{ctx: ctx, overlap: overlap, check: func(b []byte) bool {
		lower := strings.ToLower(string(b))
		for i, s := range v.meta.privateMetadata {
			if i%256 == 0 && ctx.Err() != nil {
				return false
			}
			if strings.Contains(lower, s) {
				return false
			}
		}
		return true
	}}}
	if dst == nil {
		dst = io.Discard
	}
	out := &limitWriter{w: dst, remaining: maxCompanionProjectionBytes}
	return withDecodedTranscript(ctx, v, func(input io.Reader) error {
		reader := bufio.NewReaderSize(input, 64<<10)
		first := true
		timing := false
		for {
			if e := ctx.Err(); e != nil {
				return e
			}
			line, e := reader.ReadSlice('\n')
			if e != nil && e != io.EOF {
				return errMediaHeld
			}
			if len(line) > 0 {
				if !utf8.Valid(line) {
					return errMediaHeld
				}
				trim := bytes.TrimRight(line, "\r\n")
				if first && v.typ == "text/vtt" && !(bytes.Equal(trim, []byte("WEBVTT")) || bytes.HasPrefix(trim, []byte("WEBVTT ")) || bytes.HasPrefix(trim, []byte("WEBVTT\t"))) {
					return errMediaHeld
				}
				first = false
				if er := raw.add(line); er != nil {
					return er
				}
				filtered := line
				if bytes.Contains(line, []byte(" --> ")) {
					if !subtitleTiming.Match(trim) {
						return errMediaHeld
					}
					timing = true
					filtered = bytes.Replace(line, []byte(" --> "), []byte(" "), 1)
				}
				if er := proof.add(filtered); er != nil {
					return er
				}
				if _, er := out.Write(line); er != nil {
					return er
				}
			}
			if e == io.EOF {
				break
			}
		}
		if !timing {
			return errMediaHeld
		}
		if e := raw.flush(); e != nil {
			return e
		}
		return proof.flush()
	})
}

// encoding/xml reads a complete token into memory. Supply a ByteReader whose
// allowance is reset only at token boundaries, not at arbitrary input chunks.
// Both token length and token count stay finite independently of file length.
type htmlTokenReader struct {
	r         *bufio.Reader
	remaining int
}

func (r *htmlTokenReader) ReadByte() (byte, error) {
	if r.remaining <= 0 {
		return 0, errMediaHeld
	}
	b, e := r.r.ReadByte()
	if e == nil {
		r.remaining--
	}
	return b, e
}
func (r *htmlTokenReader) Read(b []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, errMediaHeld
	}
	n, e := r.r.Read(b[:min(len(b), r.remaining)])
	r.remaining -= n
	return n, e
}
func projectLargeHTML(ctx context.Context, v companionFilePresentation, dst io.Writer) error {
	if dst == nil {
		dst = io.Discard
	}
	out := &limitWriter{w: dst, remaining: maxCompanionProjectionBytes}
	proof, e := newStructuredTextProof(ctx, &v.meta, out)
	if e != nil {
		return e
	}
	return withDecodedTranscript(ctx, v, func(input io.Reader) error {
		r := &htmlTokenReader{r: bufio.NewReaderSize(io.MultiReader(strings.NewReader("<note>"), input, strings.NewReader("</note>")), 64<<10)}
		d := xml.NewDecoder(r)
		d.Strict = false
		d.AutoClose = xml.HTMLAutoClose
		d.Entity = xml.HTMLEntity
		depth, hidden := 0, 0
		for count := 0; ; count++ {
			if e := ctx.Err(); e != nil {
				return e
			}
			if count > 1_000_000 {
				return errMediaHeld
			}
			r.remaining = 1 << 20
			tok, e := d.Token()
			if e == io.EOF {
				break
			}
			if e != nil {
				return errMediaHeld
			}
			switch t := tok.(type) {
			case xml.StartElement:
				depth++
				if depth > 64 {
					return errMediaHeld
				}
				tag := strings.ToLower(t.Name.Local)
				if hidden == 0 && publisherExcludedElement(tag) {
					hidden = depth
				}
				if hidden == 0 && publisherBlockElement(tag) {
					if e = proof.add([]byte("\n")); e != nil {
						return e
					}
				}
			case xml.EndElement:
				if depth == hidden {
					hidden = 0
				} else if hidden == 0 && publisherBlockElement(strings.ToLower(t.Name.Local)) {
					if e = proof.add([]byte("\n")); e != nil {
						return e
					}
				}
				depth--
				if depth < 0 {
					return errMediaHeld
				}
			case xml.CharData:
				if hidden == 0 {
					if e = proof.add(t); e != nil {
						return e
					}
				}
			case xml.Directive:
				if !strings.EqualFold(strings.TrimSpace(string(t)), "doctype html") {
					return errMediaHeld
				}
			case xml.ProcInst:
				return errMediaHeld
			}
		}
		if depth != 0 || hidden != 0 {
			return errMediaHeld
		}
		return proof.flush()
	})
}
