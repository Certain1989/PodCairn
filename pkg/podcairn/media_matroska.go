package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"math"
	"os"
	"strings"
)

// A bounded EBML reader for self-contained, audio-only WebM/Matroska. Element
// lengths must account for the entire file. This is not a video demuxer.
type ebmlElement struct {
	id         uint64
	start, end int64
	unknown    bool
}
type ebmlInspector struct {
	ctx        context.Context
	f          *os.File
	p          passthroughMetadata
	count      int
	track, uid uint64
	streams    int
	vorbis     *vorbisSetup
	codec      string
	scale      uint64
	frames     uint64
	lastTime   int64
	webm       bool
}

func ebmlVint(b []byte, identifier bool) (uint64, int, bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	n := 1
	for b[0]&(0x80>>uint(n-1)) == 0 {
		n++
	}
	if n > len(b) || identifier && n > 4 {
		return 0, 0, false
	}
	var x uint64
	for _, v := range b[:n] {
		x = x<<8 | uint64(v)
	}
	if !identifier {
		x ^= uint64(1) << uint(7*n)
	}
	return x, n, true
}
func (p *ebmlInspector) element(pos, end int64) (ebmlElement, error) {
	var e ebmlElement
	if p.ctx.Err() != nil {
		return e, p.ctx.Err()
	}
	p.count++
	if p.count > 4_000_000 || pos >= end {
		return e, errMediaHeld
	}
	var h [12]byte
	n := min(int64(len(h)), end-pos)
	if _, er := p.f.ReadAt(h[:n], pos); er != nil {
		return e, errBodyRead
	}
	id, ni, ok := ebmlVint(h[:n], true)
	if !ok {
		return e, errMediaHeld
	}
	sz, ns, ok := ebmlVint(h[ni:n], false)
	if !ok {
		return e, errMediaHeld
	}
	at := pos + int64(ni+ns)
	unknown := sz == (uint64(1)<<uint(7*ns))-1
	if unknown {
		sz = uint64(end - at)
	}
	if sz > uint64(end-at) {
		return e, errMediaHeld
	}
	return ebmlElement{id, at, at + int64(sz), unknown}, nil
}
func (p *ebmlInspector) children(e ebmlElement, limit int, fn func(ebmlElement) error) error {
	for pos, count := e.start, 0; pos < e.end; count++ {
		if count >= limit {
			return errMediaHeld
		}
		c, er := p.element(pos, e.end)
		if er != nil {
			return er
		}
		if c.unknown {
			return errMediaHeld
		}
		if c.id == 0xbf {
			// CRC-32 is little-endian and covers the parent payload except
			// for the CRC element itself. Its first-child placement avoids
			// multiple passes over arbitrary data.
			if count != 0 || c.end-c.start != 4 {
				return errMediaHeld
			}
			var want [4]byte
			if _, er = p.f.ReadAt(want[:], c.start); er != nil {
				return errBodyRead
			}
			h := crc32.NewIEEE()
			var buf [64 << 10]byte
			for at := c.end; at < e.end; {
				if p.ctx.Err() != nil {
					return p.ctx.Err()
				}
				n := min(int64(len(buf)), e.end-at)
				if _, er = p.f.ReadAt(buf[:n], at); er != nil {
					return errBodyRead
				}
				h.Write(buf[:n])
				at += n
			}
			if h.Sum32() != binary.LittleEndian.Uint32(want[:]) {
				return errMediaHeld
			}
			pos = c.end
			continue
		}
		if er = fn(c); er != nil {
			return er
		}
		pos = c.end
	}
	return nil
}
func (p *ebmlInspector) data(e ebmlElement, limit int64) ([]byte, error) {
	n := e.end - e.start
	if n > limit {
		return nil, errMediaHeld
	}
	b := make([]byte, n)
	if _, er := p.f.ReadAt(b, e.start); er != nil {
		return nil, errBodyRead
	}
	return b, nil
}
func (p *ebmlInspector) uint(e ebmlElement) (uint64, error) {
	b, er := p.data(e, 8)
	if er != nil {
		return 0, er
	}
	if len(b) == 0 {
		return 0, errMediaHeld
	}
	var n uint64
	for _, v := range b {
		n = n<<8 | uint64(v)
	}
	return n, nil
}
func (p *ebmlInspector) float(e ebmlElement) (float64, error) {
	b, er := p.data(e, 8)
	if er != nil {
		return 0, er
	}
	var v float64
	switch len(b) {
	case 4:
		v = float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case 8:
		v = math.Float64frombits(binary.BigEndian.Uint64(b))
	default:
		return 0, errMediaHeld
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, errMediaHeld
	}
	return v, nil
}
func (p *ebmlInspector) text(e ebmlElement) (string, error) {
	b, er := p.data(e, maxMediaNoteBytes)
	if er != nil {
		return "", er
	}
	if er = p.p.budget(len(b)); er != nil {
		return "", er
	}
	s := string(bytes.TrimRight(b, "\x00"))
	if !p.p.notes(s) {
		return "", errMediaHeld
	}
	return s, nil
}
func (p *ebmlInspector) opaque(e ebmlElement) error {
	if !p.p.meta.retentionOnly {
		return errMediaHeld
	}
	return p.p.budget(int(e.end - e.start))
}
func (p *ebmlInspector) padding(e ebmlElement) error {
	b, er := p.data(e, maxTagBytes)
	if er != nil {
		return er
	}
	if !mp4Zero(b) && !p.p.meta.retentionOnly {
		return errMediaHeld
	}
	return p.p.budget(len(b))
}
func (p *ebmlInspector) header(e ebmlElement) error {
	if e.id != 0x1a45dfa3 || e.unknown || e.end-e.start > 4096 {
		return errMediaHeld
	}
	seen := map[uint64]bool{}
	var doc string
	er := p.children(e, 16, func(c ebmlElement) error {
		if seen[c.id] {
			return errMediaHeld
		}
		seen[c.id] = true
		switch c.id {
		case 0x4282:
			b, er := p.data(c, 16)
			if er != nil {
				return er
			}
			doc = string(b)
		case 0x4286, 0x42f7, 0x42f2, 0x42f3, 0x4287, 0x4285:
			n, er := p.uint(c)
			if er != nil {
				return er
			}
			switch c.id {
			case 0x4286, 0x42f7:
				if n != 1 {
					return errMediaHeld
				}
			case 0x42f2:
				if n > 4 || n == 0 {
					return errMediaHeld
				}
			case 0x42f3:
				if n > 8 || n == 0 {
					return errMediaHeld
				}
			default:
				if n == 0 || n > 4 {
					return errMediaHeld
				}
			}
		default:
			return errMediaHeld
		}
		return nil
	})
	if er != nil {
		return er
	}
	if doc != "webm" && doc != "matroska" {
		return errMediaHeld
	}
	p.webm = doc == "webm"
	return nil
}
func (p *ebmlInspector) info(e ebmlElement) error {
	return p.children(e, 128, func(c ebmlElement) error {
		switch c.id {
		case 0x2ad7b1:
			n, er := p.uint(c)
			if er != nil || n == 0 || n > 1_000_000_000 {
				return errMediaHeld
			}
			p.scale = n
		case 0x4489:
			_, er := p.float(c)
			return er
		case 0x4d80, 0x5741, 0x7ba9:
			_, er := p.text(c)
			return er
		case 0x73a4, 0x4461: // segment identifier and UTC date
			if c.end-c.start != 16 && c.id == 0x73a4 || c.end-c.start != 8 && c.id == 0x4461 {
				return errMediaHeld
			}
		case 0xec:
			return p.padding(c)
		default:
			return p.opaque(c)
		}
		return nil
	})
}
func (p *ebmlInspector) tracks(e ebmlElement) error {
	if p.track != 0 {
		return errMediaHeld
	}
	var ch uint64 = 1
	var rate float64 = 8000
	var kind uint64
	var config []byte
	var codec string
	er := p.children(e, 16, func(t ebmlElement) error {
		if t.id != 0xae || p.track != 0 {
			return errMediaHeld
		}
		seen := map[uint64]bool{}
		return p.children(t, 128, func(c ebmlElement) error {
			if seen[c.id] {
				return errMediaHeld
			}
			seen[c.id] = true
			switch c.id {
			case 0xd7:
				n, er := p.uint(c)
				if er != nil || n == 0 || n > 0x0fffffff {
					return errMediaHeld
				}
				p.track = n
			case 0x73c5:
				n, er := p.uint(c)
				if er != nil || n == 0 {
					return errMediaHeld
				}
				p.uid = n
			case 0x83:
				n, er := p.uint(c)
				if er != nil {
					return er
				}
				kind = n
			case 0x86:
				b, er := p.data(c, 32)
				if er != nil {
					return er
				}
				codec = string(b)
			case 0x63a2:
				b, er := p.data(c, maxTagBytes)
				if er != nil {
					return er
				}
				config = b
			case 0xe1:
				return p.children(c, 16, func(a ebmlElement) error {
					switch a.id {
					case 0x9f:
						n, er := p.uint(a)
						if er != nil {
							return er
						}
						ch = n
					case 0xb5, 0x78b5:
						n, er := p.float(a)
						if er != nil {
							return er
						}
						rate = n
					case 0x6264:
						n, er := p.uint(a)
						if er != nil || n == 0 || n > 64 {
							return errMediaHeld
						}
					default:
						return p.opaque(a)
					}
					return nil
				})
			case 0x22b59c, 0x22b59d, 0x536e, 0x258688:
				_, er := p.text(c)
				return er
			case 0x55ee: // maximum BlockAdditionID; no additions are supported
				n, er := p.uint(c)
				if er != nil || n != 0 {
					return errMediaHeld
				}
			case 0x88, 0x9c, 0xb9, 0x55aa, 0x56aa, 0x56bb, 0x23e383:
				_, er := p.uint(c)
				return er
			default:
				return errMediaHeld // reject encryption, external mappings, video and unsupported track structures
			}
			return nil
		})
	})
	if er != nil {
		return er
	}
	if kind != 2 || p.track == 0 || p.uid == 0 || ch == 0 || ch > 8 || rate < 1 || rate > 768000 {
		return errMediaHeld
	}
	switch codec {
	case "A_OPUS":
		if len(config) < 19 || !bytes.Equal(config[:8], []byte("OpusHead")) || config[8] != 1 || uint64(config[9]) != ch || rate != 48000 {
			return errMediaHeld
		}
		p.streams = 1
		if config[18] == 0 {
			if ch > 2 || len(config) != 19 {
				return errMediaHeld
			}
		} else if config[18] == 1 {
			if len(config) != 21+int(ch) || config[19] == 0 || config[20] > config[19] || uint64(config[19])+uint64(config[20]) != ch {
				return errMediaHeld
			}
			p.streams = int(config[19])
			seen := map[byte]bool{}
			for _, v := range config[21:] {
				if uint64(v) >= ch || seen[v] {
					return errMediaHeld
				}
				seen[v] = true
			}
		} else {
			return errMediaHeld
		}
	case "A_VORBIS":
		// Matroska stores the three Vorbis headers using Xiph lacing.
		if len(config) < 3 || config[0] != 2 {
			return errMediaHeld
		}
		b := config[1:]
		var sizes [2]int
		for i := range sizes {
			for {
				if len(b) == 0 || sizes[i] > maxTagBytes {
					return errMediaHeld
				}
				v := int(b[0])
				b = b[1:]
				sizes[i] += v
				if v < 255 {
					break
				}
			}
		}
		if sizes[0] != 30 || sizes[1] < 8 || sizes[0]+sizes[1] >= len(b) {
			return errMediaHeld
		}
		ident, comment, setup := b[:sizes[0]], b[sizes[0]:sizes[0]+sizes[1]], b[sizes[0]+sizes[1]:]
		if !bytes.HasPrefix(ident, []byte("\x01vorbis")) || binary.LittleEndian.Uint32(ident[7:11]) != 0 || uint64(ident[11]) != ch || float64(binary.LittleEndian.Uint32(ident[12:16])) != rate || ident[28]&15 < 6 || ident[28]>>4 > 13 || ident[28]&15 > ident[28]>>4 || ident[29] != 1 || !bytes.HasPrefix(comment, []byte("\x03vorbis")) || !bytes.HasPrefix(setup, []byte("\x05vorbis")) {
			return errMediaHeld
		}
		rest, er := p.p.comments(comment[7:])
		if er != nil {
			return er
		}
		if !bytes.Equal(rest, []byte{1}) {
			return errMediaHeld
		}
		if er = p.p.budget(len(setup)); er != nil {
			return er
		}
		var ok bool
		p.vorbis, ok = parseVorbisSetup(p.ctx, setup[7:], uint32(ch), uint64(1)<<uint(ident[28]&15), uint64(1)<<uint(ident[28]>>4))
		if !ok {
			return errMediaHeld
		}
	default:
		return errMediaHeld
	}
	p.codec = codec
	return nil
}
func (p *ebmlInspector) block(e ebmlElement, clock uint64) error {
	if (p.codec != "A_OPUS" && p.codec != "A_VORBIS") || clock > math.MaxInt64 {
		return errMediaHeld
	}
	b, er := p.data(e, 1<<20)
	if er != nil {
		return er
	}
	track, n, ok := ebmlVint(b, false)
	if !ok || track != p.track || len(b) < n+4 {
		return errMediaHeld
	}
	stamp := int64(int16(binary.BigEndian.Uint16(b[n:])))
	if stamp > 0 && clock > uint64(math.MaxInt64-stamp) {
		return errMediaHeld
	}
	at := int64(clock) + stamp
	if p.frames > 0 && at < p.lastTime {
		return errMediaHeld
	}
	p.lastTime = at
	// Ordinary publisher files use one Opus packet per block. Laced blocks
	// require independent size and timing validation and are not assumed safe.
	flags := b[n+2]
	if flags&0x76 != 0 {
		return errMediaHeld
	}
	if p.codec == "A_OPUS" {
		if _, ok := opusMultiSamples(b[n+3:], p.streams); !ok {
			return errMediaHeld
		}
	} else {
		if _, ok := p.vorbis.packetSamples(b[n+3:]); !ok {
			return errMediaHeld
		}
	}
	p.frames++
	return nil
}
func (p *ebmlInspector) cluster(e ebmlElement) error {
	var clock uint64
	var have bool
	before := p.frames
	er := p.children(e, 2_000_000, func(c ebmlElement) error {
		switch c.id {
		case 0xe7:
			if have {
				return errMediaHeld
			}
			n, er := p.uint(c)
			if er != nil {
				return er
			}
			clock = n
			have = true
		case 0xa3:
			if !have {
				return errMediaHeld
			}
			return p.block(c, clock)
		case 0xa0:
			if !have {
				return errMediaHeld
			}
			var got bool
			er := p.children(c, 8, func(b ebmlElement) error {
				switch b.id {
				case 0xa1:
					if got {
						return errMediaHeld
					}
					got = true
					return p.block(b, clock)
				case 0x75a2, 0x9b:
					_, er := p.uint(b)
					return er
				default:
					return errMediaHeld
				}
			})
			if er != nil {
				return er
			}
			if !got {
				return errMediaHeld
			}
		case 0xa7, 0xab:
			_, er := p.uint(c)
			return er
		case 0xec:
			return p.padding(c)
		default:
			return errMediaHeld
		}
		return nil
	})
	if er != nil {
		return er
	}
	if !have || p.frames == before {
		return errMediaHeld
	}
	return nil
}
func (p *ebmlInspector) tags(e ebmlElement, depth int) error {
	if depth > 8 {
		return errMediaHeld
	}
	return p.children(e, maxID3Frames, func(c ebmlElement) error {
		switch c.id {
		case 0x7373, 0x63c0, 0x67c8:
			return p.tags(c, depth+1)
		case 0x45a3, 0x4487, 0x447a, 0x447b, 0x63ca:
			_, er := p.text(c)
			return er
		case 0x63c5, 0x63c9, 0x63c4, 0x68ca, 0x4484:
			_, er := p.uint(c)
			return er
		default:
			return p.opaque(c)
		}
	})
}
func (p *ebmlInspector) index(e ebmlElement, depth int) error {
	if depth > 4 {
		return errMediaHeld
	}
	return p.children(e, 2_000_000, func(c ebmlElement) error {
		switch c.id {
		case 0x4dbb, 0xbb, 0xb7:
			return p.index(c, depth+1)
		case 0x53ab:
			b, er := p.data(c, 4)
			if er != nil {
				return er
			}
			_, n, ok := ebmlVint(b, true)
			if !ok || n != len(b) {
				return errMediaHeld
			}
			return nil
		case 0x53ac, 0xb3, 0xf7, 0xf1, 0xf0, 0xb2, 0x5378, 0xea:
			_, er := p.uint(c)
			return er
		default:
			return p.opaque(c)
		}
	})
}
func inspectMatroska(ctx context.Context, f *os.File, size int64, m *PodcastMeta) (string, error) {
	if size < 32 || size > maxEpisodeBytes {
		return "", errMediaHeld
	}
	p := ebmlInspector{ctx: ctx, f: f, p: passthroughMetadata{ctx: ctx, meta: m}, scale: 1_000_000}
	h, er := p.element(0, size)
	if er != nil {
		return "", er
	}
	if er = p.header(h); er != nil {
		return "", er
	}
	seg, er := p.element(h.end, size)
	if er != nil || seg.id != 0x18538067 || seg.end != size {
		return "", errMediaHeld
	}
	var info bool
	er = p.children(seg, 2_000_000, func(c ebmlElement) error {
		switch c.id {
		case 0x1549a966:
			if info {
				return errMediaHeld
			}
			info = true
			return p.info(c)
		case 0x1654ae6b:
			return p.tracks(c)
		case 0x1f43b675:
			return p.cluster(c)
		case 0x1254c367:
			return p.tags(c, 0)
		case 0x114d9b74, 0x1c53bb6b:
			return p.index(c, 0)
		case 0xec:
			return p.padding(c)
		case 0x1043a770, 0x1941a469: // chapters and attachments retained only privately until inspected
			return p.opaque(c)
		default:
			return errMediaHeld
		}
	})
	if er != nil {
		return "", er
	}
	if !info || p.frames == 0 || p.track == 0 || !strings.HasPrefix(p.codec, "A_") {
		return "", errMediaHeld
	}
	if p.webm {
		return "webm", nil
	}
	return "mka", nil
}
