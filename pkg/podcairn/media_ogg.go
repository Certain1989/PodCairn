package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"os"
)

// Ogg's CRC is MSB-first, with no initial/final XOR. The standard Go CRC32
// implementation is reflected and is not the Ogg page checksum.
var oggCRCTable = func() [256]uint32 {
	var table [256]uint32
	for i := range table {
		v := uint32(i) << 24
		for range 8 {
			if v&0x80000000 != 0 {
				v = v<<1 ^ 0x04c11db7
			} else {
				v <<= 1
			}
		}
		table[i] = v
	}
	return table
}()

func oggCRC(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)^b]
	}
	return crc
}

// Validate the Opus packet envelope (RFC 6716 section 3). This does not
// decode the compressed frames. Opaque nonzero padding is not admitted.
func opusPacketSamples(packet []byte) (uint64, bool) {
	if len(packet) == 0 {
		return 0, false
	}
	toc := packet[0]
	b := packet[1:]
	config := toc >> 3
	var samples uint64
	switch {
	case config < 12:
		samples = [...]uint64{480, 960, 1920, 2880}[config%4]
	case config < 16:
		samples = [...]uint64{480, 960}[config%2]
	default:
		samples = [...]uint64{120, 240, 480, 960}[config%4]
	}
	count := 1
	vbr := false
	switch toc & 3 {
	case 1:
		count = 2
	case 2:
		count, vbr = 2, true
	case 3:
		if len(b) == 0 {
			return 0, false
		}
		control := b[0]
		b = b[1:]
		count = int(control & 63)
		vbr = control&128 != 0
		if control&64 != 0 {
			padding := 0
			for {
				if len(b) == 0 {
					return 0, false
				}
				n := int(b[0])
				b = b[1:]
				if n == 255 {
					padding += 254
				} else {
					padding += n
				}
				if padding > len(b) {
					return 0, false
				}
				if n != 255 {
					break
				}
			}
			if len(bytes.Trim(b[len(b)-padding:], "\x00")) != 0 {
				return 0, false
			}
			b = b[:len(b)-padding]
		}
	}
	if count == 0 || samples*uint64(count) > 5760 {
		return 0, false
	}
	if !vbr {
		if len(b)%count != 0 || len(b)/count > 1275 {
			return 0, false
		}
	} else {
		total := 0
		for range count - 1 {
			if len(b) == 0 {
				return 0, false
			}
			n := int(b[0])
			b = b[1:]
			if n >= 252 {
				if len(b) == 0 {
					return 0, false
				}
				n += 4 * int(b[0])
				b = b[1:]
			}
			total += n
			if total > len(b) {
				return 0, false
			}
		}
		if len(b)-total > 1275 {
			return 0, false
		}
	}
	return samples * uint64(count), true
}

// Qualify a single, non-chained audio logical stream. Validate every page,
// complete packet envelope, codec identification and comment packet. This is
// not a full audio decode; audio packet internals remain codec payload.
func inspectOgg(ctx context.Context, f *os.File, size int64, meta *PodcastMeta) (mediaFamily, error) {
	if size < 27 || size > maxEpisodeBytes {
		return mediaGeneric, errMediaHeld
	}
	r := io.NewSectionReader(f, 0, size)
	p := passthroughMetadata{ctx: ctx, meta: meta}
	var family mediaFamily
	var serial, seq uint32
	var lastGranule uint64
	var preskip uint16
	var vorbis *vorbisSetup
	var channels uint32
	var sampleRate uint64
	var small, large uint64
	var packet []byte
	packets := 0
	audioPackets := 0
	pageCount := 0
	continued := false
	eos := false
	var page [27 + 255 + 255*255]byte
	for pos := int64(0); pos < size; {
		if ctx.Err() != nil {
			return mediaGeneric, ctx.Err()
		}
		if eos || pageCount >= 4_000_000 || size-pos < 27 {
			return mediaGeneric, errMediaHeld
		}
		pageCount++
		h := page[:27]
		if _, e := io.ReadFull(r, h); e != nil || string(h[:4]) != "OggS" || h[4] != 0 || h[5]&^byte(7) != 0 {
			return mediaGeneric, errMediaHeld
		}
		flags := h[5]
		granule := binary.LittleEndian.Uint64(h[6:14])
		s := binary.LittleEndian.Uint32(h[14:18])
		number := binary.LittleEndian.Uint32(h[18:22])
		want := binary.LittleEndian.Uint32(h[22:26])
		n := int(h[26])
		if n == 0 {
			return mediaGeneric, errMediaHeld
		}
		if pageCount == 1 {
			serial = s
			if number != 0 || flags != 2 || granule != 0 {
				return mediaGeneric, errMediaHeld
			}
		} else if s != serial || number != seq+1 || flags&2 != 0 {
			return mediaGeneric, errMediaHeld
		}
		seq = number
		if (flags&1 != 0) != continued {
			return mediaGeneric, errMediaHeld
		}
		lace := page[27 : 27+n]
		if _, e := io.ReadFull(r, lace); e != nil {
			return mediaGeneric, errMediaHeld
		}
		total := 0
		for _, l := range lace {
			total += int(l)
		}
		if int64(27+n+total) > size-pos {
			return mediaGeneric, errMediaHeld
		}
		body := page[27+n : 27+n+total]
		if _, e := io.ReadFull(r, body); e != nil {
			return mediaGeneric, errMediaHeld
		}
		clear(h[22:26])
		if oggCRC(page[:27+n+total]) != want {
			return mediaGeneric, errMediaHeld
		}
		pos += int64(27 + n + total)
		completed := 0
		before := audioPackets
		var pageSamples uint64
		for _, l := range lace {
			length := int(l)
			limit := maxTagBytes
			if packets >= 3 || family == mediaOpus && packets >= 2 {
				limit = 1 << 20
			}
			if length > limit-len(packet) {
				return mediaGeneric, errMediaHeld
			}
			packet = append(packet, body[:length]...)
			body = body[length:]
			continued = l == 255
			if continued {
				continue
			}
			completed++
			switch packets {
			case 0:
				switch {
				case bytes.HasPrefix(packet, []byte("OpusHead")):
					// Mapping family 0 is the ordinary mono/stereo Opus profile. Other
					// mappings require separately qualified multichannel semantics.
					if len(packet) != 19 || packet[8] != 1 || packet[9] == 0 || packet[9] > 2 || packet[18] != 0 {
						return mediaGeneric, errMediaHeld
					}
					family = mediaOpus
					sampleRate = 48000
					preskip = binary.LittleEndian.Uint16(packet[10:12])
				case bytes.HasPrefix(packet, []byte("\x01vorbis")):
					if len(packet) != 30 || binary.LittleEndian.Uint32(packet[7:11]) != 0 || packet[11] == 0 || packet[11] > 8 || binary.LittleEndian.Uint32(packet[12:16]) == 0 || packet[28]&15 < 6 || packet[28]>>4 > 13 || packet[28]&15 > packet[28]>>4 || packet[29] != 1 {
						return mediaGeneric, errMediaHeld
					}
					family = mediaVorbis
					sampleRate = uint64(binary.LittleEndian.Uint32(packet[12:16]))
					channels = uint32(packet[11])
					small, large = uint64(1)<<uint(packet[28]&15), uint64(1)<<uint(packet[28]>>4)
				default:
					return mediaGeneric, errMediaHeld
				}
			case 1:
				var rest []byte
				var e error
				if family == mediaOpus {
					if !bytes.HasPrefix(packet, []byte("OpusTags")) {
						return mediaGeneric, errMediaHeld
					}
					rest, e = p.comments(packet[8:])
					if e != nil || len(bytes.Trim(rest, "\x00")) != 0 {
						return mediaGeneric, errMediaHeld
					}
				} else {
					if !bytes.HasPrefix(packet, []byte("\x03vorbis")) {
						return mediaGeneric, errMediaHeld
					}
					rest, e = p.comments(packet[7:])
					if e != nil || !bytes.Equal(rest, []byte{1}) {
						return mediaGeneric, errMediaHeld
					}
				}
			default:
				if family == mediaVorbis && packets == 2 {
					if len(packet) < 8 || !bytes.HasPrefix(packet, []byte("\x05vorbis")) {
						return mediaGeneric, errMediaHeld
					}
					if e := p.budget(len(packet)); e != nil {
						return mediaGeneric, e
					}
					var ok bool
					vorbis, ok = parseVorbisSetup(ctx, packet[7:], channels, small, large)
					if !ok {
						return mediaGeneric, errMediaHeld
					}
				} else {
					if len(packet) == 0 || family == mediaVorbis && packet[0]&1 != 0 {
						return mediaGeneric, errMediaHeld
					}
					if family == mediaOpus {
						samples, ok := opusPacketSamples(packet)
						if !ok {
							return mediaGeneric, errMediaHeld
						}
						pageSamples += samples
					} else {
						samples, ok := vorbis.packetSamples(packet)
						if !ok {
							return mediaGeneric, errMediaHeld
						}
						pageSamples += samples
					}
					audioPackets++
				}
			}
			packets++
			packet = packet[:0]
		}
		if pageCount == 1 && (packets != 1 || continued) {
			return mediaGeneric, errMediaHeld
		}
		if completed == 0 {
			if granule != math.MaxUint64 {
				return mediaGeneric, errMediaHeld
			}
		} else if granule == math.MaxUint64 || granule > math.MaxInt64 || granule < lastGranule {
			return mediaGeneric, errMediaHeld
		} else {
			if before == audioPackets && audioPackets == 0 && granule != 0 {
				return mediaGeneric, errMediaHeld
			}
			if family == mediaOpus && pageSamples > 0 {
				if before == 0 {
					if flags&4 == 0 && granule < pageSamples {
						return mediaGeneric, errMediaHeld
					}
				} else if granule-lastGranule > pageSamples || flags&4 == 0 && granule-lastGranule != pageSamples {
					return mediaGeneric, errMediaHeld
				}
			}
			if family == mediaVorbis && audioPackets > before {
				if granule-lastGranule > pageSamples || before != 0 && flags&4 == 0 && granule-lastGranule != pageSamples {
					return mediaGeneric, errMediaHeld
				}
			}
			lastGranule = granule
		}
		if flags&4 != 0 {
			if continued || completed == 0 || audioPackets == 0 || lastGranule == 0 || family == mediaOpus && lastGranule <= uint64(preskip) {
				return mediaGeneric, errMediaHeld
			}
			eos = true
		}
	}
	if !eos || continued || audioPackets == 0 {
		return mediaGeneric, errMediaHeld
	}
	if family == mediaOpus {
		lastGranule -= uint64(preskip)
	}
	if e := p.validateChapters(lastGranule, sampleRate); e != nil {
		return mediaGeneric, e
	}
	return family, nil
}
