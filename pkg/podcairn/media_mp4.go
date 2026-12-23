package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/bits"
	"sort"
)

// Bounded self-contained ISO-BMFF audio profiles. All non-media boxes are
// inspected in their parent context; unknown or encrypted/external layouts
// fail closed. Validate the complete sample map against mdat, not just ftyp.
type mp4Box struct {
	kind string
	data []byte
}
type mp4Span struct {
	start, end int64
	chapter    bool
}
type mp4Inspector struct {
	ctx                               context.Context
	meta                              passthroughMetadata
	count                             int
	duration                          uint64
	scale                             uint32
	chpl                              bool
	lastChapterStamp                  uint64
	chapterStamps                     []uint64
	chapterRef                        uint32
	tracks                            []mp4Track
	spans                             []mp4Span
	fragmented, indexed, quicktime    bool
	defaults                          fragmentDefaults
	fragments                         []fragmentPoint
	fragmentDuration, fragmentSamples uint64
}
type mp4Track struct {
	id, scale        uint32
	duration         uint64
	presentation     uint64
	edits            []mp4Edit
	frameLimit       uint32
	frameBytes       uint32
	pcmBytes         uint32
	kind             string
	sampleSizes      []uint32
	fixedSize, count uint32
	chunks           []uint64
	mapping          []mp4Map
	timings          []mp4Time
	ref              uint32
	pictureRef       uint32
	pictureW         int
	pictureH         int
	displaySize      bool
	roll             bool
	groupCount       uint64
	codec            string
	amrFrames        int
	amrModes         uint16
	mpegObject       byte
	mpegChannels     int
	ac3              ac3Frame
}
type mp4Map struct{ first, count uint32 }
type mp4Time struct{ count, delta uint32 }
type mp4Edit struct {
	duration uint64
	start    int64
}

const maxMP4Samples = maxTagBytes / 4 // as many as a sample table can hold

func mp4U32(b []byte) uint32 { return binary.BigEndian.Uint32(b) }
func mp4U64(b []byte) uint64 { return binary.BigEndian.Uint64(b) }
func mp4Zero(b []byte) bool  { return len(bytes.Trim(b, "\x00")) == 0 }
func (p *mp4Inspector) boxes(b []byte) ([]mp4Box, error) {
	var out []mp4Box
	for len(b) > 0 {
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}
		p.count++
		if p.count > maxID3Frames || len(b) < 8 {
			return nil, errMediaHeld
		}
		n := uint64(mp4U32(b))
		header := 8
		if n == 1 {
			if len(b) < 16 {
				return nil, errMediaHeld
			}
			n = mp4U64(b[8:])
			header = 16
		}
		if n < uint64(header) || n > uint64(len(b)) {
			return nil, errMediaHeld
		}
		out = append(out, mp4Box{string(b[4:8]), b[header:n]})
		b = b[n:]
	}
	return out, nil
}
func mp4Full(b []byte, version byte) bool { return len(b) >= 4 && b[0] == version && mp4Zero(b[1:4]) }
func inspectMP4(ctx context.Context, f io.ReaderAt, size int64, meta *PodcastMeta) (string, error) {
	if size < 32 || size > maxEpisodeBytes {
		return "", errMediaHeld
	}
	p := mp4Inspector{ctx: ctx, meta: passthroughMetadata{ctx: ctx, meta: meta}}
	var mdats []mp4Span
	var brand string
	moov := false
	seenFTYP := false
	var metadataBytes int64
	for pos := int64(0); pos < size; {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		p.count++
		if p.count > maxID3Frames || size-pos < 8 {
			return "", errMediaHeld
		}
		var h [16]byte
		if _, e := f.ReadAt(h[:8], pos); e != nil {
			return "", errMediaHeld
		}
		n := uint64(mp4U32(h[:]))
		kind := string(h[4:8])
		header := int64(8)
		if n == 1 {
			if size-pos < 16 {
				return "", errMediaHeld
			}
			if _, e := f.ReadAt(h[8:], pos+8); e != nil {
				return "", errMediaHeld
			}
			n = mp4U64(h[8:])
			header = 16
		}
		if n == 0 && kind == "mdat" {
			n = uint64(size - pos)
		}
		if n < uint64(header) || n > uint64(size-pos) {
			return "", errMediaHeld
		}
		start, end := pos+header, pos+int64(n)
		if !seenFTYP && kind != "ftyp" {
			// Permit one explicit, bounded zero-filled free box before ftyp.
			// It is safe because it contributes no sample data or metadata and
			// all later absolute sample offsets remain based on the original file.
			if pos != 0 || kind != "free" {
				return "", errMediaHeld
			}
		}
		if kind == "mdat" {
			if end == start {
				return "", errMediaHeld
			}
			mdats = append(mdats, mp4Span{start: start, end: end})
		} else {
			metadataBytes += end - start
			if metadataBytes > maxTagBytes {
				return "", errMediaHeld
			}
			data := make([]byte, end-start)
			if _, e := f.ReadAt(data, start); e != nil {
				return "", errMediaHeld
			}
			switch kind {
			case "ftyp":
				if seenFTYP || len(data) < 12 || len(data)%4 != 0 || len(data) > 256 {
					return "", errMediaHeld
				}
				seenFTYP = true
				brand = string(data[:4])
				p.quicktime = brand == "qt  "
				for i := 0; i < len(data); i += 4 {
					if i == 4 {
						continue
					}
					switch string(data[i : i+4]) {
					case "M4A ", "M4B ", "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "mp41", "mp42", "qt  ", "3gp4", "3gp5", "3gp6", "3gp7", "3gp8", "3gp9", "3g2a", "3g2b", "3g2c":
					case "\x00\x00\x00\x00":
						// Some muxers pad the compatible-brand list with zero
						// entries; they declare nothing.
						if i == 0 {
							return "", errMediaHeld
						}
					default:
						// The brand is a compatibility declaration, not proof
						// of audio. A well-formed unfamiliar code need not
						// prevent original retention; the complete audio track
						// and sample map are independently checked below.
						code := data[i : i+4]
						for _, v := range code {
							if v < 0x20 || v > 0x7e {
								return "", errMediaHeld
							}
						}
						if !p.meta.text(string(code)) {
							return "", errMediaMetadata
						}
					}
				}
			case "moov":
				if moov {
					return "", errMediaHeld
				}
				moov = true
				if e := p.movie(data); e != nil {
					return "", e
				}
			case "moof":
				if e := p.fragment(f, data, pos); e != nil {
					return "", e
				}
			case "mfra":
				if end != size {
					return "", errMediaHeld
				}
				if e := p.fragmentIndex(data, int64(n)); e != nil {
					return "", e
				}
			case "free", "skip", "wide":
				// Muxers leave stale copies of earlier boxes in free space.
				// The bytes are never interpreted; they stay with a private
				// original and are delivered only under the owner rule, like
				// other opaque publisher metadata.
				if !mp4Zero(data) && !p.meta.meta.retentionOnly && !p.meta.ownerOpaque(data) {
					return "", errMediaMetadata
				}
			default:
				return "", errMediaHeld
			}
		}
		pos = end
	}
	if !moov || brand == "" || len(mdats) == 0 {
		return "", errMediaHeld
	}
	validate := p.validateTracks
	if p.fragmented {
		validate = p.validateFragments
	}
	if e := validate(f, mdats); e != nil {
		return "", e
	}
	if p.duration != 0 {
		noteAudioLength(ctx, p.duration, uint64(p.scale))
	} else if p.fragmented && len(p.tracks) == 1 {
		noteAudioLength(ctx, p.fragmentDuration, uint64(p.tracks[0].scale))
	}
	if brand[:3] == "3gp" {
		return ".3gp", nil
	}
	if brand[:3] == "3g2" {
		return ".3g2", nil
	}
	if p.quicktime {
		for _, t := range p.tracks {
			if t.pcmBytes != 0 {
				return ".mov", nil
			}
		}
	}
	if brand == "M4B " {
		return ".m4b", nil
	}
	return ".m4a", nil
}
func (p *mp4Inspector) movie(b []byte) error {
	boxes, e := p.boxes(b)
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, a := range boxes {
		if a.kind == "mvex" {
			p.fragmented = true
		}
	}
	for _, a := range boxes {
		if seen[a.kind] && a.kind != "trak" && a.kind != "free" {
			return errMediaHeld
		}
		seen[a.kind] = true
		switch a.kind {
		case "mvhd":
			p.scale, p.duration, e = mp4HeaderTime(a.data, true)
			if e != nil {
				return e
			}
		case "trak":
			if len(p.tracks) >= 3 {
				return errMediaHeld
			}
			t, e := p.track(a.data)
			if e != nil {
				return e
			}
			p.tracks = append(p.tracks, t)
		case "mvex":
			if e := p.fragmentDefaults(a.data); e != nil {
				return e
			}
		case "udta":
			if e := p.userData(a.data); e != nil {
				return e
			}
		case "free", "skip":
			if !mp4Zero(a.data) {
				return errMediaHeld
			}
		default:
			return errMediaHeld
		}
	}
	if !seen["mvhd"] || p.scale == 0 || p.duration == 0 && !p.fragmented || len(p.tracks) == 0 {
		return errMediaHeld
	}
	return nil
}
func mp4HeaderTime(b []byte, movie bool) (uint32, uint64, error) {
	n := 24
	if movie {
		n = 100
	}
	if len(b) == n && mp4Full(b, 0) {
		return mp4U32(b[12:]), uint64(mp4U32(b[16:])), nil
	}
	if len(b) == n+12 && mp4Full(b, 1) {
		return mp4U32(b[20:]), mp4U64(b[24:]), nil
	}
	return 0, 0, errMediaHeld
}
func (p *mp4Inspector) track(b []byte) (mp4Track, error) {
	var t mp4Track
	boxes, e := p.boxes(b)
	if e != nil {
		return t, e
	}
	seen := map[string]bool{}
	for _, a := range boxes {
		if seen[a.kind] && a.kind != "free" {
			return t, errMediaHeld
		}
		seen[a.kind] = true
		switch a.kind {
		case "tkhd":
			d := a.data
			if len(d) == 84 && d[0] == 0 {
				t.id = mp4U32(d[12:])
				t.presentation = uint64(mp4U32(d[20:]))
			} else if len(d) == 96 && d[0] == 1 {
				t.id = mp4U32(d[20:])
				t.presentation = mp4U64(d[28:])
			} else {
				return t, errMediaHeld
			}
			if d[1] != 0 || d[2] != 0 || d[3]&^byte(15) != 0 || t.id == 0 {
				return t, errMediaHeld
			}
			t.displaySize = !mp4Zero(d[len(d)-8:])
		case "edts":
			if e := p.edits(a.data, &t); e != nil {
				return t, e
			}
		case "tref":
			// One chapter text track, optionally followed by one chapter
			// picture track (MPEG-4 timed text chapters with artwork).
			refs, e := p.boxes(a.data)
			if e != nil || len(refs) != 1 || refs[0].kind != "chap" || len(refs[0].data) != 4 && len(refs[0].data) != 8 {
				return t, errMediaHeld
			}
			t.ref = mp4U32(refs[0].data)
			if len(refs[0].data) == 8 {
				t.pictureRef = mp4U32(refs[0].data[4:])
				if t.pictureRef == 0 || t.pictureRef == t.ref {
					return t, errMediaHeld
				}
			}
			if t.ref == 0 {
				return t, errMediaHeld
			}
		case "mdia":
			if e := p.media(a.data, &t); e != nil {
				return t, e
			}
		case "free":
			if !mp4Zero(a.data) {
				return t, errMediaHeld
			}
		default:
			return t, errMediaHeld
		}
	}
	if !seen["tkhd"] || !seen["mdia"] || t.displaySize && t.kind == "soun" {
		return t, errMediaHeld
	}
	return t, nil
}
func (p *mp4Inspector) edits(b []byte, t *mp4Track) error {
	a, e := p.boxes(b)
	if e != nil || len(a) != 1 || a[0].kind != "elst" {
		return errMediaHeld
	}
	d := a[0].data
	if len(d) < 8 || !mp4Zero(d[1:4]) || d[0] > 1 {
		return errMediaHeld
	}
	n := int(mp4U32(d[4:]))
	width := 12
	if d[0] == 1 {
		width = 20
	}
	if n < 1 || n > 16 || len(d) != 8+n*width {
		return errMediaHeld
	}
	for i := 0; i < n; i++ {
		v := d[8+i*width:]
		if mp4U32(v[width-4:]) != 0x00010000 {
			return errMediaHeld
		}
		var edit mp4Edit
		if width == 12 {
			edit = mp4Edit{uint64(mp4U32(v)), int64(int32(mp4U32(v[4:])))}
		} else {
			edit = mp4Edit{mp4U64(v), int64(mp4U64(v[8:]))}
		}
		if edit.duration == 0 || edit.start < -1 || edit.start == -1 && i != 0 {
			return errMediaHeld
		}
		t.edits = append(t.edits, edit)
	}
	return nil
}
func (p *mp4Inspector) quickTimeHandler(b []byte, component, kind string) bool {
	return len(b) >= 25 && mp4Full(b, 0) && string(b[4:8]) == component && string(b[8:12]) == kind && mp4Zero(b[12:24]) && int(b[24]) == len(b)-25 && p.meta.text(string(b[25:]))
}
func (p *mp4Inspector) handler(b []byte, metadata bool) (string, error) {
	if p.quicktime && !metadata && p.quickTimeHandler(b, "mhlr", "soun") {
		return "soun", nil
	}
	if len(b) < 24 || !mp4Full(b, 0) || !mp4Zero(b[4:8]) {
		return "", errMediaHeld
	}
	kind := string(b[8:12])
	if metadata {
		if (kind != "mdir" || string(b[12:16]) != "appl" || !mp4Zero(b[16:24])) && (kind != "mdta" || !mp4Zero(b[12:24])) {
			return "", errMediaHeld
		}
	} else if !mp4Zero(b[12:24]) || kind != "soun" && kind != "text" && kind != "vide" {
		return "", errMediaHeld
	}
	name := string(bytes.TrimRight(b[24:], "\x00"))
	if !p.meta.text(name) {
		return "", errMediaHeld
	}
	return kind, nil
}
func (p *mp4Inspector) media(b []byte, t *mp4Track) error {
	boxes, e := p.boxes(b)
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	var minf []byte
	for _, a := range boxes {
		if seen[a.kind] {
			return errMediaHeld
		}
		seen[a.kind] = true
		switch a.kind {
		case "mdhd":
			t.scale, t.duration, e = mp4HeaderTime(a.data, false)
			if e != nil || t.scale == 0 || t.duration == 0 && !p.fragmented {
				return errMediaHeld
			}
		case "hdlr":
			t.kind, e = p.handler(a.data, false)
			if e != nil {
				return e
			}
		case "minf":
			minf = a.data
		default:
			return errMediaHeld
		}
	}
	if !seen["mdhd"] || !seen["hdlr"] || minf == nil {
		return errMediaHeld
	}
	return p.mediaInfo(minf, t)
}
func (p *mp4Inspector) mediaInfo(b []byte, t *mp4Track) error {
	boxes, e := p.boxes(b)
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, a := range boxes {
		if seen[a.kind] {
			return errMediaHeld
		}
		seen[a.kind] = true
		switch a.kind {
		case "smhd":
			if t.kind != "soun" || len(a.data) != 8 || !mp4Full(a.data, 0) || !mp4Zero(a.data[6:]) {
				return errMediaHeld
			}
		case "nmhd":
			// MPEG-4 timed text uses the null media header.
			if t.kind != "text" || len(a.data) != 4 || !mp4Zero(a.data) {
				return errMediaHeld
			}
		case "vmhd":
			if t.kind != "vide" || len(a.data) != 12 || !bytes.Equal(a.data[:4], []byte{0, 0, 0, 1}) || !mp4Zero(a.data[4:]) {
				return errMediaHeld
			}
		case "gmhd":
			if t.kind != "text" {
				return errMediaHeld
			}
			v, e := p.boxes(a.data)
			if e != nil || len(v) != 2 || v[0].kind != "gmin" || len(v[0].data) != 16 || v[1].kind != "text" || len(v[1].data) != 36 {
				return errMediaHeld
			}
		case "hdlr":
			if !p.quicktime || t.kind != "soun" || !p.quickTimeHandler(a.data, "dhlr", "url ") {
				return errMediaHeld
			}
		case "dinf":
			v, e := p.boxes(a.data)
			if e != nil || len(v) != 1 || v[0].kind != "dref" || len(v[0].data) < 8 || !mp4Full(v[0].data, 0) || mp4U32(v[0].data[4:]) != 1 {
				return errMediaHeld
			}
			refs, e := p.boxes(v[0].data[8:])
			if e != nil || len(refs) != 1 || refs[0].kind != "url " || !bytes.Equal(refs[0].data, []byte{0, 0, 0, 1}) {
				return errMediaHeld
			}
		case "stbl":
			if e := p.sampleTable(a.data, t); e != nil {
				return e
			}
		default:
			return errMediaHeld
		}
	}
	if !seen["dinf"] || !seen["stbl"] || t.kind == "soun" && !seen["smhd"] || t.kind == "text" && seen["gmhd"] == seen["nmhd"] || t.kind == "vide" && !seen["vmhd"] {
		return errMediaHeld
	}
	return nil
}
func mp4Table(b []byte, width int) (int, []byte, error) {
	if len(b) < 8 || !mp4Full(b, 0) {
		return 0, nil, errMediaHeld
	}
	n := uint64(mp4U32(b[4:]))
	if n == 0 || n > maxMP4Samples || n*uint64(width) != uint64(len(b)-8) {
		return 0, nil, errMediaHeld
	}
	return int(n), b[8:], nil
}
func (p *mp4Inspector) sampleTable(b []byte, t *mp4Track) error {
	boxes, e := p.boxes(b)
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, a := range boxes {
		if seen[a.kind] {
			return errMediaHeld
		}
		seen[a.kind] = true
		d := a.data
		switch a.kind {
		case "stsd":
			if len(d) < 8 || !mp4Full(d, 0) || mp4U32(d[4:]) != 1 {
				return errMediaHeld
			}
			entries, e := p.boxes(d[8:])
			if e != nil || len(entries) != 1 {
				return errMediaHeld
			}
			if e = p.sampleEntry(entries[0], t); e != nil {
				return e
			}
		case "stts":
			if p.fragmented && len(d) == 8 && mp4Full(d, 0) && mp4U32(d[4:]) == 0 {
				continue
			}
			n, v, e := mp4Table(d, 8)
			if e != nil {
				return e
			}
			for i := 0; i < n; i++ {
				c, delta := mp4U32(v[i*8:]), mp4U32(v[i*8+4:])
				if c == 0 || delta == 0 {
					return errMediaHeld
				}
				t.timings = append(t.timings, mp4Time{c, delta})
			}
		case "stsc":
			if p.fragmented && len(d) == 8 && mp4Full(d, 0) && mp4U32(d[4:]) == 0 {
				continue
			}
			n, v, e := mp4Table(d, 12)
			if e != nil {
				return e
			}
			var last uint32
			for i := 0; i < n; i++ {
				f, c, idx := mp4U32(v[i*12:]), mp4U32(v[i*12+4:]), mp4U32(v[i*12+8:])
				if f <= last || c == 0 || idx != 1 || i == 0 && f != 1 {
					return errMediaHeld
				}
				t.mapping = append(t.mapping, mp4Map{f, c})
				last = f
			}
		case "stsz":
			if len(d) < 12 || !mp4Full(d, 0) {
				return errMediaHeld
			}
			t.fixedSize, t.count = mp4U32(d[4:]), mp4U32(d[8:])
			if t.count == 0 && p.fragmented && t.fixedSize == 0 && len(d) == 12 {
				continue
			}
			if t.count == 0 || t.fixedSize == 0 && t.count > maxMP4Samples {
				return errMediaHeld
			}
			if t.fixedSize == 0 {
				if uint64(len(d)-12) != 4*uint64(t.count) {
					return errMediaHeld
				}
				t.sampleSizes = make([]uint32, t.count)
				for i := range t.sampleSizes {
					t.sampleSizes[i] = mp4U32(d[12+i*4:])
					if t.sampleSizes[i] == 0 {
						return errMediaHeld
					}
				}
			} else if len(d) != 12 {
				return errMediaHeld
			}
		case "stco", "co64":
			if p.fragmented && len(d) == 8 && mp4Full(d, 0) && mp4U32(d[4:]) == 0 {
				continue
			}
			width := 4
			if a.kind == "co64" {
				width = 8
			}
			n, v, e := mp4Table(d, width)
			if e != nil || len(t.chunks) != 0 {
				return errMediaHeld
			}
			t.chunks = make([]uint64, n)
			for i := range t.chunks {
				if width == 4 {
					t.chunks[i] = uint64(mp4U32(v[i*width:]))
				} else {
					t.chunks[i] = mp4U64(v[i*width:])
				}
				if i > 0 && t.chunks[i] <= t.chunks[i-1] {
					return errMediaHeld
				}
			}
		case "sgpd":
			if len(d) != 18 || !mp4Full(d, 1) || string(d[4:8]) != "roll" || mp4U32(d[8:]) != 2 || mp4U32(d[12:]) != 1 {
				return errMediaHeld
			}
			t.roll = true
		case "sbgp":
			if len(d) < 12 || !mp4Full(d, 0) || string(d[4:8]) != "roll" {
				return errMediaHeld
			}
			n := uint64(mp4U32(d[8:]))
			if n == 0 || n > maxMP4Samples || n*8 != uint64(len(d)-12) {
				return errMediaHeld
			}
			for i := uint64(0); i < n; i++ {
				count, idx := mp4U32(d[12+i*8:]), mp4U32(d[16+i*8:])
				if count == 0 || idx > 1 {
					return errMediaHeld
				}
				t.groupCount += uint64(count)
			}
		default:
			return errMediaHeld
		}
	}
	// PCM stores each sample frame as a fixed-size entry. A normal podcast
	// can contain hundreds of millions of frames without a large table.
	// Bound the actual extent, not the number of constant-size frames.
	if t.pcmBytes != 0 {
		if p.fragmented || t.fixedSize != t.pcmBytes || uint64(t.count)*uint64(t.pcmBytes) > uint64(maxEpisodeBytes) {
			return errMediaHeld
		}
	} else if t.count > maxMP4Samples {
		return errMediaHeld
	}
	if !seen["stsd"] || !seen["stts"] || !seen["stsc"] || !seen["stsz"] || !seen["stco"] && !seen["co64"] || len(t.chunks) == 0 && !p.fragmented || t.roll != seen["sbgp"] || t.roll && t.groupCount != uint64(t.count) {
		return errMediaHeld
	}
	return nil
}
func (p *mp4Inspector) sampleEntry(a mp4Box, t *mp4Track) error {
	d := a.data
	if len(d) < 8 || !mp4Zero(d[:6]) || binary.BigEndian.Uint16(d[6:]) != 1 {
		return errMediaHeld
	}
	if t.kind == "vide" {
		return p.pictureSampleEntry(a, t)
	}
	if t.kind == "text" && a.kind == "tx3g" {
		return p.timedTextSampleEntry(a, t)
	}
	if t.kind == "text" {
		if a.kind != "text" || len(d) < 38 {
			return errMediaHeld
		} // bounded QuickTime chapter text style, optional font table
		if !mp4Zero(d[8:12]) && mp4U32(d[8:]) != 1 {
			return errMediaHeld
		}
		v, e := p.boxes(d[38:])
		if e != nil || len(v) != 1 || v[0].kind != "ftab" || !bytes.Equal(v[0].data, []byte{0, 1, 0, 1, 0}) {
			return errMediaHeld
		}
		t.codec = "text"
		return nil
	}
	if a.kind == "ipcm" || a.kind == "sowt" || a.kind == "twos" {
		return p.pcmSampleEntry(a, t)
	}
	// Only the recognized compressed-audio sample entries are admitted here.
	switch a.kind {
	case "mp4a", "alac", "samr", "sawb", "Opus", "fLaC", "ac-3":
	default:
		return errMediaHeld
	}
	if len(d) < 28 || !mp4Zero(d[8:16]) {
		return errMediaHeld
	}
	entryChannels := uint32(binary.BigEndian.Uint16(d[16:]))
	if entryChannels == 0 || entryChannels > 8 || !mp4Zero(d[20:24]) {
		return errMediaHeld
	}
	entryDepth := uint32(binary.BigEndian.Uint16(d[18:]))
	// 16.16 fixed-point sample rate, in Hz. Rates above 65535 Hz do not fit
	// the integer part, so writers store zero; only codec configurations
	// that state the rate themselves may then prove it (see entryClock).
	entryRate := mp4U32(d[24:])
	if entryRate&65535 != 0 || entryRate == 0 && t.scale <= 65535 {
		return errMediaHeld
	}
	entryClock := entryRate >> 16
	// highRate reports whether rate, stated independently by the codec
	// configuration, agrees with the sample entry and the track clock.
	highRate := func(rate uint32) bool {
		return rate == t.scale && (entryClock == rate || entryClock == 0 && rate > 65535)
	}
	children, e := p.boxes(d[28:])
	if e != nil {
		return e
	}
	if a.kind == "samr" || a.kind == "sawb" {
		rate := uint32(8000)
		t.codec = "amr"
		if a.kind == "sawb" {
			rate = 16000
			t.codec = "amr-wb"
		}
		if entryChannels != 1 || entryDepth != 16 || entryClock != rate || t.scale != rate || len(children) > 1 {
			return errMediaCodec
		}
		t.amrFrames, t.amrModes = 1, 0xffff
		if len(children) == 1 {
			c := children[0]
			if c.kind != "damr" || len(c.data) != 9 || c.data[4] != 0 || c.data[8] == 0 || c.data[8] > 50 {
				return errMediaCodec
			}
			if !p.meta.meta.retentionOnly && !p.meta.text(string(c.data[:4])) {
				return errMediaMetadata
			}
			t.amrFrames = int(c.data[8])
			t.amrModes = binary.BigEndian.Uint16(c.data[5:7])
			if t.amrModes == 0 {
				return errMediaCodec
			}
		}
		t.frameLimit = uint32(t.amrFrames) * rate / 50
		t.frameBytes = uint32(t.amrFrames) * 61
		return nil
	}
	seen := map[string]bool{}
	for _, c := range children {
		if seen[c.kind] {
			return errMediaHeld
		}
		seen[c.kind] = true
		switch c.kind {
		case "esds":
			if object, ok := mp4MPEGObject(c.data); ok {
				if a.kind != "mp4a" || entryDepth != 16 || entryChannels > 2 || entryClock != t.scale {
					return errMediaCodec
				}
				t.codec, t.mpegObject, t.mpegChannels = "mpeg3", object, int(entryChannels)
				t.frameLimit = 1152
				if object == 0x69 {
					t.frameLimit = 576
				}
				continue
			}
			config, ok := mp4AAC(c.data)
			// ISO sample entries may use the conventional two-channel
			// placeholder for AAC; the ASC defines the actual channels.
			if a.kind != "mp4a" || !ok || !config.validClock(t.scale) || !(config.validClock(entryClock) || entryClock == 0 && t.scale > 65535) || entryChannels != config.channels && entryChannels != 2 || entryDepth != 16 {
				return errMediaCodec
			}
			// An implicitly signalled SBR stream can carry only the AAC-LC
			// core ASC (e.g. after ADTS remux), with the track clock at the
			// doubled output rate. Validate frame duration in track ticks;
			// the ASC alone is not proof of the decoded profile.
			t.codec, t.frameLimit = "aac", uint32((uint64(config.frames)*uint64(t.scale)+uint64(config.rate)-1)/uint64(config.rate))
		case "alac":
			if a.kind != "alac" || len(c.data) != 28 || !mp4Full(c.data, 0) {
				return errMediaHeld
			}
			frames, depth := mp4U32(c.data[4:]), uint32(c.data[9])
			// A bounded ALAC profile, including normal 4096-frame packets.
			if frames == 0 || frames > 65536 || c.data[8] != 0 {
				return errMediaHeld
			}
			switch depth {
			case 16, 20, 24, 32:
			default:
				return errMediaHeld
			}
			if entryDepth != depth && !(depth == 20 && entryDepth == 24) {
				return errMediaHeld
			}
			if c.data[12] == 0 || c.data[12] > 31 || uint32(c.data[13]) != entryChannels {
				return errMediaHeld
			}
			if !highRate(mp4U32(c.data[24:])) {
				return errMediaHeld
			}
			t.codec, t.frameLimit, t.frameBytes = "alac", frames, mp4U32(c.data[16:])
		case "dOps":
			// ISO Opus configuration consists solely of technical fields;
			// the shared mapping parser rejects surplus opaque bytes. The
			// confined decoder validates the actual compressed packets.
			if a.kind != "Opus" || len(c.data) < 11 || c.data[0] != 0 || uint32(c.data[1]) != entryChannels || entryDepth != 16 || entryClock != 48000 || t.scale != 48000 {
				return errMediaCodec
			}
			if _, ok := opusMapping(int(entryChannels), c.data[10:]); !ok {
				return errMediaCodec
			}
			t.codec, t.frameLimit = "opus", 5760
		case "dac3":
			cfg, ok := parseDAC3(c.data)
			if a.kind != "ac-3" || !ok || p.fragmented || uint32(cfg.rate) != t.scale || entryClock != t.scale || uint32(cfg.channels) != entryChannels || entryDepth != 16 {
				return errMediaCodec
			}
			if !p.meta.meta.retentionOnly {
				return errMediaMetadata
			}
			t.codec, t.ac3, t.frameLimit, t.frameBytes = "ac3", cfg, 1536, 3840
		case "dfLa":
			// Only the bounded STREAMINFO block is currently ordinary;
			// additional FLAC metadata needs its own disclosure proof.
			if a.kind != "fLaC" || len(c.data) != 42 || !mp4Full(c.data, 0) || !bytes.Equal(c.data[4:8], []byte{0x80, 0, 0, 34}) {
				return errMediaCodec
			}
			stream, err := parseFLACStreamInfo(c.data[8:])
			if err != nil || uint32(stream.channels) != entryChannels || !highRate(uint32(stream.rate)) || uint32(stream.bits) != entryDepth {
				return errMediaCodec
			}
			t.codec, t.frameLimit, t.frameBytes = "flac", uint32(stream.maxBlock), uint32(stream.maxFrame)
		case "btrt":
			if len(c.data) != 12 {
				return errMediaHeld
			}
		default:
			return errMediaHeld
		}
	}
	if t.codec == "" {
		return errMediaHeld
	}
	return nil
}

// Self-contained ISO PCM and version-zero QuickTime 16-bit PCM. The
// independent extent proof treats one sample as one channel-interleaved
// frame; the decoder validates the complete bounded audio payload.
func (p *mp4Inspector) pcmSampleEntry(a mp4Box, t *mp4Track) error {
	d := a.data
	if len(d) < 28 || !mp4Zero(d[8:16]) || !mp4Zero(d[20:24]) || p.fragmented {
		return errMediaCodec
	}
	channels, depth := uint32(binary.BigEndian.Uint16(d[16:])), uint32(binary.BigEndian.Uint16(d[18:]))
	rate := mp4U32(d[24:])
	if channels == 0 || channels > 8 || rate&65535 != 0 || rate>>16 == 0 || rate>>16 != t.scale {
		return errMediaCodec
	}
	qt := a.kind == "sowt" || a.kind == "twos"
	if qt {
		if !p.quicktime || channels > 2 || depth != 16 {
			return errMediaCodec
		}
	} else if p.quicktime || depth != 16 {
		return errMediaCodec
	}
	children, e := p.boxes(d[28:])
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, c := range children {
		if seen[c.kind] {
			return errMediaHeld
		}
		seen[c.kind] = true
		switch c.kind {
		case "pcmC":
			if qt || len(c.data) != 6 || !mp4Full(c.data, 0) || c.data[4] > 1 || uint32(c.data[5]) != depth {
				return errMediaCodec
			}
		case "chan":
			// Version-zero mono/stereo layout, without arbitrary channel
			// labels, descriptions, or unused payload bytes.
			if !qt || len(c.data) != 16 || !mp4Full(c.data, 0) || mp4U32(c.data[4:]) != (99+channels)<<16|channels || !mp4Zero(c.data[8:]) {
				return errMediaCodec
			}
		case "btrt":
			if len(c.data) != 12 {
				return errMediaHeld
			}
		default:
			return errMediaHeld
		}
	}
	if !qt && !seen["pcmC"] {
		return errMediaCodec
	}
	t.codec, t.pcmBytes, t.frameLimit = "pcm", channels*depth/8, 1
	return nil
}

// MPEG-4 ES descriptors: no URLs, dependency or OCR references. Decoder
// configuration must identify MPEG-4 audio and a bounded AAC config.
func mp4Descriptor(b []byte, tag byte) (data, rest []byte, ok bool) {
	if len(b) < 2 || b[0] != tag {
		return nil, nil, false
	}
	b = b[1:]
	n := uint64(0)
	for i := 0; i < 4 && len(b) > 0; i++ {
		v := b[0]
		b = b[1:]
		n = n<<7 | uint64(v&127)
		if v&128 == 0 {
			if n > uint64(len(b)) {
				return nil, nil, false
			}
			return b[:n], b[n:], true
		}
	}
	return nil, nil, false
}

type aacConfiguration struct {
	rate, channels, frames, coreRate uint32
	implicit                         bool
}

func (c aacConfiguration) validClock(rate uint32) bool {
	return rate == c.rate || rate == c.coreRate || c.implicit && rate == 2*c.coreRate
}

type aacBits struct {
	b   []byte
	pos int
	bad bool
}

func (r *aacBits) take(n int) uint32 {
	if n < 0 || n > 32 || n > r.left() || r.bad {
		r.bad = true
		return 0
	}
	var v uint32
	for range n {
		v = v<<1 | uint32((r.b[r.pos/8]>>uint(7-r.pos%8))&1)
		r.pos++
	}
	return v
}
func (r *aacBits) left() int { return len(r.b)*8 - r.pos }

// MPEG audio in an mp4a entry uses the MPEG-1 or MPEG-2 Audio object
// type, not an AAC AudioSpecificConfig. No external ES references or
// unqualified extra decoder data are admitted.
func mp4MPEGObject(b []byte) (byte, bool) {
	if !mp4Full(b, 0) {
		return 0, false
	}
	es, rest, ok := mp4Descriptor(b[4:], 3)
	if !ok || len(rest) != 0 || len(es) < 3 || es[2] != 0 {
		return 0, false
	}
	dec, rest, ok := mp4Descriptor(es[3:], 4)
	if !ok || len(dec) != 13 || dec[0] != 0x6b && dec[0] != 0x69 || dec[1] != 0x15 {
		return 0, false
	}
	sl, tail, ok := mp4Descriptor(rest, 6)
	if !ok || len(tail) != 0 || !bytes.Equal(sl, []byte{2}) {
		return 0, false
	}
	return dec[0], true
}

func (t *mp4Track) inspectMPEGAt(f io.ReaderAt, offset int64, size, delta uint32, final bool) error {
	var header [4]byte
	if size < 4 {
		return errMediaCodec
	}
	if _, e := f.ReadAt(header[:], offset); e != nil {
		return errBodyRead
	}
	samples, version, ok := mpegContainerFrame(header[:], int(size), 3, int(t.scale), t.mpegChannels)
	if !ok || t.mpegObject == 0x6b && version != 3 || t.mpegObject == 0x69 && version != 2 || delta == 0 || delta > uint32(samples) || !final && delta != uint32(samples) {
		return errMediaCodec
	}
	return nil
}

func mp4AAC(b []byte) (aacConfiguration, bool) {
	var config aacConfiguration
	if !mp4Full(b, 0) {
		return config, false
	}
	es, rest, ok := mp4Descriptor(b[4:], 3)
	if !ok || len(rest) != 0 || len(es) < 3 || es[2] != 0 {
		return config, false
	}
	dec, rest, ok := mp4Descriptor(es[3:], 4)
	if !ok || len(dec) < 13 || dec[0] != 0x40 || dec[1] != 0x15 {
		return config, false
	}
	sl, tail, ok := mp4Descriptor(rest, 6)
	if !ok || len(tail) != 0 || !bytes.Equal(sl, []byte{2}) {
		return config, false
	}
	asc, tail, ok := mp4Descriptor(dec[13:], 5)
	if !ok || len(tail) != 0 {
		return config, false
	}
	return parseAACConfiguration(asc)
}

// AudioSpecificConfig is shared by ISO BMFF and Matroska AAC tracks.
func parseAACConfiguration(asc []byte) (aacConfiguration, bool) {
	var config aacConfiguration
	if len(asc) < 2 || len(asc) > 16 {
		return config, false
	}
	r := aacBits{b: asc}
	object, rate, channels := r.take(5), r.take(4), r.take(4)
	rates := [...]uint32{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
	if rate >= uint32(len(rates)) || channels == 0 || channels > 7 {
		return config, false
	}
	config = aacConfiguration{rate: rates[rate], coreRate: rates[rate], channels: channels, frames: 1024}
	if channels == 7 {
		config.channels = 8
	}
	// Explicit SBR/PS AudioSpecificConfig: the base AAC-LC stream and
	// extension output rates are both defined. No opaque extension data.
	sbr, ps := object == 5 || object == 29, object == 29
	if sbr {
		ext := r.take(4)
		if ext >= uint32(len(rates)) || rates[ext] != 2*config.coreRate {
			return config, false
		}
		config.rate = rates[ext]
		object = r.take(5)
	}
	if object != 2 {
		return config, false
	}
	if r.take(1) == 1 {
		config.frames = 960
	}
	if r.take(1) != 0 || r.take(1) != 0 {
		return config, false
	}
	if !sbr && r.left() <= 7 {
		config.implicit = true
	}
	if !sbr && r.left() > 7 {
		if r.take(11) != 0x2b7 || r.take(5) != 5 {
			return config, false
		}
		sbr = r.take(1) == 1
		if sbr {
			ext := r.take(4)
			if ext >= uint32(len(rates)) || rates[ext] != 2*config.coreRate {
				return config, false
			}
			config.rate = rates[ext]
		}
		if r.left() > 7 {
			if r.take(11) != 0x548 {
				return config, false
			}
			ps = r.take(1) == 1
		}
	}
	if ps {
		if !sbr || channels != 1 {
			return config, false
		}
		config.channels = 2
	}
	if sbr {
		config.frames *= 2
	}

	return config, !r.bad && r.left() <= 7 && r.take(r.left()) == 0 && !r.bad
}
func (p *mp4Inspector) userData(b []byte) error {
	boxes, e := p.boxes(b)
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, a := range boxes {
		if seen[a.kind] {
			return errMediaHeld
		}
		seen[a.kind] = true
		switch a.kind {
		case "meta":
			if e := p.metadata(a.data); e != nil {
				return e
			}
		case "\xa9swr":
			// QuickTime software name: exact length, language code and
			// bounded text subject to the same disclosure policy as tags.
			if !p.quicktime {
				if !p.meta.meta.retentionOnly && !p.meta.ownerOpaque(a.data) {
					return errMediaMetadata
				}
				if e := p.meta.budget(len(a.data)); e != nil {
					return e
				}
				continue
			}
			if len(a.data) < 4 || int(binary.BigEndian.Uint16(a.data)) != len(a.data)-4 {
				return errMediaHeld
			}
			if e := p.meta.budget(len(a.data)); e != nil {
				return e
			}
			if !p.meta.text(string(a.data[4:])) {
				return errMediaMetadata
			}
		case "chpl":
			if e := p.chapterList(a.data); e != nil {
				return e
			}
		case "free", "skip":
			if !mp4Zero(a.data) && !p.meta.meta.retentionOnly {
				return errMediaHeld
			}
		default:
			// Unknown, bounded user data is not a codec failure. It is
			// delivered only under the owner rule, never used to qualify
			// anything else.
			if !p.meta.meta.retentionOnly && !p.meta.ownerOpaque(a.data) {
				return errMediaMetadata
			}
			if e := p.meta.budget(len(a.data)); e != nil {
				return e
			}
		}
	}
	return nil
}
func (p *mp4Inspector) metadata(b []byte) error {
	if !mp4Full(b, 0) {
		return errMediaHeld
	}
	boxes, e := p.boxes(b[4:])
	if e != nil {
		return e
	}
	if p.meta.meta.retentionOnly {
		// The complete outer meta/child-box envelope is bounded and not
		// used to establish the audio track or sample-table integrity.
		return p.meta.budget(len(b))
	}
	seen := map[string]bool{}
	var handler string
	var keys, items []byte
	for _, a := range boxes {
		if seen[a.kind] {
			return errMediaHeld
		}
		seen[a.kind] = true
		switch a.kind {
		case "hdlr":
			handler, e = p.handler(a.data, true)
			if e != nil {
				return e
			}
		case "ilst":
			items = a.data
		case "keys":
			keys = a.data
		case "free":
			if !mp4Zero(a.data) && !p.meta.meta.retentionOnly {
				return errMediaHeld
			}
		default:
			return errMediaHeld
		}
	}
	if !seen["hdlr"] || !seen["ilst"] {
		return errMediaHeld
	}
	if handler == "mdta" {
		if !seen["keys"] {
			return errMediaHeld
		}
		return p.indexedMetadata(keys, items)
	}
	if seen["keys"] {
		return errMediaHeld
	}
	return p.items(items)
}
func (p *mp4Inspector) items(b []byte) error {
	items, e := p.boxes(b)
	if e != nil {
		return e
	}
	for _, a := range items {
		entries, e := p.boxes(a.data)
		if e != nil || len(entries) == 0 {
			return errMediaMetadata
		}
		if a.kind == "----" {
			if len(entries) != 3 || entries[0].kind != "mean" || entries[1].kind != "name" || entries[2].kind != "data" || !mp4Full(entries[0].data, 0) || !mp4Full(entries[1].data, 0) || string(entries[0].data[4:]) != "com.apple.iTunes" {
				return errMediaMetadata
			}
			name := string(entries[1].data[4:])
			d := entries[2].data
			if len(d) < 8 || mp4U32(d) != 1 || !mp4Zero(d[4:8]) || !p.meta.text(name) || !p.meta.text(string(d[8:])) {
				return errMediaMetadata
			}
			switch name {
			case "iTunSMPB", "iTunNORM", "replaygain_track_gain", "replaygain_track_peak", "replaygain_album_gain", "replaygain_album_peak":
			default:
				if !p.meta.meta.retentionOnly && !p.meta.ownerOpaque(a.data) {
					return errMediaMetadata
				}
			}
			continue
		}
		for _, v := range entries {
			if v.kind != "data" || len(v.data) < 8 || !mp4Zero(v.data[4:8]) {
				return errMediaMetadata
			}
			typ := mp4U32(v.data)
			d := v.data[8:]
			switch a.kind {
			case "\xa9nam", "\xa9ART", "aART", "\xa9alb", "\xa9day", "\xa9gen", "\xa9too", "\xa9wrt", "cprt", "\xa9grp", "\xa9pub", "\xa9cpy", "catg", "keyw", "tvsh", "tven", "tvnn":
				if typ != 1 || !p.meta.text(string(d)) {
					return errMediaMetadata
				}
			case "\xa9cmt", "desc", "ldes", "\xa9lyr":
				if typ != 1 || !p.meta.notes(string(d)) {
					return errMediaMetadata
				}
			case "covr":
				mime := ""
				if typ == 13 {
					mime = "image/jpeg"
				} else if typ == 14 {
					mime = "image/png"
				}
				if e := p.meta.picture(mime, d, 0, 0); e != nil {
					return e
				}
			case "trkn", "disk":
				if typ != 0 || len(d) != 6 && len(d) != 8 || !mp4Zero(d[:2]) || len(d) == 8 && !mp4Zero(d[6:]) {
					return errMediaMetadata
				}
			case "cpil", "pgap", "pcst", "stik", "rtng", "tmpo":
				if typ != 21 || len(d) != 1 && len(d) != 2 {
					return errMediaMetadata
				}
			default:
				if len(d) > maxTagBytes || !p.meta.meta.retentionOnly && !p.meta.ownerOpaque(a.data) {
					return errMediaMetadata
				}
			}
		}
	}
	return nil
}
func (p *mp4Inspector) chapterList(b []byte) error {
	if p.chpl || len(b) < 5 || b[0] > 1 || !mp4Zero(b[1:4]) {
		return errMediaHeld
	}
	p.chpl = true
	d := b[4:]
	if b[0] == 1 {
		if len(d) < 5 || !mp4Zero(d[:4]) {
			return errMediaHeld
		}
		d = d[4:]
	}
	count := int(d[0])
	d = d[1:]
	if count == 0 {
		return errMediaHeld
	}
	var prior uint64
	for i := 0; i < count; i++ {
		if len(d) < 9 {
			return errMediaHeld
		}
		stamp, n := mp4U64(d), int(d[8])
		d = d[9:]
		if n > len(d) || n == 0 || i > 0 && stamp <= prior || !p.meta.text(string(d[:n])) {
			return errMediaHeld
		}
		prior = stamp
		p.lastChapterStamp = stamp
		p.chapterStamps = append(p.chapterStamps, stamp)
		d = d[n:]
	}
	if len(d) != 0 {
		return errMediaHeld
	}
	return nil
}

// Rescale with checked 128-bit multiplication, avoiding overflow and
// allowing at most one destination tick for ordinary container rounding.
func mp4CeilScale(value uint64, from, to uint32) (uint64, bool) {
	if from == 0 || to == 0 {
		return 0, false
	}
	hi, lo := bits.Mul64(value, uint64(to))
	if hi >= uint64(from) {
		return 0, false
	}
	q, rem := bits.Div64(hi, lo, uint64(from))
	if rem != 0 {
		if q == ^uint64(0) {
			return 0, false
		}
		q++
	}
	return q, true
}
func mp4WithinTick(a, b uint64) bool {
	if a > b {
		return a-b <= 1
	}
	return b-a <= 1
}
func (p *mp4Inspector) timeline(t *mp4Track) bool {
	if t.presentation == 0 || t.presentation > p.duration {
		return false
	}
	if len(t.edits) == 0 {
		duration, ok := mp4CeilScale(t.duration, t.scale, p.scale)
		return ok && mp4WithinTick(duration, t.presentation)
	}
	var total uint64
	for _, edit := range t.edits {
		if edit.duration > t.presentation-total {
			return false
		}
		total += edit.duration
		if edit.start < 0 {
			continue
		}
		start := uint64(edit.start)
		if start >= t.duration {
			return false
		}
		// Edit duration is in movie ticks; media start is in track ticks.
		available, ok := mp4CeilScale(t.duration-start, t.scale, p.scale)
		if !ok || edit.duration > available {
			return false
		}
	}
	// AC-3 encoders can round the final edit and track presentation
	// differently by a single movie tick; all edits and frame extents
	// must still fit their independently checked durations.
	return total == t.presentation || t.codec == "ac3" && mp4WithinTick(total, t.presentation)
}
func (p *mp4Inspector) validateTracks(f io.ReaderAt, mdats []mp4Span) error {
	var audio, secondary, chap, pictures *mp4Track
	for i := range p.tracks {
		t := &p.tracks[i]
		switch {
		case t.kind == "soun" && audio == nil:
			audio = t
		case t.kind == "soun" && secondary == nil && audio.id != t.id:
			secondary = t
		case t.kind == "text" && chap == nil:
			chap = t
		case t.kind == "vide" && pictures == nil:
			pictures = t
		default:
			return errMediaHeld
		}
	}
	if audio == nil || chap == nil && audio.ref != 0 || chap != nil && (audio.ref != chap.id || chap.ref != 0 || audio.id == chap.id || chap.count > maxID3Chapters) {
		return errMediaHeld
	}
	// Chapter pictures exist only as the audio track's second chapter
	// reference, beside a chapter text track, with at most one per chapter.
	if pictures == nil && audio.pictureRef != 0 || pictures != nil && (chap == nil || audio.pictureRef != pictures.id || pictures.ref != 0 || pictures.pictureRef != 0 || pictures.id == audio.id || pictures.count > chap.count) {
		return errMediaHeld
	}
	// The product can exceed 64 bits; an overflowing bound cannot be exceeded.
	if hi, lo := bits.Mul64(uint64(maxEpisodeBytes), uint64(p.scale)); p.scale == 0 || hi == 0 && p.duration > lo {
		return errMediaHeld
	}
	// The existing two-track bound also permits two independent audio
	// presentations without chapters. Each has its own checked timeline;
	// the longest determines movie duration. The shared span walk below
	// proves every track's samples and forbids cross-track byte aliases.
	presentation := audio.presentation
	if secondary != nil {
		if chap != nil || p.chpl || secondary.ref != 0 || !p.timeline(secondary) {
			return errMediaHeld
		}
		presentation = max(presentation, secondary.presentation)
	}
	// Nero chapter timestamps are in 100ns units. Compare products without
	// truncation or overflowing a 64-bit timestamp supplied by the file.
	if p.chpl {
		a, b := bits.Mul64(p.lastChapterStamp, uint64(p.scale))
		c, d := bits.Mul64(audio.presentation, 10_000_000)
		if a > c || a == c && b >= d {
			return errMediaHeld
		}
	}
	if !p.timeline(audio) || !mp4WithinTick(presentation, p.duration) {
		return errMediaHeld
	}
	if pictures != nil && (!p.timeline(pictures) || pictures.presentation > audio.presentation || len(pictures.edits) > 1 || len(pictures.edits) == 1 && pictures.edits[0].start != 0) {
		return errMediaHeld
	}
	if chap != nil {
		// Chapter samples describe the audio presentation, not an unrelated
		// media timeline or hidden edit. The ordinary chapter track is untrimmed.
		if !p.timeline(chap) || chap.presentation > audio.presentation || len(chap.edits) > 1 || len(chap.edits) == 1 && chap.edits[0].start != 0 {
			return errMediaHeld
		}
		chapterDuration, ok := mp4CeilScale(chap.duration, chap.scale, p.scale)
		if !ok || !mp4WithinTick(chapterDuration, chap.presentation) {
			return errMediaHeld
		}
		if p.chpl {
			if len(p.chapterStamps) != int(chap.count) {
				return errMediaHeld
			}
			var start uint64
			var index int
			for _, v := range chap.timings {
				for range v.count {
					if index >= len(p.chapterStamps) {
						return errMediaHeld
					}
					stamp, ok := mp4CeilScale(p.chapterStamps[index], 10_000_000, chap.scale)
					if !ok || !mp4WithinTick(start, stamp) {
						return errMediaHeld
					}
					start += uint64(v.delta)
					index++
				}
			}
		}
	}
	for _, t := range p.tracks {
		var count, duration uint64
		for _, v := range t.timings {
			if t.frameLimit != 0 && v.delta > t.frameLimit || t.amrFrames > 0 && v.delta != t.frameLimit {
				return errMediaHeld
			}
			// The muxer may trim only the final AC-3 sample's clock;
			// the whole encoded frame must still be present and checked.
			if t.codec == "ac3" && v.delta != 1536 && (v.count != 1 || count+1 != uint64(t.count)) {
				return errMediaHeld
			}
			count += uint64(v.count)
			if count > uint64(t.count) || uint64(v.count)*uint64(v.delta) > ^uint64(0)-duration {
				return errMediaHeld
			}
			duration += uint64(v.count) * uint64(v.delta)
		}
		if count != uint64(t.count) || duration != t.duration {
			return errMediaHeld
		}
		if len(t.mapping) == 0 || int(t.mapping[len(t.mapping)-1].first) > len(t.chunks) {
			return errMediaHeld
		}
		var index uint32
		timing := 0
		var timeIndex uint32
		mapping := 0
		for i, offset := range t.chunks {
			if p.ctx.Err() != nil {
				return p.ctx.Err()
			}
			if mapping+1 < len(t.mapping) && t.mapping[mapping+1].first == uint32(i+1) {
				mapping++
			}
			n := t.mapping[mapping].count
			if n > t.count-index || offset > uint64(maxEpisodeBytes) {
				return errMediaHeld
			}
			end := offset
			if t.pcmBytes != 0 {
				// Validated constant-size sample frames need no per-sample
				// iteration or allocation. Still account for every byte.
				length := uint64(n) * uint64(t.pcmBytes)
				if length == 0 || length > uint64(maxEpisodeBytes)-end {
					return errMediaHeld
				}
				end += length
				index += n
				p.spans = append(p.spans, mp4Span{int64(offset), int64(end), false})
				continue
			}
			for range n {
				size := t.fixedSize
				if size == 0 {
					size = t.sampleSizes[index]
				}
				if size == 0 || t.frameBytes != 0 && size > t.frameBytes || uint64(size) > uint64(maxEpisodeBytes)-end {
					return errMediaHeld
				}
				if t.amrFrames > 0 {
					if e := t.inspectAMRAt(f, int64(end), size); e != nil {
						return e
					}
				}
				if t.codec == "ac3" {
					if e := t.inspectAC3At(f, int64(end), size); e != nil {
						return e
					}
				}
				if t.mpegObject != 0 {
					if timing >= len(t.timings) {
						return errMediaCodec
					}
					if e := t.inspectMPEGAt(f, int64(end), size, t.timings[timing].delta, index+1 == t.count); e != nil {
						return e
					}
					timeIndex++
					if timeIndex == t.timings[timing].count {
						timing++
						timeIndex = 0
					}
				}
				if t.kind == "vide" {
					if uint64(size) > maxTagBytes {
						return errMediaPicture
					}
					sample := make([]byte, size)
					if _, e := f.ReadAt(sample, int64(end)); e != nil {
						return errMediaHeld
					}
					if e := p.meta.picture("image/jpeg", sample, t.pictureW, t.pictureH); e != nil {
						return e
					}
				}
				if t.kind == "text" {
					if size > 2048 {
						return errMediaHeld
					}
					sample := make([]byte, size)
					if _, e := f.ReadAt(sample, int64(end)); e != nil || !p.chapterSample(sample) {
						return errMediaHeld
					}
				}
				end += uint64(size)
				index++
			}
			p.spans = append(p.spans, mp4Span{int64(offset), int64(end), t.kind == "text"})
		}
		if index != t.count {
			return errMediaHeld
		}
	}
	return p.validateSpans(f, mdats)
}
func (p *mp4Inspector) validateSpans(f io.ReaderAt, mdats []mp4Span) error {
	// Ensure every referenced byte is in an mdat, ranges never alias, and no
	// unreferenced opaque payload remains (only bounded zero padding).
	sort.Slice(p.spans, func(i, j int) bool { return p.spans[i].start < p.spans[j].start })
	i := 0
	for _, m := range mdats {
		pos := m.start
		for i < len(p.spans) && p.spans[i].start < m.end {
			s := p.spans[i]
			if s.start < pos || s.end > m.end || s.end <= s.start || !mp4Padding(f, pos, s.start) {
				return errMediaHeld
			}
			pos = s.end
			i++
		}
		if !mp4Padding(f, pos, m.end) {
			return errMediaHeld
		}
	}
	if i != len(p.spans) {
		return errMediaHeld
	}
	return nil
}
func mp4Padding(f io.ReaderAt, start, end int64) bool {
	if start == end {
		return true
	}
	if start > end || end-start > 4096 {
		return false
	}
	b := make([]byte, end-start)
	_, e := f.ReadAt(b, start)
	return e == nil && mp4Zero(b)
}

// MPEG-4 timed text (3GPP TS 26.245) chapter style: display flags,
// justification, background colour, default text box and one style record,
// then at most one font table naming bounded fonts. Text samples are checked
// like QuickTime chapter text.
func (p *mp4Inspector) timedTextSampleEntry(a mp4Box, t *mp4Track) error {
	d := a.data
	if len(d) < 38 {
		return errMediaHeld
	}
	if len(d) == 38 {
		t.codec = "text"
		return nil
	}
	v, e := p.boxes(d[38:])
	if e != nil || len(v) != 1 || v[0].kind != "ftab" || len(v[0].data) < 2 {
		return errMediaHeld
	}
	fonts := v[0].data
	n := int(binary.BigEndian.Uint16(fonts))
	fonts = fonts[2:]
	if n == 0 || n > 16 {
		return errMediaHeld
	}
	for range n {
		if len(fonts) < 3 || int(fonts[2]) > len(fonts)-3 || !p.technicalName(fonts[3:3+int(fonts[2])]) {
			return errMediaHeld
		}
		fonts = fonts[3+int(fonts[2]):]
	}
	if len(fonts) != 0 {
		return errMediaHeld
	}
	t.codec = "text"
	return nil
}

// A chapter picture track carries one JPEG per sample. The visual sample
// entry is fixed-size and declares the picture dimensions; each sample is
// inspected as embedded artwork. The decoder never maps this track.
func (p *mp4Inspector) pictureSampleEntry(a mp4Box, t *mp4Track) error {
	d := a.data
	// Layout after the generic entry: version, revision, vendor, temporal
	// and spatial quality, width, height, resolutions, data size, frame
	// count, compressor name, depth and the -1 colour table marker.
	if a.kind != "jpeg" || len(d) < 78 || !mp4Zero(d[8:12]) || !mp4Zero(d[36:40]) || binary.BigEndian.Uint16(d[40:]) != 1 || binary.BigEndian.Uint16(d[76:]) != 0xffff {
		return errMediaHeld
	}
	for _, c := range d[12:16] {
		if c != 0 && (c < 0x20 || c > 0x7e) {
			return errMediaHeld
		}
	}
	// An optional bit-rate box is the only child.
	if len(d) > 78 {
		v, e := p.boxes(d[78:])
		if e != nil || len(v) != 1 || v[0].kind != "btrt" || len(v[0].data) != 12 {
			return errMediaHeld
		}
	}
	t.pictureW, t.pictureH = int(binary.BigEndian.Uint16(d[24:])), int(binary.BigEndian.Uint16(d[26:]))
	name := d[42:74]
	if t.pictureW == 0 || t.pictureH == 0 || int(name[0]) > 31 || !mp4Zero(name[1+int(name[0]):]) || !p.technicalName(name[1:1+int(name[0])]) {
		return errMediaHeld
	}
	t.codec = "jpeg"
	return nil
}

// Font and compressor names are short technical identifiers, not
// descriptive text: plain ASCII words that carry no private value.
func (p *mp4Inspector) technicalName(b []byte) bool {
	if len(b) > 64 {
		return false
	}
	for _, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ' ' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return p.meta.meta.retentionOnly || !p.meta.knownPrivate(b)
}
func (p *mp4Inspector) chapterSample(b []byte) bool {
	if len(b) < 2 {
		return false
	}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	if n > len(b) || !p.meta.text(string(b[:n])) {
		return false
	}
	b = b[n:]
	return len(b) == 0 || bytes.Equal(b, []byte{0, 0, 0, 12, 'e', 'n', 'c', 'd', 0, 0, 1, 0})
}
