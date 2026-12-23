package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// minPlausibleFrames is the least number of matching frames that makes a
	// frame stream recognizable as audio.
	minPlausibleFrames = 16
	// Bound on the header bytes searched for the kind of the streams.
	maxPlausibleHeader = 32 << 20
)

// retainPlausibleMedia decides about a completely received file whose exact
// structure was refused with cause. Publishers serve files with cut frames,
// foreign bytes, damaged tags or unusual headers, and may withdraw them at any
// time. Such a file is kept as a protected original, which is never delivered,
// if it is recognizably audio, whatever type the server declared. Everything
// else keeps the refusal.
func retainPlausibleMedia(ctx context.Context, src *os.File, size int64, reserved string, cause error) (qualifiedMedia, error) {
	format, e := plausibleFormat(ctx, src, size)
	if e != nil {
		if errors.Is(e, errMediaHeld) {
			return qualifiedMedia{}, cause
		}
		return qualifiedMedia{}, e
	}
	q := mediaForFormat(format)
	if named := mediaForFormat(strings.TrimPrefix(filepath.Ext(reserved), ".")); named.format != "" && named.family == q.family {
		// One container has several extensions; an existing name is kept.
		q = named
	}
	if q.format == "" || reserved != "" && !validQualifiedMedia(q.format, reserved) {
		return qualifiedMedia{}, cause
	}
	q.protected, q.protectedReason = true, failureReason(cause)
	if q.protectedReason == "unsupported-content-type" {
		noteFinding(ctx, findingType)
	}
	if !slices.Contains(protectedReasons, q.protectedReason) {
		// The format was recognized after all.
		q.protectedReason = failureReason(errMediaHeld)
	}
	slog.Warn("audio structure not qualified; original kept privately", "format", q.format, "reason", q.protectedReason, "detail", structureDetail(cause))
	return q, nil
}

// plausibleFormat recognizes a supported audio format from its identifying
// header, or from the frames of a stream without one. This is evidence of the
// format, not of an intact file.
func plausibleFormat(ctx context.Context, src *os.File, size int64) (string, error) {
	h := make([]byte, min(size, 1<<10))
	if len(h) < 32 {
		return "", errMediaHeld
	}
	if _, e := src.ReadAt(h, 0); e != nil {
		return "", errBodyRead
	}
	magic := func(at int, s string) bool { return string(h[at:at+len(s)]) == s }
	switch {
	case magic(0, asfHeader):
		return plausibleASF(src, size)
	case magic(0, "\x1a\x45\xdf\xa3"):
		return plausibleMatroska(src, size)
	case magic(0, "wvpk"):
		return "wv", nil
	case magic(0, "#!AMR\n"):
		return "amr", nil
	case magic(0, "#!AMR-WB\n"):
		return "awb", nil
	case magic(0, ".snd"):
		return "au", nil
	case magic(0, "fLaC"):
		return "flac", nil
	case magic(0, "OggS"):
		return plausibleOgg(h)
	case magic(4, "ftyp"), hasMP4FreePrefix(src, size):
		return plausibleMP4(ctx, src, size)
	case magic(0, wave64RIFF):
		return "w64", nil
	case (magic(0, "RIFF") || magic(0, "RIFX") || magic(0, "RF64") || magic(0, "BW64")) && magic(8, "WAVE"):
		return "wav", nil
	case magic(0, "FORM") && (magic(8, "AIFF") || magic(8, "AIFC")):
		return "aiff", nil
	case magic(0, "caff"):
		return "caf", nil
	case hasTTAHeader(src, size):
		return "tta", nil
	}
	return plausibleFrames(ctx, src, size)
}

// plausibleOgg reads the codec from the first packet, which identifies it.
func plausibleOgg(h []byte) (string, error) {
	packet := h[min(len(h), 27+int(h[26])):]
	for _, v := range [...]struct{ magic, format string }{
		{"OpusHead", "opus"}, {"\x01vorbis", "ogg"}, {"Speex   ", "spx"}, {"\x7fFLAC", "oga"},
	} {
		if bytes.HasPrefix(packet, []byte(v.magic)) {
			return v.format, nil
		}
	}
	return "", errMediaHeld
}

func plausibleHeader(src *os.File, at, n int64) ([]byte, error) {
	if n <= 0 || n > maxPlausibleHeader {
		return nil, errMediaHeld
	}
	b := make([]byte, n)
	if _, e := src.ReadAt(b, at); e != nil {
		return nil, errBodyRead
	}
	return b, nil
}

// plausibleASF requires an audio stream and no video stream.
func plausibleASF(src *os.File, size int64) (string, error) {
	const mediaType = "\xcf\x11\xa8\xfd\x00\x80\x5f\x5c\x44\x2b"
	b, e := plausibleHeader(src, 0, min(size, 1<<20))
	if e != nil {
		return "", e
	}
	if !bytes.Contains(b, []byte("\x40\x9e\x69\xf8\x4d\x5b"+mediaType)) || bytes.Contains(b, []byte("\xc0\xef\x19\xbc\x4d\x5b"+mediaType)) {
		return "", errMediaHeld
	}
	return "wma", nil
}

// plausibleMatroska requires an audio codec and no video codec.
func plausibleMatroska(src *os.File, size int64) (string, error) {
	b, e := plausibleHeader(src, 0, min(size, 1<<20))
	if e != nil {
		return "", e
	}
	audio := false
	for i := 0; i+4 <= len(b); i++ {
		// CodecID with a one-byte length.
		if b[i] == 0x86 && b[i+1] > 0x82 && b[i+3] == '_' {
			if b[i+2] == 'V' {
				return "", errMediaHeld
			}
			audio = audio || b[i+2] == 'A'
		}
	}
	if !audio {
		return "", errMediaHeld
	}
	if bytes.Contains(b[:min(len(b), 64)], []byte("webm")) {
		return "webm", nil
	}
	return "mka", nil
}

// plausibleMP4 requires a movie box with an audio track and no common video
// coding. Picture tracks for chapters are ordinary.
func plausibleMP4(ctx context.Context, src *os.File, size int64) (string, error) {
	var h [16]byte
	for at, boxes := int64(0), 0; size-at >= 16 && boxes < 1<<16; boxes++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if _, e := src.ReadAt(h[:], at); e != nil {
			return "", errBodyRead
		}
		n := int64(binary.BigEndian.Uint32(h[:4]))
		switch n {
		case 0:
			n = size - at
		case 1:
			n = int64(min(binary.BigEndian.Uint64(h[8:]), 1<<62))
		}
		if n < 8 {
			break
		}
		if string(h[4:8]) != "moov" {
			at += min(n, size-at)
			continue
		}
		b, e := plausibleHeader(src, at, min(n, size-at))
		if e != nil {
			return "", e
		}
		audio := false
		for p := b; ; {
			i := bytes.Index(p, []byte("hdlr"))
			if i < 0 || len(p)-i < 16 {
				break
			}
			audio = audio || string(p[i+12:i+16]) == "soun"
			p = p[i+4:]
		}
		for p := b; ; {
			i := bytes.Index(p, []byte("stsd"))
			if i < 0 || len(p)-i < 20 {
				break
			}
			switch string(p[i+16 : i+20]) {
			case "avc1", "avc3", "hvc1", "hev1", "vp08", "vp09", "av01", "s263":
				return "", errMediaHeld
			}
			p = p[i+4:]
		}
		if !audio {
			return "", errMediaHeld
		}
		return "m4a", nil
	}
	return "", errMediaHeld
}

// plausibleFrame identifies the frame at the start of h: its format, its
// length, and the properties that stay the same within one stream.
func plausibleFrame(h []byte) (format string, length int, id [2]byte) {
	switch {
	case h[0] == 0xff && h[1]&0xf6 == 0xf0: // ADTS
		if h[2]>>2&15 < 13 {
			return "aac", int(h[3]&3)<<11 | int(h[4])<<3 | int(h[5]>>5), [2]byte{h[1] & 8, h[2] & 0xfc}
		}
	case h[0] == 0xff: // MPEG
		layer := 4 - int(h[1]>>1&3)
		if n := mpegFrameLength(h[:4], layer); n > 0 {
			// Version and layer, then the sample rate.
			return [4]string{"", "mp1", "mp2", "mp3"}[layer], n, [2]byte{h[1] & 0x1e, h[2] & 0x0c}
		}
	case h[0] == 0x0b:
		if f, ok := parseAC3Frame(h); ok {
			format = "ac3"
			if f.enhanced {
				format = "eac3"
			}
			return format, f.size, [2]byte{byte(f.rate / 1000), byte(f.channels)}
		}
	case h[0] == 0x56 && h[1]&0xe0 == 0xe0:
		return "loas", int(h[1]&31)<<8 | int(h[2]) + 3, id
	}
	return "", 0, id
}

// plausibleFrames finds runs of consecutive frames of one kind. Unlike the
// qualifying scans it steps over bytes that belong to no frame, but at least
// three quarters of the file behind a leading tag have to be frames.
func plausibleFrames(ctx context.Context, src *os.File, size int64) (string, error) {
	const header = 7
	const maxFrame = 8<<10 + header
	start := int64(0)
	var tag [10]byte
	if _, e := src.ReadAt(tag[:], 0); e != nil {
		return "", errBodyRead
	}
	if string(tag[:3]) == "ID3" {
		start = int64(len(tag))
		// A damaged tag may state any size. Frames are searched from the tag
		// header onwards when the size cannot be right.
		if n, ok := syncSafe(tag[6:]); ok && n <= maxID3TagBytes && start+n < size {
			start += n
		}
	}
	r := bufio.NewReaderSize(io.NewSectionReader(src, start, size-start), 64<<10)
	var format string
	var frames int
	var id [2]byte
	var covered int64
	linked := false // the previous frame ended exactly here
	for steps := 0; ; steps++ {
		if steps%4096 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		h, e := r.Peek(header)
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", errBodyRead
		}
		if f, n, k := plausibleFrame(h); n > 3 && n <= maxFrame && (frames == 0 || f == format && k == id) {
			next, e := r.Peek(n + header)
			if e != nil && e != io.EOF {
				return "", errBodyRead
			}
			follows := false
			if e == nil {
				nf, _, nk := plausibleFrame(next[n:])
				follows = nf == f && nk == k
			}
			if len(next) >= n && (linked || follows) {
				format, id = f, k
				frames++
				covered += int64(n)
				linked = follows
				if _, e = r.Discard(n); e != nil {
					return "", errBodyRead
				}
				continue
			}
		}
		linked = false
		if frames < minPlausibleFrames {
			// Too short a run to settle on: other data can resemble a few
			// frames, so the next run may be of another kind.
			frames, covered = 0, 0
		}
		if _, e = r.Discard(1); e != nil {
			return "", errBodyRead
		}
	}
	if frames < minPlausibleFrames || covered < (size-start)/4*3 {
		return "", errMediaHeld
	}
	return format, nil
}
