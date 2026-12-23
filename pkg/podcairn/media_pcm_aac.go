package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
)

// Validate a complete RIFF/WAVE stream, including ordinary companded and
// block-compressed PCM variants. Unknown ancillary chunks are retained only
// in protected storage, not exposed by default. Codec payload is not decoded.
type wavFormat struct {
	kind, channels, block, samples, rate uint64
	coefficients                         byte
}

func parseWAVFormat(d []byte) (wavFormat, error) {
	var w wavFormat
	if len(d) < 16 || len(d) > 1024 {
		return w, errMediaCodec
	}
	u16 := func(i int) uint64 { return uint64(binary.LittleEndian.Uint16(d[i:])) }
	w.kind, w.channels, w.block = u16(0), u16(2), u16(12)
	rate, byteRate, bits := uint64(binary.LittleEndian.Uint32(d[4:])), uint64(binary.LittleEndian.Uint32(d[8:])), u16(14)
	w.rate = rate
	if w.channels == 0 || w.channels > 64 || rate == 0 || rate > 768000 || w.block == 0 || w.kind != 0x55 && w.kind != 0x31 && (byteRate == 0 || bits == 0 || bits > 64) {
		return w, errMediaCodec
	}
	if len(d) != 16 && (len(d) < 18 || u16(16) != uint64(len(d)-18)) {
		return w, errMediaCodec
	}
	if w.kind == 0xfffe {
		if len(d) != 40 || !bytes.Equal(d[26:], []byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}) || u16(18) == 0 || u16(18) > bits {
			return w, errMediaCodec
		}
		w.kind = u16(24)
		// Extensible PCM/float has valid-bits and channel-mask fields, not
		// the codec-specific compressed extensions parsed below.
		if w.kind != 1 && w.kind != 3 {
			return w, errMediaCodec
		}
	} else if w.kind == 1 || w.kind == 3 || w.kind == 6 || w.kind == 7 {
		if len(d) != 16 && len(d) != 18 {
			return w, errMediaCodec
		}
	}
	switch w.kind {
	case 1, 3:
		if bits%8 != 0 || w.block != w.channels*(bits/8) || byteRate != rate*w.block || w.kind == 3 && bits != 32 && bits != 64 {
			return w, errMediaCodec
		}
		w.samples = 1
	case 6, 7: // G.711 A-law and mu-law
		if bits != 8 || w.block != w.channels || byteRate != rate*w.block {
			return w, errMediaCodec
		}
		w.samples = 1
	case 0x31: // GSM 6.10 WAV49: two 160-sample frames per 65-byte block.
		if len(d) != 20 || bits != 0 || w.channels != 1 || rate != 8000 || byteRate != 1625 || w.block != 65 || u16(18) != 320 {
			return w, errMediaCodec
		}
		w.samples = 320
	case 0x028f: // G.722 64 kbit/s: one octet represents two 16 kHz samples.
		// Some encoders write the sample rate as the average byte rate.
		// The actual coded extent and fact clock below do not rely on it.
		if len(d) != 18 || bits != 4 || w.channels != 1 || rate != 16000 || w.block != 1 || byteRate != 8000 && byteRate != 16000 {
			return w, errMediaCodec
		}
		w.samples = 2
	case 0x55: // MPEG Layer III WAVEFORMATEX, checked against every frame below.
		if len(d) != 30 || bits != 0 || w.channels > 2 || u16(18) != 1 || binary.LittleEndian.Uint32(d[20:24]) > 2 || u16(24) == 0 || u16(26) != 1 {
			return w, errMediaCodec
		}
		w.samples = 1152
		if rate <= 24000 {
			w.samples = 576
		}
		if w.block != 1 && w.block != w.samples {
			return w, errMediaCodec
		}
	case 0x11: // Microsoft IMA ADPCM (four bits per sample)
		if bits != 4 || len(d) != 20 || w.channels > 8 || w.block <= 4*w.channels || (w.block-4*w.channels)%(4*w.channels) != 0 {
			return w, errMediaCodec
		}
		w.samples = 1 + 2*(w.block-4*w.channels)/w.channels
		if u16(18) != w.samples {
			return w, errMediaCodec
		}
	case 2: // Microsoft ADPCM, with a bounded coefficient table
		if bits != 4 || len(d) < 26 || w.channels > 2 || w.block <= 7*w.channels || 2*(w.block-7*w.channels)%w.channels != 0 {
			return w, errMediaCodec
		}
		coeff := u16(20)
		if coeff == 0 || coeff > 256 || uint64(len(d)) != 22+4*coeff {
			return w, errMediaCodec
		}
		// Predictor is a byte: permit all 256 possible coefficient indices.
		w.coefficients = byte(coeff - 1)
		w.samples = 2 + 2*(w.block-7*w.channels)/w.channels
		if u16(18) != w.samples {
			return w, errMediaCodec
		}
	default:
		return w, errMediaCodec
	}
	return w, nil
}

// MPEG WAVE block alignment is a codec hint, not a byte stride through
// variable-sized MPEG frames. Validate their entire extent and sample clock.
func (w wavFormat) checkAudio(ctx context.Context, f io.ReaderAt, pos, n int64) (uint64, error) {
	if w.kind != 0x55 {
		if e := w.checkBlocks(ctx, f, pos, n); e != nil {
			return 0, e
		}
		return uint64(n) / w.block * w.samples, nil
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, pos, n), 64<<10)
	var h [4]byte
	var total uint64
	for n > 0 {
		if e := ctx.Err(); e != nil {
			return 0, e
		}
		if n < 4 {
			return 0, errMediaHeld
		}
		if _, e := io.ReadFull(r, h[:]); e != nil {
			return 0, errMediaHeld
		}
		length := mpegFrameLength(h[:], 3)
		if length < 4 || int64(length) > n {
			return 0, errMediaHeld
		}
		samples, _, ok := mpegContainerFrame(h[:], length, 3, int(w.rate), int(w.channels))
		if !ok || uint64(samples) != w.samples {
			return 0, errMediaCodec
		}
		if _, e := io.CopyN(io.Discard, r, int64(length-4)); e != nil {
			return 0, errMediaHeld
		}
		total += uint64(samples)
		n -= int64(length)
	}
	if total == 0 {
		return 0, errMediaHeld
	}
	return total, nil
}

func (w wavFormat) checkBlocks(ctx context.Context, f io.ReaderAt, pos, n int64) error {
	if n <= 0 || uint64(n)%w.block != 0 {
		return errMediaHeld
	}
	if w.kind != 0x11 && w.kind != 2 {
		return nil
	}
	width := 4 * w.channels
	if w.kind == 2 {
		width = 7 * w.channels
	}
	buf := make([]byte, width)
	// Verify every block's independently interpretable predictor header.
	// Read through a bounded buffer to avoid a syscall per small block.
	r := bufio.NewReaderSize(io.NewSectionReader(f, pos, n), 64<<10)
	for left := n; left > 0; left -= int64(w.block) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, e := io.ReadFull(r, buf); e != nil {
			return errBodyRead
		}
		for i := uint64(0); i < w.channels; i++ {
			if w.kind == 0x11 {
				if buf[4*i+2] > 88 || buf[4*i+3] != 0 {
					return errMediaHeld
				}
			} else if buf[i] > w.coefficients || binary.LittleEndian.Uint16(buf[w.channels+2*i:]) == 0 {
				return errMediaHeld
			}
		}
		if _, e := io.CopyN(io.Discard, r, int64(w.block-width)); e != nil {
			return errBodyRead
		}
	}
	return nil
}

func inspectWAV(ctx context.Context, f io.ReaderAt, size int64, m *PodcastMeta) error {
	var head [12]byte
	if size < 44 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	if _, e := f.ReadAt(head[:], 0); e != nil {
		return errBodyRead
	}
	extended := string(head[:4]) == "RF64" || string(head[:4]) == "BW64"
	if string(head[8:]) != "WAVE" || (!extended && (string(head[:4]) != "RIFF" || int64(binary.LittleEndian.Uint32(head[4:]))+8 != size)) {
		return errMediaHeld
	}
	pos := int64(12)
	var dataSize, sampleCount uint64
	var extendedSizes map[string][]uint64
	if extended {
		// RF64/BW64's mandatory ds64 describes the exact 64-bit extents.
		// EBU Tech 3306; no inference from a truncated 32-bit size.
		if binary.LittleEndian.Uint32(head[4:]) != 0xffffffff || size-pos < 36 {
			return errMediaHeld
		}
		var ds [36]byte
		if _, e := f.ReadAt(ds[:], pos); e != nil {
			return errBodyRead
		}
		n := int64(binary.LittleEndian.Uint32(ds[4:]))
		count := int64(binary.LittleEndian.Uint32(ds[32:]))
		if string(ds[:4]) != "ds64" || count > maxID3Frames || n != 28+12*count || n > size-pos-8 || binary.LittleEndian.Uint64(ds[8:]) != uint64(size-8) {
			return errMediaHeld
		}
		dataSize = binary.LittleEndian.Uint64(ds[16:])
		sampleCount = binary.LittleEndian.Uint64(ds[24:])
		if dataSize == 0 || dataSize > uint64(size) {
			return errMediaHeld
		}
		extendedSizes = map[string][]uint64{}
		for at := pos + 36; at < pos+8+n; at += 12 {
			var item [12]byte
			if _, e := f.ReadAt(item[:], at); e != nil {
				return errBodyRead
			}
			k := string(item[:4])
			v := binary.LittleEndian.Uint64(item[4:])
			if k == "data" || k == "ds64" || v > uint64(size) {
				return errMediaHeld
			}
			extendedSizes[k] = append(extendedSizes[k], v)
		}
		pos += 8 + n
	}
	var w wavFormat
	var gotData, gotFact bool
	var fact, capacity uint64
	p := passthroughMetadata{ctx: ctx, meta: m}
	for count := 0; pos < size; count++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if count >= maxID3Frames || size-pos < 8 {
			return errMediaHeld
		}
		var h [8]byte
		if _, e := f.ReadAt(h[:], pos); e != nil {
			return errBodyRead
		}
		pos += 8
		n := int64(binary.LittleEndian.Uint32(h[4:]))
		if extended {
			k := string(h[:4])
			if k == "ds64" {
				return errMediaHeld
			}
			if k == "data" {
				if n != 0xffffffff && uint64(n) != dataSize {
					return errMediaHeld
				}
				n = int64(dataSize)
			} else if n == 0xffffffff {
				values := extendedSizes[k]
				if len(values) == 0 {
					return errMediaHeld
				}
				n = int64(values[0])
				extendedSizes[k] = values[1:]
			}
		}
		if n > size-pos || n+n%2 > size-pos {
			return errMediaHeld
		}
		switch string(h[:4]) {
		case "fmt ":
			if w.block != 0 || gotData || n < 16 || n > 1024 {
				return errMediaHeld
			}
			d := make([]byte, n)
			if _, e := f.ReadAt(d, pos); e != nil {
				return errBodyRead
			}
			var e error
			w, e = parseWAVFormat(d)
			if e != nil {
				return e
			}
		case "data":
			if w.block == 0 || gotData {
				return errMediaHeld
			}
			var e error
			capacity, e = w.checkAudio(ctx, f, pos, n)
			if e != nil {
				return e
			}
			gotData = true
		case "fact":
			if gotFact || n != 4 {
				return errMediaHeld
			}
			var b [4]byte
			if _, e := f.ReadAt(b[:], pos); e != nil {
				return errBodyRead
			}
			fact = uint64(binary.LittleEndian.Uint32(b[:]))
			gotFact = true
		case "LIST":
			if n < 4 || n > maxTagBytes {
				return errMediaHeld
			}
			d := make([]byte, n)
			if _, e := f.ReadAt(d, pos); e != nil {
				return errBodyRead
			}
			if e := inspectWAVInfo(&p, d); e != nil {
				return e
			}
		default:
			if n > maxTagBytes || !m.retentionOnly {
				return errMediaHeld
			}
			if e := p.budget(int(n)); e != nil {
				return e
			}
		}
		if n%2 != 0 && !m.retentionOnly {
			var pad [1]byte
			if _, e := f.ReadAt(pad[:], pos+n); e != nil || pad[0] != 0 {
				return errMediaHeld
			}
		}
		pos += n + n%2
	}
	// fact can trim the final compressed block; it must not claim samples
	// outside the available complete block envelope.
	for _, values := range extendedSizes {
		if len(values) != 0 {
			return errMediaHeld
		}
	}
	if extended && sampleCount != 0 && (sampleCount > capacity || capacity-sampleCount >= w.samples || gotFact && fact != sampleCount && fact != 0xffffffff) {
		return errMediaHeld
	}
	if extended && gotFact && fact == 0xffffffff && sampleCount != 0 {
		fact = sampleCount
	}
	if !gotData || gotFact && (fact == 0 || fact > capacity || capacity-fact >= w.samples) {
		return errMediaHeld
	}
	return ctx.Err()
}

// inspectRIFXPCM8 admits only the endian-neutral PCM8 subset of big-endian
// RIFF/WAVE. Other RIFX codecs and ancillary chunks remain unqualified.
func inspectRIFXPCM8(ctx context.Context, file io.ReaderAt, size int64) error {
	if size < 44 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	var head [12]byte
	if _, err := file.ReadAt(head[:], 0); err != nil {
		return errBodyRead
	}
	if string(head[:4]) != "RIFX" || string(head[8:]) != "WAVE" || int64(binary.BigEndian.Uint32(head[4:]))+8 != size {
		return errMediaHeld
	}
	pos := int64(12)
	var format bool
	var data bool
	var channels uint16
	for chunks := 0; pos < size; chunks++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if chunks >= 2 || size-pos < 8 {
			return errMediaHeld
		}
		var chunk [8]byte
		if _, err := file.ReadAt(chunk[:], pos); err != nil {
			return errBodyRead
		}
		n := int64(binary.BigEndian.Uint32(chunk[4:]))
		pos += 8
		if n > size-pos || n%2 != 0 && n+1 > size-pos {
			return errMediaHeld
		}
		switch string(chunk[:4]) {
		case "fmt ":
			if format || data || n != 16 {
				return errMediaHeld
			}
			var fields [16]byte
			if _, err := file.ReadAt(fields[:], pos); err != nil {
				return errBodyRead
			}
			// RIFX PCM8 uses unsigned bytes, so only its numeric fields need
			// endian conversion; the media samples themselves are endian neutral.
			if binary.BigEndian.Uint16(fields[0:]) != 1 || binary.BigEndian.Uint16(fields[14:]) != 8 {
				return errMediaCodec
			}
			channels = binary.BigEndian.Uint16(fields[2:])
			rate := binary.BigEndian.Uint32(fields[4:])
			byteRate := binary.BigEndian.Uint32(fields[8:])
			if channels == 0 || channels > 64 || rate == 0 || rate > 768000 || byteRate != uint32(channels)*rate || binary.BigEndian.Uint16(fields[12:]) != channels {
				return errMediaCodec
			}
			format = true
		case "data":
			if !format || data || n == 0 || n%int64(channels) != 0 {
				return errMediaHeld
			}
			data = true
		default:
			return errMediaHeld
		}
		if n%2 != 0 {
			var pad [1]byte
			if _, err := file.ReadAt(pad[:], pos+n); err != nil || pad[0] != 0 {
				return errMediaHeld
			}
		}
		pos += n + n%2
	}
	if !format || !data || pos != size {
		return errMediaHeld
	}
	return nil
}
func inspectWAVInfo(p *passthroughMetadata, d []byte) error {
	if e := p.budget(len(d)); e != nil {
		return e
	}
	if string(d[:4]) != "INFO" {
		if p.meta.retentionOnly {
			return nil
		}
		return errMediaHeld
	}
	d = d[4:]
	for count := 0; len(d) > 0; count++ {
		if count >= maxID3Frames || len(d) < 8 {
			return errMediaHeld
		}
		n := uint64(binary.LittleEndian.Uint32(d[4:]))
		if n == 0 || n+n%2 > uint64(len(d)-8) {
			return errMediaHeld
		}
		if !p.text(string(d[:4])) || !p.notes(string(bytes.TrimRight(d[8:8+n], "\x00"))) {
			return errMediaHeld
		}
		if n%2 != 0 && !p.meta.retentionOnly && d[8+n] != 0 {
			return errMediaHeld
		}
		d = d[8+n+n%2:]
	}
	return nil
}

// ADTS is a framed audio representation, not a proof of successful decoding.
// Validate the full stream and constant codec configuration, including each
// declared frame length. No arbitrary trailing bytes are accepted.
func inspectADTS(ctx context.Context, f io.ReaderAt, size int64) error {
	_, e := scanADTS(ctx, f, 0, size, nil)
	return e
}

func hasTaggedADTS(f io.ReaderAt, size int64) bool {
	start, end, _, e := inspectMP3Tag(f, size)
	if e != nil || start == 0 || end-start < 7 {
		return false
	}
	var h [2]byte
	_, e = f.ReadAt(h[:], start)
	return e == nil && h[0] == 0xff && h[1]&0xf6 == 0xf0
}
func scanADTS(ctx context.Context, f io.ReaderAt, start, end int64, offsets map[uint32]bool) (uint64, error) {
	size := end - start
	if start < 0 || size < 8 || end > maxEpisodeBytes {
		return 0, errMediaHeld
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, start, size), 64<<10)
	var config [3]byte
	var samples uint64
	var rate uint64
	for pos := start; pos < end; {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if pos <= int64(^uint32(0)) {
			if _, ok := offsets[uint32(pos)]; ok {
				offsets[uint32(pos)] = true
			}
		}
		var h [7]byte
		if _, e := io.ReadFull(r, h[:]); e != nil {
			return 0, errMediaHeld
		}
		if h[0] != 0xff || h[1]&0xf6 != 0xf0 || h[2]>>2&15 >= 13 {
			return 0, errMediaHeld
		}
		channels := (h[2]&1)<<2 | h[3]>>6
		if channels == 0 || channels > 7 {
			return 0, errMediaCodec
		}
		current := [3]byte{h[1] & 8, h[2] & 0xfd, h[3] & 0xc0}
		if rate != 0 && config != current {
			return 0, errMediaCodec
		}
		config = current
		rate = [13]uint64{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}[h[2]>>2&15]
		n := int64(h[3]&3)<<11 | int64(h[4])<<3 | int64(h[5]>>5)
		header := int64(7)
		if h[1]&1 == 0 {
			header = 9
		}
		if n <= header || n > end-pos {
			return 0, errMediaHeld
		}
		if _, e := io.CopyN(io.Discard, r, n-7); e != nil {
			return 0, errMediaHeld
		}
		samples += 1024 * (uint64(h[6]&3) + 1)
		pos += n
	}
	if end <= int64(^uint32(0)) {
		if _, ok := offsets[uint32(end)]; ok {
			offsets[uint32(end)] = true
		}
	}
	if rate == 0 {
		return 0, errMediaHeld
	}
	return (samples*1000 + rate - 1) / rate, nil
}
