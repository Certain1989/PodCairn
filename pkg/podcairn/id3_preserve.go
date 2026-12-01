package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	maxID3Chapters       = 512
	maxID3GraphDepth     = 16
	maxID3Pictures       = 16
	unknownChapterOffset = math.MaxUint32
)

type id3Chapter struct {
	id, normalized, kind string
	times                [2]uint32
	offsets              [2]uint32
	flags                byte
	children             []string
	nested               []byte
}

type id3Preserver struct {
	ctx                 context.Context
	meta                *PodcastMeta
	frames              id3Inspector
	pictures            int
	pixels              int64
	imageBytes          int64
	pictureDescriptions map[string]bool
}

func id3SyncSize(n int) []byte {
	return []byte{byte(n>>21) & 127, byte(n>>14) & 127, byte(n>>7) & 127, byte(n) & 127}
}
func id3Frame(id string, data []byte) []byte {
	out := make([]byte, 10+len(data))
	copy(out, id)
	copy(out[4:8], id3SyncSize(len(data)))
	copy(out[10:], data)
	return out
}
func appendID3Frame(dst []byte, id string, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > maxTagBytes-10-len(dst) {
		return nil, errMediaHeld
	}
	return append(dst, id3Frame(id, data)...), nil
}

func (p *id3Preserver) picture(f inspectedID3Frame) ([]byte, error) {
	if len(f.data) < 6 || p.pictures >= maxID3Pictures || p.ctx.Err() != nil {
		return nil, errMediaHeld
	}
	enc := f.data[0]
	rest := f.data[1:]
	var mime string
	if f.id == "PIC" {
		switch string(rest[:3]) {
		case "PNG":
			mime = "image/png"
		case "JPG":
			mime = "image/jpeg"
		default:
			return nil, errMediaHeld
		}
		rest = rest[3:]
	} else {
		at := bytes.IndexByte(rest, 0)
		if at < 0 || at > 32 {
			return nil, errMediaHeld
		}
		mime = strings.ToLower(string(rest[:at]))
		rest = rest[at+1:]
	}
	if len(rest) < 2 || rest[0] > 20 || mime != "image/jpeg" && mime != "image/png" {
		return nil, errMediaHeld
	} // includes linked pictures
	kind := rest[0]
	desc, img, e := id3String(enc, rest[1:], true)
	if e != nil || len(img) == 0 || int64(len(img)) > maxCoverBytes {
		return nil, errMediaHeld
	}
	if !coverDecode.TryLock() {
		return nil, errBudget
	}
	defer coverDecode.Unlock()
	cfg, format, e := image.DecodeConfig(bytes.NewReader(img))
	if e != nil || mime != "image/"+format || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 {
		return nil, errMediaHeld
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > 16_000_000-p.pixels {
		return nil, errMediaHeld
	}
	p.pixels += pixels
	p.pictures++
	im, actual, e := image.Decode(bytes.NewReader(img))
	if e != nil || actual != format || im.Bounds().Dx() != cfg.Width || im.Bounds().Dy() != cfg.Height {
		return nil, errMediaHeld
	}
	// Re-encode pixels, not source image metadata. Keep the original format
	// and alpha channel for PNG; never fetch or carry an external image URL.
	var clean bytes.Buffer
	w := &limitWriter{w: &clean, remaining: min(maxCoverBytes, int64(maxTagBytes)-p.imageBytes)}
	if format == "png" {
		e = png.Encode(w, im)
	} else {
		e = jpeg.Encode(w, im, &jpeg.Options{Quality: 90})
	}
	if e != nil {
		return nil, errMediaHeld
	}
	if p.ctx.Err() != nil {
		return nil, p.ctx.Err()
	}
	p.imageBytes += int64(clean.Len())
	desc = publicText(p.meta, desc, "")
	// Descriptions are not identities for our output; choose a safe unique
	// label if an unclassifiable/duplicate description would lose a picture.
	if p.pictureDescriptions == nil {
		p.pictureDescriptions = make(map[string]bool)
	}
	if desc == "" || p.pictureDescriptions[desc] {
		for i := p.pictures; ; i++ {
			desc = "Picture " + strconv.Itoa(i)
			if !p.pictureDescriptions[desc] {
				break
			}
		}
	}
	p.pictureDescriptions[desc] = true
	out := append([]byte{3}, mime...)
	out = append(out, 0, kind)
	out = append(out, desc...)
	out = append(out, 0)
	out = append(out, clean.Bytes()...)
	return out, nil
}

func id3Element(data []byte) (string, []byte, error) {
	at := bytes.IndexByte(data, 0)
	if at <= 0 || at > 255 {
		return "", nil, errMediaHeld
	}
	return string(data[:at]), data[at+1:], nil
}

func (p *id3Preserver) chapter(f inspectedID3Frame) (id3Chapter, error) {
	var c id3Chapter
	var e error
	c.kind = f.id
	c.id, f.data, e = id3Element(f.data)
	if e != nil {
		return c, e
	}
	if c.kind == "CHAP" {
		if len(f.data) < 16 {
			return c, errMediaHeld
		}
		for i := range 2 {
			c.times[i] = binary.BigEndian.Uint32(f.data[4*i:])
			c.offsets[i] = binary.BigEndian.Uint32(f.data[8+4*i:])
		}
		if c.times[0] >= c.times[1] || c.times[1] == math.MaxUint32 {
			return c, errMediaHeld
		}
		f.data = f.data[16:]
	} else {
		if len(f.data) < 2 || f.data[0]&0xfc != 0 || f.data[1] == 0 {
			return c, errMediaHeld
		}
		c.flags = f.data[0]
		n := int(f.data[1])
		f.data = f.data[2:]
		seen := map[string]bool{}
		for range n {
			var child string
			child, f.data, e = id3Element(f.data)
			if e != nil || seen[child] {
				return c, errMediaHeld
			}
			seen[child] = true
			c.children = append(c.children, child)
		}
	}
	sub, e := p.frames.parse(f.data, f.version, false, false)
	if e != nil {
		return c, e
	}
	c.nested, e = p.nonChapterFrames(sub, true)
	return c, e
}

// Frame identities are private input. Recreate the graph using deterministic
// local element IDs while retaining times, titles and the TOC child ordering.
func (p *id3Preserver) nonChapterFrames(frames []inspectedID3Frame, nested bool) ([]byte, error) {
	var out []byte
	seen := map[string]bool{}
	for _, f := range frames {
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}
		id := f.id
		var data []byte
		var e error
		switch {
		case id == "PIC" || id == "APIC":
			id = "APIC"
			data, e = p.picture(f)
			if e != nil {
				return nil, e
			}
		case nested && (id == "TIT2" || id == "TIT3"):
			if seen[id] {
				return nil, errMediaHeld
			}
			seen[id] = true
			text, _, e := id3String(f.data[0], f.data[1:], false)
			if e != nil {
				return nil, e
			}
			data = append([]byte{3}, publicText(p.meta, text, "Chapter")...)
		case !nested && (id == "TPOS" || id == "TPA"):
			// Preserve only numeric disc number/total, not arbitrary text. The
			// immutable episode ordinal remains the authoritative track number.
			id = "TPOS"
			if seen[id] {
				return nil, errMediaHeld
			}
			seen[id] = true
			text, _, e := id3String(f.data[0], f.data[1:], false)
			if e != nil {
				return nil, e
			}
			if !validID3Disc(text) || publicText(p.meta, text, "") != text {
				continue
			}
			data = append([]byte{3}, text...)
		case id == "TXXX" || id == "TXX":
			name, value, e := id3String(f.data[0], f.data[1:], true)
			if e != nil {
				return nil, e
			}
			name = strings.ToUpper(name)
			switch name {
			case "REPLAYGAIN_TRACK_GAIN", "REPLAYGAIN_ALBUM_GAIN", "REPLAYGAIN_TRACK_PEAK", "REPLAYGAIN_ALBUM_PEAK":
			default:
				continue
			}
			// A UTF-16 description and value may share a BOM; if the second
			// field has no own BOM use the first one's byte order.
			enc := f.data[0]
			if enc == 1 && len(value) > 0 && (len(value) < 2 || value[0] != 0xff && value[0] != 0xfe) {
				if len(f.data) < 3 {
					return nil, errMediaHeld
				}
				value = append(append([]byte{}, f.data[1:3]...), value...)
			}
			text, _, e := id3String(enc, value, false)
			if e != nil {
				return nil, e
			}
			if !validReplayGain(name, text) || publicText(p.meta, text, "") != strings.TrimSpace(text) {
				continue
			}
			if seen[name] {
				return nil, errMediaHeld
			}
			seen[name] = true
			id = "TXXX"
			data = append([]byte{3}, name...)
			data = append(data, 0)
			data = append(data, text...)
		case id == "CHAP" || id == "CTOC":
			return nil, errMediaHeld // graph frames occur only at top level
		case id[0] == 'T' || id[0] == 'W' || id == "COMM" || id == "COM" || id == "PRIV" || id == "UFID" || id == "UFI" || id == "POPM" || id == "POP" || id == "PCNT" || id == "CNT" || id == "USLT" || id == "ULT":
			// Known nonessential metadata: canonical feed text replaces the old
			// text; never export arbitrary URLs, comments, lyrics or identifiers.
			continue
		default:
			return nil, errMediaHeld // opaque/unqualified metadata
		}
		out, e = appendID3Frame(out, id, data)
		if e != nil {
			return nil, e
		}
	}
	return out, nil
}

func validID3Disc(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) > 2 {
		return false
	}
	var prev uint64
	for _, part := range parts {
		if len(part) > 5 || !decimalIdentifier(part) {
			return false
		}
		n, e := strconv.ParseUint(part, 10, 16)
		if e != nil || n == 0 || n < prev {
			return false
		}
		prev = n
	}
	return true
}
func validReplayGain(name, s string) bool {
	peak := strings.HasSuffix(name, "PEAK")
	v := strings.TrimSpace(s)
	if !peak {
		if !strings.HasSuffix(v, " dB") {
			return false
		}
		v = strings.TrimSuffix(v, " dB")
	}
	if len(v) > 16 || v == "" {
		return false
	}
	for _, r := range v {
		if !(r >= '0' && r <= '9' || r == '.' || r == '+' || r == '-') {
			return false
		}
	}
	x, e := strconv.ParseFloat(v, 64)
	return e == nil && !math.IsNaN(x) && !math.IsInf(x, 0) && ((peak && x >= 0 && x <= 100) || (!peak && x >= -100 && x <= 100))
}

func validateChapterGraph(chapters []id3Chapter, ids map[string]int, duration uint64) error {
	states := make([]byte, len(chapters))
	starts := make([]uint32, len(chapters))
	ends := make([]uint32, len(chapters))
	heights := make([]int, len(chapters))
	tops := 0
	parents := make([]int, len(chapters))
	var visit func(int, int) error
	visit = func(i, depth int) error {
		if depth > maxID3GraphDepth || states[i] == 1 {
			return errMediaHeld
		}
		if states[i] == 2 {
			if depth+heights[i] > maxID3GraphDepth {
				return errMediaHeld
			}
			return nil
		}
		states[i] = 1
		c := chapters[i]
		if c.kind == "CHAP" {
			if uint64(c.times[1]) > duration {
				return errMediaHeld
			}
			starts[i], ends[i] = c.times[0], c.times[1]
		} else {
			starts[i] = math.MaxUint32
			var last uint32
			for j, child := range c.children {
				k, ok := ids[child]
				if !ok {
					return errMediaHeld
				}
				if e := visit(k, depth+1); e != nil {
					return e
				}
				if c.flags&1 != 0 && j > 0 && starts[k] < last {
					return errMediaHeld
				}
				last = starts[k]
				heights[i] = max(heights[i], heights[k]+1)
				starts[i] = min(starts[i], starts[k])
				ends[i] = max(ends[i], ends[k])
			}
		}
		states[i] = 2
		return nil
	}
	for i, c := range chapters {
		if c.kind == "CTOC" && c.flags&2 != 0 {
			tops++
			if tops > 1 {
				return errMediaHeld
			}
		}
		for _, child := range c.children {
			k, ok := ids[child]
			if !ok {
				return errMediaHeld
			}
			parents[k]++
			if parents[k] > 1 {
				return errMediaHeld
			}
		}
		if e := visit(i, 0); e != nil {
			return e
		}
	}
	for i, c := range chapters {
		if c.kind == "CTOC" && c.flags&2 != 0 && parents[i] != 0 {
			return errMediaHeld
		}
	}
	return nil
}

func scanChapterAudio(ctx context.Context, src *os.File, start, end int64, offsets map[uint32]bool) (uint64, error) {
	return scanMPEGAudio(ctx, src, start, end, offsets, 3)
}

func scanMPEGAudio(ctx context.Context, src *os.File, start, end int64, offsets map[uint32]bool, layer int) (uint64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(src, start, end-start), 64<<10)
	var h [4]byte
	var samples uint64
	var rate int
	var version byte
	for pos := start; pos < end; {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if _, ok := offsets[uint32(pos)]; ok {
			offsets[uint32(pos)] = true
		}
		if end-pos < 4 {
			return 0, errMediaHeld
		}
		if _, e := io.ReadFull(r, h[:]); e != nil {
			return 0, errMediaHeld
		}
		n := mpegFrameLength(h[:], layer)
		if n < 4 || int64(n) > end-pos {
			return 0, errMediaHeld
		}
		v := (h[1] >> 3) & 3
		sampleRate := [3]int{44100, 48000, 32000}[(h[2]>>2)&3]
		num := uint64(1152)
		if v != 3 {
			if layer == 3 {
				num = 576
			}
			sampleRate /= 2
			if v == 0 {
				sampleRate /= 2
			}
		}
		if layer == 1 {
			num = 384
		}
		if rate != 0 && (rate != sampleRate || v != version) {
			return 0, errMediaHeld
		}
		rate, version = sampleRate, v
		samples += num
		if _, e := io.CopyN(io.Discard, r, int64(n-4)); e != nil {
			return 0, errMediaHeld
		}
		pos += int64(n)
	}
	if _, ok := offsets[uint32(end)]; ok {
		offsets[uint32(end)] = true
	}
	if rate == 0 {
		return 0, errMediaHeld
	}
	return (samples*1000 + uint64(rate) - 1) / uint64(rate), nil
}

func preserveID3(ctx context.Context, src *os.File, start, end int64, frames []inspectedID3Frame, meta *PodcastMeta, canonical []byte) ([]byte, error) {
	p := id3Preserver{ctx: ctx, meta: meta, frames: id3Inspector{frames: len(frames)}}
	var other []inspectedID3Frame
	var chapters []id3Chapter
	ids := map[string]int{}
	offsets := map[uint32]bool{}
	for _, f := range frames {
		if f.id != "CHAP" && f.id != "CTOC" {
			other = append(other, f)
			continue
		}
		if len(chapters) >= maxID3Chapters {
			return nil, errMediaHeld
		}
		c, e := p.chapter(f)
		if e != nil {
			return nil, e
		}
		if _, exists := ids[c.id]; exists {
			return nil, errMediaHeld
		}
		ids[c.id] = len(chapters)
		c.normalized = "element-" + strconv.Itoa(len(chapters)+1)
		chapters = append(chapters, c)
		if c.kind == "CHAP" {
			for _, o := range c.offsets {
				if o != unknownChapterOffset {
					offsets[o] = false
				}
			}
		}
	}
	extra, e := p.nonChapterFrames(other, false)
	if e != nil {
		return nil, e
	}
	if len(chapters) != 0 {
		duration, e := scanChapterAudio(ctx, src, start, end, offsets)
		if e != nil {
			return nil, e
		}
		if e = validateChapterGraph(chapters, ids, duration); e != nil {
			return nil, e
		}
	}
	// Compute the final tag length before translating source byte offsets.
	// Every offset field occupies four bytes whether known or unknown.
	size := len(canonical) + len(extra)
	for _, c := range chapters {
		size += 10 + len(c.normalized) + 1 + len(c.nested)
		if c.kind == "CHAP" {
			size += 16
		} else {
			size += 2
			for _, child := range c.children {
				size += len(chapters[ids[child]].normalized) + 1
			}
		}
	}
	if size > maxTagBytes {
		return nil, errMediaHeld
	}
	for _, c := range chapters {
		data := append([]byte(c.normalized), 0)
		if c.kind == "CHAP" {
			for _, v := range c.times {
				data = binary.BigEndian.AppendUint32(data, v)
			}
			// An invalid or absent source offset has the specified all-ones
			// representation: consumers use the validated chapter time instead.
			if c.offsets[0] != unknownChapterOffset && c.offsets[1] != unknownChapterOffset && c.offsets[0] > c.offsets[1] {
				return nil, errMediaHeld
			}
			for _, v := range c.offsets {
				out := uint32(unknownChapterOffset)
				if offsets[v] && int64(v) >= start && int64(v) <= end {
					out = uint32(int64(v) - start + int64(size))
				}
				data = binary.BigEndian.AppendUint32(data, out)
			}
		} else {
			data = append(data, c.flags, byte(len(c.children)))
			for _, child := range c.children {
				data = append(data, chapters[ids[child]].normalized...)
				data = append(data, 0)
			}
		}
		data = append(data, c.nested...)
		extra, e = appendID3Frame(extra, c.kind, data)
		if e != nil {
			return nil, e
		}
	}
	out := append(append([]byte{}, canonical...), extra...)
	if len(out) != size {
		return nil, errMediaHeld
	}
	copy(out[6:10], id3SyncSize(size-10))
	return out, nil
}
