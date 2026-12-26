package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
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

// OpusHead and ISO dOps share the channel-mapping layout, with different
// byte order for the preceding technical fields. Keep one bounded parser
// for the mapping and reject unknown or unused mapping bytes.
func opusMapping(ch int, mapping []byte) (int, bool) {
	if ch < 1 || ch > 8 || len(mapping) == 0 {
		return 0, false
	}
	if mapping[0] == 0 {
		return 1, ch <= 2 && len(mapping) == 1
	}
	if mapping[0] != 1 || len(mapping) != 3+ch {
		return 0, false
	}
	streams, coupled := int(mapping[1]), int(mapping[2])
	if streams < 1 || coupled > streams || streams+coupled != ch {
		return 0, false
	}
	var seen [8]bool
	for _, v := range mapping[3:] {
		if int(v) >= ch || seen[v] {
			return 0, false
		}
		seen[v] = true
	}
	return streams, true
}

// Validate the Opus packet envelope (RFC 6716 section 3). This does not
// decode the compressed frames. Opaque nonzero padding is not admitted.
func opusPacketSamples(packet []byte) (uint64, bool) {
	samples, _, ok := opusStreamPacket(packet, false)
	return samples, ok
}

func opusStreamPacket(packet []byte, selfDelimited bool) (uint64, int, bool) {
	if len(packet) == 0 {
		return 0, 0, false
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
	padding := 0
	count := 1
	vbr := false
	switch toc & 3 {
	case 1:
		count = 2
	case 2:
		count, vbr = 2, true
	case 3:
		if len(b) == 0 {
			return 0, 0, false
		}
		control := b[0]
		b = b[1:]
		count = int(control & 63)
		vbr = control&128 != 0
		if control&64 != 0 {
			padding = 0
			for {
				if len(b) == 0 {
					return 0, 0, false
				}
				n := int(b[0])
				b = b[1:]
				if n == 255 {
					padding += 254
				} else {
					padding += n
				}
				if padding > len(b) {
					return 0, 0, false
				}
				if n != 255 {
					break
				}
			}

		}
	}
	if count == 0 || samples*uint64(count) > 5760 {
		return 0, 0, false
	}
	total := 0
	readLen := func() (int, bool) {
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
		return n, n <= 1275
	}
	if vbr {
		for range count - 1 {
			n, ok := readLen()
			if !ok {
				return 0, 0, false
			}
			total += n
		}
	}
	if selfDelimited {
		n, ok := readLen()
		if !ok {
			return 0, 0, false
		}
		if vbr {
			total += n
		} else {
			total = n * count
		}
	} else {
		if len(b) < padding+total {
			return 0, 0, false
		}
		if vbr {
			if len(b)-padding-total > 1275 {
				return 0, 0, false
			}
		} else if (len(b)-padding)%count != 0 || (len(b)-padding)/count > 1275 {
			return 0, 0, false
		}
		total = len(b) - padding
	}
	if total+padding > len(b) || len(bytes.Trim(b[total:total+padding], "\x00")) != 0 {
		return 0, 0, false
	}
	return samples * uint64(count), len(packet) - len(b) + total + padding, true
}

func opusMultiSamples(packet []byte, streams int) (uint64, bool) {
	var samples uint64
	for i := 0; i < streams; i++ {
		n, used, ok := opusStreamPacket(packet, i < streams-1)
		if !ok || i > 0 && n != samples || used <= 0 || used > len(packet) {
			return 0, false
		}
		samples = n
		packet = packet[used:]
	}
	return samples, len(packet) == 0
}

// Qualify a single, non-chained audio logical stream. Validate every page,
// complete packet envelope, codec identification and comment packet. This is
// not a full audio decode; audio packet internals remain codec payload.
func inspectOgg(ctx context.Context, f io.ReaderAt, size int64, meta *PodcastMeta) (mediaFamily, error) {
	if size < 27 || size > maxEpisodeBytes {
		return mediaGeneric, errMediaHeld
	}
	r := io.NewSectionReader(f, 0, size)
	p := passthroughMetadata{ctx: ctx, meta: meta}
	var family mediaFamily
	var streamSerial, pageSequence uint32
	seenSerial := map[uint32]bool{}
	// Serial uniqueness and page count span all chained logical streams.
	var chainFamily mediaFamily
	var chainMicros uint64 // playing time of all chained streams
	addChainLength := func(samples, rate uint64) {
		if rate != 0 && samples/rate <= maxAudioSeconds {
			chainMicros += samples/rate*1_000_000 + samples%rate*1_000_000/rate
		}
	}
	var opusStreamCount int
	streamPages := 0
	var lastGranule uint64
	var preskip uint16
	var vorbis *vorbisSetup
	var flac *oggFLACStream
	var speex *speexStream
	var speexSamples uint64
	var channels uint32
	var sampleRate uint64
	var small, large uint64
	var packet []byte
	packets := 0
	audioPackets := 0
	pageCount := 0
	continued := false
	eos := false
	// Where the audio of a single logical stream begins, after all its headers.
	// The rest is pages of its audio only and need not be read again.
	audioStart := int64(0)
	finish := func(duration uint64) (mediaFamily, error) {
		if e := p.validateChapters(duration, sampleRate); e != nil {
			return mediaGeneric, e
		}
		addChainLength(duration, sampleRate)
		noteAudioLength(ctx, chainMicros, 1_000_000)
		return family, nil
	}
	var page [27 + 255 + 255*255]byte
	for pos := int64(0); pos < size; {
		if ctx.Err() != nil {
			return mediaGeneric, ctx.Err()
		}
		if pageCount >= 4_000_000 || size-pos < 27 {
			return mediaGeneric, errMediaHeld
		}
		if eos {
			// Finish the previous logical stream before resetting per-stream state.
			duration := lastGranule
			if family == mediaOpus {
				duration -= uint64(preskip)
			}
			if e := p.validateChapters(duration, sampleRate); e != nil {
				return mediaGeneric, e
			}
			addChainLength(duration, sampleRate)
			chainFamily = family
			streamPages = 0
			packets = 0
			audioPackets = 0
			lastGranule = 0
			preskip = 0
			vorbis = nil
			flac = nil
			speex = nil
			speexSamples = 0
			channels = 0
			sampleRate = 0
			small = 0
			large = 0
			continued = false
			eos = false
			p.chapters = nil
		}
		if chainFamily == mediaGeneric && audioStart == 0 && !continued && packets > 1 && audioPackets == 0 && packets == oggHeaders(family, flac, speex) {
			audioStart = pos
			if duration, ok := knownAudioScan(ctx, pos, size); ok {
				return finish(duration)
			}
		}
		// Page framing and CRC precede any packet interpretation.
		pageCount++
		streamPages++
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
		if streamPages == 1 {
			if seenSerial[s] || len(seenSerial) >= maxID3Frames {
				return mediaGeneric, errMediaHeld
			}
			seenSerial[s] = true
			streamSerial = s
			if number != 0 || flags != 2 || granule != 0 {
				return mediaGeneric, errMediaHeld
			}
		} else if s != streamSerial || number != pageSequence+1 || flags&2 != 0 {
			return mediaGeneric, errMediaHeld
		}
		pageSequence = number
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
		// Assemble complete packets across lacing segments; retain an incomplete
		// packet for the next page.
		completed := 0
		before := audioPackets
		var pageSamples uint64
		for _, l := range lace {
			length := int(l)
			limit := maxTagBytes
			if family == mediaOggFLAC && flac != nil {
				if uint64(packets) > flac.headers {
					limit = 1 << 24
				}
			} else if packets >= 3 || family == mediaOpus && packets >= 2 {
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
				case bytes.HasPrefix(packet, []byte("\x7fFLAC")):
					var e error
					flac, e = parseOggFLACHead(packet)
					if e != nil {
						return mediaGeneric, e
					}
					family = mediaOggFLAC
					sampleRate = uint64(flac.stream.rate)
				case bytes.HasPrefix(packet, []byte("Speex   ")):
					var e error
					speex, e = parseSpeexHead(&p, packet)
					if e != nil {
						return mediaGeneric, e
					}
					family = mediaSpeex
					sampleRate = uint64(speex.rate)
				case bytes.HasPrefix(packet, []byte("OpusHead")):
					if len(packet) < 19 || packet[8] != 1 || packet[9] == 0 {
						return mediaGeneric, errMediaHeld
					}
					var ok bool
					opusStreamCount, ok = opusMapping(int(packet[9]), packet[18:])
					if !ok {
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
				if chainFamily != mediaGeneric && chainFamily != family {
					return mediaGeneric, errMediaHeld
				}
				var rest []byte
				var e error
				if family == mediaOggFLAC && flac != nil {
					if e = flac.metadata(&p, packet, packets); e != nil {
						return mediaGeneric, e
					}
				} else if family == mediaSpeex {
					rest, e = p.comments(packet, 0)
					if e != nil || len(rest) != 0 {
						return mediaGeneric, errMediaHeld
					}
				} else if family == mediaOpus {
					if !bytes.HasPrefix(packet, []byte("OpusTags")) {
						return mediaGeneric, errMediaHeld
					}
					rest, e = p.comments(packet[8:], 0)
					if e != nil || len(bytes.Trim(rest, "\x00")) != 0 {
						return mediaGeneric, errMediaHeld
					}
				} else {
					if !bytes.HasPrefix(packet, []byte("\x03vorbis")) {
						return mediaGeneric, errMediaHeld
					}
					rest, e = p.comments(packet[7:], 0)
					if e != nil || !bytes.Equal(rest, []byte{1}) {
						return mediaGeneric, errMediaHeld
					}
				}
			default:
				if family == mediaOggFLAC && flac != nil {
					if uint64(packets) <= flac.headers {
						if e := flac.metadata(&p, packet, packets); e != nil {
							return mediaGeneric, e
						}
					} else {
						n, e := flac.frame(&p, packet)
						if e != nil {
							return mediaGeneric, e
						}
						pageSamples += n
						audioPackets++
					}
				} else if family == mediaSpeex && speex != nil {
					if packets < 2+speex.extra {
						if e := p.budget(len(packet)); e != nil {
							return mediaGeneric, e
						}
					} else {
						samples, e := speex.packet(&p, packet)
						if e != nil {
							return mediaGeneric, e
						}
						pageSamples += samples
						audioPackets++
					}
				} else if family == mediaVorbis && packets == 2 {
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
						samples, ok := opusMultiSamples(packet, opusStreamCount)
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
		// Prove granule progression against this page's completed audio packets.
		if streamPages == 1 && (packets != 1 || continued) {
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
			if family == mediaOggFLAC && granule-lastGranule != pageSamples {
				return mediaGeneric, errMediaHeld
			}
			if family == mediaSpeex && audioPackets > before {
				speexSamples += pageSamples
				// Encoder lookahead can be recovered in the final granule.
				// Bound it against the total actual frame count instead of
				// requiring a final-page delta equal to its own frame count.
				if granule > speexSamples || (flags&4 == 0 && before != 0 && granule-lastGranule != pageSamples) {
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
			if family == mediaOggFLAC && !flac.complete(lastGranule) {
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
	if chainFamily == mediaGeneric && audioStart != 0 {
		recordAudioScan(ctx, audioStart, size, lastGranule)
	}
	return finish(lastGranule)
}

// oggHeaders is the number of packets before the first one of audio.
func oggHeaders(family mediaFamily, flac *oggFLACStream, speex *speexStream) int {
	switch family {
	case mediaOpus:
		return 2
	case mediaVorbis:
		return 3
	case mediaOggFLAC:
		return int(flac.headers) + 1
	case mediaSpeex:
		return speex.extra + 2
	}
	return 0
}
