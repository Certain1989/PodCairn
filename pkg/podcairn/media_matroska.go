package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math"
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
	ctx                      context.Context
	f                        io.ReaderAt
	p                        passthroughMetadata
	count                    int
	track, uid               uint64
	streams                  int
	vorbis                   *vorbisSetup
	flac                     *oggFLACStream // shared FLAC packet sequence verifier
	pcmAlign                 int
	audioRate, audioChannels int
	alacMaxBytes             uint32
	ttaFrames                uint64
	wavPackVersion           uint16
	wavPackSamples           uint64
	codec                    string
	scale                    uint64
	duration                 float64
	frames                   uint64
	lastTime                 int64
	webm                     bool
	lacing                   bool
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
	b, er := p.data(e, maxTagBytes)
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

// Unknown elements stay intact: privately under retention, and for delivery
// under the owner rule when the bounded element holds no known private value.
func (p *ebmlInspector) opaque(e ebmlElement) error {
	if !p.p.meta.retentionOnly {
		if !p.p.ownerRule() || e.end-e.start > maxTagBytes {
			return errMediaHeld
		}
		b, er := p.data(e, maxTagBytes)
		if er != nil {
			return er
		}
		if !p.p.ownerOpaque(b) {
			return errMediaHeld
		}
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
	var haveScale, haveDuration bool
	return p.children(e, 128, func(c ebmlElement) error {
		switch c.id {
		case 0x2ad7b1:
			if haveScale {
				return errMediaHeld
			}
			haveScale = true
			n, er := p.uint(c)
			if er != nil || n == 0 || n > 1_000_000_000 {
				return errMediaHeld
			}
			p.scale = n
		case 0x4489:
			if haveDuration {
				return errMediaHeld
			}
			haveDuration = true
			v, er := p.float(c)
			p.duration = v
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
	var channels uint64 = 1
	var sampleBits uint64
	var sampleRateHz float64 = 8000
	var declaredRateHz, outputRateHz float64
	var trackType uint64
	var codecPrivate []byte
	var codec string
	p.lacing = true // Matroska FlagLacing defaults to one.
	// Read one track entry and its bounded audio descriptor before checking the codec.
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
				trackType = n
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
				codecPrivate = b
			case 0xe1:
				audioSeen := map[uint64]bool{}
				return p.children(c, 16, func(a ebmlElement) error {
					if audioSeen[a.id] {
						return errMediaHeld
					}
					audioSeen[a.id] = true
					switch a.id {
					case 0x9f:
						n, er := p.uint(a)
						if er != nil {
							return er
						}
						channels = n
					case 0xb5, 0x78b5:
						n, er := p.float(a)
						if er != nil {
							return er
						}
						sampleRateHz = n
						if a.id == 0xb5 {
							declaredRateHz = n
						} else {
							outputRateHz = n
						}
					case 0x6264:
						n, er := p.uint(a)
						if er != nil || n == 0 || n > 64 {
							return errMediaHeld
						}
						sampleBits = n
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
			case 0x9c:
				n, er := p.uint(c)
				if er != nil || n > 1 {
					return errMediaHeld
				}
				p.lacing = n == 1
			case 0x88, 0xb9, 0x55aa, 0x56aa, 0x56bb, 0x23e383:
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
	if trackType != 2 || p.track == 0 || p.uid == 0 {
		return errMediaHeld
	}
	if channels == 0 || channels > 8 || sampleRateHz < 1 || sampleRateHz > 768000 {
		return errMediaHeld
	}
	// The track descriptor is bounded; validate the codec-specific private data
	// against it before publishing the inspector's audio configuration.
	switch codec {
	case "A_OPUS":
		if len(codecPrivate) < 19 || !bytes.Equal(codecPrivate[:8], []byte("OpusHead")) || codecPrivate[8] != 1 || uint64(codecPrivate[9]) != channels || sampleRateHz != 48000 {
			return errMediaHeld
		}
		var ok bool
		p.streams, ok = opusMapping(int(channels), codecPrivate[18:])
		if !ok {
			return errMediaHeld
		}
	case "A_VORBIS":
		// Matroska stores the three Vorbis headers using Xiph lacing.
		if len(codecPrivate) < 3 || codecPrivate[0] != 2 {
			return errMediaHeld
		}
		b := codecPrivate[1:]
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
		if !bytes.HasPrefix(ident, []byte("\x01vorbis")) || binary.LittleEndian.Uint32(ident[7:11]) != 0 || uint64(ident[11]) != channels || float64(binary.LittleEndian.Uint32(ident[12:16])) != sampleRateHz || ident[28]&15 < 6 || ident[28]>>4 > 13 || ident[28]&15 > ident[28]>>4 || ident[29] != 1 || !bytes.HasPrefix(comment, []byte("\x03vorbis")) || !bytes.HasPrefix(setup, []byte("\x05vorbis")) {
			return errMediaHeld
		}
		rest, er := p.p.comments(comment[7:], 0)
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
		p.vorbis, ok = parseVorbisSetup(p.ctx, setup[7:], uint32(channels), uint64(1)<<uint(ident[28]&15), uint64(1)<<uint(ident[28]>>4))
		if !ok {
			return errMediaHeld
		}
	case "A_AAC":
		cfg, ok := parseAACConfiguration(codecPrivate)
		if p.webm || !ok || sampleRateHz != float64(uint32(sampleRateHz)) || !cfg.validClock(uint32(sampleRateHz)) || uint64(cfg.channels) != channels {
			return errMediaCodec
		}
	case "A_MPEG/L1", "A_MPEG/L2", "A_MPEG/L3":
		if p.webm || len(codecPrivate) != 0 || sampleRateHz != float64(uint32(sampleRateHz)) || channels > 2 {
			return errMediaCodec
		}
	case "A_ALAC":
		// Matroska CodecPrivate can carry an ALACSpecificConfig or a
		// complete QuickTime ALAC box. Use the same cookie constraints
		// as CAF. The strict decoder consumes the complete access units.
		if p.webm || channels > 2 {
			return errMediaCodec
		}
		if len(codecPrivate) == 36 && bigEndian.Uint32(codecPrivate) == 36 && string(codecPrivate[4:8]) == "alac" && allZero(codecPrivate[8:12]) {
			codecPrivate = codecPrivate[12:]
		}
		if len(codecPrivate) != 24 {
			return errMediaCodec
		}
		frames := uint64(bigEndian.Uint32(codecPrivate))
		if frames == 0 || frames > 65536 {
			return errMediaCodec
		}
		maxBytes, e := cafALACCookie(codecPrivate, sampleRateHz, frames, channels, sampleBits)
		if e != nil {
			return e
		}
		p.alacMaxBytes = uint32(maxBytes)
	case "A_AC3":
		if p.webm || len(codecPrivate) != 0 || sampleRateHz != math.Trunc(sampleRateHz) || declaredRateHz != sampleRateHz || outputRateHz != 0 && outputRateHz != sampleRateHz || channels > 6 {
			return errMediaCodec
		}
		if !p.p.meta.retentionOnly {
			return errMediaMetadata
		}
	case "A_WAVPACK4":
		if p.webm || len(codecPrivate) != 2 || channels > 2 || sampleBits != 16 || sampleRateHz != math.Trunc(sampleRateHz) || declaredRateHz != sampleRateHz || outputRateHz != 0 && outputRateHz != sampleRateHz {
			return errMediaCodec
		}
		p.wavPackVersion = binary.LittleEndian.Uint16(codecPrivate)
		if p.wavPackVersion < 0x402 || p.wavPackVersion > 0x410 {
			return errMediaCodec
		}
	case "A_TTA1":
		// See https://www.matroska.org/technical/codec_specs.html (A_TTA1).
		// Some writers omit CodecPrivate; require the explicit track and
		// segment clock evidence used by common demuxers to initialize TTA.
		// No inferred duration from the number of frames alone.
		samples := p.duration * float64(p.scale) / 1e9 * sampleRateHz
		if p.webm || sampleRateHz != math.Trunc(sampleRateHz) || declaredRateHz != sampleRateHz || outputRateHz != 0 && outputRateHz != sampleRateHz || sampleBits < 8 || sampleBits > 24 || samples < 1 || samples > math.MaxUint32 || math.Abs(samples-math.Round(samples)) > 0.0001 {
			return errMediaCodec
		}
		total := uint64(math.Round(samples))
		if len(codecPrivate) != 0 {
			le := binary.LittleEndian
			if len(codecPrivate) != 22 || string(codecPrivate[:4]) != "TTA1" || le.Uint16(codecPrivate[4:]) != 1 || uint64(le.Uint16(codecPrivate[6:])) != channels || uint64(le.Uint16(codecPrivate[8:])) != sampleBits || float64(le.Uint32(codecPrivate[10:])) != sampleRateHz || uint64(le.Uint32(codecPrivate[14:])) != total || le.Uint32(codecPrivate[18:]) != 0 && crc32.ChecksumIEEE(codecPrivate[:18]) != le.Uint32(codecPrivate[18:]) {
				return errMediaCodec
			}
		}
		frameSamples := uint64(sampleRateHz) * 256 / 245
		p.ttaFrames = (total + frameSamples - 1) / frameSamples
	case "A_FLAC":
		if p.webm {
			return errMediaCodec
		}
		stream, e := p.matroskaFLACConfiguration(codecPrivate)
		if e != nil {
			return e
		}
		if float64(stream.stream.rate) != sampleRateHz || uint64(stream.stream.channels) != channels || sampleBits != 0 && uint64(stream.stream.bits) != sampleBits {
			return errMediaCodec
		}
		p.flac = stream
	case "A_PCM/INT/LIT", "A_PCM/INT/BIG", "A_PCM/FLOAT/IEEE":
		if p.webm || len(codecPrivate) != 0 || sampleRateHz != float64(uint32(sampleRateHz)) || sampleBits != 8 && sampleBits != 16 && sampleBits != 24 && sampleBits != 32 && sampleBits != 64 || codec == "A_PCM/FLOAT/IEEE" && sampleBits != 32 && sampleBits != 64 || codec != "A_PCM/FLOAT/IEEE" && sampleBits == 64 {
			return errMediaCodec
		}
		p.pcmAlign = int(channels * sampleBits / 8)
	default:
		return errMediaCodec
	}
	p.codec = codec
	p.audioRate, p.audioChannels = int(sampleRateHz), int(channels)
	return nil
}

// A block may contain up to 256 consecutive frames. Lacing describes only
// packet boundaries; every packet still goes through its codec inspector.
// Signed EBML size deltas use a biased integer, not a two's-complement value.
func ebmlLacedPackets(b []byte, mode byte) ([][]byte, bool) {
	if len(b) == 0 {
		return nil, false
	}
	if mode == 0 {
		return [][]byte{b}, true
	}
	count := int(b[0]) + 1
	b = b[1:]
	if count < 2 {
		return nil, false
	}
	var sizes [256]int64
	switch mode {
	case 2: // Xiph
		for i := 0; i < count-1; i++ {
			for {
				if len(b) == 0 {
					return nil, false
				}
				v := b[0]
				b = b[1:]
				sizes[i] += int64(v)
				if sizes[i] > 1<<20 {
					return nil, false
				}
				if v < 255 {
					break
				}
			}
		}
	case 4: // fixed size
		if len(b)%count != 0 {
			return nil, false
		}
		for i := 0; i < count-1; i++ {
			sizes[i] = int64(len(b) / count)
		}
	case 6: // EBML
		for i := 0; i < count-1; i++ {
			v, n, ok := ebmlVint(b, false)
			if !ok {
				return nil, false
			}
			b = b[n:]
			if i == 0 {
				sizes[i] = int64(v)
			} else {
				bias := (int64(1) << uint(7*n-1)) - 1
				sizes[i] = sizes[i-1] + int64(v) - bias
			}
			if sizes[i] <= 0 || sizes[i] > 1<<20 {
				return nil, false
			}
		}
	default:
		return nil, false
	}
	var total int64
	for i := 0; i < count-1; i++ {
		if sizes[i] <= 0 || sizes[i] > int64(len(b))-total {
			return nil, false
		}
		total += sizes[i]
	}
	sizes[count-1] = int64(len(b)) - total
	if sizes[count-1] <= 0 {
		return nil, false
	}
	packets := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		n := int(sizes[i])
		packets = append(packets, b[:n])
		b = b[n:]
	}
	return packets, true
}

func (p *ebmlInspector) block(e ebmlElement, clock uint64) error {
	if p.codec == "" || clock > math.MaxInt64 {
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
	flags := b[n+2]
	if flags&0x70 != 0 || flags&6 != 0 && !p.lacing {
		return errMediaHeld
	}
	packets, ok := ebmlLacedPackets(b[n+3:], flags&6)
	if !ok || p.frames+uint64(len(packets)) > 16_000_000 {
		return errMediaHeld
	}
	for _, packet := range packets {
		switch p.codec {
		case "A_OPUS":
			if _, ok := opusMultiSamples(packet, p.streams); !ok {
				return errMediaHeld
			}
		case "A_VORBIS":
			if _, ok := p.vorbis.packetSamples(packet); !ok {
				return errMediaHeld
			}
		case "A_AC3":
			f, ok := checkAC3Frame(packet)
			if !ok || f.enhanced || f.rate != p.audioRate || f.channels != p.audioChannels {
				return errMediaCodec
			}
		case "A_WAVPACK4":
			if e := p.wavPackPacket(packet); e != nil {
				return e
			}
		case "A_TTA1":
			if len(packet) <= 4 || crc32.ChecksumIEEE(packet[:len(packet)-4]) != binary.LittleEndian.Uint32(packet[len(packet)-4:]) {
				return errMediaCodec
			}
		case "A_FLAC":
			if _, e := p.flac.frame(&p.p, packet); e != nil {
				return e
			}
		case "A_MPEG/L1", "A_MPEG/L2", "A_MPEG/L3":
			if len(packet) < 4 {
				return errMediaCodec
			}
			if _, _, ok := mpegContainerFrame(packet[:4], len(packet), int(p.codec[len(p.codec)-1]-'0'), p.audioRate, p.audioChannels); !ok {
				return errMediaCodec
			}
		case "A_ALAC":
			if len(packet) == 0 || p.alacMaxBytes != 0 && uint64(len(packet)) > uint64(p.alacMaxBytes) {
				return errMediaCodec
			}
		case "A_AAC":
			// As in MP4, a qualified ASC and bounded, nonempty framed
			// samples are structural evidence, not full AAC decoding.
			if len(packet) == 0 {
				return errMediaCodec
			}
		default:
			if p.pcmAlign <= 0 || len(packet)%p.pcmAlign != 0 {
				return errMediaCodec
			}
		}
	}
	p.frames += uint64(len(packets))
	return nil
}

// Matroska A_WAVPACK4 single-block framing (see the Matroska codec
// mappings). The container stores the sample count, flags, decoded CRC and
// metadata records. Reconstruct only the structural native header in memory
// to reuse the existing record and disclosure checks. Never change the file.
// Multi-block channel groups, hybrid, extended precision and encoded block
// checksums requiring omitted original header fields remain unqualified.
func (p *ebmlInspector) wavPackPacket(packet []byte) error {
	if len(packet) < 14 || len(packet)%2 != 0 {
		return errMediaCodec
	}
	le := binary.LittleEndian
	samples, flags := le.Uint32(packet), le.Uint32(packet[4:])
	rates := [...]int{6000, 8000, 9600, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000, 64000, 88200, 96000, 192000, 0}
	// 16-bit integer, normal channel mapping, no omitted correction data.
	if flags&3 != 1 || flags&0x1800 != 0x1800 || flags&(0x8|0x80|0x100|0x3e000|0x10000000|0x40000000|0x80000000) != 0 || (flags&4 != 0) != (p.audioChannels == 1) || rates[(flags>>23)&15] != p.audioRate {
		return errMediaCodec
	}
	block := make([]byte, 20+len(packet))
	copy(block[:4], "wvpk")
	le.PutUint32(block[4:], uint32(len(block)-8))
	le.PutUint16(block[8:], p.wavPackVersion)
	le.PutUint32(block[12:], samples)
	copy(block[20:], packet)
	if e := inspectWavPackFramedStream(&p.p, bytes.NewReader(block), int64(len(block)), false, nil); e != nil {
		return e
	}
	p.wavPackSamples += uint64(samples)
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
func inspectMatroska(ctx context.Context, f io.ReaderAt, size int64, m *PodcastMeta) (string, error) {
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
	if !info || p.frames == 0 || p.track == 0 || !strings.HasPrefix(p.codec, "A_") || p.flac != nil && !p.flac.complete(p.flac.total) || p.ttaFrames != 0 && p.frames != p.ttaFrames {
		return "", errMediaHeld
	}
	if p.wavPackVersion != 0 && p.duration > 0 {
		// Duration is a segment-clock value; allow one tick of rounding.
		want := p.duration * float64(p.scale) / 1e9 * float64(p.audioRate)
		tick := float64(p.scale) / 1e9 * float64(p.audioRate)
		if math.Abs(want-float64(p.wavPackSamples)) > tick {
			return "", errMediaCodec
		}
	}
	if p.webm {
		return "webm", nil
	}
	return "mka", nil
}

// Matroska FLAC CodecPrivate is the native FLAC metadata header. Verify
// STREAMINFO and the same bounded metadata forms as other FLAC containers;
// actual frames use the shared CRC and sample-sequence verifier.
func (p *ebmlInspector) matroskaFLACConfiguration(b []byte) (*oggFLACStream, error) {
	if len(b) < 42 || !bytes.HasPrefix(b, []byte("fLaC")) {
		return nil, errMediaCodec
	}
	b = b[4:]
	f := &oggFLACStream{}
	var last bool
	for i := 0; len(b) > 0; i++ {
		if last || i >= maxID3Frames || len(b) < 4 {
			return nil, errMediaCodec
		}
		kind := b[0] & 127
		last = b[0]&128 != 0
		n := int(b[1])<<16 | int(b[2])<<8 | int(b[3])
		b = b[4:]
		if n > len(b) || (kind == 0) != (i == 0) || f.seen[kind] && kind != 1 && kind != 6 {
			return nil, errMediaCodec
		}
		d := b[:n]
		b = b[n:]
		f.seen[kind] = true
		switch kind {
		case 0:
			var e error
			f.stream, e = parseFLACStreamInfo(d)
			if e != nil {
				return nil, e
			}
		case 1:
			if !mp4Zero(d) {
				return nil, errMediaMetadata
			}
		case 4:
			rest, e := p.p.comments(d, f.stream.channels)
			if e != nil {
				return nil, e
			}
			if len(rest) != 0 {
				return nil, errMediaMetadata
			}
		case 5:
			if e := p.p.budget(n); e != nil {
				return nil, e
			}
			v, e := p.p.flacCueSheet(d, f.stream.total)
			if e != nil {
				return nil, e
			}
			f.cueEnd = v
		case 6:
			if e := p.p.budget(n); e != nil {
				return nil, e
			}
			if e := p.p.flacPicture(d); e != nil {
				return nil, e
			}
		case 2, 3:
			if !p.p.meta.retentionOnly || kind == 2 && n < 4 || kind == 3 && n%18 != 0 {
				return nil, errMediaMetadata
			}
			if e := p.p.budget(n); e != nil {
				return nil, e
			}
		default:
			return nil, errMediaCodec
		}
	}
	if !last {
		return nil, errMediaCodec
	}
	return f, nil
}
