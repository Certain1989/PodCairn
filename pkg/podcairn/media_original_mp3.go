package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// Inspect the original MP3 rather than synthesize a replacement tag. Unknown
// frame payloads are not suitable for public delivery merely because an ID3
// reader can skip them. A protected retention pass can keep the intact tag.

func inspectOriginalMPEG(ctx context.Context, f io.ReaderAt, size int64, meta *PodcastMeta, layer int) error {
	return inspectID3WrappedAudio(ctx, f, size, meta, func(ctx context.Context, f io.ReaderAt, start, end int64, offsets map[uint32]bool) (uint64, error) {
		return scanMPEGAudio(ctx, f, start, end, offsets, layer)
	})
}

// The ID3 structure and chapter graph are independent of the framed audio
// codec. Qualify metadata and the complete framed stream together.
func inspectID3WrappedAudio(ctx context.Context, f io.ReaderAt, size int64, meta *PodcastMeta, scan func(context.Context, io.ReaderAt, int64, int64, map[uint32]bool) (uint64, error)) error {
	start, end, frames, err := inspectMP3Tag(f, size)
	if err != nil {
		return err
	}
	p := originalID3{metadata: passthroughMetadata{ctx: ctx, meta: meta}, parser: id3Inspector{frames: len(frames)}}
	var chapters []id3Chapter
	ids := map[string]int{}
	offsets := map[uint32]bool{}
	for _, frame := range frames {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if frame.id != "CHAP" && frame.id != "CTOC" {
			if e := p.frame(frame); e != nil {
				return e
			}
			continue
		}
		if len(chapters) >= maxID3Chapters || frame.opaque && !meta.retentionOnly {
			return errMediaHeld
		}
		c := id3Chapter{kind: frame.id}
		var rest []byte
		c.id, rest, err = id3Element(frame.data)
		if err != nil || !p.metadata.text(c.id) {
			return errMediaHeld
		}
		if _, ok := ids[c.id]; ok {
			return errMediaHeld
		}
		ids[c.id] = len(chapters)
		if c.kind == "CHAP" {
			if len(rest) < 16 {
				return errMediaHeld
			}
			for i := range 2 {
				c.times[i] = binary.BigEndian.Uint32(rest[4*i:])
				c.offsets[i] = binary.BigEndian.Uint32(rest[8+4*i:])
				if c.offsets[i] != unknownChapterOffset {
					offsets[c.offsets[i]] = false
				}
			}
			if c.times[0] >= c.times[1] || c.times[1] == unknownChapterOffset {
				return errMediaHeld
			}
			rest = rest[16:]
		} else {
			if len(rest) < 2 || rest[0]&0xfc != 0 || rest[1] == 0 {
				return errMediaHeld
			}
			c.flags = rest[0]
			n := int(rest[1])
			rest = rest[2:]
			seen := map[string]bool{}
			for range n {
				var child string
				child, rest, err = id3Element(rest)
				if err != nil || seen[child] || !p.metadata.text(child) {
					return errMediaHeld
				}
				seen[child] = true
				c.children = append(c.children, child)
			}
		}
		sub, e := p.parser.parse(rest, frame.version, false, false)
		if e != nil {
			return e
		}
		for _, s := range sub {
			if s.id == "CHAP" || s.id == "CTOC" {
				return errMediaHeld
			}
			if e = p.frame(s); e != nil {
				return e
			}
		}
		chapters = append(chapters, c)
	}
	duration, e := scanAudioOnce(ctx, start, end, offsets, func() (uint64, error) { return scan(ctx, f, start, end, offsets) })
	if e != nil {
		return e
	}
	noteAudioLength(ctx, duration, 1000)
	for _, c := range chapters {
		if uint64(c.times[1]) > duration {
			noteFinding(ctx, findingLateChapter)
		}
	}
	if e = validateChapterGraph(chapters, ids); e != nil {
		return e
	}
	// Offsets are hints from publishers. If not on a frame boundary, the
	// original still has valid audio and timings, but do not qualify it for
	// public distribution until that metadata can be safely handled.
	if !meta.retentionOnly {
		for _, valid := range offsets {
			if !valid {
				return errMediaHeld
			}
		}
	}
	if end != size && !meta.retentionOnly {
		var tag [128]byte
		if _, e = f.ReadAt(tag[:], end); e != nil {
			return errBodyRead
		}
		for _, field := range [][]byte{tag[3:33], tag[33:63], tag[63:93], tag[93:97], tag[97:127]} {
			// ID3v1.1 uses the final two comment bytes for a numeric track.
			if len(field) == 30 && &field[0] == &tag[97] && field[28] == 0 {
				field = field[:28]
			}
			s, _, e := id3String(0, bytes.TrimRight(field, "\x00 "), false)
			if e != nil || !p.metadata.notes(s) {
				return errMediaHeld
			}
		}
	}
	return ctx.Err()
}

type originalID3 struct {
	metadata passthroughMetadata
	parser   id3Inspector
}

// A second UTF-16 field may use the byte order declared by the first one.
func id3FollowingString(enc byte, first, rest []byte) (string, error) {
	if enc == 1 && len(rest) > 0 && (len(rest) < 2 || !(rest[0] == 0xfe && rest[1] == 0xff || rest[0] == 0xff && rest[1] == 0xfe)) {
		if len(first) < 2 {
			return "", errMediaHeld
		}
		rest = append(append([]byte{}, first[:2]...), rest...)
	}
	// Publishers commonly terminate the last text field as well.
	if enc == 1 || enc == 2 {
		for len(rest) >= 2 && rest[len(rest)-1] == 0 && rest[len(rest)-2] == 0 {
			rest = rest[:len(rest)-2]
		}
	} else {
		rest = bytes.TrimRight(rest, "\x00")
	}
	s, _, e := id3String(enc, rest, false)
	return s, e
}

// frame applies the structural allow-list first. A structurally delimited
// frame it does not interpret (an unknown, proprietary or unusual frame) then
// follows the owner rule for opaque publisher metadata. Refusals the owner
// rule itself made (text, links, pictures and their bounds) are final.
func (p *originalID3) frame(f inspectedID3Frame) error {
	e := p.strictFrame(f)
	if !errors.Is(e, errMediaMetadata) || p.metadata.ctx.Err() != nil || !p.metadata.ownerRule() {
		return e
	}
	if id3Interpreted(f.id) {
		// Artwork and text frames have a structural reading and bounds of
		// their own; a frame that fails them is not opaque metadata.
		return e
	}
	if !p.metadata.ownerOpaque(f.data) {
		return errMediaPrivacy
	}
	return nil
}

// id3Interpreted reports whether strictFrame reads the frame's structure
// (artwork, comments, lyrics, user text and URL frames, text and URL frames).
func id3Interpreted(id string) bool {
	switch id {
	case "APIC", "PIC", "COMM", "COM", "USLT", "ULT", "TXXX", "TXX", "WXXX", "WXX":
		return true
	}
	return id[0] == 'T' || id[0] == 'W'
}

func (p *originalID3) strictFrame(f inspectedID3Frame) error {
	if p.metadata.ctx.Err() != nil {
		return p.metadata.ctx.Err()
	}
	if f.opaque && !p.metadata.meta.retentionOnly {
		return errMediaMetadata
	}
	switch f.id {
	case "APIC", "PIC":
		if len(f.data) < 6 {
			return errMediaMetadata
		}
		enc, rest := f.data[0], f.data[1:]
		var mime string
		if f.id == "PIC" {
			switch string(rest[:3]) {
			case "PNG":
				mime = "image/png"
			case "JPG":
				mime = "image/jpeg"
			case "-->":
				if !p.metadata.meta.retentionOnly {
					return errMediaLinkedPicture
				}
				return errMediaMetadata
			default:
				return errMediaMetadata
			}
			rest = rest[3:]
		} else {
			at := bytes.IndexByte(rest, 0)
			if at < 1 || at > 32 {
				return errMediaMetadata
			}
			mime = strings.ToLower(string(rest[:at]))
			rest = rest[at+1:]
		}
		if len(rest) < 2 || rest[0] > 20 {
			return errMediaMetadata
		}
		desc, img, e := id3String(enc, rest[1:], true)
		if e != nil {
			return errMediaMetadata
		}
		if e := p.note(desc); e != nil {
			return e
		}
		return p.metadata.picture(mime, img, 0, 0)
	case "COMM", "COM", "USLT", "ULT":
		if len(f.data) < 5 {
			return errMediaMetadata
		}
		// ISO 639-2 codes are case-insensitive identifiers; publishers and
		// ad-insertion services commonly write them in upper case ("ENG"),
		// and some taggers write NUL or space bytes for an unspecified
		// language. A protected original keeps the publisher's bytes as
		// received, and the owner rule does not judge the code itself.
		for _, b := range f.data[1:4] {
			if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && b != 0 && b != ' ' && !p.metadata.meta.retentionOnly && !p.metadata.ownerRule() {
				return errMediaMetadata
			}
		}
		desc, rest, e := id3String(f.data[0], f.data[4:], true)
		if e != nil {
			return errMediaMetadata
		}
		if e := p.note(desc); e != nil {
			return e
		}
		s, e := id3FollowingString(f.data[0], f.data[4:], rest)
		if e != nil {
			return errMediaMetadata
		}
		return p.note(s)
	case "TXXX", "TXX", "WXXX", "WXX":
		desc, rest, e := id3String(f.data[0], f.data[1:], true)
		if e != nil {
			return errMediaMetadata
		}
		if e := p.note(desc); e != nil {
			return e
		}
		enc := f.data[0]
		if f.id[0] == 'W' {
			enc = 0
		}
		s, e := id3FollowingString(enc, f.data[1:], rest)
		if e != nil {
			return errMediaMetadata
		}
		return p.note(s)
	}
	if f.id[0] == 'T' {
		s, e := id3FollowingString(f.data[0], f.data[1:], f.data[1:])
		if e != nil {
			return errMediaMetadata
		}
		return p.note(s)
	}
	if f.id[0] == 'W' {
		s, e := id3FollowingString(0, f.data, f.data)
		if e != nil {
			return errMediaMetadata
		}
		return p.note(s)
	}
	// Uninterpreted metadata is retained only inside the protected archive.
	if p.metadata.meta.retentionOnly {
		return nil
	}
	return errMediaMetadata
}

// Distinguish a publisher text field that would disclose a protected value
// (for example an episode identifier) from one that is otherwise unqualified.
func (p *originalID3) note(s string) error {
	if p.metadata.notes(s) {
		return nil
	}
	if p.metadata.ownerRule() {
		// The owner rule has already judged this text and its links.
		if len(s) > maxMediaTextBytes || !utf8.ValidString(s) {
			return errMediaMetadata
		}
		return errMediaPrivacy
	}
	m := p.metadata.meta
	if !m.retentionOnly && m.metadataClassified && utf8.ValidString(s) && metadataContainsSecret(p.metadata.ctx, m, strings.ToLower(s)) {
		return errMediaPrivacy
	}
	return errMediaMetadata
}
