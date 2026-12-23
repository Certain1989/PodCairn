package podcairn

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"unicode/utf16"
)

// Repairs for a delivered copy never decode or encode audio. They leave out or
// blank what is damaged, or not fit for delivery, around the audio data, and
// every result has to pass the same checks as an intact original. Formats that
// are not listed have no repair: their originals stay private.
//
// Those checks cannot tell what a copy lacks. Each repair therefore states how
// much audio may be missing or silent, or refuses if it cannot tell: where the
// file names more audio than it has, and where audio that a copy cannot contain
// is recognizable.

// mediaRepair collects possible copies, the one that keeps most first.
type mediaRepair struct {
	ctx   context.Context
	src   io.ReaderAt
	size  int64
	job   catalogueJob
	title string
	found []*deliveryRecipe
}

// maxLostAudio bounds the audio in milliseconds that a copy may lack. Chapters
// and transcripts keep the times that they have in the publisher's file, so
// this is also how far they can be off. Players skip the same damage there.
const maxLostAudio = 30_000

// lostAudioLimit is the bound for a copy of the given playing time: a twentieth
// of a short one, and less than usual if the time is not known.
func lostAudioLimit(length int64) int64 {
	if length <= 0 {
		return maxLostAudio / 3
	}
	return min(maxLostAudio, length/20)
}

// maxLostTail bounds what may be cut off behind the last intact part of a
// container.
func maxLostTail(size int64) int64 { return max(64<<10, size/100) }

func repairMedia(ctx context.Context, src io.ReaderAt, size int64, title string, j catalogueJob) ([]*deliveryRecipe, error) {
	h := make([]byte, min(size, 12))
	if len(h) < 12 {
		return nil, errMediaHeld
	}
	if _, e := src.ReadAt(h, 0); e != nil {
		return nil, errBodyRead
	}
	m := &mediaRepair{ctx: ctx, src: src, size: size, job: j, title: title}
	var e error
	switch {
	case string(h[:4]) == "fLaC":
		e = m.flac()
	case string(h[:4]) == "OggS":
		e = m.ogg()
	case string(h[4:8]) == "ftyp" || hasMP4FreePrefix(src, size):
		e = m.mp4()
	case string(h[:4]) == "RIFF" && string(h[8:]) == "WAVE":
		e = m.wav()
	case string(h[:4]) == "FORM" && (string(h[8:]) == "AIFF" || string(h[8:]) == "AIFC"):
		e = m.aiff()
	case bytes.Equal(h[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}):
		e = m.matroska()
	default:
		if _, e = plausibleFormat(ctx, src, size); e == nil {
			e = m.frames()
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return m.found, e
}

func (m *mediaRepair) read(at, n int64) ([]byte, error) {
	if n < 0 || n > maxTagBytes || at < 0 || n > m.size-at {
		return nil, errMediaHeld
	}
	b := make([]byte, n)
	if _, e := m.src.ReadAt(b, at); e != nil {
		return nil, errBodyRead
	}
	return b, nil
}

func (m *mediaRepair) offer(r *deliveryRecipe) {
	if r.size > 0 && !r.identical(m.size) && r.lost <= maxLostAudio {
		m.found = append(m.found, r)
	}
}

// names reports whether one of the words, all of four bytes, occurs from at on.
func (m *mediaRepair) names(at int64, words ...string) (bool, error) {
	w := &frameWindow{src: m.src, size: m.size}
	for steps := 0; m.size-at >= 4; steps++ {
		if m.ctx.Err() != nil {
			return false, m.ctx.Err()
		}
		b := w.peek(at, frameWindowBytes)
		if w.err != nil {
			return false, w.err
		}
		for _, word := range words {
			if bytes.Contains(b, []byte(word)) {
				return true, nil
			}
		}
		at += int64(len(b)) - 3
	}
	return false, nil
}

func (m *mediaRepair) inspector() passthroughMetadata {
	return passthroughMetadata{ctx: m.ctx, meta: &m.job.meta}
}

// frames repairs MP1, MP2, MP3 and ADTS streams, with or without a tag.
func (m *mediaRepair) frames() error {
	h, e := m.read(0, 10)
	if e != nil {
		return e
	}
	start := int64(0)
	tagged := string(h[:3]) == "ID3"
	intact := false
	if tagged {
		start = 10
		if at, _, _, e := inspectMP3Tag(m.src, m.size); e == nil {
			start, intact = at, true
		}
	}
	// A damaged tag can still state its size.
	metadata := start
	if tagged && !intact {
		metadata = m.size
		if n, ok := syncSafe(h[6:]); ok {
			metadata = min(10+n, m.size)
		}
	}
	audio, format, e := repairFrames(m.ctx, m.src, start, metadata, m.size)
	if e != nil {
		return e
	}
	if format == "aac" && !tagged {
		m.offer(audio)
		return nil
	}
	if intact {
		r := &deliveryRecipe{}
		r.keep(0, start)
		r.append(audio)
		m.offer(r)
	}
	var tags []*deliveryRecipe
	if tagged {
		end := start
		for _, p := range audio.parts {
			if p.kind == recipeKeep {
				end = p.offset
				break
			}
		}
		tags = m.cleanTags(h, end)
	}
	for _, tag := range append(tags, titleTag(m.title)) {
		r := &deliveryRecipe{}
		r.append(tag)
		r.append(audio)
		m.offer(r)
	}
	return nil
}

func putSyncSafe(b []byte, n int64) {
	b[0], b[1], b[2], b[3] = byte(n>>21&127), byte(n>>14&127), byte(n>>7&127), byte(n&127)
}

func id3Header(version byte, n int64) []byte {
	b := []byte{'I', 'D', '3', version, 0, 0, 0, 0, 0, 0}
	putSyncSafe(b[6:], n)
	return b
}

func id3FrameHeader(version byte, id string, n int64) []byte {
	b := append([]byte(id), 0, 0, 0, 0, 0, 0)
	switch version {
	case 2:
		return append([]byte(id), byte(n>>16), byte(n>>8), byte(n))
	case 3:
		binary.BigEndian.PutUint32(b[4:], uint32(n))
	default:
		putSyncSafe(b[4:], n)
	}
	return b
}

func titleFrame(title string) []byte {
	b := []byte{1, 0xff, 0xfe}
	for _, v := range utf16.Encode([]rune(title)) {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	return b
}

// titleTag is a tag with nothing but the title that the archive shows.
func titleTag(title string) *deliveryRecipe {
	body := titleFrame(title)
	r := &deliveryRecipe{}
	r.literal(id3Header(3, int64(len(body))+10))
	r.literal(id3FrameHeader(3, "TIT2", int64(len(body))))
	r.literal(body)
	return r
}

// Pictures of a tag whose bytes have to be rewritten are part of the recipe
// and only fit when they are small.
const maxRewrittenFrame = 128 << 10

type cleanFrame struct {
	id    string
	body  *deliveryRecipe
	child bool // a chapter or table of contents
}

// cleanTags rebuilds a leading tag from the frames that are sound and fit for
// delivery, once with the chapters and once without.
func (m *mediaRepair) cleanTags(h []byte, end int64) []*deliveryRecipe {
	version, flags := h[3], h[5]
	n, ok := syncSafe(h[6:])
	if version < 2 || version > 4 || version == 2 && flags&0x40 != 0 {
		return nil
	}
	if !ok || n > end-10 {
		n = end - 10
	}
	data, e := m.read(10, min(n, maxID3TagBytes))
	if e != nil {
		return nil
	}
	// Where the bytes in data are in the file, or -1 once they were changed.
	at := int64(10)
	if version < 4 && flags&0x80 != 0 {
		data, at = bytes.ReplaceAll(data, []byte{0xff, 0}, []byte{0xff}), -1
	}
	if version >= 3 && flags&0x40 != 0 {
		if len(data) < 6 {
			return nil
		}
		skip := int64(binary.BigEndian.Uint32(data)) + 4
		if version == 4 {
			skip, _ = syncSafe(data[:4])
		}
		if skip <= 0 || skip > int64(len(data)) {
			return nil
		}
		data = data[skip:]
		if at >= 0 {
			at += skip
		}
	}
	hlen, idlen := 10, 4
	if version == 2 {
		hlen, idlen = 6, 3
	}
	var frames []cleanFrame
	var literals int64
	titled := false
	for count := 0; len(data) > hlen && count < maxID3Frames; count++ {
		id := string(data[:idlen])
		if !id3FrameID(id) {
			break
		}
		size, ok := m.frameSize(data, version, hlen, idlen)
		if !ok {
			break
		}
		if f, ok := m.cleanFrame(id, data[:int64(hlen)+size], at, version, flags&0x80 != 0, hlen); ok {
			if literals += f.body.literals; f.body.over || literals > maxRecipeBytes {
				return nil
			}
			titled = titled || id == "TIT2" || id == "TT2"
			frames = append(frames, f)
		}
		data = data[int64(hlen)+size:]
		if at >= 0 {
			at += int64(hlen) + size
		}
	}
	if !titled {
		id := "TIT2"
		if version == 2 {
			id = "TT2"
		}
		body := &deliveryRecipe{}
		body.literal(titleFrame(m.title))
		frames = append(frames, cleanFrame{id: id, body: body})
	}
	build := func(chapters bool) *deliveryRecipe {
		tag := &deliveryRecipe{}
		var n int64
		for _, f := range frames {
			if chapters || !f.child {
				n += int64(hlen) + f.body.size
			}
		}
		tag.literal(id3Header(version, n))
		for _, f := range frames {
			if chapters || !f.child {
				tag.literal(id3FrameHeader(version, f.id, f.body.size))
				tag.append(f.body)
			}
		}
		return tag
	}
	return []*deliveryRecipe{build(true), build(false)}
}

func id3FrameID(id string) bool {
	for _, c := range []byte(id) {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return id != ""
}

// frameSize reads the size of the frame at the start of data. Some programs
// write plain numbers where version 4 wants another form; the one that leads to
// the following frame is right.
func (m *mediaRepair) frameSize(data []byte, version byte, hlen, idlen int) (int64, bool) {
	fits := func(n int64) bool {
		if n <= 0 || n > int64(len(data)-hlen) {
			return false
		}
		rest := data[int64(hlen)+n:]
		return len(rest) < hlen || rest[0] == 0 || id3FrameID(string(rest[:idlen]))
	}
	if version == 2 {
		n := int64(data[3])<<16 | int64(data[4])<<8 | int64(data[5])
		return n, fits(n)
	}
	plain := int64(binary.BigEndian.Uint32(data[4:8]))
	if version == 4 {
		if n, ok := syncSafe(data[4:8]); ok && fits(n) {
			return n, true
		}
	}
	return plain, fits(plain)
}

// cleanFrame accepts one frame, header included, if it is sound by itself.
func (m *mediaRepair) cleanFrame(id string, raw []byte, at int64, version byte, unsync bool, hlen int) (cleanFrame, bool) {
	stored := raw[hlen:]
	head := id3FrameHeader(version, id, int64(len(stored)))
	if version > 2 {
		copy(head[8:10], raw[8:10])
	}
	parsed, e := (&id3Inspector{}).parse(append(head, stored...), version, version == 4 && unsync, false)
	if e != nil || len(parsed) != 1 || parsed[0].opaque {
		return cleanFrame{}, false
	}
	body := parsed[0].data
	f := cleanFrame{id: id, body: &deliveryRecipe{}}
	// Unchanged bytes are taken from the original.
	from := int64(-1)
	if at >= 0 && bytes.Equal(body, stored) {
		from = at + int64(hlen)
	}
	emit := func(b []byte, offset int64) bool {
		if from >= 0 && len(b) > 64 {
			f.body.keep(from+offset, from+offset+int64(len(b)))
			return true
		}
		f.body.literal(b)
		return len(b) <= maxRewrittenFrame
	}
	if id != "CHAP" && id != "CTOC" {
		p := originalID3{metadata: m.inspector()}
		return f, p.frame(parsed[0]) == nil && emit(body, 0)
	}
	f.child = true
	name, rest, e := id3Element(body)
	if e != nil {
		return f, false
	}
	fixed := 0
	if id == "CHAP" {
		if len(rest) < 16 {
			return f, false
		}
		// The audio has moved, so a position in the file means nothing.
		fixed = 16
	} else {
		if len(rest) < 2 {
			return f, false
		}
		children := rest[2:]
		for range int(rest[1]) {
			if _, children, e = id3Element(children); e != nil {
				return f, false
			}
		}
		fixed = len(rest) - len(children)
	}
	lead := append([]byte(nil), body[:len(name)+1+fixed]...)
	if id == "CHAP" {
		for i := len(lead) - 8; i < len(lead); i++ {
			lead[i] = 0xff
		}
	}
	f.body.literal(lead)
	offset := int64(len(lead))
	for rest = body[offset:]; len(rest) > hlen && id3FrameID(string(rest[:hlen-6])); {
		n, ok := m.frameSize(rest, version, hlen, hlen-6)
		if !ok {
			break
		}
		part := rest[:int64(hlen)+n]
		sub, e := (&id3Inspector{}).parse(part, version, false, false)
		p := originalID3{metadata: m.inspector()}
		if e == nil && len(sub) == 1 && sub[0].id != "CHAP" && sub[0].id != "CTOC" && p.frame(sub[0]) == nil && !emit(part, offset) {
			return f, false
		}
		offset += int64(len(part))
		rest = rest[len(part):]
	}
	return f, true
}

// flac keeps the stream description, sound pictures and comments, and the seek
// table if it is right.
func (m *mediaRepair) flac() error {
	type block struct {
		kind     byte
		from, to int64
	}
	var blocks []block
	pos := int64(4)
	for last := false; !last; {
		h, e := m.read(pos, 4)
		if e != nil || len(blocks) >= maxID3Frames {
			return errMediaHeld
		}
		last = h[0]&128 != 0
		n := int64(h[1])<<16 | int64(h[2])<<8 | int64(h[3])
		b := block{h[0] & 127, pos + 4, pos + 4 + n}
		if b.to > m.size || (len(blocks) == 0) != (b.kind == 0) {
			return errMediaHeld
		}
		blocks = append(blocks, b)
		pos = b.to
	}
	head, e := m.read(blocks[0].from, blocks[0].to-blocks[0].from)
	if e != nil {
		return e
	}
	info, e := parseFLACStreamInfo(head)
	if e != nil {
		return e
	}
	commented := false
	var kept []block
	var seeks *block
	for _, b := range blocks[1:] {
		if b.kind == 3 && seeks == nil {
			seeks = &b
			continue
		}
		if b.kind != 4 && b.kind != 6 {
			continue
		}
		data, e := m.read(b.from, b.to-b.from)
		if e != nil {
			return e
		}
		p := m.inspector()
		if b.kind == 4 && !commented {
			if rest, e := p.comments(data, info.channels); e == nil && len(rest) == 0 {
				commented, kept = true, append(kept, b)
			}
		} else if b.kind == 6 && p.budget(len(data)) == nil && p.flacPicture(data) == nil {
			kept = append(kept, b)
		}
	}
	end := m.size
	if tail, e := m.read(max(0, m.size-128), min(128, m.size)); e == nil && len(tail) == 128 && string(tail[:3]) == "TAG" && end-128 > pos {
		end -= 128
	}
	build := func(blocks []block, comment bool) {
		r := &deliveryRecipe{}
		r.literal([]byte("fLaC"))
		for i, b := range blocks {
			n := b.to - b.from
			h := []byte{b.kind, byte(n >> 16), byte(n >> 8), byte(n)}
			if i == len(blocks)-1 && !comment {
				h[0] |= 128
			}
			r.literal(h)
			r.keep(b.from, b.to)
		}
		if comment {
			b := commentBody(0, m.title)
			r.literal([]byte{4 | 128, byte(len(b) >> 16), byte(len(b) >> 8), byte(len(b))})
			r.literal(b)
		}
		r.keep(pos, end)
		m.offer(r)
	}
	if seeks != nil {
		build(append([]block{blocks[0], *seeks}, kept...), !commented)
	}
	build(append(blocks[:1:1], kept...), !commented)
	build(blocks[:1], true)
	return nil
}

// commentBody is a Vorbis comment with the title alone. A size other than 0
// asks for exactly that many bytes; blanks in the program name make up for the
// rest, and a body that is too short for the title goes without it.
func commentBody(size int64, title string) []byte {
	entry := []byte("TITLE=" + title)
	need := int64(4 + 4 + 4 + len(entry))
	count := uint32(1)
	if size != 0 && size < need {
		count, need = 0, 8
	}
	if size == 0 {
		size = need
	}
	if size < need {
		return nil
	}
	b := binary.LittleEndian.AppendUint32(nil, uint32(size-need))
	b = append(b, bytes.Repeat([]byte{' '}, int(size-need))...)
	b = binary.LittleEndian.AppendUint32(b, count)
	if count == 1 {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(entry)))
		b = append(b, entry...)
	}
	return b
}

type oggPage struct {
	from, to int64
	b        []byte // the whole page, with its checksum cleared
}

// ogg blanks the comments in place, so that no page moves, and ends a stream
// that was cut off, or has foreign bytes at its end, at its last whole page.
func (m *mediaRepair) ogg() error {
	clean := &deliveryRecipe{} // up to the last rewritten page
	cleaned := int64(0)
	cleanable := true
	var pages []oggPage // of the comment packet being read
	var packet []byte
	var last oggPage // where the stream can end; without its bytes
	var ended bool
	packets, stream, rate := 0, uint32(0), uint64(0)
	granule := uint64(0) // of the latest page that has one
	heard := uint64(0)   // of the page where the stream can end
	begun := false
	w := &frameWindow{src: m.src, size: m.size}
	pos := int64(0)
	for steps := 0; pos < m.size; steps++ {
		if steps%256 == 0 && m.ctx.Err() != nil {
			return m.ctx.Err()
		}
		h := w.peek(pos, 27)
		if len(h) < 27 || string(h[:4]) != "OggS" {
			break
		}
		total := 27 + int(h[26])
		lace := w.peek(pos, total)
		if len(lace) < total {
			break
		}
		laces := append([]byte(nil), lace[27:]...)
		for _, v := range laces {
			total += int(v)
		}
		b := append([]byte(nil), w.peek(pos, total)...)
		if len(b) < total || len(laces) == 0 {
			break
		}
		want := binary.LittleEndian.Uint32(b[22:])
		clear(b[22:26])
		if oggCRC(b) != want {
			break
		}
		if serial := binary.LittleEndian.Uint32(b[14:]); !begun || b[5]&2 != 0 {
			begun, stream, packets, packet, pages = true, serial, 0, nil, nil
			granule, rate = 0, 0
		} else if serial != stream {
			return errMediaHeld
		}
		page := oggPage{pos, pos + int64(total), b}
		if v := binary.LittleEndian.Uint64(b[6:]); v != oggUnfinished {
			granule = v
		}
		if packets < 2 {
			pages = append(pages, page)
			at := 27 + len(laces)
			for _, v := range laces {
				if packets < 2 {
					packet = append(packet, b[at:at+int(v)]...)
				}
				at += int(v)
				if v == 255 {
					continue
				}
				switch packets {
				case 0:
					rate = oggRate(packet)
					pages = pages[:0] // the comment begins on the next one
				case 1:
					text := cleanOggComment(packet, m.title)
					cleanable = cleanable && text != nil && oggPacket(pages, text)
					if cleanable {
						for _, v := range pages {
							binary.LittleEndian.PutUint32(v.b[22:], oggCRC(v.b))
							clean.keep(cleaned, v.from)
							clean.oggPage(v.b)
							cleaned = v.to
						}
					}
					pages = nil
				}
				packets++
				packet = packet[:0]
			}
			if len(packet) > maxTagBytes {
				return errMediaHeld
			}
		}
		if laces[len(laces)-1] < 255 {
			last, heard, ended = oggPage{from: page.from, to: page.to}, granule, b[5]&4 != 0
		}
		pos = page.to
	}
	if w.err != nil {
		return w.err
	}
	if last.to == 0 || m.size-last.to > maxLostTail(m.size) {
		return errMediaHeld
	}
	lost, e := m.oggLoss(pos, stream, max(heard, granule), rate)
	if e != nil {
		return e
	}
	if pos > last.to { // whole pages before a packet without an end
		if granule > heard {
			if rate == 0 || (granule-heard)/rate > maxLostAudio/1000 {
				return errMediaHeld
			}
			lost += int64((granule-heard)*1000/rate) + 1
		}
		lost += oggPacketTime
	}
	build := func(head *deliveryRecipe, at int64) error {
		end := last.to
		if !ended {
			end = last.from
		}
		if at > end {
			return errMediaHeld
		}
		r := &deliveryRecipe{lost: lost}
		r.append(head)
		r.keep(at, end)
		if !ended {
			b, e := m.read(last.from, last.to-last.from)
			if e != nil {
				return e
			}
			b[5] |= 4
			clear(b[22:26])
			binary.LittleEndian.PutUint32(b[22:], oggCRC(b))
			r.literal(b)
		}
		m.offer(r)
		return nil
	}
	if e := build(&deliveryRecipe{}, 0); e != nil || !cleanable {
		return e
	}
	return build(clean, cleaned)
}

const (
	oggUnfinished = 1<<64 - 1 // the granule of a page on which no packet ends
	oggPacketTime = 2_000     // milliseconds, more than usual packets have
)

// oggLoss says how much audio is behind the last whole page, which ends at pos.
// The header of a page that was cut off tells it. Any other page there would
// silently be lost with its audio.
func (m *mediaRepair) oggLoss(pos int64, stream uint32, granule, rate uint64) (int64, error) {
	if pos == m.size {
		return 0, nil
	}
	b, e := m.read(pos, min(m.size-pos, 27+255))
	if e != nil {
		return 0, e
	}
	at := pos
	lost := int64(0)
	if n := min(len(b), 4); n > 0 && string(b[:n]) == "OggS"[:n] {
		if len(b) < 18 || b[5]&2 != 0 || binary.LittleEndian.Uint32(b[14:]) != stream {
			return 0, errMediaHeld
		}
		if len(b) >= 27 {
			total := 27 + int(b[26])
			for _, v := range b[27:min(len(b), total)] {
				total += int(v)
			}
			if int64(total) <= m.size-pos {
				return 0, errMediaHeld // complete, but damaged
			}
		}
		if end := binary.LittleEndian.Uint64(b[6:]); end == oggUnfinished {
			lost = oggPacketTime
		} else if rate == 0 || end < granule || (end-granule)/rate > maxLostAudio/1000 {
			return 0, errMediaHeld
		} else {
			lost = int64((end-granule)*1000/rate) + 1
		}
		at += 4
	}
	more, e := m.names(at, "OggS")
	if e != nil || more {
		return 0, cmp.Or(e, errMediaHeld)
	}
	return lost, nil
}

// oggRate reads the units of a granule per second from the first packet.
func oggRate(packet []byte) uint64 {
	switch {
	case bytes.HasPrefix(packet, []byte("OpusHead")):
		return 48000
	case bytes.HasPrefix(packet, []byte("\x01vorbis")) && len(packet) >= 16:
		return uint64(binary.LittleEndian.Uint32(packet[12:]))
	case bytes.HasPrefix(packet, []byte("Speex   ")) && len(packet) >= 40:
		return uint64(binary.LittleEndian.Uint32(packet[36:]))
	case bytes.HasPrefix(packet, []byte("\x7fFLAC")) && len(packet) >= 13+38:
		return uint64(packet[27])<<12 | uint64(packet[28])<<4 | uint64(packet[29])>>4
	}
	return 0
}

// oggPacket writes a packet back over the pages that it came from. It began on
// the first one of them.
func oggPacket(pages []oggPage, packet []byte) bool {
	for _, page := range pages {
		body := page.b[27+int(page.b[26]):]
		for _, v := range page.b[27 : 27+int(page.b[26])] {
			n := min(int(v), len(packet))
			copy(body, packet[:n])
			body, packet = body[v:], packet[n:]
			if v < 255 {
				break
			}
		}
	}
	return len(packet) == 0
}

// oggPage adds a rewritten page. The blanks of a large picture are not written
// out one by one.
func (r *deliveryRecipe) oggPage(b []byte) {
	for len(b) > 0 {
		at := bytes.Index(b, bytes.Repeat([]byte{' '}, 64))
		if at < 0 {
			r.literal(b)
			return
		}
		r.literal(b[:at])
		n := len(b) - at - len(bytes.TrimLeft(b[at:], " "))
		r.fill(' ', int64(n))
		b = b[at+n:]
	}
}

// cleanOggComment returns a comment packet of the same length with the title
// alone, or nil for a packet of another kind.
func cleanOggComment(packet []byte, title string) []byte {
	lead, tail := []byte{}, []byte{}
	switch {
	case bytes.HasPrefix(packet, []byte("OpusTags")):
		lead = packet[:8]
	case bytes.HasPrefix(packet, []byte("\x03vorbis")):
		lead, tail = packet[:7], []byte{1}
	case len(packet) > 4 && packet[0]&127 == 4 && int(packet[1])<<16|int(packet[2])<<8|int(packet[3]) == len(packet)-4:
		lead = packet[:4] // FLAC in Ogg
	default:
		return nil // Speex has no mark to recognize the packet by
	}
	n := len(packet) - len(lead) - len(tail)
	if n < 8 {
		return nil
	}
	return bytes.Join([][]byte{lead, commentBody(int64(n), title), tail}, nil)
}

type riffChunk struct {
	id       string
	from, to int64 // without header and padding
}

// chunks lists the chunks of a RIFF or AIFF file. The last one may claim more
// than there is.
func (m *mediaRepair) chunks(order binary.ByteOrder, audio string) ([]riffChunk, error) {
	var out []riffChunk
	for pos := int64(12); m.size-pos >= 8; {
		if m.ctx.Err() != nil {
			return nil, m.ctx.Err()
		}
		h, e := m.read(pos, 8)
		if e != nil {
			return nil, e
		}
		id, n := string(h[:4]), int64(order.Uint32(h[4:]))
		if len(out) >= maxID3Frames {
			return nil, errMediaHeld
		}
		for _, c := range h[:4] {
			if c < 0x20 || c > 0x7e {
				return out, nil // foreign bytes at the end
			}
		}
		if id == audio {
			for _, c := range out {
				if c.id == audio {
					return nil, errMediaHeld // a copy has room for one
				}
			}
			if unknownAudioSize(n) {
				n = m.size - pos - 8
			} else if n > m.size-pos-8 {
				return nil, errMediaHeld // the file lacks audio that it names
			}
		}
		if n > m.size-pos-8 {
			return out, nil
		}
		out = append(out, riffChunk{id, pos + 8, pos + 8 + n})
		pos += 8 + n + n%2
	}
	return out, nil
}

// unknownAudioSize recognizes the sizes that programs write while they record
// and don't know the real one: none at all, or the largest possible, sometimes
// less the header.
func unknownAudioSize(n int64) bool {
	return n == 0 || n >= 0xffffff00 || n >= 0x7ffff000 && n <= 0x7fffffff
}

func (r *deliveryRecipe) chunk(order binary.ByteOrder, c riffChunk) {
	n := c.to - c.from
	h := append([]byte(c.id), 0, 0, 0, 0)
	order.PutUint32(h[4:], uint32(n))
	r.literal(h)
	r.keep(c.from, c.to)
	r.fill(0, n%2)
}

// container puts the chunks behind a new file header.
func (m *mediaRepair) container(order binary.ByteOrder, head, typ string, chunks []riffChunk, lost int64) {
	body := &deliveryRecipe{}
	for _, c := range chunks {
		body.chunk(order, c)
	}
	if body.size > 1<<32-16 {
		return
	}
	h := append([]byte(head), 0, 0, 0, 0)
	order.PutUint32(h[4:], uint32(body.size+4))
	r := &deliveryRecipe{lost: lost}
	r.literal(append(h, typ...))
	r.append(body)
	m.offer(r)
}

// pick returns the first chunk of each kind, in the given order.
func pickChunks(chunks []riffChunk, ids ...string) (out []riffChunk) {
	for _, id := range ids {
		for _, c := range chunks {
			if c.id == id {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func (m *mediaRepair) wav() error {
	chunks, e := m.chunks(binary.LittleEndian, "data")
	if e != nil {
		return e
	}
	need := pickChunks(chunks, "fmt ", "data")
	if len(need) != 2 {
		return errMediaHeld
	}
	b, e := m.read(need[0].from, need[0].to-need[0].from)
	if e != nil || len(b) < 16 {
		return errMediaHeld
	}
	w, e := parseWAVFormat(b)
	if e != nil {
		return e
	}
	if w.kind != 0x55 {
		need[1].to -= (need[1].to - need[1].from) % int64(w.block)
	}
	samples, e := w.checkAudio(m.ctx, m.src, need[1].from, need[1].to-need[1].from)
	if e != nil {
		return e
	}
	if samples == 0 {
		return errMediaHeld
	}
	// Bytes behind the last chunk belong to nothing that the file names. They
	// can be audio if the stated size is too small.
	lost := int64(0)
	if rest := m.size - chunks[len(chunks)-1].to - 1; rest > 0 {
		perByte := float64(samples) / float64(need[1].to-need[1].from) / float64(w.rate)
		lost = int64(float64(rest)*perByte*1000) + 1
	}
	var info []riffChunk
	for _, c := range pickChunks(chunks, "LIST") {
		if b, e := m.read(c.from, c.to-c.from); e == nil && len(b) >= 4 {
			if p := m.inspector(); inspectWAVInfo(&p, b) == nil {
				info = []riffChunk{c}
			}
		}
	}
	fact := pickChunks(chunks, "fact")
	if len(fact) == 1 {
		if b, e := m.read(fact[0].from, min(4, fact[0].to-fact[0].from)); e != nil {
			return e
		} else if len(b) == 4 {
			// The file's own count of samples is only left out if it does not
			// name more than there are.
			if n := int64(binary.LittleEndian.Uint32(b)); !unknownAudioSize(n) && uint64(n) > samples {
				return errMediaHeld
			}
		}
	}
	m.container(binary.LittleEndian, "RIFF", "WAVE", append(append(need[:1:1], fact...), append(info, need[1])...), lost)
	m.container(binary.LittleEndian, "RIFF", "WAVE", append(need[:1:1], append(info, need[1])...), lost)
	return nil
}

func (m *mediaRepair) aiff() error {
	h, e := m.read(8, 4)
	if e != nil {
		return e
	}
	chunks, e := m.chunks(binary.BigEndian, "SSND")
	if e != nil {
		return e
	}
	need := pickChunks(chunks, "FVER", "COMM", "SSND")
	// The number of samples in COMM is checked against the size of SSND.
	m.container(binary.BigEndian, "FORM", string(h), need, 0)
	return nil
}

// patched is a copy of the same size in which single ranges are replaced.
type filePatch struct {
	from, to int64
	head     []byte // followed by zeros
}

func (m *mediaRepair) patched(patches []filePatch, end int64) {
	r := &deliveryRecipe{}
	at := int64(0)
	for _, p := range patches {
		r.keep(at, p.from)
		r.literal(p.head)
		r.fill(0, p.to-p.from-int64(len(p.head)))
		at = p.to
	}
	r.keep(at, end)
	m.offer(r)
}

type mp4Place struct {
	kind           string
	from, data, to int64
}

func (m *mediaRepair) mp4Boxes(from, to int64) ([]mp4Place, error) {
	var out []mp4Place
	for pos := from; pos < to; {
		if m.ctx.Err() != nil {
			return nil, m.ctx.Err()
		}
		h, e := m.read(pos, min(16, to-pos))
		if e != nil {
			return nil, e
		}
		if len(h) < 8 || len(out) >= maxID3Frames {
			return out, errMediaHeld
		}
		n, head := int64(mp4U32(h)), int64(8)
		if n == 1 && len(h) == 16 {
			n, head = int64(min(mp4U64(h[8:]), 1<<62)), 16
		} else if n == 0 && to == m.size {
			n = to - pos
		}
		if n < head || n > to-pos {
			return out, errMediaHeld
		}
		out = append(out, mp4Place{string(h[4:8]), pos, pos + head, pos + n})
		pos += n
	}
	return out, nil
}

// mp4 turns boxes that hold no audio into free space of the same size, because
// the sample tables name positions in the file.
func (m *mediaRepair) mp4() error {
	top, e := m.mp4Boxes(0, m.size)
	if e != nil && !isHeld(e) || len(top) == 0 {
		return e
	}
	end := top[len(top)-1].to
	if m.size-end > maxLostTail(m.size) {
		return errMediaHeld
	}
	if audio, e := m.names(end, "mdat", "moof", "moov"); e != nil || audio {
		return cmp.Or(e, errMediaHeld)
	}
	free := func(b mp4Place) filePatch {
		h, _ := m.read(b.from, b.data-b.from)
		if len(h) >= 8 {
			copy(h[4:], "free")
		}
		return filePatch{b.from, b.to, h}
	}
	var unknown, described, chapters []filePatch
	for _, b := range top {
		switch b.kind {
		case "ftyp", "mdat", "moof", "mfra":
		case "moov":
			boxes, e := m.mp4Boxes(b.data, b.to)
			if e != nil {
				return e
			}
			for _, b := range boxes {
				switch b.kind {
				case "mvhd", "mvex":
				case "udta":
					described = append(described, free(b))
				case "trak":
					parts, e := m.mp4Boxes(b.data, b.to)
					if e != nil {
						return e
					}
					if !m.mp4Sound(parts) {
						chapters = append(chapters, free(b))
						continue
					}
					if len(unknown)+len(chapters) > maxRecipeParts/2 {
						return errMediaInspectionLimit
					}
					for _, b := range parts {
						switch b.kind {
						case "tkhd", "edts", "mdia":
						case "tref":
							chapters = append(chapters, free(b))
						default:
							unknown = append(unknown, free(b))
						}
					}
				default:
					unknown = append(unknown, free(b))
				}
			}
		default:
			if b.kind == "free" && b.from == 0 {
				continue
			}
			unknown = append(unknown, free(b))
		}
	}
	offer := func(sets ...[]filePatch) {
		var all []filePatch
		for _, s := range sets {
			all = append(all, s...)
		}
		if len(all) > maxRecipeParts/2 {
			return
		}
		sortPatches(all)
		m.patched(all, end)
	}
	offer(unknown)
	offer(unknown, described)
	offer(unknown, described, chapters)
	return nil
}

func (m *mediaRepair) mp4Sound(track []mp4Place) bool {
	for _, b := range track {
		if b.kind != "mdia" {
			continue
		}
		parts, e := m.mp4Boxes(b.data, b.to)
		if e != nil {
			return false
		}
		for _, b := range parts {
			if b.kind != "hdlr" {
				continue
			}
			h, e := m.read(b.data, min(12, b.to-b.data))
			return e == nil && len(h) == 12 && string(h[8:]) == "soun"
		}
	}
	return false
}

// matroska blanks tags, chapters, attachments and the index of them in place.
func (m *mediaRepair) matroska() error {
	p := ebmlInspector{ctx: m.ctx, f: m.src}
	h, e := p.element(0, m.size)
	if e != nil {
		return e
	}
	seg, e := p.element(h.end, m.size)
	if e != nil || seg.id != 0x18538067 {
		return errMediaHeld
	}
	var patches []filePatch
	for pos := seg.start; pos < seg.end; {
		c, e := p.element(pos, seg.end)
		if e != nil || c.unknown {
			return errMediaHeld
		}
		switch c.id {
		case 0x1254c367, 0x1043a770, 0x1941a469, 0x114d9b74, 0xbf:
			// Void with a size field that fills the element exactly.
			n := c.end - pos
			head := []byte{0xec, 0x80 | byte(n-2)}
			if n >= 128 {
				head = binary.BigEndian.AppendUint64([]byte{0xec}, 1<<56|uint64(n-9))
			}
			if patches = append(patches, filePatch{pos, c.end, head}); len(patches) > maxRecipeParts/2 {
				return errMediaInspectionLimit
			}
		}
		pos = c.end
	}
	m.patched(patches, m.size)
	return nil
}

func isHeld(e error) bool { return errors.Is(e, errMediaHeld) }

func sortPatches(p []filePatch) {
	slices.SortFunc(p, func(a, b filePatch) int { return cmp.Compare(a.from, b.from) })
}
