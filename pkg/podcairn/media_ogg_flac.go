package podcairn

import (
	"bufio"
	"bytes"
	"encoding/binary"
)

// Ogg FLAC mapping 1.0: the identification packet carries STREAMINFO and a
// count of subsequent header packets. Each audio packet is one FLAC frame.
// Share the native frame verifier; Ogg page CRC alone is not audio evidence.
type oggFLACStream struct {
	stream                         flacStreamInfo
	headers, cueEnd, frames, total uint64
	priorBlock                     int
	variable                       bool
	seen                           [128]bool
}

func parseOggFLACHead(b []byte) (*oggFLACStream, error) {
	if len(b) != 51 || !bytes.Equal(b[:7], []byte{0x7f, 'F', 'L', 'A', 'C', 1, 0}) || string(b[9:13]) != "fLaC" || b[13]&127 != 0 || !bytes.Equal(b[14:17], []byte{0, 0, 34}) {
		return nil, errMediaHeld
	}
	n := uint64(binary.BigEndian.Uint16(b[7:9]))
	if n == 0 || n >= maxID3Frames || b[13]&128 != 0 {
		return nil, errMediaHeld
	}
	stream, e := parseFLACStreamInfo(b[17:])
	if e != nil {
		return nil, e
	}
	f := &oggFLACStream{stream: stream, headers: n}
	f.seen[0] = true
	return f, nil
}
func (f *oggFLACStream) metadata(p *passthroughMetadata, b []byte, packet int) error {
	if len(b) < 4 || packet < 1 || uint64(packet) > f.headers || len(b)-4 != int(b[1])<<16|int(b[2])<<8|int(b[3]) || (b[0]&128 != 0) != (uint64(packet) == f.headers) {
		return errMediaHeld
	}
	kind := b[0] & 127
	b = b[4:]
	if kind == 0 || f.seen[kind] && kind != 1 && kind != 6 || packet == 1 && kind != 4 {
		return errMediaHeld
	}
	f.seen[kind] = true
	switch kind {
	case 1:
		if len(bytes.Trim(b, "\x00")) != 0 {
			return errMediaHeld
		}
		return p.budget(len(b))
	case 4:
		rest, e := p.comments(b, f.stream.channels)
		if e != nil {
			return e
		}
		if len(rest) != 0 {
			return errMediaHeld
		}
	case 5:
		if e := p.budget(len(b)); e != nil {
			return e
		}
		n, e := p.flacCueSheet(b, f.stream.total)
		if e != nil {
			return e
		}
		f.cueEnd = n
	case 6:
		if e := p.budget(len(b)); e != nil {
			return e
		}
		return p.flacPicture(b)
	case 2, 3:
		// Application and seek offsets do not qualify for public distribution
		// in Ogg, but bounded private metadata can be retained intact.
		if !p.meta.retentionOnly || kind == 2 && len(b) < 4 || kind == 3 && len(b)%18 != 0 {
			return errMediaHeld
		}
		return p.budget(len(b))
	default:
		return errMediaHeld
	}
	return nil
}
func (f *oggFLACStream) frame(p *passthroughMetadata, b []byte) (uint64, error) {
	if f.frames >= 16_000_000 || len(b) == 0 {
		return 0, errMediaHeld
	}
	q := flacBits{ctx: p.ctx, r: bufio.NewReader(bytes.NewReader(b)), left: int64(len(b)), header: true}
	h, e := q.frameHeader(f.stream)
	if e != nil {
		return 0, e
	}
	if f.frames == 0 {
		f.variable = h.variable
	} else if f.variable != h.variable || f.priorBlock < f.stream.minBlock || !f.variable && f.priorBlock != f.stream.maxBlock {
		return 0, errMediaHeld
	}
	if h.variable && h.number != f.total || !h.variable && h.number != f.frames || h.block < 1 || h.block > f.stream.maxBlock {
		return 0, errMediaHeld
	}
	if e = q.frameBody(f.stream, h); e != nil {
		return 0, e
	}
	if q.left != 0 {
		return 0, errMediaHeld
	}
	f.priorBlock = h.block
	f.frames++
	f.total += uint64(h.block)
	if f.stream.total != 0 && f.total > f.stream.total {
		return 0, errMediaHeld
	}
	return uint64(h.block), nil
}
func (f *oggFLACStream) complete(granule uint64) bool {
	return f.frames > 0 && f.total == granule && (f.stream.total == 0 || f.total == f.stream.total) && (f.cueEnd == 0 || f.total == f.cueEnd)
}
