package podcairn

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Independently qualify the metadata of a hash-verified archived file without
// recovering historical secrets, changing bytes, or trusting its filename.
// A negative result is a policy exclusion; uncertain reads remain errors.
func genericArchiveProof(ctx context.Context, f *intentFile, item rssFile) (bool, error) {
	var before, after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return false, errInspectionUncertain
	}
	var allowed bool
	var e error
	switch item.mime {
	case "audio/mpeg":
		if item.tag == "passthrough" {
			var layer int
			layer, e = originalMPEGLayer(f.file, f.size)
			if e == nil {
				e = inspectOriginalMPEG(ctx, f.file, f.size, &PodcastMeta{}, layer)
			}
			allowed = e == nil
		} else {
			allowed, e = genericMP3Proof(ctx, f, item)
		}
	case "audio/webm", "audio/x-matroska":
		_, e = inspectMatroska(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/x-wavpack":
		e = inspectWavPack(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/basic":
		e = inspectAU(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/wav":
		e = inspectWAV(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/aiff":
		e = inspectAIFF(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/x-caf":
		e = inspectCAF(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/aac":
		e = inspectADTS(ctx, f.file, f.size)
		allowed = e == nil
	case "audio/flac":
		e = inspectFLAC(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/mp4":
		_, e = inspectMP4(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	case "audio/ogg":
		_, e = inspectOgg(ctx, f.file, f.size, &PodcastMeta{})
		allowed = e == nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if unix.Fstat(int(f.file.Fd()), &after) != nil || !statStable(before, after) {
		return false, errInspectionUncertain
	}
	// Passthrough inspection does not distinguish every malformed structure
	// from a read failure. Keep unqualified files excluded; propagate explicit
	// operational errors so clients can retry.
	if e != nil && errors.Is(e, errMediaHeld) {
		return false, nil
	}
	return allowed, e
}

func genericMP3Proof(ctx context.Context, f *intentFile, item rssFile) (bool, error) {
	// Canonical output has a single flagless v2.4 leading tag and no trailing
	// ID3v1. Parse and compare the raw frame serialization; no ignored grouping
	// byte, extension, hidden tag or arbitrary picture description is accepted.
	var h [10]byte
	if _, e := f.file.ReadAt(h[:], 0); e != nil {
		return false, errInspectionUncertain
	}
	if !bytes.Equal(h[:6], []byte{'I', 'D', '3', 4, 0, 0}) {
		return false, nil
	}
	start, end, frames, e := inspectMP3Tag(f.file, f.size)
	if e != nil {
		return false, errInspectionUncertain
	}
	if end != f.size {
		return false, nil
	}
	raw := make([]byte, start-10)
	if _, e = f.file.ReadAt(raw, 10); e != nil {
		return false, errInspectionUncertain
	}
	if !exactGenericFrames(raw, frames) {
		return false, nil
	}
	expected := map[string]string{"TIT2": "Episode", "TALB": "Podcast", "TCON": "Podcast", "TPE1": "", "TRCK": strconv.FormatUint(uint64(item.ordinal), 10)}
	if date, e := time.Parse(time.RFC3339Nano, item.published); e == nil {
		expected["TDRC"] = date.UTC().Format("2006-01-02")
	}
	seen := map[string]bool{}
	inspector := id3Inspector{frames: len(frames)}
	pictures := passthroughMetadata{ctx: ctx, meta: &PodcastMeta{}}
	chapterCount := 0
	chapterIDs := map[string]bool{}
	var children []string
	pictureIDs := map[int]bool{}
	safePicture := func(frame inspectedID3Frame) (bool, error) {
		if len(frame.data) < 4 || frame.data[0] != 3 {
			return false, nil
		}
		sep := bytes.IndexByte(frame.data[1:], 0)
		if sep < 1 || sep > 32 {
			return false, nil
		}
		mime, rest := string(frame.data[1:1+sep]), frame.data[2+sep:]
		if len(rest) < 2 || rest[0] > 20 {
			return false, nil
		}
		desc, img, e := id3String(3, rest[1:], true)
		n, ne := strconv.Atoi(strings.TrimPrefix(desc, "Picture "))
		if e != nil || ne != nil || n < 1 || n > maxID3Pictures || desc != "Picture "+strconv.Itoa(n) || pictureIDs[n] {
			return false, nil
		}
		pictureIDs[n] = true
		e = pictures.picture(mime, img, 0, 0)
		if e == errBudget || ctx.Err() != nil {
			return false, errBudget
		}
		return e == nil, nil
	}
	for _, frame := range frames {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if frame.id == "APIC" {
			ok, e := safePicture(frame)
			if e != nil || !ok {
				return ok, e
			}
			continue
		}
		if frame.id == "CHAP" || frame.id == "CTOC" {
			chapterCount++
			if chapterCount > maxID3Chapters {
				return false, nil
			}
			id, rest, e := id3Element(frame.data)
			if e != nil || id != "element-"+strconv.Itoa(chapterCount) {
				return false, nil
			}
			chapterIDs[id] = true
			if frame.id == "CHAP" {
				if len(rest) < 16 {
					return false, nil
				}
				rest = rest[16:]
			} else {
				if len(rest) < 2 || rest[0]&0xfc != 0 || rest[1] == 0 {
					return false, nil
				}
				n := int(rest[1])
				rest = rest[2:]
				for range n {
					var child string
					child, rest, e = id3Element(rest)
					if e != nil {
						return false, nil
					}
					children = append(children, child)
				}
			}
			nested, e := inspector.parse(rest, 4, false, false)
			if e != nil || !exactGenericFrames(rest, nested) {
				return false, nil
			}
			nestedSeen := map[string]bool{}
			for _, sub := range nested {
				if sub.id == "APIC" {
					ok, e := safePicture(sub)
					if e != nil || !ok {
						return ok, e
					}
					continue
				}
				if (sub.id != "TIT2" && sub.id != "TIT3") || nestedSeen[sub.id] || !genericText(sub, "Chapter") {
					return false, nil
				}
				nestedSeen[sub.id] = true
			}
			continue
		}
		want, ok := expected[frame.id]
		if !ok || seen[frame.id] || !genericText(frame, want) {
			return false, nil
		}
		seen[frame.id] = true
	}
	for _, id := range children {
		if !chapterIDs[id] {
			return false, nil
		}
	}
	return seen["TIT2"] && seen["TALB"] && seen["TCON"] && seen["TRCK"], nil
}

func genericText(f inspectedID3Frame, want string) bool {
	if len(f.data) == 0 || f.data[0] != 3 {
		return false
	}
	v, _, e := id3String(3, f.data[1:], false)
	return e == nil && v == want
}
func exactGenericFrames(raw []byte, frames []inspectedID3Frame) bool {
	for _, f := range frames {
		encoded := id3Frame(f.id, f.data)
		if !bytes.HasPrefix(raw, encoded) {
			return false
		}
		raw = raw[len(encoded):]
	}
	return len(bytes.Trim(raw, "\x00")) == 0
}
