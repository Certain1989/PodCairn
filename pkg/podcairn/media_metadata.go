package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Passthrough cannot remove metadata. Admit only explicitly inspected text and
// pictures, and fail closed when strict metadata policy would require rewriting.
type passthroughMetadata struct {
	ctx      context.Context
	meta     *PodcastMeta
	bytes    int64
	pixels   int64
	pictures int
	chapters map[int]chapterComment
}

// Per-file inspection budgets. Chaptered episodes carry one picture per
// chapter, so the cumulative bounds follow the whole-tag bound rather than
// a single tag item; each picture keeps its own size and dimension bounds.
const maxInspectedPixels = 256_000_000

func (p *passthroughMetadata) budget(n int) error {
	if n < 0 || int64(n) > maxID3TagBytes-p.bytes {
		return errMediaInspectionLimit
	}
	p.bytes += int64(n)
	return p.ctx.Err()
}
func (p *passthroughMetadata) text(s string) bool {
	if p.meta.retentionOnly {
		return utf8.ValidString(s)
	}
	if s == "" {
		return true
	}
	if !utf8.ValidString(s) {
		return false
	}
	return p.meta.metadataClassified && p.meta.descriptiveMetadata && publicTextContext(p.ctx, p.meta, s, "") == s || p.disclosableText(s)
}
func (p *passthroughMetadata) comment(key, value string, flacChannels int) error {
	if len(key) > 64 || !p.text(key) {
		return errMediaMetadata
	}
	upper := strings.ToUpper(key)
	if strings.HasPrefix(upper, "CHAPTER") {
		return p.chapterComment(upper, value)
	}
	switch upper {
	case "WAVEFORMATEXTENSIBLE_CHANNEL_MASK":
		// FLAC's standardized WAVE speaker layout is technical metadata, not
		// arbitrary descriptive text. Require a known, channel-consistent mask.
		if flacChannels == 0 || !strings.HasPrefix(value, "0x") || len(value) < 3 || len(value) > 10 || strings.Trim(value[2:], "0123456789abcdefABCDEF") != "" {
			return errMediaMetadata
		}
		mask, e := strconv.ParseUint(value[2:], 16, 32)
		if e != nil || mask & ^uint64(0x3ffff) != 0 || bits.OnesCount64(mask) != flacChannels {
			return errMediaMetadata
		}
	case "METADATA_BLOCK_PICTURE":
		if len(value) > base64.StdEncoding.EncodedLen(maxTagBytes) {
			return errMediaMetadata
		}
		raw, e := base64.StdEncoding.Strict().DecodeString(value)
		if e != nil {
			return errMediaMetadata
		}
		return p.flacPicture(raw)
	case "DESCRIPTION", "COMMENT":
		if !p.notes(value) {
			return errMediaMetadata
		}
		return nil
	case "TITLE", "ARTIST", "ALBUM", "ALBUMARTIST", "DATE", "TRACKNUMBER", "TRACKTOTAL", "TOTALTRACKS", "DISCNUMBER", "DISCTOTAL", "TOTALDISCS", "GENRE", "COMPOSER", "PERFORMER", "COPYRIGHT", "LICENSE", "ENCODER", "ENCODED-BY", "PUBLISHER", "ORGANIZATION", "LANGUAGE", "REPLAYGAIN_TRACK_GAIN", "REPLAYGAIN_TRACK_PEAK", "REPLAYGAIN_ALBUM_GAIN", "REPLAYGAIN_ALBUM_PEAK":
	default:
		if !p.meta.retentionOnly && !p.ownerRule() {
			return errMediaMetadata
		}
	}
	if !p.text(value) {
		return errMediaMetadata
	}
	return nil
}

// Parse a bounded Vorbis-comment block, used by FLAC, Vorbis and Opus. No
// uninspected suffix is returned to the caller (each container defines it).
// Pass the validated channel count for this FLAC stream, or zero for other codecs.
func (p *passthroughMetadata) comments(data []byte, flacChannels int) ([]byte, error) {
	if e := p.budget(len(data)); e != nil {
		return nil, e
	}
	read := func() ([]byte, bool) {
		if len(data) < 4 {
			return nil, false
		}
		n := uint64(binary.LittleEndian.Uint32(data))
		data = data[4:]
		if n > uint64(len(data)) {
			return nil, false
		}
		v := data[:n]
		data = data[n:]
		return v, true
	}
	vendor, ok := read()
	if !ok || (!p.meta.retentionOnly && !p.text(string(vendor))) || len(data) < 4 {
		return nil, errMediaMetadata
	}
	count := binary.LittleEndian.Uint32(data)
	data = data[4:]
	if count > maxID3Frames {
		return nil, errMediaMetadata
	}
	for range count {
		raw, ok := read()
		if !ok {
			return nil, errMediaMetadata
		}
		k, v, ok := strings.Cut(string(raw), "=")
		if !ok {
			return nil, errMediaMetadata
		}
		// A complete, bounded comment record is enough for private retention;
		// public disclosure still requires checking every semantic field.
		// Chapter fields keep their timing/graph checks in both modes.
		if p.meta.retentionOnly && !strings.HasPrefix(strings.ToUpper(k), "CHAPTER") {
			continue
		}
		if e := p.comment(k, v, flacChannels); e != nil {
			return nil, e
		}
	}
	return data, nil
}
func (p *passthroughMetadata) flacPicture(data []byte) error {
	if len(data) < 32 || len(data) > maxTagBytes {
		return errMediaPicture
	}
	read32 := func() (uint32, bool) {
		if len(data) < 4 {
			return 0, false
		}
		v := binary.BigEndian.Uint32(data)
		data = data[4:]
		return v, true
	}
	read := func() ([]byte, bool) {
		n, ok := read32()
		if !ok || uint64(n) > uint64(len(data)) {
			return nil, false
		}
		v := data[:n]
		data = data[n:]
		return v, true
	}
	kind, ok := read32()
	if !ok || kind > 20 {
		return errMediaPicture
	}
	mime, ok := read()
	if !ok {
		return errMediaPicture
	}
	desc, ok := read()
	if !ok || (!p.meta.retentionOnly && !p.text(string(desc))) {
		return errMediaPicture
	}
	w, ok := read32()
	if !ok {
		return errMediaPicture
	}
	h, ok := read32()
	if !ok {
		return errMediaPicture
	}
	// Width, height and depth are advisory; writers such as common podcast
	// production tools leave all three zero. Declared dimensions are still
	// checked against the fully decoded image.
	depth, ok := read32()
	if !ok || depth > 64 {
		return errMediaPicture
	}
	colors, ok := read32()
	if !ok || colors > 256 {
		return errMediaPicture
	}
	img, ok := read()
	if !ok || len(data) != 0 {
		return errMediaPicture
	}
	return p.picture(string(mime), img, int(w), int(h))
}
func (p *passthroughMetadata) picture(mime string, data []byte, w, h int) error {
	if len(data) == 0 || len(data) > maxTagBytes || p.pictures >= maxID3Pictures && !p.meta.retentionOnly {
		return errMediaPicture
	}
	if mime == "-->" && !p.meta.retentionOnly {
		return errMediaLinkedPicture
	}
	before := p.pictures
	e := p.strictPicture(mime, data, w, h)
	if (errors.Is(e, errMediaPicture) || errors.Is(e, errMediaPrivacy) || errors.Is(e, errMediaInspectionLimit)) && p.ctx.Err() == nil && p.ownerRule() {
		// Publisher artwork, its metadata and even an undecodable or very
		// large picture
		// are the publisher's own disclosure. It is delivered unless it
		// carries a private value of this subscription.
		if p.knownPrivate(data) {
			return errMediaPrivacy
		}
		p.pictures = before + 1
		return p.ctx.Err()
	}
	return e
}

func (p *passthroughMetadata) strictPicture(mime string, data []byte, w, h int) error {
	if p.meta.retentionOnly {
		// Bound the original bytes, not the decoded pixels of an image we will
		// never decode or expose. A linked picture is not embedded artwork.
		if mime == "-->" {
			return errMediaPicture
		}
		p.pictures++
		return p.ctx.Err()
	}
	switch mime {
	case "image/png":
		if !p.metadataFreePNG(data) {
			return errMediaPrivacy
		}
	case "image/jpeg":
		if !p.metadataFreeJPEG(data) {
			return errMediaPrivacy
		}
	default:
		return errMediaPicture
	}
	if int64(len(data)) > maxCoverBytes {
		return errMediaPicture
	}
	cfg, kind, e := image.DecodeConfig(bytes.NewReader(data))
	if e != nil || mime != "image/"+kind || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 || w != 0 && cfg.Width != w || h != 0 && cfg.Height != h {
		return errMediaPicture
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > maxInspectedPixels-p.pixels {
		return errMediaInspectionLimit
	}
	if kind == "jpeg" {
		if blocks, e := completeJPEGExtent(bufio.NewReader(bytes.NewReader(data))); e != nil {
			return errMediaPicture
		} else if blocks > maxRasterBlocks {
			return errMediaInspectionLimit
		}
	}
	p.pixels += pixels
	p.pictures++
	return checkPicture(p.ctx, pictureWhole, catalogueDigest(data), errMediaPicture, func() error {
		if e := waitCoverDecode(p.ctx); e != nil {
			return e
		}
		defer coverDecode.Unlock()
		im, actual, e := image.Decode(bytes.NewReader(data))
		if e != nil || actual != kind || im.Bounds().Dx() != cfg.Width || im.Bounds().Dy() != cfg.Height {
			return errMediaPicture
		}
		return p.ctx.Err()
	})
}

// Unknown ancillary chunks are not safe merely because an image decoder
// ignores them. Restrict retained PNG to image-critical and fixed-size colour
// information. Full decoding is still mandatory after this envelope check.
func (p *passthroughMetadata) metadataFreePNG(b []byte) bool {
	if !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
		return false
	}
	b = b[8:]
	count := 0
	for len(b) >= 12 {
		count++
		if count > maxID3Frames {
			return false
		}
		n := uint64(binary.BigEndian.Uint32(b))
		if n > uint64(len(b)-12) {
			return false
		}
		kind := string(b[4:8])
		data := b[8 : 8+n]
		if crc32.ChecksumIEEE(b[4:8+n]) != binary.BigEndian.Uint32(b[8+n:]) {
			return false
		}
		b = b[12+n:]
		switch kind {
		case "IHDR":
			if count != 1 || n != 13 {
				return false
			}
		case "PLTE":
			if n == 0 || n > 768 || n%3 != 0 {
				return false
			}
		case "IDAT":
		case "IEND":
			return n == 0 && len(b) == 0 && count > 2
		case "tRNS":
			if n == 0 || n > 256 {
				return false
			}
		case "gAMA":
			if n != 4 {
				return false
			}
		case "sRGB":
			if n != 1 || data[0] > 3 {
				return false
			}
		case "cHRM":
			if n != 32 {
				return false
			}
		case "eXIf":
			if !p.imageEXIF(data) {
				return false
			}
		case "tEXt", "zTXt":
			at := bytes.IndexByte(data, 0)
			if at < 1 || at > 79 || !p.text(string(data[:at])) {
				return false
			}
			v := data[at+1:]
			if kind == "zTXt" {
				if len(v) < 2 || v[0] != 0 {
					return false
				}
				var ok bool
				v, ok = boundedImageInflate(v[1:])
				if !ok {
					return false
				}
			}
			if !p.imageText(string(v)) {
				return false
			}
		case "iCCP":
			at := bytes.IndexByte(data, 0)
			if at < 1 || at > 79 || at+2 >= len(data) || data[at+1] != 0 || !p.text(string(data[:at])) {
				return false
			}
			profile, ok := boundedImageInflate(data[at+2:])
			if !ok || !p.imageICC(profile) {
				return false
			}
		case "pHYs":
			if n != 9 || data[8] > 1 {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// Only image coding markers and a fixed, thumbnail-free JFIF/Adobe header.
// Follow entropy-coded scans to the next marker, including stuffing/restarts;
// reject appended data, comments, EXIF, ICC and other opaque APP segments.
func (p *passthroughMetadata) metadataFreeJPEG(b []byte) bool {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return false
	}
	b = b[2:]
	scanned := false
	count := 0
	var icc [][]byte
	var iccSize int
	for len(b) >= 2 {
		count++
		if count > maxID3Frames || b[0] != 0xff {
			return false
		}
		for len(b) > 1 && b[1] == 0xff {
			b = b[1:]
		}
		if len(b) < 2 {
			return false
		}
		m := b[1]
		b = b[2:]
		if m == 0xd9 {
			if len(icc) > 0 {
				for _, part := range icc {
					if len(part) == 0 {
						return false
					}
				}
				if !p.imageICC(bytes.Join(icc, nil)) {
					return false
				}
			}
			return scanned && len(b) == 0
		}
		if len(b) < 2 {
			return false
		}
		n := int(binary.BigEndian.Uint16(b))
		if n < 2 || n > len(b) {
			return false
		}
		d := b[2:n]
		b = b[n:]
		switch m {
		case 0xe0:
			if len(d) != 14 || !bytes.HasPrefix(d, []byte("JFIF\x00")) || d[12] != 0 || d[13] != 0 {
				return false
			}
		case 0xe1:
			if !bytes.HasPrefix(d, []byte("Exif\x00\x00")) || !p.imageEXIF(d[6:]) {
				return false
			}
		case 0xe2:
			if len(d) < 15 || !bytes.HasPrefix(d, []byte("ICC_PROFILE\x00")) {
				return false
			}
			idx, total := int(d[12]), int(d[13])
			if idx < 1 || idx > total || total > 64 {
				return false
			}
			if icc == nil {
				icc = make([][]byte, total)
			}
			if len(icc) != total || icc[idx-1] != nil {
				return false
			}
			icc[idx-1] = d[14:]
			iccSize += len(d) - 14
			if iccSize > 2<<20 {
				return false
			}
		case 0xfe:
			if !p.imageText(string(d)) {
				return false
			}
		case 0xee:
			if len(d) != 12 || !bytes.HasPrefix(d, []byte("Adobe")) {
				return false
			}
		case 0xc0, 0xc1, 0xc2, 0xc4, 0xdb, 0xdd:
		case 0xda:
			scanned = true
			for {
				at := bytes.IndexByte(b, 0xff)
				if at < 0 || at+1 >= len(b) {
					return false
				}
				b = b[at:]
				next := b[1]
				if next == 0 || next >= 0xd0 && next <= 0xd7 {
					b = b[2:]
					continue
				}
				break
			}
		default:
			return false
		}
	}
	return false
}
