package podcairn

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// A response declaration constrains the possible container; it never proves
// what the response contains. Empty means no usable declaration (generic).
type mediaFamily string

const (
	mediaGeneric mediaFamily = ""
	mediaMP3     mediaFamily = "mp3"
	mediaMP4     mediaFamily = "mp4"
	mediaFLAC    mediaFamily = "flac"
	mediaOgg     mediaFamily = "ogg"
	mediaOpus    mediaFamily = "opus"
	mediaVorbis  mediaFamily = "vorbis"
)

// Qualified media is returned only after the final bytes have been inspected
// and written successfully. Keep this common to acquisition and repair.
type qualifiedMedia struct {
	family    mediaFamily
	extension string
	format    string
	tagStatus string
}

func declaredMediaType(h http.Header) (mediaFamily, error) {
	values := h.Values("Content-Type")
	if len(values) == 0 {
		return mediaGeneric, nil
	}
	if len(values) != 1 {
		return mediaGeneric, errMediaType
	}
	if strings.TrimSpace(values[0]) == "" {
		return mediaGeneric, nil
	}
	typ, _, err := mime.ParseMediaType(values[0])
	if err != nil {
		return mediaGeneric, errMediaType
	}
	switch typ {
	case "application/octet-stream", "binary/octet-stream":
		return mediaGeneric, nil
	case "audio/mpeg", "audio/mp3", "audio/x-mp3", "audio/mpeg3", "audio/x-mpeg-3", "audio/x-mpeg":
		return mediaMP3, nil
	case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/m4b", "audio/x-m4b", "application/mp4", "video/mp4":
		return mediaMP4, nil
	case "audio/flac", "audio/x-flac":
		return mediaFLAC, nil
	case "audio/ogg", "application/ogg":
		return mediaOgg, nil
	case "audio/opus":
		return mediaOpus, nil
	case "audio/vorbis":
		return mediaVorbis, nil
	default:
		return mediaGeneric, errMediaType
	}
}

func mediaResponseDeclaration(resp *http.Response) (mediaFamily, error) {
	if resp.StatusCode != http.StatusOK {
		return mediaGeneric, &mediaHTTPFailure{status: resp.StatusCode}
	}
	// A full acquisition never requests a range. A 200 carrying Content-Range
	// is contradictory even if its body and Content-Length appear complete.
	if len(resp.Header.Values("Content-Range")) != 0 {
		return mediaGeneric, errMediaRange
	}
	enc := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(enc) > 1 || len(enc) == 1 && strings.TrimSpace(enc[0]) != "" && !strings.EqualFold(strings.TrimSpace(enc[0]), "identity") {
		return mediaGeneric, errMediaEncoding
	}
	return declaredMediaType(resp.Header)
}

func mediaForFormat(format string) qualifiedMedia {
	switch format {
	case "mp3":
		return qualifiedMedia{mediaMP3, ".mp3", "mp3", "verified"}
	case "m4a", "m4b", "mp4":
		return qualifiedMedia{mediaMP4, "." + format, format, "passthrough"}
	case "flac":
		return qualifiedMedia{mediaFLAC, ".flac", "flac", "passthrough"}
	case "ogg":
		return qualifiedMedia{mediaVorbis, ".ogg", "ogg", "passthrough"}
	case "opus":
		return qualifiedMedia{mediaOpus, ".opus", "opus", "passthrough"}
	default:
		return qualifiedMedia{}
	}
}
func validQualifiedMedia(format, tag, name string) bool {
	q := mediaForFormat(format)
	return q.format != "" && q.tagStatus == tag && filepath.Ext(name) == q.extension
}
func compatibleDeclaration(declared, actual mediaFamily) bool {
	return declared == mediaGeneric || declared == actual || declared == mediaOgg && (actual == mediaVorbis || actual == mediaOpus)
}
func qualifyCatalogueMedia(ctx context.Context, dst, src *os.File, size int64, declared mediaFamily, j catalogueJob, fault acquisitionFault) (qualifiedMedia, error) {
	var h [12]byte
	if size < 4 || size > maxEpisodeBytes {
		return qualifiedMedia{}, errMediaHeld
	}
	n, err := src.ReadAt(h[:], 0)
	if err != nil && err != io.EOF {
		return qualifiedMedia{}, errBodyRead
	}
	var q qualifiedMedia
	switch {
	case n >= 4 && string(h[:4]) == "fLaC":
		if !compatibleDeclaration(declared, mediaFLAC) {
			return q, errMediaType
		}
		if e := inspectFLAC(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("flac")
	case n >= 4 && string(h[:4]) == "OggS":
		if declared != mediaGeneric && declared != mediaOgg && declared != mediaOpus && declared != mediaVorbis {
			return q, errMediaType
		}
		kind, e := inspectOgg(ctx, src, size, &j.meta)
		if e != nil {
			return q, e
		}
		if !compatibleDeclaration(declared, kind) {
			return q, errMediaType
		}
		if kind == mediaOpus {
			q = mediaForFormat("opus")
		} else {
			q = mediaForFormat("ogg")
		}
	case n >= 8 && string(h[4:8]) == "ftyp":
		if !compatibleDeclaration(declared, mediaMP4) {
			return q, errMediaType
		}
		ext, e := inspectMP4(ctx, src, size, &j.meta)
		if e != nil {
			return q, e
		}
		// A locator suffix is only a naming hint after independent container
		// qualification. Existing reservations are immutable.
		hint := ""
		if j.reserved != "" {
			hint = filepath.Ext(j.reserved)
		} else if u, e := url.Parse(j.ep.EnclosureURL); e == nil {
			hint = strings.ToLower(path.Ext(u.Path))
		}
		if hint == ".m4b" || hint == ".mp4" || hint == ".m4a" {
			ext = hint
		}
		q = mediaForFormat(strings.TrimPrefix(ext, "."))
	default:
		if !compatibleDeclaration(declared, mediaMP3) {
			return q, errMediaType
		}
		if e := writeQualifiedMP3WithFault(ctx, dst, src, size, &j.meta, &j.ep, j.ordinal, j.publisher, fault); e != nil {
			return q, e
		}
		q = mediaForFormat("mp3")
	}
	if j.reserved != "" && !validQualifiedMedia(q.format, q.tagStatus, j.reserved) {
		return qualifiedMedia{}, errMediaHeld
	}
	if q.tagStatus == "passthrough" {
		if e := tripAcquisition(fault, "before-tag-write"); e != nil {
			return qualifiedMedia{}, e
		}
		r := io.NewSectionReader(src, 0, size)
		var buf [64 << 10]byte
		for left := size; left > 0; {
			if ctx.Err() != nil {
				return qualifiedMedia{}, ctx.Err()
			}
			n, e := io.ReadFull(r, buf[:min(int64(len(buf)), left)])
			if e != nil {
				return qualifiedMedia{}, errBodyRead
			}
			if written, e := dst.Write(buf[:n]); e != nil || written != n {
				return qualifiedMedia{}, errBodyRead
			}
			left -= int64(n)
		}
		if e := tripAcquisition(fault, "after-tag-prefix"); e != nil {
			return qualifiedMedia{}, e
		}
		if e := tripAcquisition(fault, "before-tag-readback"); e != nil {
			return qualifiedMedia{}, e
		}
		st, e := dst.Stat()
		if e != nil || st.Size() != size {
			return qualifiedMedia{}, errMediaHeld
		}
		var got [64 << 10]byte
		for pos := int64(0); pos < size; {
			if ctx.Err() != nil {
				return qualifiedMedia{}, ctx.Err()
			}
			n := min(int64(len(buf)), size-pos)
			if _, e := src.ReadAt(buf[:n], pos); e != nil {
				return qualifiedMedia{}, errBodyRead
			}
			if _, e := dst.ReadAt(got[:n], pos); e != nil || !bytes.Equal(buf[:n], got[:n]) {
				return qualifiedMedia{}, errMediaHeld
			}
			pos += n
		}
	}
	return q, nil
}

// Request.Response links a redirected request to the response that caused
// it. Keep only bounded private locator context; never include it in errors.
func mediaEffectiveLocators(resp *http.Response, original string) ([]string, error) {
	var effective []string
	req := resp.Request
	for n := 0; req != nil; n++ {
		if n > 5 || req.URL == nil || len(req.URL.String()) > maxLocatorBytes {
			return nil, errOutboundPolicy
		}
		if loc := req.URL.String(); loc != original {
			effective = append(effective, loc)
		}
		if req.Response == nil {
			break
		}
		req = req.Response.Request
	}
	return effective, nil
}
