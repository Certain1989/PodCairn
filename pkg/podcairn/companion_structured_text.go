package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SubRip has no registered media type; publishers and the podcast namespace
// documentation use application/srt besides the two common forms. Archived
// representations use application/x-subrip.
func subtitleMIME(typ string) bool {
	return typ == "text/vtt" || typ == "text/srt" || typ == "application/x-subrip" || typ == "application/srt"
}
func canonicalTranscriptMIME(typ string) string {
	if typ == "text/srt" || typ == "application/srt" {
		return "application/x-subrip"
	}
	if typ == "application/json+transcript" {
		return "application/json"
	}
	return typ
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
	input := io.NewSectionReader(v.f.data(), int64(v.skip), v.f.size-int64(v.skip))
	if v.encoding == "" || v.encoding == "utf-8" {
		return consume(backupContextReader{ctx, input})
	}
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		var e error
		defer func() {
			_ = writer.CloseWithError(e)
			done <- e
		}()
		defer contained("transcript", errMediaHeld, &e)
		checking("transcript")
		e = walkEncodedTranscript(ctx, input, v.encoding, writer)
	}()
	defer reader.Close()
	e := consume(reader)
	_ = reader.Close()
	decodeErr := <-done
	if e != nil && !errors.Is(decodeErr, errCheckFault) {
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
	return &structuredTextProof{proof: transcriptWindowWriter{ctx: ctx, overlap: overlap, check: check, dst: dst, tokenAware: true}}, nil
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

// A single bounded parser qualifies both inline and file-backed subtitles.
// A valid timing line is not enough: every cue must have an identifier (SRT)
// or optional identifier (VTT), ordered endpoints, and a complete payload.
var subtitleTimestamp = regexp.MustCompile(`^(?:([0-9]{2,}):)?([0-5][0-9]):([0-5][0-9])([.,])([0-9]{3})$`)
var subtitleIndex = regexp.MustCompile(`^[0-9]{1,18}$`)
var subtitleSetting = regexp.MustCompile(`^[a-zA-Z0-9.,%_+-]+$`)
var subtitlePercentage = regexp.MustCompile(`^[0-9]{1,3}(?:\.[0-9]{1,8})?%$`)
var subtitleLineNumber = regexp.MustCompile(`^-?[0-9]{1,9}$`)
var subtitleClass = regexp.MustCompile(`^[a-zA-Z0-9_-]+(?:\.[a-zA-Z0-9_-]+)*$`)

func validSubtitlePercentage(s string) bool {
	if !subtitlePercentage.MatchString(s) {
		return false
	}
	n, e := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	return e == nil && n >= 0 && n <= 100
}
func validSubtitleSetting(k, v string) bool {
	value, alignment, hasAlignment := strings.Cut(v, ",")
	switch k {
	case "vertical":
		return v == "rl" || v == "lr"
	case "align":
		return v == "start" || v == "center" || v == "middle" || v == "end" || v == "left" || v == "right"
	case "line":
		return (value == "auto" || subtitleLineNumber.MatchString(value) || validSubtitlePercentage(value)) && (!hasAlignment || alignment == "start" || alignment == "center" || alignment == "end")
	case "position":
		return (value == "auto" || validSubtitlePercentage(value)) && (!hasAlignment || alignment == "line-left" || alignment == "center" || alignment == "line-right" || alignment == "auto")
	case "size":
		return validSubtitlePercentage(v)
	case "region":
		return len(v) <= 128 && subtitleClass.MatchString(v)
	default:
		return false
	}
}

func subtitleMillis(s string, vtt bool) (uint64, bool) {
	m := subtitleTimestamp.FindStringSubmatch(s)
	if m == nil || (!vtt && (m[1] == "" || m[4] != ",")) || (vtt && m[4] != ".") {
		return 0, false
	}
	var h uint64
	if m[1] != "" {
		var e error
		h, e = strconv.ParseUint(m[1], 10, 32)
		if e != nil {
			return 0, false
		}
	}
	minutes, _ := strconv.ParseUint(m[2], 10, 8)
	seconds, _ := strconv.ParseUint(m[3], 10, 8)
	ms, _ := strconv.ParseUint(m[5], 10, 16)
	return ((h*60+minutes)*60+seconds)*1000 + ms, true
}

// A cue keeps its timing and markup state across payload lines. The raw
// document is independently checked for private evidence before delivery.
type subtitleCue struct {
	start, end, last uint64
	stack            []string
}

func (c *subtitleCue) timing(line string, vtt bool, regions map[string]bool) bool {
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[1] != "-->" {
		return false
	}
	a, ok := subtitleMillis(fields[0], vtt)
	b, ok2 := subtitleMillis(fields[2], vtt)
	if !ok || !ok2 || a >= b {
		return false
	}
	if !vtt && len(fields) != 3 {
		return false
	}
	seen := map[string]bool{}
	for _, f := range fields[3:] {
		k, v, ok := strings.Cut(f, ":")
		if !ok || seen[k] || !subtitleSetting.MatchString(v) || !validSubtitleSetting(k, v) || k == "region" && !regions[v] {
			return false
		}
		seen[k] = true
	}
	c.start, c.end, c.last = a, b, a
	return true
}

// Only inert cue markup is supported. Preserve the original bytes and
// check decoded visible text and annotations as well as raw private evidence.
// CSS, arbitrary attributes and external resources are not passed.
func (c *subtitleCue) text(line []byte, vtt bool, p *passthroughMetadata) ([]byte, error) {
	var text []byte
	for len(line) > 0 {
		i := bytes.IndexByte(line, '<')
		if i < 0 {
			text = append(text, line...)
			break
		}
		text = append(text, line[:i]...)
		line = line[i+1:]
		j := bytes.IndexByte(line, '>')
		if j < 0 {
			return nil, errMediaHeld
		}
		tag := string(line[:j])
		line = line[j+1:]
		if vtt {
			if stamp, ok := subtitleMillis(tag, true); ok {
				if stamp <= c.last || stamp >= c.end {
					return nil, errMediaHeld
				}
				c.last = stamp
				continue
			}
		}
		close := strings.HasPrefix(tag, "/")
		tag = strings.TrimPrefix(tag, "/")
		name, annotation := tag, ""
		if i := strings.IndexAny(name, " \t"); i >= 0 {
			name, annotation = name[:i], strings.TrimSpace(name[i:])
		}
		name, classes, hasClasses := strings.Cut(name, ".")
		if close && tag != name || hasClasses && (!vtt || !subtitleClass.MatchString(classes) || !p.notes(classes)) {
			return nil, errMediaHeld
		}
		switch name {
		case "b", "i", "u":
		case "ruby", "rt", "c", "v", "lang":
			if !vtt {
				return nil, errMediaHeld
			}
		default:
			return nil, errMediaHeld
		}
		if !close {
			switch name {
			case "v":
				// Voice text is visible to some clients and is not an
				// arbitrary HTML attribute. Qualify its decoded value.
				if annotation == "" || !p.notes(html.UnescapeString(annotation)) {
					return nil, errMediaHeld
				}
			case "lang":
				if annotation == "" || !validCompanionLanguage(annotation) || !p.notes(annotation) {
					return nil, errMediaHeld
				}
			default:
				if annotation != "" {
					return nil, errMediaHeld
				}
			}
			if len(c.stack) >= 32 {
				return nil, errMediaHeld
			}
			c.stack = append(c.stack, name)
		} else {
			if len(c.stack) == 0 || c.stack[len(c.stack)-1] != name {
				return nil, errMediaHeld
			}
			c.stack = c.stack[:len(c.stack)-1]
		}
	}
	return []byte(html.UnescapeString(string(text))), nil
}

// WebVTT regions are bounded, inert presentation geometry. Validate all
// fields and require each cue reference to identify a previously defined
// region; do not allow arbitrary styling or ambiguous duplicate settings.
func subtitleRegionSetting(k, v string) bool {
	switch k {
	case "id":
		return len(v) <= 128 && subtitleClass.MatchString(v)
	case "width":
		return validSubtitlePercentage(v)
	case "lines":
		n, e := strconv.ParseUint(v, 10, 31)
		return e == nil && n > 0
	case "regionanchor", "viewportanchor":
		a, b, ok := strings.Cut(v, ",")
		return ok && validSubtitlePercentage(a) && validSubtitlePercentage(b)
	case "scroll":
		return v == "up"
	}
	return false
}
func (p *structuredTextProof) finish() error {
	if e := p.flush(); e != nil {
		return e
	}
	return p.proof.finish()
}
func projectSubtitle(ctx context.Context, meta *PodcastMeta, typ string, input io.Reader, dst io.Writer) error {
	proof, e := newStructuredTextProof(ctx, meta, nil)
	if e != nil {
		return e
	}
	overlap, _, e := largePlainTextPolicy(ctx, meta)
	if e != nil {
		return e
	}
	raw := structuredTextProof{proof: transcriptWindowWriter{ctx: ctx, overlap: overlap, tokenAware: true, check: func(b []byte) bool {
		for _, f := range noteDecodedForms(string(b)) {
			if metadataContainsSecret(ctx, meta, strings.ToLower(f)) {
				return false
			}
		}
		return true
	}}}
	if dst == nil {
		dst = io.Discard
	}
	out := &limitWriter{w: dst, remaining: maxCompanionProjectionBytes}
	vtt := typ == "text/vtt"
	reader := bufio.NewReaderSize(input, 64<<10)
	// states: first/header, cue start, timing after ID, cue text, VTT note/region.
	const (
		header   = 0
		cueStart = 1
		needTime = 2
		cueText  = 3
		note     = 4
		region   = 5
	)
	state := cueStart
	first := true
	if vtt {
		state = header
	}
	payload := false
	cues := 0
	var cue subtitleCue
	metadata := &passthroughMetadata{ctx: ctx, meta: meta}
	regions := map[string]bool{}
	var regionFields map[string]string
	finishRegion := func() error {
		id := regionFields["id"]
		if id == "" || regions[id] || len(regions) >= 4096 {
			return errMediaHeld
		}
		regions[id] = true
		return nil
	}
	finishCue := func() error {
		if !payload || len(cue.stack) != 0 {
			return errMediaHeld
		}
		cues++
		payload = false
		return nil
	}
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
			blank := len(bytes.TrimSpace(trim)) == 0
			// What is looked at as it is written. The arrow of a line that proves
			// to be a valid timing holds nothing, and without it both texts are
			// the same for a transcript without markup.
			filtered, written := line, line
			switch state {
			case header:
				if first {
					if !(bytes.Equal(trim, []byte("WEBVTT")) || bytes.HasPrefix(trim, []byte("WEBVTT ")) || bytes.HasPrefix(trim, []byte("WEBVTT\t"))) || bytes.Contains(trim, []byte("-->")) {
						return errMediaHeld
					}
				} else if blank {
					state = cueStart
				} else if bytes.Contains(trim, []byte("-->")) {
					return errMediaHeld
				}
			case cueStart:
				if blank {
					break
				}
				if vtt && (bytes.Equal(trim, []byte("NOTE")) || bytes.HasPrefix(trim, []byte("NOTE ")) || bytes.HasPrefix(trim, []byte("NOTE\t"))) {
					state = note
					break
				}
				if vtt && bytes.Equal(trim, []byte("REGION")) {
					if cues != 0 {
						return errMediaHeld
					}
					regionFields = map[string]string{}
					state = region
					break
				}
				if vtt && cue.timing(string(trim), true, regions) {
					state = cueText
					filtered = bytes.Replace(line, []byte("-->"), []byte(" "), 1)
					written = filtered
					break
				}
				if (!vtt && !subtitleIndex.Match(trim)) || bytes.Contains(trim, []byte("-->")) {
					return errMediaHeld
				}
				state = needTime
			case needTime:
				if !cue.timing(string(trim), vtt, regions) {
					return errMediaHeld
				}
				state = cueText
				filtered = bytes.Replace(line, []byte("-->"), []byte(" "), 1)
				written = filtered
			case cueText:
				if blank {
					if er := finishCue(); er != nil {
						return er
					}
					state = cueStart
					break
				}
				if bytes.Contains(trim, []byte("-->")) {
					return errMediaHeld
				}
				var er error
				filtered, er = cue.text(line, vtt, metadata)
				if er != nil {
					return er
				}
				payload = payload || len(bytes.TrimSpace(filtered)) > 0
			case region:
				if blank {
					if er := finishRegion(); er != nil {
						return er
					}
					state = cueStart
					break
				}
				k, v, ok := strings.Cut(string(trim), ":")
				if !ok || regionFields[k] != "" || !subtitleRegionSetting(k, v) || !metadata.notes(v) {
					return errMediaHeld
				}
				regionFields[k] = v
			case note:
				if blank {
					state = cueStart
				}
				if bytes.Contains(trim, []byte("-->")) {
					return errMediaHeld
				}
			}
			first = false
			if er := raw.add(written); er != nil {
				return er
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
	if state == cueText {
		if e := finishCue(); e != nil {
			return e
		}
	} else if state == needTime || state == header || state == region {
		return errMediaHeld
	}
	if cues == 0 {
		return errMediaHeld
	}
	if e := raw.finish(); e != nil {
		return e
	}
	return proof.finish()
}
func projectLargeSubtitle(ctx context.Context, v companionFilePresentation, dst io.Writer) error {
	return withDecodedTranscript(ctx, v, func(input io.Reader) error { return projectSubtitle(ctx, &v.meta, v.typ, input, dst) })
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
				if hidden == 0 && publisherHiddenElement(t) {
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
		return proof.finish()
	})
}
