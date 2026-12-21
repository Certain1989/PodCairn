package podcairn

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"unicode/utf16"
)

// Independently implemented bounded reader for the ASF object/packet framing
// described at https://learn.microsoft.com/en-us/windows/win32/medfound/asf-file-structure
// and exercised against separately encoded WMA1/WMA2 publications. This is
// structural qualification, not a decoder, DRM handler or general ASF player.
const (
	asfHeader            = "\x30\x26\xb2\x75\x8e\x66\xcf\x11\xa6\xd9\x00\xaa\x00\x62\xce\x6c"
	asfData              = "\x36\x26\xb2\x75\x8e\x66\xcf\x11\xa6\xd9\x00\xaa\x00\x62\xce\x6c"
	asfFile              = "\xa1\xdc\xab\x8c\x47\xa9\xcf\x11\x8e\xe4\x00\xc0\x0c\x20\x53\x65"
	asfExtension         = "\xb5\x03\xbf\x5f\x2e\xa9\xcf\x11\x8e\xe3\x00\xc0\x0c\x20\x53\x65"
	asfExtensionReserved = "\x11\xd2\xd3\xab\xba\xa9\xcf\x11\x8e\xe6\x00\xc0\x0c\x20\x53\x65"
	asfStream            = "\x91\x07\xdc\xb7\xb7\xa9\xcf\x11\x8e\xe6\x00\xc0\x0c\x20\x53\x65"
	asfAudio             = "\x40\x9e\x69\xf8\x4d\x5b\xcf\x11\xa8\xfd\x00\x80\x5f\x5c\x44\x2b"
	asfAudioSpread       = "\x50\xcd\xc3\xbf\x8f\x61\xcf\x11\x8b\xb2\x00\xaa\x00\xb4\xe2\x20"
	asfNoCorrection      = "\x00\x57\xfb\x20\x55\x5b\xcf\x11\xa8\xfd\x00\x80\x5f\x5c\x44\x2b"
	asfCodec             = "\x40\x52\xd1\x86\x1d\x31\xd0\x11\xa3\xa4\x00\xa0\xc9\x03\x48\xf6"
	asfCodecReserved     = "\x41\x52\xd1\x86\x1d\x31\xd0\x11\xa3\xa4\x00\xa0\xc9\x03\x48\xf6"
	asfDescription       = "\x33\x26\xb2\x75\x8e\x66\xcf\x11\xa6\xd9\x00\xaa\x00\x62\xce\x6c"
	asfExtended          = "\x40\xa4\xd0\xd2\x07\xe3\xd2\x11\x97\xf0\x00\xa0\xc9\x5e\xa8\x50"
	asfPadding           = "\x74\xd4\x06\x18\xdf\xca\x09\x45\xa4\xba\x9a\xab\xcb\x96\xaa\xe8"
	asfSimpleIndex       = "\x90\x08\x00\x33\xb1\xe5\xcf\x11\x89\xf4\x00\xa0\xc9\x03\x49\xcb"
	asfBitrate           = "\xce\x75\xf8\x7b\x8d\x46\xd1\x11\x8d\x82\x00\x60\x97\xc9\xa2\xb2"
	// Header extension objects written by ordinary Windows Media encoders.
	asfCompatibility    = "\x5d\x8b\xf1\x26\x84\x45\xec\x47\x9f\x5f\x0e\x65\x1f\x04\x52\xc9"
	asfMetadataObject   = "\xea\xcb\xf8\xc5\xaf\x5b\x77\x48\x84\x67\xaa\x8c\x44\xfa\x4c\xca"
	asfLanguageList     = "\xa9\x46\x43\x7c\xe0\xef\xfc\x4b\xb2\x29\x39\x3e\xde\x41\x5c\x85"
	asfStreamExtended   = "\xcb\xa5\xe6\x14\x72\xc6\x32\x43\x83\x99\xa9\x69\x52\x06\x5b\x5a"
	asfIndexPlaceholder = "\x20\xde\xaa\xd9\x17\x7c\x9c\x4f\xbc\x28\x85\x55\xdd\x98\xe2\xa2"
)

type asfCursor struct {
	b   []byte
	bad bool
}

func (c *asfCursor) take(n int) []byte {
	if n < 0 || n > len(c.b) {
		c.bad = true
		return nil
	}
	v := c.b[:n]
	c.b = c.b[n:]
	return v
}
func (c *asfCursor) number(n int) uint32 {
	b := c.take(n)
	if c.bad {
		return 0
	}
	var v uint32
	for i, x := range b {
		v |= uint32(x) << (8 * i)
	}
	return v
}
func (c *asfCursor) varNumber(kind byte) uint32 { return c.number([4]int{0, 1, 2, 4}[kind&3]) }
func asfU16(b []byte) uint16                    { return binary.LittleEndian.Uint16(b) }
func asfU32(b []byte) uint32                    { return binary.LittleEndian.Uint32(b) }
func asfU64(b []byte) uint64                    { return binary.LittleEndian.Uint64(b) }

// UTF-16LE strings have explicit byte extents. Accept a single terminal NUL,
// never ignore an embedded suffix or replace invalid surrogate pairs.
func asfText(b []byte) (string, bool) {
	if len(b)%2 != 0 || len(b) > maxTagBytes {
		return "", false
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = asfU16(b[2*i:])
	}
	if len(u) > 0 && u[len(u)-1] == 0 {
		u = u[:len(u)-1]
	}
	for i := 0; i < len(u); i++ {
		v := u[i]
		if v == 0 {
			return "", false
		}
		if v >= 0xd800 && v <= 0xdbff {
			if i+1 >= len(u) || u[i+1] < 0xdc00 || u[i+1] > 0xdfff {
				return "", false
			}
			i++
		} else if v >= 0xdc00 && v <= 0xdfff {
			return "", false
		}
	}
	return string(utf16.Decode(u)), true
}
func asfMetadataText(p *passthroughMetadata, b []byte, notes bool) error {
	s, ok := asfText(b)
	if !ok {
		return errMediaMetadata
	}
	if notes {
		if !p.notes(s) {
			return errMediaMetadata
		}
	} else if !p.text(s) {
		return errMediaMetadata
	}
	return nil
}
func asfMetadata(p *passthroughMetadata, id string, b []byte) error {
	c := asfCursor{b: b}
	switch id {
	case asfDescription:
		var lens [5]int
		for i := range lens {
			lens[i] = int(c.number(2))
		}
		for i, n := range lens {
			if e := asfMetadataText(p, c.take(n), i == 3); e != nil {
				return e
			}
		}
	case asfExtended:
		n := c.number(2)
		if n > maxID3Frames {
			return errMediaInspectionLimit
		}
		for range n {
			name, ok := asfText(c.take(int(c.number(2))))
			if !ok || name == "" {
				return errMediaMetadata
			}
			kind := c.number(2)
			raw := c.take(int(c.number(2)))
			if c.bad {
				return errMediaMetadata
			}
			if e := asfAttribute(p, name, kind, raw, 4); e != nil {
				return e
			}
		}
	case asfCodec:
		if string(c.take(16)) != asfCodecReserved {
			return errMediaHeld
		}
		n := c.number(4)
		if n != 1 {
			return errMediaCodec
		}
		if c.number(2) != 2 {
			return errMediaCodec
		}
		for range 2 {
			if e := asfMetadataText(p, c.take(2*int(c.number(2))), false); e != nil {
				return e
			}
		}
		if c.number(2) != 2 {
			return errMediaCodec
		}
		k := c.number(2)
		if k != 0x160 && k != 0x161 {
			return errMediaCodec
		}
	}
	if c.bad || len(c.b) != 0 {
		return errMediaMetadata
	}
	return nil
}

// asfAttribute qualifies one named attribute value of the extended content
// description or metadata objects. Their boolean widths differ (4 and 2 bytes).
func asfAttribute(p *passthroughMetadata, name string, kind uint32, raw []byte, boolBytes int) error {
	// Unknown attributes and binary values remain intact; they are
	// delivered only under the owner rule without a known private value.
	if !p.meta.retentionOnly {
		switch strings.ToLower(name) {
		case "wm/encodingsettings", "wm/albumtitle", "wm/albumartist", "wm/genre", "wm/year", "wm/tracknumber", "wm/composer", "wm/publisher", "wm/language", "wm/description", "title", "author", "copyright", "description":
		default:
			if !p.ownerOpaque(raw) {
				return errMediaMetadata
			}
		}
		if !p.text(name) {
			return errMediaMetadata
		}
	}
	switch kind {
	case 0:
		return asfMetadataText(p, raw, strings.EqualFold(name, "Description") || strings.EqualFold(name, "WM/Description"))
	case 1:
		if !p.meta.retentionOnly && !p.ownerOpaque(raw) {
			return errMediaMetadata
		}
	case 2:
		if len(raw) != boolBytes {
			return errMediaMetadata
		}
	case 3:
		if len(raw) != 4 {
			return errMediaMetadata
		}
	case 4:
		if len(raw) != 8 {
			return errMediaMetadata
		}
	case 5:
		if len(raw) != 2 {
			return errMediaMetadata
		}
	case 6:
		if boolBytes != 2 || len(raw) != 16 {
			return errMediaMetadata
		}
	default:
		return errMediaMetadata
	}
	return nil
}

// asfHeaderExtension accepts only the bounded, non-structural objects that
// Windows Media encoders place there: compatibility flags, a language list,
// per-stream metadata attributes, the extended properties of the single audio
// stream (without stream names or payload extension systems, which would
// change payload parsing), index placeholders and padding. Anything else,
// including mutual exclusion, bandwidth sharing or protection objects, keeps
// the original unqualified.
func asfHeaderExtension(p *passthroughMetadata, b []byte) (streams []uint32, err error) {
	if len(b) < 22 || string(b[:16]) != asfExtensionReserved || asfU16(b[16:]) != 6 || uint64(asfU32(b[18:])) != uint64(len(b)-22) {
		return nil, errMediaCodec
	}
	seen := map[string]bool{}
	c := asfCursor{b: b[22:]}
	for len(c.b) > 0 {
		if len(c.b) < 24 {
			return nil, errMediaHeld
		}
		id := string(c.take(16))
		n := uint64(c.number(4)) | uint64(c.number(4))<<32
		if n < 24 || n-24 > uint64(len(c.b)) || seen[id] && id != asfPadding {
			return nil, errMediaHeld
		}
		seen[id] = true
		v := c.take(int(n - 24))
		switch id {
		case asfCompatibility:
			if len(v) != 2 {
				return nil, errMediaCodec
			}
		case asfIndexPlaceholder:
			if !allZero(v) {
				return nil, errMediaCodec
			}
		case asfPadding:
			if !p.meta.retentionOnly && !allZero(v) {
				return nil, errMediaMetadata
			}
		case asfLanguageList:
			l := asfCursor{b: v}
			for range l.number(2) {
				if e := asfMetadataText(p, l.take(int(l.number(1))), false); e != nil {
					return nil, e
				}
			}
			if l.bad || len(l.b) != 0 {
				return nil, errMediaMetadata
			}
		case asfMetadataObject:
			l := asfCursor{b: v}
			count := l.number(2)
			if count > maxID3Frames {
				return nil, errMediaInspectionLimit
			}
			for range count {
				reserved, stream := l.number(2), l.number(2)
				nameBytes, kind, dataBytes := l.number(2), l.number(2), l.number(4)
				name, ok := asfText(l.take(int(nameBytes)))
				raw := l.take(int(dataBytes))
				if l.bad || !ok || name == "" || reserved != 0 || stream > 127 {
					return nil, errMediaMetadata
				}
				if stream != 0 { // zero describes the whole file
					streams = append(streams, stream)
				}
				if e := asfAttribute(p, name, kind, raw, 2); e != nil {
					return nil, e
				}
			}
			if l.bad || len(l.b) != 0 {
				return nil, errMediaMetadata
			}
		case asfStreamExtended:
			// Fixed 64-byte form: times, bitrates, buffers, maximum object
			// size, flags, stream number, language index, frame time and zero
			// stream-name and payload-extension-system counts.
			if len(v) != 64 || asfU16(v[60:]) != 0 || asfU16(v[62:]) != 0 || asfU32(v[44:])&^uint32(0x0f) != 0 {
				return nil, errMediaCodec
			}
			streams = append(streams, uint32(asfU16(v[48:])))
		default:
			return nil, errMediaCodec
		}
	}
	if c.bad {
		return nil, errMediaHeld
	}
	return streams, nil
}

type asfAudioStream struct {
	stream                  byte
	block                   uint32
	object, total, received uint32
	seen                    bool
}

func asfInspectStream(b []byte) (asfAudioStream, error) {
	var a asfAudioStream
	if len(b) < 54 || string(b[:16]) != asfAudio {
		return a, errMediaCodec
	}
	n, correction := asfU32(b[40:]), asfU32(b[44:])
	flags := asfU16(b[48:])
	// The trailing reserved doubleword is not interpreted; Windows Media
	// encoders leave arbitrary values there.
	if flags == 0 || flags > 127 || uint64(n)+uint64(correction) != uint64(len(b)-54) || n < 18 || n > 1024 {
		return a, errMediaCodec
	}
	w := b[54 : 54+int(n)]
	k := asfU16(w)
	channels, rate, avg, block, bits := asfU16(w[2:]), asfU32(w[4:]), asfU32(w[8:]), asfU16(w[12:]), asfU16(w[14:])
	extra := asfU16(w[16:])
	if channels < 1 || channels > 2 || rate < 8000 || rate > 48000 || avg == 0 || block == 0 || bits != 16 || int(extra)+18 != len(w) || !(k == 0x160 && extra == 4 || k == 0x161 && extra == 10) {
		return a, errMediaCodec
	}
	ec := b[54+int(n):]
	switch string(b[16:32]) {
	case asfNoCorrection:
		if len(ec) != 0 {
			return a, errMediaCodec
		}
	case asfAudioSpread:
		if len(ec) != 8 || ec[0] != 1 || asfU16(ec[1:]) != block || asfU16(ec[3:]) != block || asfU16(ec[5:]) != 1 || ec[7] != 0 {
			return a, errMediaCodec
		}
	default:
		return a, errMediaCodec
	}
	a.stream = byte(flags)
	a.block = uint32(block)
	return a, nil
}

// Inspect every packet's complete payload extents and media-object assembly.
// This profile uses a single audio stream, fixed packet sizes, ordinary
// replicated length/timestamp data and non-compressed payload headers.
func (a *asfAudioStream) packet(b []byte, retain bool) error {
	c := asfCursor{b: b}
	flags := byte(c.number(1))
	if flags&0x80 != 0 {
		if flags != 0x82 || c.number(2) != 0 {
			return errMediaCodec
		}
		flags = byte(c.number(1))
	}
	if flags&0x80 != 0 {
		return errMediaHeld
	}
	prop := byte(c.number(1))
	if prop>>6 != 1 {
		return errMediaHeld
	}
	length := c.varNumber(flags >> 5)
	c.varNumber(flags >> 1)
	pad := c.varNumber(flags >> 3)
	c.take(6)
	if c.bad || length != 0 && uint64(length) != uint64(len(b)) || uint64(pad) >= uint64(len(c.b)) {
		return errMediaHeld
	}
	end := len(c.b) - int(pad)
	if !retain && !allZero(c.b[end:]) {
		return errMediaMetadata
	}
	c.b = c.b[:end]
	count, kind := 1, byte(0)
	if flags&1 != 0 {
		v := byte(c.number(1))
		count = int(v & 63)
		kind = v >> 6
		if count == 0 || kind == 0 {
			return errMediaHeld
		}
	}
	for range count {
		stream := byte(c.number(1)) & 127
		obj := c.varNumber(prop >> 4)
		off := c.varNumber(prop >> 2)
		r := c.varNumber(prop)
		if r != 8 || stream != a.stream {
			return errMediaCodec
		}
		total := c.number(4)
		c.number(4)
		n := len(c.b)
		if kind != 0 {
			n = int(c.varNumber(kind))
		}
		if c.bad || n <= 0 || n > len(c.b) || total == 0 || total%a.block != 0 || uint64(off)+uint64(n) > uint64(total) {
			return errMediaHeld
		}
		if off == 0 {
			if a.seen && a.received != a.total {
				return errMediaHeld
			}
			a.object = obj
			a.total = total
			a.received = 0
			a.seen = true
		} else if !a.seen || obj != a.object || total != a.total || off != a.received {
			return errMediaHeld
		}
		a.received += uint32(n)
		c.take(n)
	}
	if c.bad || len(c.b) != 0 {
		return errMediaHeld
	}
	return nil
}

func inspectASF(ctx context.Context, f *os.File, size int64, m *PodcastMeta) error {
	if size < 80 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	var head [30]byte
	if _, e := f.ReadAt(head[:], 0); e != nil {
		return errBodyRead
	}
	end := asfU64(head[16:])
	count := asfU32(head[24:])
	if string(head[:16]) != asfHeader || end < 30 || end > uint64(size-50) || end > maxTagBytes || count == 0 || count > maxID3Frames || head[28] != 1 || head[29] != 2 {
		return errMediaHeld
	}
	p := passthroughMetadata{ctx: ctx, meta: m}
	var fileID string
	var packets uint64
	var packetSize uint32
	var audio asfAudioStream
	var streams []uint32
	seen := map[string]bool{}
	pos := int64(30)
	for range count {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if int64(end)-pos < 24 {
			return errMediaHeld
		}
		var h [24]byte
		if _, e := f.ReadAt(h[:], pos); e != nil {
			return errBodyRead
		}
		n := asfU64(h[16:])
		id := string(h[:16])
		if n < 24 || n > uint64(int64(end)-pos) || seen[id] && id != asfPadding {
			return errMediaHeld
		}
		seen[id] = true
		b := make([]byte, int(n)-24)
		if _, e := f.ReadAt(b, pos+24); e != nil {
			return errBodyRead
		}
		pos += int64(n)
		switch id {
		case asfFile:
			if len(b) != 80 || asfU64(b[16:]) != uint64(size) || asfU32(b[64:])&^uint32(2) != 0 {
				return errMediaHeld
			}
			fileID = string(b[:16])
			packets = asfU64(b[32:])
			packetSize = asfU32(b[68:])
			if packets == 0 || packetSize < 64 || packetSize > 1<<20 || packetSize != asfU32(b[72:]) || packets > uint64(size)/uint64(packetSize) {
				return errMediaHeld
			}
		case asfExtension:
			// Unknown extensions can contain hidden stream or protection objects.
			s, e := asfHeaderExtension(&p, b)
			if e != nil {
				return e
			}
			streams = append(streams, s...)
		case asfBitrate:
			// One bitrate record; its stream must be the single audio stream.
			if len(b) != 8 || asfU16(b) != 1 || asfU16(b[2:])&^uint16(127) != 0 {
				return errMediaCodec
			}
			streams = append(streams, uint32(asfU16(b[2:])))
		case asfStream:
			var e error
			audio, e = asfInspectStream(b)
			if e != nil {
				return e
			}
		case asfCodec, asfDescription, asfExtended:
			if e := asfMetadata(&p, id, b); e != nil {
				return e
			}
		case asfPadding:
			if !m.retentionOnly && !allZero(b) {
				return errMediaMetadata
			}
		default:
			return errMediaCodec // not an authorization to accept unknown/DRM/video objects
		}
	}
	if pos != int64(end) || !seen[asfFile] || !seen[asfExtension] || audio.stream == 0 {
		return errMediaHeld
	}
	for _, s := range streams {
		if s != uint32(audio.stream) {
			return errMediaCodec
		}
	}
	var data [50]byte
	if _, e := f.ReadAt(data[:], pos); e != nil {
		return errBodyRead
	}
	length := asfU64(data[16:])
	if string(data[:16]) != asfData || length != 50+packets*uint64(packetSize) || length > uint64(size-pos) || string(data[24:40]) != fileID || asfU64(data[40:]) != packets || data[48] != 1 || data[49] != 1 {
		return errMediaHeld
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, pos+50, int64(length)-50), 64<<10)
	buf := make([]byte, packetSize)
	for range packets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, e := io.ReadFull(r, buf); e != nil {
			return errBodyRead
		}
		if e := audio.packet(buf, m.retentionOnly); e != nil {
			return e
		}
	}
	if !audio.seen || audio.received != audio.total {
		return errMediaHeld
	}
	pos += int64(length)
	// The optional simple index has fixed-width packet references, not media.
	if pos < size {
		if size-pos < 56 {
			return errMediaHeld
		}
		var h [56]byte
		if _, e := f.ReadAt(h[:], pos); e != nil {
			return errBodyRead
		}
		n := uint64(asfU32(h[52:]))
		if string(h[:16]) != asfSimpleIndex || asfU64(h[16:]) != uint64(size-pos) || string(h[24:40]) != fileID || asfU64(h[40:]) == 0 || n > (uint64(size-pos)-56)/6 || 56+6*n != uint64(size-pos) {
			return errMediaHeld
		}
		r := bufio.NewReaderSize(io.NewSectionReader(f, pos+56, int64(6*n)), 64<<10)
		var v [6]byte
		for range n {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, e := io.ReadFull(r, v[:]); e != nil {
				return errBodyRead
			}
			p, c := uint64(asfU32(v[:])), uint64(asfU16(v[4:]))
			if c == 0 || p >= packets || c > packets-p || c > uint64(asfU32(h[48:])) {
				return errMediaHeld
			}
		}
	}
	return ctx.Err()
}
