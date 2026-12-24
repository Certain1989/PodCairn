package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
)

var bigEndian = binary.BigEndian

// AIFF uses an extended 80-bit floating-point sample frequency. Bound it to
// the same practical audio range as WAVE; standard integer rates are exact.
func aiffRate(b []byte) bool {
	if len(b) != 10 {
		return false
	}
	exponent := int(bigEndian.Uint16(b))
	mantissa := bigEndian.Uint64(b[2:])
	if exponent < 16383 || exponent > 16402 || mantissa>>63 != 1 {
		return false
	}
	rate := math.Ldexp(float64(mantissa), exponent-16383-63)
	return rate >= 1 && rate <= 768000
}

// Validate complete AIFF/AIFC PCM and companded audio by the declared sample
// count and sound-data chunk. Bounded ancillary bytes never qualify merely
// because an audio decoder ignores them.
func inspectAIFF(ctx context.Context, f io.ReaderAt, size int64, m *PodcastMeta) error {
	var h [12]byte
	if size < 54 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	if _, e := f.ReadAt(h[:], 0); e != nil {
		return errBodyRead
	}
	typ := string(h[8:])
	if string(h[:4]) != "FORM" || int64(bigEndian.Uint32(h[4:]))+8 != size || typ != "AIFF" && typ != "AIFC" {
		return errMediaHeld
	}
	var frames uint64
	var block uint64
	var data, version bool
	p := passthroughMetadata{ctx: ctx, meta: m}
	for pos, count := int64(12), 0; pos < size; count++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if count >= maxID3Frames || size-pos < 8 {
			return errMediaHeld
		}
		var head [8]byte
		if _, e := f.ReadAt(head[:], pos); e != nil {
			return errBodyRead
		}
		pos += 8
		n := int64(bigEndian.Uint32(head[4:]))
		if n+n%2 > size-pos {
			return errMediaHeld
		}
		read := func() ([]byte, error) {
			if n > maxTagBytes {
				return nil, errMediaHeld
			}
			if e := p.budget(int(n)); e != nil {
				return nil, e
			}
			b := make([]byte, n)
			if _, e := f.ReadAt(b, pos); e != nil {
				return nil, errBodyRead
			}
			return b, nil
		}
		switch string(head[:4]) {
		case "COMM":
			if block != 0 || data || n < 18 || n > 280 || typ == "AIFF" && n != 18 || typ == "AIFC" && n < 23 {
				return errMediaHeld
			}
			b, e := read()
			if e != nil {
				return e
			}
			channels := uint64(bigEndian.Uint16(b))
			frames = uint64(bigEndian.Uint32(b[2:]))
			bits := uint64(bigEndian.Uint16(b[6:]))
			if channels == 0 || channels > 64 || frames == 0 || bits == 0 || bits > 64 || !aiffRate(b[8:18]) {
				return errMediaHeld
			}
			block = channels * ((bits + 7) / 8)
			if typ == "AIFC" {
				codec := string(b[18:22])
				nameLen := int(b[22])
				if 23+nameLen > len(b) || len(b)-(23+nameLen) > 1 || !p.notes(string(b[23:23+nameLen])) {
					return errMediaHeld
				}
				if len(b) > 23+nameLen && b[len(b)-1] != 0 && !m.retentionOnly {
					return errMediaHeld
				}
				switch codec {
				case "NONE", "twos", "sowt", "in24", "in32":
				case "fl32", "FL32":
					if bits != 32 {
						return errMediaHeld
					}
				case "fl64", "FL64":
					if bits != 64 {
						return errMediaHeld
					}
				case "ulaw", "ULAW", "alaw", "ALAW":
					if bits != 8 && bits != 16 {
						return errMediaHeld
					}
					block = channels
				default:
					return errMediaHeld
				}
			}
		case "FVER":
			if version || typ != "AIFC" || n != 4 {
				return errMediaHeld
			}
			b, e := read()
			if e != nil {
				return e
			}
			if bigEndian.Uint32(b) != 0xa2805140 {
				return errMediaHeld
			}
			version = true
		case "SSND":
			if block == 0 || data || n < 8 {
				return errMediaHeld
			}
			var b [8]byte
			if _, e := f.ReadAt(b[:], pos); e != nil {
				return errBodyRead
			}
			offset := int64(bigEndian.Uint32(b[:]))
			if offset > n-8 || offset > maxTagBytes || uint64(n-8-offset) != frames*block {
				return errMediaHeld
			}
			if offset > 0 && !m.retentionOnly {
				pad := make([]byte, offset)
				if _, e := f.ReadAt(pad, pos+8); e != nil {
					return errBodyRead
				}
				if !allZero(pad) {
					return errMediaHeld
				}
			}
			data = true
		case "NAME", "AUTH", "(c) ", "ANNO":
			b, e := read()
			if e != nil {
				return e
			}
			if !p.notes(string(bytes.TrimRight(b, "\x00"))) {
				return errMediaHeld
			}
		case "MARK":
			b, e := read()
			if e != nil {
				return e
			}
			if !aiffMarkers(&p, b, frames) {
				return errMediaHeld
			}
		case "INST":
			if n != 20 {
				return errMediaHeld
			}
		default:
			if !m.retentionOnly || n > maxTagBytes {
				return errMediaHeld
			}
			if e := p.budget(int(n)); e != nil {
				return e
			}
		}
		if n%2 != 0 && !m.retentionOnly {
			var pad [1]byte
			if _, e := f.ReadAt(pad[:], pos+n); e != nil {
				return errBodyRead
			}
			if pad[0] != 0 {
				return errMediaHeld
			}
		}
		pos += n + n%2
	}
	if !data || typ == "AIFC" && !version {
		return errMediaHeld
	}
	return ctx.Err()
}
func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}
func aiffMarkers(p *passthroughMetadata, b []byte, frames uint64) bool {
	if len(b) < 2 {
		return false
	}
	count := int(bigEndian.Uint16(b))
	b = b[2:]
	if count > maxID3Chapters {
		return false
	}
	seen := map[uint16]bool{}
	for range count {
		if len(b) < 7 {
			return false
		}
		id := bigEndian.Uint16(b)
		pos := uint64(bigEndian.Uint32(b[2:]))
		n := int(b[6])
		end := 7 + n
		pad := end % 2
		if id == 0 || seen[id] || frames != 0 && pos > frames || end+pad > len(b) || !p.notes(string(b[7:end])) || pad != 0 && b[end] != 0 && !p.meta.retentionOnly {
			return false
		}
		seen[id] = true
		b = b[end+pad:]
	}
	return len(b) == 0
}

// CAF PCM/companded audio: validate complete chunk bounds and integral packet
// counts. Unknown ancillary metadata is kept only in the protected original.
func inspectCAF(ctx context.Context, f io.ReaderAt, size int64, m *PodcastMeta) error {
	var head [8]byte
	if size < 64 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	if _, e := f.ReadAt(head[:], 0); e != nil {
		return errBodyRead
	}
	if string(head[:4]) != "caff" || bigEndian.Uint16(head[4:]) != 1 || bigEndian.Uint16(head[6:]) != 0 {
		return errMediaHeld
	}
	var bytesPerPacket, framesPerPacket, channels, bitsPerSample, dataBytes uint64
	var sampleRateHz float64
	var codec string
	var gotData, gotCookie, gotTable, gotChannels bool
	var dataOffset, tableOffset, tableSize int64
	var packetBytes, largestPacket, packetCount, validFrames, maxFrameBytes uint64
	p := passthroughMetadata{ctx: ctx, meta: m}
	for pos, count := int64(8), 0; pos < size; count++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if count >= maxID3Frames || size-pos < 12 {
			return errMediaHeld
		}
		var h [12]byte
		if _, e := f.ReadAt(h[:], pos); e != nil {
			return errBodyRead
		}
		pos += 12
		kind := string(h[:4])
		n := int64(bigEndian.Uint64(h[4:]))
		if n == -1 && kind == "data" {
			n = size - pos
		}
		if n < 0 || n > size-pos {
			return errMediaHeld
		}
		if count == 0 && kind != "desc" {
			return errMediaHeld
		}
		read := func() ([]byte, error) {
			if n > maxTagBytes {
				return nil, errMediaHeld
			}
			if e := p.budget(int(n)); e != nil {
				return nil, e
			}
			b := make([]byte, n)
			if _, e := f.ReadAt(b, pos); e != nil {
				return nil, errBodyRead
			}
			return b, nil
		}
		switch kind {
		case "desc":
			if codec != "" || n != 32 {
				return errMediaHeld
			}
			b, e := read()
			if e != nil {
				return e
			}
			sampleRateHz = math.Float64frombits(bigEndian.Uint64(b))
			codec = string(b[8:12])
			flags := bigEndian.Uint32(b[12:])
			bytesPerPacket = uint64(bigEndian.Uint32(b[16:]))
			framesPerPacket = uint64(bigEndian.Uint32(b[20:]))
			channels = uint64(bigEndian.Uint32(b[24:]))
			bitsPerSample = uint64(bigEndian.Uint32(b[28:]))
			if math.IsNaN(sampleRateHz) || math.IsInf(sampleRateHz, 0) || sampleRateHz < 1 || sampleRateHz > 768000 {
				return errMediaHeld
			}
			if framesPerPacket == 0 || channels == 0 || channels > 64 || bitsPerSample > 64 {
				return errMediaHeld
			}
			// Variable-byte codecs describe packet sizes in the packet table.
			if codec != "alac" && codec != "opus" && (bytesPerPacket == 0 || bitsPerSample == 0) {
				return errMediaHeld
			}
			switch codec {
			case "lpcm":
				if flags&^uint32(3) != 0 || flags&1 != 0 && bitsPerSample != 32 && bitsPerSample != 64 || bytesPerPacket != framesPerPacket*channels*((bitsPerSample+7)/8) {
					return errMediaHeld
				}
			case "ulaw", "alaw":
				if flags != 0 || bytesPerPacket != framesPerPacket*channels || bitsPerSample != 8 {
					return errMediaHeld
				}
			case "ima4":
				if flags != 0 || framesPerPacket != 64 || bitsPerSample != 4 || bytesPerPacket != 34*channels || channels > 8 {
					return errMediaCodec
				}
			case "opus":
				// Self-contained mono/stereo CAF Opus with constant packet duration.
				if flags != 0 || sampleRateHz != 48000 || channels > 2 || bytesPerPacket != 0 || bitsPerSample != 0 || framesPerPacket < 120 || framesPerPacket > 5760 || framesPerPacket%120 != 0 {
					return errMediaCodec
				}
			case "alac":
				if flags > 4 || framesPerPacket > 65536 || channels > 8 || bytesPerPacket != 0 {
					return errMediaCodec
				}
			default:
				return errMediaHeld
			}
		case "kuki":
			if codec == "opus" {
				return errMediaCodec // no opaque alternate mapping/cookie
			}
			if codec != "alac" {
				if !m.retentionOnly || n > maxTagBytes {
					return errMediaHeld
				}
				if e := p.budget(int(n)); e != nil {
					return e
				}
				break
			}
			if gotCookie {
				return errMediaCodec
			}
			b, e := read()
			if e != nil {
				return e
			}
			maxFrameBytes, e = cafALACCookie(b, sampleRateHz, framesPerPacket, channels, bitsPerSample)
			if e != nil {
				return e
			}
			gotCookie = true
		case "pakt":
			if codec != "alac" && codec != "opus" {
				if !m.retentionOnly || n > maxTagBytes {
					return errMediaHeld
				}
				if e := p.budget(int(n)); e != nil {
					return e
				}
				break
			}
			if gotTable || n < 24 {
				return errMediaCodec
			}
			tableOffset, tableSize = pos, n
			gotTable = true
		case "data":
			if codec == "" || gotData || n <= 4 || bytesPerPacket != 0 && uint64(n-4)%bytesPerPacket != 0 {
				return errMediaHeld
			}
			var edit [4]byte
			if _, e := f.ReadAt(edit[:], pos); e != nil {
				return errBodyRead
			}
			if !m.retentionOnly && !allZero(edit[:]) {
				return errMediaHeld
			}
			// Integral IMA4 packet extents are covered above; the confined
			// decoder checks each predictor/index and decodes each packet.
			gotData = true
			dataBytes = uint64(n - 4)
			dataOffset = pos + 4
		case "chan":
			b, e := read()
			if e != nil {
				return e
			}
			if codec == "opus" && (gotChannels || len(b) != 12 || bigEndian.Uint32(b) != uint32((99+channels)<<16|channels) || !allZero(b[4:])) {
				return errMediaCodec
			}
			gotChannels = true
			if len(b) < 12 || uint64(len(b)) != 12+20*uint64(bigEndian.Uint32(b[8:])) || bigEndian.Uint32(b[8:]) > 64 {
				return errMediaHeld
			}
		case "info":
			b, e := read()
			if e != nil {
				return e
			}
			if len(b) < 4 {
				return errMediaHeld
			}
			count := bigEndian.Uint32(b)
			b = b[4:]
			if count > maxID3Frames {
				return errMediaHeld
			}
			for range count * 2 {
				i := bytes.IndexByte(b, 0)
				if i < 0 || !p.notes(string(b[:i])) {
					return errMediaHeld
				}
				b = b[i+1:]
			}
			if len(b) != 0 {
				return errMediaHeld
			}
		case "free":
			b, e := read()
			if e != nil {
				return e
			}
			if !m.retentionOnly && !allZero(b) {
				return errMediaHeld
			}
		default:
			if !m.retentionOnly || n > maxTagBytes {
				return errMediaHeld
			}
			if e := p.budget(int(n)); e != nil {
				return e
			}
		}
		pos += n
	}
	// Once all chunks are bounded, prove that the declared packets account
	// for the complete data extent.
	if !gotData {
		return errMediaHeld
	}
	if codec == "alac" || codec == "opus" {
		if !gotTable || codec == "alac" && !gotCookie {
			return errMediaCodec
		}
		var check func(uint64, uint64) error
		if codec == "opus" {
			// Reuse the Ogg/MP4 envelope proof, reading only one packet at a
			// time from the exact declared data extent.
			buf := make([]byte, 64<<10)
			check = func(offset, length uint64) error {
				if length > uint64(len(buf)) || offset > dataBytes || length > dataBytes-offset {
					return errMediaCodec
				}
				if _, e := f.ReadAt(buf[:length], dataOffset+int64(offset)); e != nil {
					return errBodyRead
				}
				samples, ok := opusPacketSamples(buf[:length])
				if !ok || samples != framesPerPacket {
					return errMediaCodec
				}
				return nil
			}
		}
		var e error
		packetCount, validFrames, packetBytes, largestPacket, e = cafVariablePackets(ctx, f, tableOffset, tableSize, framesPerPacket, check)
		if e != nil {
			return e
		}
		if packetCount == 0 || validFrames == 0 || dataBytes != packetBytes || maxFrameBytes != 0 && largestPacket > maxFrameBytes {
			return errMediaCodec
		}
	}
	return ctx.Err()
}

// CAF ALAC magic cookies are either the 24-byte ALACSpecificConfig or
// the established QuickTime-compatible frma/alac box pair. Every byte of
// the recognized configuration is structural, not publisher text.
func cafALACCookie(b []byte, rate float64, frames, channels, bits uint64) (uint64, error) {
	if len(b) == 48 {
		if bigEndian.Uint32(b) != 12 || string(b[4:12]) != "frmaalac" || bigEndian.Uint32(b[12:]) != 36 || string(b[16:20]) != "alac" || !allZero(b[20:24]) {
			return 0, errMediaCodec
		}
		b = b[24:]
	}
	if len(b) != 24 {
		return 0, errMediaCodec
	}
	depth := uint64(b[5])
	if uint64(bigEndian.Uint32(b)) != frames || b[4] != 0 || (depth != 16 && depth != 20 && depth != 24 && depth != 32) || bits != 0 && bits != depth || b[8] == 0 || b[8] > 31 || uint64(b[9]) != channels || float64(bigEndian.Uint32(b[20:])) != rate {
		return 0, errMediaCodec
	}
	return uint64(bigEndian.Uint32(b[12:])), nil
}

// Variable-byte packet lengths are numeric evidence, streamed rather than
// copied into a whole-document allocation. The table must consume its
// exact extent and account for every byte of the data chunk.
func cafVariablePackets(ctx context.Context, f io.ReaderAt, pos, n int64, frames uint64, check func(uint64, uint64) error) (count, valid, total, largest uint64, result error) {
	if n < 24 {
		return 0, 0, 0, 0, errMediaCodec
	}
	var h [24]byte
	if _, e := f.ReadAt(h[:], pos); e != nil {
		return 0, 0, 0, 0, errBodyRead
	}
	count = bigEndian.Uint64(h[:])
	valid = bigEndian.Uint64(h[8:])
	priming := uint64(bigEndian.Uint32(h[16:]))
	remainder := uint64(bigEndian.Uint32(h[20:]))
	if count == 0 || count > uint64(n-24) || count > uint64(maxEpisodeBytes) || valid == 0 || valid > uint64(maxEpisodeBytes)*65536 || priming > math.MaxInt32 || remainder > math.MaxInt32 || frames == 0 || count > math.MaxUint64/frames {
		return 0, 0, 0, 0, errMediaCodec
	}
	capacity := count * frames
	if valid > capacity || priming+remainder > capacity-valid || capacity-valid-priming-remainder >= frames {
		return 0, 0, 0, 0, errMediaCodec
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, pos+24, n-24), 64<<10)
	for range count {
		if e := ctx.Err(); e != nil {
			return 0, 0, 0, 0, e
		}
		var length uint64
		complete := false
		for range 5 {
			v, e := r.ReadByte()
			if e != nil {
				return 0, 0, 0, 0, errMediaCodec
			}
			length = length<<7 | uint64(v&127)
			if v&128 == 0 {
				complete = true
				break
			}
		}
		if !complete || length == 0 || length > math.MaxUint32 || length > uint64(maxEpisodeBytes)-total {
			return 0, 0, 0, 0, errMediaCodec
		}
		if check != nil {
			if e := check(total, length); e != nil {
				return 0, 0, 0, 0, e
			}
		}
		total += length
		largest = max(largest, length)
	}
	if _, e := r.ReadByte(); e != io.EOF {
		return 0, 0, 0, 0, errMediaCodec
	}
	return count, valid, total, largest, nil
}
