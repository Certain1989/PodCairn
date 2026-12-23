package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
)

// FLAC is self-framing at the bit level. Walk the subframe and Rice residual
// envelopes to find the actual CRC16 boundary; searching for sync words in
// arbitrary compressed data is not sufficient. No PCM allocation/decoding.
type flacStreamInfo struct {
	minBlock, maxBlock, minFrame, maxFrame, rate, channels, bits int
	total                                                        uint64
}
type flacSeek struct {
	sample, offset uint64
	block          uint16
}

func parseFLACStreamInfo(data []byte) (flacStreamInfo, error) {
	var stream flacStreamInfo
	if len(data) != 34 {
		return stream, errMediaHeld
	}
	stream.minBlock = int(binary.BigEndian.Uint16(data))
	stream.maxBlock = int(binary.BigEndian.Uint16(data[2:]))
	stream.minFrame = int(data[4])<<16 | int(data[5])<<8 | int(data[6])
	stream.maxFrame = int(data[7])<<16 | int(data[8])<<8 | int(data[9])
	v := binary.BigEndian.Uint64(data[10:18])
	stream.rate = int(v >> 44)
	stream.channels = int(v>>41&7) + 1
	stream.bits = int(v>>36&31) + 1
	stream.total = v & 0xfffffffff
	if stream.minBlock < 16 || stream.maxBlock < stream.minBlock || stream.minFrame != 0 && stream.maxFrame != 0 && stream.maxFrame < stream.minFrame || stream.rate < 1 || stream.rate > 655350 || stream.bits < 4 || stream.bits > 32 {
		return stream, errMediaHeld
	}
	return stream, nil
}

func inspectFLAC(ctx context.Context, f *os.File, size int64, meta *PodcastMeta) error {
	if size < 42 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
	var magic [4]byte
	if _, e := io.ReadFull(r, magic[:]); e != nil || string(magic[:]) != "fLaC" {
		return errMediaHeld
	}
	p := passthroughMetadata{ctx: ctx, meta: meta}
	var stream flacStreamInfo
	var seeks []flacSeek
	var cueEnd uint64
	metadataEnd := int64(4)
	var seen [128]bool
	for blocks := 0; ; blocks++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if blocks >= maxID3Frames || size-metadataEnd < 4 {
			return errMediaHeld
		}
		var header [4]byte
		if _, e := io.ReadFull(r, header[:]); e != nil {
			return errMediaHeld
		}
		kind := header[0] & 127
		n := int(header[1])<<16 | int(header[2])<<8 | int(header[3])
		metadataEnd += 4
		if int64(n) > size-metadataEnd || metadataEnd+int64(n) > maxTagBytes+4 || kind == 0 && blocks != 0 || blocks == 0 && kind != 0 {
			return errMediaHeld
		}
		data := make([]byte, n)
		if _, e := io.ReadFull(r, data); e != nil {
			return errMediaHeld
		}
		metadataEnd += int64(n)
		if seen[kind] && kind != 1 && kind != 6 {
			return errMediaHeld
		}
		seen[kind] = true
		switch kind {
		case 0:
			var e error
			stream, e = parseFLACStreamInfo(data)
			if e != nil {
				return e
			}
		case 1:
			if len(bytes.Trim(data, "\x00")) != 0 {
				return errMediaHeld
			}
		case 3:
			if n%18 != 0 || n/18 > maxID3Frames {
				return errMediaHeld
			}
			var last uint64
			placeholder := false
			for len(data) > 0 {
				sample := binary.BigEndian.Uint64(data)
				offset := binary.BigEndian.Uint64(data[8:])
				block := binary.BigEndian.Uint16(data[16:])
				data = data[18:]
				if sample == ^uint64(0) {
					placeholder = true
					if offset != 0 || block != 0 {
						return errMediaHeld
					}
					continue
				}
				if placeholder || len(seeks) > 0 && sample <= last || block == 0 {
					return errMediaHeld
				}
				last = sample
				seeks = append(seeks, flacSeek{sample, offset, block})
			}
		case 4:
			rest, e := p.comments(data, stream.channels)
			if e != nil {
				return e
			}
			if len(rest) != 0 {
				return errMediaHeld
			}
		case 6:
			if e := p.budget(n); e != nil {
				return e
			}
			if e := p.flacPicture(data); e != nil {
				return e
			}
		case 5:
			if e := p.budget(n); e != nil {
				return e
			}
			var e error
			cueEnd, e = p.flacCueSheet(data, stream.total)
			if e != nil {
				return e
			}
		case 2:
			if !meta.retentionOnly || n < 4 {
				return errMediaHeld
			}
			if e := p.budget(n); e != nil {
				return e
			}
		default:
			return errMediaHeld // reserved metadata type
		}
		if header[0]&128 != 0 {
			break
		}
	}
	if size <= metadataEnd {
		return errMediaHeld
	}
	total, e := scanAudioOnce(ctx, metadataEnd, size, nil, func() (uint64, error) {
		return scanFLACFrames(ctx, r, size-metadataEnd, stream, seeks, cueEnd)
	})
	if e != nil {
		return e
	}
	noteAudioLength(ctx, total, uint64(stream.rate))
	return p.validateChapters(total, uint64(stream.rate))
}

// scanFLACFrames checks every audio frame and returns the number of samples.
func scanFLACFrames(ctx context.Context, r *bufio.Reader, length int64, stream flacStreamInfo, seeks []flacSeek, cueEnd uint64) (uint64, error) {
	q := flacBits{ctx: ctx, r: r, left: length}
	var frames, total uint64
	seekIndex := 0
	priorBlock := 0
	var variable bool
	for q.left > 0 {
		if q.ctx.Err() != nil {
			return 0, q.ctx.Err()
		}
		if frames >= 16_000_000 {
			return 0, errMediaHeld
		}
		start := uint64(length - q.left)
		q.crc16, q.crc8, q.frameBytes = 0, 0, 0
		q.header = true
		h, e := q.frameHeader(stream)
		if e != nil {
			return 0, e
		}
		if frames == 0 {
			variable = h.variable
		} else if variable != h.variable || priorBlock < stream.minBlock || !variable && priorBlock != stream.maxBlock {
			return 0, errMediaHeld
		}
		if variable && h.number != total || !variable && h.number != frames {
			return 0, errMediaHeld
		}
		if h.block > stream.maxBlock || h.block < 1 {
			return 0, errMediaHeld
		}
		priorBlock = h.block
		if seekIndex < len(seeks) {
			s := seeks[seekIndex]
			if s.sample < total || s.offset < start {
				return 0, errMediaHeld
			}
			if s.sample == total || s.offset == start {
				if s.sample != total || s.offset != start || int(s.block) != h.block {
					return 0, errMediaHeld
				}
				seekIndex++
			}
		}
		if e = q.frameBody(stream, h); e != nil {
			return 0, e
		}
		total += uint64(h.block)
		if stream.total != 0 && total > stream.total {
			return 0, errMediaHeld
		}
		frames++
	}
	if frames == 0 || stream.total != 0 && total != stream.total || seekIndex != len(seeks) || cueEnd != 0 && cueEnd != total {
		return 0, errMediaHeld
	}
	return total, nil
}

// Shared by the native and Ogg FLAC frame envelope inspectors.
func (q *flacBits) frameBody(stream flacStreamInfo, h flacFrameHeader) error {
	for channel := 0; channel < stream.channels; channel++ {
		bits := stream.bits
		if h.assignment == 8 && channel == 1 || h.assignment == 9 && channel == 0 || h.assignment == 10 && channel == 1 {
			bits++
		}
		if e := q.subframe(h.block, bits); e != nil {
			return e
		}
	}
	if q.nbits != 0 {
		v, e := q.read(int(q.nbits))
		if e != nil || v != 0 {
			return errMediaHeld
		}
	}
	if _, e := q.read(16); e != nil || q.crc16 != 0 {
		return errMediaHeld
	}
	if stream.minFrame > 0 && q.frameBytes < stream.minFrame || stream.maxFrame > 0 && q.frameBytes > stream.maxFrame {
		return errMediaHeld
	}
	return nil
}

var flacCRC8Table = func() [256]byte {
	var t [256]byte
	for i := range t {
		v := byte(i)
		for range 8 {
			if v&128 != 0 {
				v = v<<1 ^ 7
			} else {
				v <<= 1
			}
		}
		t[i] = v
	}
	return t
}()
var flacCRC16Table = func() [256]uint16 {
	var t [256]uint16
	for i := range t {
		v := uint16(i) << 8
		for range 8 {
			if v&0x8000 != 0 {
				v = v<<1 ^ 0x8005
			} else {
				v <<= 1
			}
		}
		t[i] = v
	}
	return t
}()

type flacBits struct {
	ctx        context.Context
	r          *bufio.Reader
	left       int64
	frameBytes int
	header     bool
	crc8       byte
	crc16      uint16
	bits       byte
	nbits      uint8
}

func (q *flacBits) next() (byte, error) {
	if q.left <= 0 || q.frameBytes >= 1<<24 {
		return 0, errMediaHeld
	}
	if q.frameBytes&0xffff == 0 && q.ctx.Err() != nil {
		return 0, q.ctx.Err()
	}
	v, e := q.r.ReadByte()
	if e != nil {
		return 0, errMediaHeld
	}
	q.left--
	q.frameBytes++
	q.crc16 = q.crc16<<8 ^ flacCRC16Table[byte(q.crc16>>8)^v]
	if q.header {
		q.crc8 = flacCRC8Table[q.crc8^v]
	}
	return v, nil
}
func (q *flacBits) read(n int) (uint64, error) {
	var out uint64
	for n > 0 {
		if q.nbits == 0 {
			b, e := q.next()
			if e != nil {
				return 0, e
			}
			q.bits = b
			q.nbits = 8
		}
		take := min(n, int(q.nbits))
		shift := int(q.nbits) - take
		out = out<<take | uint64((q.bits>>shift)&byte((1<<take)-1))
		q.nbits -= uint8(take)
		n -= take
	}
	return out, nil
}
func (q *flacBits) skip(n int) error {
	if n < 0 {
		return errMediaHeld
	}
	if q.nbits != 0 {
		take := min(n, int(q.nbits))
		q.nbits -= uint8(take)
		n -= take
	}
	for n >= 8 {
		if _, e := q.next(); e != nil {
			return e
		}
		n -= 8
	}
	if n != 0 {
		_, e := q.read(n)
		return e
	}
	return nil
}
func (q *flacBits) unary(maximum uint64) (uint64, error) {
	var n uint64
	for {
		v, e := q.read(1)
		if e != nil {
			return 0, e
		}
		if v != 0 {
			return n, nil
		}
		n++
		if n > maximum {
			return 0, errMediaHeld
		}
	}
}

// FLAC's UTF-8-like unsigned integer encoding permits up to 36 bits. Enforce
// continuation bytes, shortest representation and the blocking-strategy cap.
func (q *flacBits) number() (uint64, error) {
	b, e := q.read(8)
	if e != nil {
		return 0, e
	}
	if b < 128 {
		return b, nil
	}
	n := 0
	for mask := uint64(128); b&mask != 0 && mask != 0; mask >>= 1 {
		n++
	}
	if n < 2 || n > 7 {
		return 0, errMediaHeld
	}
	v := b & uint64((1<<(7-n))-1)
	for range n - 1 {
		c, e := q.read(8)
		if e != nil || c&192 != 128 {
			return 0, errMediaHeld
		}
		v = v<<6 | c&63
	}
	minimum := []uint64{0, 0, 1 << 7, 1 << 11, 1 << 16, 1 << 21, 1 << 26, 1 << 31}[n]
	if v < minimum {
		return 0, errMediaHeld
	}
	return v, nil
}

type flacFrameHeader struct {
	variable          bool
	number            uint64
	block, assignment int
}

func (q *flacBits) frameHeader(s flacStreamInfo) (flacFrameHeader, error) {
	var h flacFrameHeader
	v, e := q.read(16)
	if e != nil || v&0xfffe != 0xfff8 {
		return h, errMediaHeld
	}
	h.variable = v&1 != 0
	v, e = q.read(16)
	if e != nil || v&1 != 0 {
		return h, errMediaHeld
	}
	block, rate, assignment, bits := int(v>>12), int(v>>8&15), int(v>>4&15), int(v>>1&7)
	h.assignment = assignment
	if assignment > 10 || assignment <= 7 && assignment+1 != s.channels || assignment >= 8 && s.channels != 2 || bits == 3 {
		return h, errMediaHeld
	}
	if bits != 0 && []int{0, 8, 12, 0, 16, 20, 24, 32}[bits] != s.bits {
		return h, errMediaHeld
	}
	h.number, e = q.number()
	if e != nil || !h.variable && h.number >= 1<<31 {
		return h, errMediaHeld
	}
	switch block {
	case 0:
		return h, errMediaHeld
	case 1:
		h.block = 192
	case 2, 3, 4, 5:
		h.block = 576 << (block - 2)
	case 6, 7:
		v, e = q.read(8 * (block - 5))
		if e != nil {
			return h, e
		}
		h.block = int(v) + 1
	default:
		h.block = 256 << (block - 8)
	}
	actual := s.rate
	switch rate {
	case 0:
	case 12, 13, 14:
		n := 16
		if rate == 12 {
			n = 8
		}
		v, e = q.read(n)
		if e != nil {
			return h, e
		}
		actual = int(v)
		if rate == 12 {
			actual *= 1000
		} else if rate == 14 {
			actual *= 10
		}
	case 15:
		return h, errMediaHeld
	default:
		actual = []int{0, 88200, 176400, 192000, 8000, 16000, 22050, 24000, 32000, 44100, 48000, 96000}[rate]
	}
	if actual != s.rate {
		return h, errMediaHeld
	}
	if _, e = q.read(8); e != nil || q.crc8 != 0 {
		return h, errMediaHeld
	}
	q.header = false
	return h, nil
}
func (q *flacBits) subframe(block, bits int) error {
	v, e := q.read(8)
	if e != nil || v&128 != 0 {
		return errMediaHeld
	}
	kind := int(v >> 1 & 63)
	if v&1 != 0 {
		w, e := q.unary(uint64(bits - 1))
		if e != nil || int(w)+1 >= bits {
			return errMediaHeld
		}
		bits -= int(w) + 1
	}
	switch {
	case kind == 0:
		return q.skip(bits)
	case kind == 1:
		return q.skip(bits * block)
	case kind >= 8 && kind <= 12:
		order := kind - 8
		if order >= block {
			return errMediaHeld
		}
		if e = q.skip(order * bits); e != nil {
			return e
		}
		return q.residual(block, order)
	case kind >= 32:
		order := kind - 31
		if order >= block {
			return errMediaHeld
		}
		if e = q.skip(order * bits); e != nil {
			return e
		}
		prec, e := q.read(4)
		if e != nil || prec == 15 {
			return errMediaHeld
		}
		if e = q.skip(5 + order*(int(prec)+1)); e != nil {
			return e
		}
		return q.residual(block, order)
	default:
		return errMediaHeld
	}
}
func (q *flacBits) residual(block, order int) error {
	method, e := q.read(2)
	if e != nil || method > 1 {
		return errMediaHeld
	}
	p, e := q.read(4)
	if e != nil {
		return e
	}
	partitions := 1 << p
	if block%partitions != 0 || block/partitions < order {
		return errMediaHeld
	}
	n := block / partitions
	width := 4 + int(method)
	for i := 0; i < partitions; i++ {
		count := n
		if i == 0 {
			count -= order
		}
		k, e := q.read(width)
		if e != nil {
			return e
		}
		if k == uint64((1<<width)-1) {
			raw, e := q.read(5)
			if e != nil {
				return e
			}
			if e = q.skip(count * int(raw)); e != nil {
				return e
			}
		} else {
			for range count {
				if _, e = q.unary(uint64(0xffffffff) >> k); e != nil {
					return e
				}
				if e = q.skip(int(k)); e != nil {
					return e
				}
			}
		}
	}
	return nil
}
