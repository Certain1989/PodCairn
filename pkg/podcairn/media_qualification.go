package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// A response declaration constrains the possible container; it never proves
// what the response contains. Empty means no usable declaration (generic).
type mediaFamily string

var errMediaUnrecognized = fmt.Errorf("unrecognized audio representation: %w", errMediaHeld)

var (
	errMediaMetadata = fmt.Errorf("metadata field not qualified: %w", errMediaHeld)
	errMediaPicture  = fmt.Errorf("embedded artwork not qualified: %w", errMediaHeld)
	// A linked picture makes players fetch an external resource. It is an
	// active reference, not publisher material, so the owner rule never admits it.
	errMediaLinkedPicture   = fmt.Errorf("linked picture: %w", errMediaPicture)
	errMediaCodec           = fmt.Errorf("codec configuration not qualified: %w", errMediaHeld)
	errMediaPrivacy         = fmt.Errorf("metadata disclosure not qualified: %w", errMediaHeld)
	errMediaTag             = fmt.Errorf("leading tag not qualified: %w", errMediaHeld)
	errMediaFrames          = fmt.Errorf("audio frame sequence not qualified: %w", errMediaHeld)
	errMediaInspectionLimit = fmt.Errorf("media inspection limit exceeded: %w", errMediaHeld)
	errMediaTime            = fmt.Errorf("structure check out of time: %w", errMediaInspectionLimit)
)

const (
	mediaGeneric  mediaFamily = ""
	mediaMP3      mediaFamily = "mp3"
	mediaMPEG     mediaFamily = "mpeg"
	mediaMP1      mediaFamily = "mp1"
	mediaMP2      mediaFamily = "mp2"
	mediaAU       mediaFamily = "au"
	mediaWV       mediaFamily = "wv"
	mediaMatroska mediaFamily = "matroska"
	mediaMP4      mediaFamily = "mp4"
	mediaFLAC     mediaFamily = "flac"
	mediaOgg      mediaFamily = "ogg"
	mediaOggFLAC  mediaFamily = "ogg-flac"
	mediaOpus     mediaFamily = "opus"
	mediaVorbis   mediaFamily = "vorbis"
	mediaSpeex    mediaFamily = "speex"
	mediaWAV      mediaFamily = "wav"
	mediaAAC      mediaFamily = "aac"
	mediaAC3      mediaFamily = "ac3"
	mediaEAC3     mediaFamily = "eac3"
	mediaAMR      mediaFamily = "amr"
	mediaAMRWB    mediaFamily = "amr-wb"
	mediaAIFF     mediaFamily = "aiff"
	mediaCAF      mediaFamily = "caf"
	mediaTTA      mediaFamily = "tta"
	mediaASF      mediaFamily = "asf"
)

// Qualified media is returned only after the final bytes have been inspected
// and written successfully. Keep this common to acquisition and repair.
type qualifiedMedia struct {
	family            mediaFamily
	extension         string
	format            string
	protected         bool
	protectedReason   string
	selectedAlternate string
	receipt           *mediaReceipt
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
	case "audio/mpeg", "audio/x-mpeg":
		return mediaMPEG, nil
	case "audio/mp1":
		return mediaMP1, nil
	case "audio/mp2", "audio/mpeg2":
		return mediaMP2, nil
	case "audio/webm", "audio/x-matroska", "application/x-matroska", "video/webm", "video/x-matroska":
		return mediaMatroska, nil
	case "audio/wavpack", "audio/x-wavpack":
		return mediaWV, nil
	case "audio/basic", "audio/au", "audio/x-au":
		return mediaAU, nil
	case "audio/mp3", "audio/x-mp3", "audio/mpeg3", "audio/x-mpeg-3":
		return mediaMP3, nil
	case "audio/mp4", "audio/quicktime", "video/quicktime", "audio/m4a", "audio/x-m4a", "audio/m4b", "audio/x-m4b", "application/mp4", "video/mp4", "audio/3gpp", "audio/3gpp2", "video/3gpp", "video/3gpp2":
		return mediaMP4, nil
	case "audio/flac", "audio/x-flac":
		return mediaFLAC, nil
	case "audio/ogg", "application/ogg":
		return mediaOgg, nil
	case "audio/opus":
		return mediaOpus, nil
	case "audio/speex", "audio/x-speex":
		return mediaSpeex, nil
	case "audio/vorbis":
		return mediaVorbis, nil
	case "audio/wav", "audio/wave", "audio/x-wav", "audio/vnd.wave", "audio/w64", "audio/x-w64", "audio/x-wave64":
		return mediaWAV, nil
	case "audio/aac", "audio/aacp", "audio/x-aac", "audio/mp4a-latm":
		return mediaAAC, nil
	case "audio/ac3", "audio/x-ac3":
		return mediaAC3, nil
	case "audio/eac3", "audio/x-eac3":
		return mediaEAC3, nil
	case "audio/amr", "audio/x-amr":
		return mediaAMR, nil
	case "audio/amr-wb", "audio/x-amr-wb":
		return mediaAMRWB, nil
	case "audio/aiff", "audio/x-aiff", "audio/aifc", "audio/x-aifc":
		return mediaAIFF, nil
	case "audio/x-ms-wma", "audio/wma", "audio/asf", "audio/x-ms-asf", "application/vnd.ms-asf", "video/x-ms-asf":
		return mediaASF, nil
	case "audio/tta", "audio/x-tta":
		return mediaTTA, nil
	case "audio/caf", "audio/x-caf":
		return mediaCAF, nil
	default:
		// An unfamiliar audio MIME is not evidence that the file is invalid.
		// Still require independent complete-container qualification.
		if strings.HasPrefix(typ, "audio/") {
			return mediaGeneric, nil
		}
		return mediaGeneric, errMediaType
	}
}

func mediaResponseDeclaration(resp *http.Response) (mediaFamily, error) {
	if resp.StatusCode != http.StatusOK {
		return mediaGeneric, upstreamHTTPFailure(resp)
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
	case "webm", "mka":
		return qualifiedMedia{family: mediaMatroska, extension: "." + format, format: format}
	case "wv":
		return qualifiedMedia{family: mediaWV, extension: ".wv", format: format}
	case "au":
		return qualifiedMedia{family: mediaAU, extension: ".au", format: format}
	case "mp1":
		return qualifiedMedia{family: mediaMP1, extension: ".mp1", format: format}
	case "mp2":
		return qualifiedMedia{family: mediaMP2, extension: ".mp2", format: format}
	case "mp3":
		return qualifiedMedia{family: mediaMP3, extension: ".mp3", format: "mp3"}
	case "m4a", "m4b", "mp4", "mov", "3gp", "3g2":
		return qualifiedMedia{family: mediaMP4, extension: "." + format, format: format}
	case "flac":
		return qualifiedMedia{family: mediaFLAC, extension: ".flac", format: "flac"}
	case "oga":
		return qualifiedMedia{family: mediaOggFLAC, extension: ".oga", format: format}
	case "ogg":
		return qualifiedMedia{family: mediaVorbis, extension: ".ogg", format: "ogg"}
	case "spx":
		return qualifiedMedia{family: mediaSpeex, extension: ".spx", format: "spx"}
	case "opus":
		return qualifiedMedia{family: mediaOpus, extension: ".opus", format: "opus"}
	case "wav", "w64":
		return qualifiedMedia{family: mediaWAV, extension: "." + format, format: format}
	case "aac", "loas":
		return qualifiedMedia{family: mediaAAC, extension: "." + format, format: format}
	case "ac3":
		return qualifiedMedia{family: mediaAC3, extension: ".ac3", format: format}
	case "eac3":
		return qualifiedMedia{family: mediaEAC3, extension: ".eac3", format: format}
	case "amr":
		return qualifiedMedia{family: mediaAMR, extension: ".amr", format: format}
	case "awb":
		return qualifiedMedia{family: mediaAMRWB, extension: ".awb", format: format}
	case "aiff":
		return qualifiedMedia{family: mediaAIFF, extension: ".aiff", format: format}
	case "wma", "asf":
		return qualifiedMedia{family: mediaASF, extension: "." + format, format: format}
	case "tta":
		return qualifiedMedia{family: mediaTTA, extension: ".tta", format: format}
	case "caf":
		return qualifiedMedia{family: mediaCAF, extension: ".caf", format: format}
	default:
		return qualifiedMedia{}
	}
}
func validQualifiedMedia(format, name string) bool {
	q := mediaForFormat(format)
	return visibleComponent(name) && q.format != "" && filepath.Ext(name) == q.extension
}
func compatibleDeclaration(declared, actual mediaFamily) bool {
	return declared == mediaGeneric || declared == actual || declared == mediaMPEG && (actual == mediaMP1 || actual == mediaMP2 || actual == mediaMP3) || declared == mediaOgg && (actual == mediaVorbis || actual == mediaOpus || actual == mediaOggFLAC || actual == mediaSpeex)
}
func inspectCatalogueMedia(ctx context.Context, src *os.File, size int64, declared mediaFamily, j catalogueJob) (qualifiedMedia, error) {
	// Only an independently supplied RSS GUID identifies the episode itself;
	// a locator fallback identity is not exempt from private-value checks.
	j.meta.episodeGUID = ""
	if j.ep.IdentityKind == "guid" {
		j.meta.episodeGUID = j.ep.GUID
	}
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
	case n >= 12 && string(h[:12]) == asfHeader[:12]:
		if !compatibleDeclaration(declared, mediaASF) {
			return q, errMediaType
		}
		if e := inspectASF(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		format := "wma"
		if filepath.Ext(j.reserved) == ".asf" {
			format = "asf"
		} else if j.reserved == "" {
			if u, e := url.Parse(j.ep.EnclosureURL); e == nil && strings.EqualFold(path.Ext(u.Path), ".asf") {
				format = "asf"
			}
		}
		q = mediaForFormat(format)
	case n >= 4 && bytes.Equal(h[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}):
		if !compatibleDeclaration(declared, mediaMatroska) {
			return q, errMediaType
		}
		format, e := inspectMatroska(ctx, src, size, &j.meta)
		if e != nil {
			return q, e
		}
		q = mediaForFormat(format)
	case n >= 4 && string(h[:4]) == "wvpk":
		if !compatibleDeclaration(declared, mediaWV) {
			return q, errMediaType
		}
		if e := inspectWavPack(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("wv")
	case n >= 6 && string(h[:6]) == "#!AMR\n" || n >= 9 && string(h[:9]) == "#!AMR-WB\n":
		wide := n >= 9 && string(h[:9]) == "#!AMR-WB\n"
		format := "amr"
		if wide {
			format = "awb"
		}
		q = mediaForFormat(format)
		if !compatibleDeclaration(declared, q.family) {
			return qualifiedMedia{}, errMediaType
		}
		if e := inspectAMR(ctx, src, size, wide); e != nil {
			return qualifiedMedia{}, e
		}
	case n >= 7 && h[0] == 0x0b && h[1] == 0x77:
		frame, ok := parseAC3Frame(h[:])
		if !ok {
			return q, errMediaCodec
		}
		format := "ac3"
		if frame.enhanced {
			format = "eac3"
		}
		q = mediaForFormat(format)
		if !compatibleDeclaration(declared, q.family) {
			return qualifiedMedia{}, errMediaType
		}
		if !j.meta.retentionOnly {
			return qualifiedMedia{}, errMediaMetadata
		}
		if e := inspectRawAC3(ctx, src, size, frame.enhanced); e != nil {
			return qualifiedMedia{}, e
		}
	case n >= 4 && string(h[:4]) == ".snd":
		if !compatibleDeclaration(declared, mediaAU) {
			return q, errMediaType
		}
		if e := inspectAU(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("au")
	case n >= 4 && string(h[:4]) == "fLaC":
		if !compatibleDeclaration(declared, mediaFLAC) {
			return q, errMediaType
		}
		if e := inspectFLAC(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("flac")
	case n >= 4 && string(h[:4]) == "OggS":
		if declared != mediaGeneric && declared != mediaOgg && declared != mediaOpus && declared != mediaVorbis && declared != mediaSpeex {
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
		} else if kind == mediaSpeex {
			q = mediaForFormat("spx")
		} else if kind == mediaOggFLAC {
			q = mediaForFormat("oga")
		} else {
			q = mediaForFormat("ogg")
		}
	case n >= 8 && string(h[4:8]) == "ftyp" || hasMP4FreePrefix(src, size):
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
		if ext != ".3gp" && ext != ".3g2" && ext != ".mov" && (hint == ".m4b" || hint == ".mp4" || hint == ".m4a") {
			ext = hint
		}
		q = mediaForFormat(strings.TrimPrefix(ext, "."))
	case n >= 12 && string(h[:12]) == wave64RIFF[:12]:
		if !compatibleDeclaration(declared, mediaWAV) {
			return q, errMediaType
		}
		if e := inspectWave64(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("w64")
	case n >= 12 && string(h[:4]) == "RIFX" && string(h[8:12]) == "WAVE":
		if !compatibleDeclaration(declared, mediaWAV) {
			return q, errMediaType
		}
		if e := inspectRIFXPCM8(ctx, src, size); e != nil {
			return q, e
		}
		q = mediaForFormat("wav")
	case n >= 12 && (string(h[:4]) == "RIFF" || string(h[:4]) == "RF64" || string(h[:4]) == "BW64") && string(h[8:12]) == "WAVE":
		if !compatibleDeclaration(declared, mediaWAV) {
			return q, errMediaType
		}
		if e := inspectWAV(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("wav")
	case n >= 3 && h[0] == 0x56 && h[1]&0xe0 == 0xe0:
		if !compatibleDeclaration(declared, mediaAAC) {
			return q, errMediaType
		}
		if e := inspectLOAS(ctx, src, size); e != nil {
			return q, e
		}
		q = mediaForFormat("loas")
	case n >= 10 && string(h[:3]) == "ID3" && hasTaggedADTS(src, size):
		if !compatibleDeclaration(declared, mediaAAC) {
			return q, errMediaType
		}
		if e := inspectID3WrappedAudio(ctx, src, size, &j.meta, scanADTS); e != nil {
			return q, e
		}
		q = mediaForFormat("aac")
	case n >= 7 && h[0] == 0xff && h[1]&0xf6 == 0xf0:
		if !compatibleDeclaration(declared, mediaAAC) {
			return q, errMediaType
		}
		if e := inspectADTS(ctx, src, size); e != nil {
			return q, e
		}
		q = mediaForFormat("aac")
	case n >= 12 && string(h[:4]) == "FORM" && (string(h[8:12]) == "AIFF" || string(h[8:12]) == "AIFC"):
		if !compatibleDeclaration(declared, mediaAIFF) {
			return q, errMediaType
		}
		if e := inspectAIFF(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("aiff")
	case n >= 4 && string(h[:4]) == "TTA1" || n >= 10 && string(h[:3]) == "ID3" && hasTTAHeader(src, size):
		if !compatibleDeclaration(declared, mediaTTA) {
			return q, errMediaType
		}
		if e := inspectTTA(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("tta")
	case n >= 8 && string(h[:4]) == "caff":
		if !compatibleDeclaration(declared, mediaCAF) {
			return q, errMediaType
		}
		if e := inspectCAF(ctx, src, size, &j.meta); e != nil {
			return q, e
		}
		q = mediaForFormat("caf")
	default:
		if declared == mediaGeneric && string(h[:3]) != "ID3" && !(h[0] == 0xff && h[1]&0xe0 == 0xe0) {
			return q, errMediaUnrecognized
		}
		layer, e := originalMPEGLayer(src, size)
		if e != nil {
			return q, e
		}
		q = mediaForFormat([4]string{"", "mp1", "mp2", "mp3"}[layer])
		if !compatibleDeclaration(declared, q.family) {
			return qualifiedMedia{}, errMediaType
		}
		if e = inspectOriginalMPEG(ctx, src, size, &j.meta, layer); e != nil {
			return qualifiedMedia{}, e
		}
	}
	if j.reserved != "" && !validQualifiedMedia(q.format, j.reserved) {
		return qualifiedMedia{}, errMediaHeld
	}
	return q, nil
}

func hasMP4FreePrefix(src *os.File, size int64) bool {
	if size < 28 {
		return false
	}
	var prefix [24]byte
	if _, err := src.ReadAt(prefix[:], 0); err != nil {
		return false
	}
	return binary.BigEndian.Uint32(prefix[:4]) == 16 && string(prefix[4:8]) == "free" && bytes.Equal(prefix[8:16], make([]byte, 8)) && string(prefix[20:24]) == "ftyp"
}

func qualifyCatalogueMedia(ctx context.Context, dst, src *os.File, size int64, declared mediaFamily, j catalogueJob, fault acquisitionFault) (qualifiedMedia, error) {
	scan, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if scan == nil {
		ctx, scan = withAudioScan(ctx, "")
	}
	inspect := func(work context.Context) (qualifiedMedia, error) {
		return inspectCatalogueMedia(work, src, size, declared, j)
	}
	q, e := inspectMediaWithin(ctx, mediaCheckLimit(size), inspect)
	if !j.fullyReceived && slices.Contains(scan.findings, findingCutFrame) {
		return qualifiedMedia{}, errMediaLength
	}
	noteAssessed(ctx, e)
	if errors.Is(e, errMediaHeld) && j.allowProtected && ctx.Err() == nil {
		reason := failureReason(e)
		j.meta.retentionOnly = true
		if !errors.Is(e, errMediaTime) {
			// A second complete check would not be any faster.
			q, e = inspectMediaWithin(ctx, mediaCheckLimit(size), inspect)
		}
		if e == nil {
			q.protected = true
			q.protectedReason = reason
		} else if errors.Is(e, errMediaHeld) && j.fullyReceived && ctx.Err() == nil {
			q, e = retainPlausibleMedia(ctx, src, size, j.reserved, e)
		}
	}
	if e != nil {
		return qualifiedMedia{}, e
	}
	if q.format == "" {
		return qualifiedMedia{}, errMediaHeld
	}
	// Historical tag-named fault hooks now exercise the original-byte copy
	// and readback boundaries. Keep their labels stable for fault tests.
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
