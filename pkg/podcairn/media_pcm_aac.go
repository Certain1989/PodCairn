package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
)

// Validate a complete RIFF/WAVE PCM or IEEE float stream. Unknown ancillary
// chunks are retained only in protected storage, not exposed by default.
func inspectWAV(ctx context.Context, f *os.File, size int64, m *PodcastMeta) error {
	var head [12]byte
	if size < 44 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	if _, e := f.ReadAt(head[:], 0); e != nil {
		return errBodyRead
	}
	if string(head[:4]) != "RIFF" || string(head[8:]) != "WAVE" || int64(binary.LittleEndian.Uint32(head[4:]))+8 != size {
		return errMediaHeld
	}
	var block uint16
	var gotData bool
	p := passthroughMetadata{ctx: ctx, meta: m}
	for pos, count := int64(12), 0; pos < size; count++ {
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
		if n > size-pos || n+n%2 > size-pos {
			return errMediaHeld
		}
		switch string(h[:4]) {
		case "fmt ":
			if block != 0 || gotData || n < 16 || n > 64 {
				return errMediaHeld
			}
			d := make([]byte, n)
			if _, e := f.ReadAt(d, pos); e != nil {
				return errBodyRead
			}
			kind := binary.LittleEndian.Uint16(d)
			channels := binary.LittleEndian.Uint16(d[2:])
			rate := binary.LittleEndian.Uint32(d[4:])
			byteRate := binary.LittleEndian.Uint32(d[8:])
			block = binary.LittleEndian.Uint16(d[12:])
			bits := binary.LittleEndian.Uint16(d[14:])
			if kind == 0xfffe {
				if n != 40 || binary.LittleEndian.Uint16(d[16:]) != 22 || !bytes.Equal(d[26:], []byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}) {
					return errMediaHeld
				}
				kind = binary.LittleEndian.Uint16(d[24:])
				valid := binary.LittleEndian.Uint16(d[18:])
				if valid == 0 || valid > bits {
					return errMediaHeld
				}
			} else if n != 16 && (n != 18 || binary.LittleEndian.Uint16(d[16:]) != 0) {
				return errMediaHeld
			}
			if channels == 0 || channels > 64 || rate == 0 || rate > 768000 || bits == 0 || bits > 64 || bits%8 != 0 || uint32(block) != uint32(channels)*uint32(bits/8) || uint64(byteRate) != uint64(rate)*uint64(block) || (kind != 1 && kind != 3) || (kind == 3 && bits != 32 && bits != 64) {
				return errMediaHeld
			}
		case "data":
			if block == 0 || gotData || n == 0 || n%int64(block) != 0 {
				return errMediaHeld
			}
			gotData = true
		case "fact":
			if n != 4 {
				return errMediaHeld
			}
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
	if !gotData {
		return errMediaHeld
	}
	return ctx.Err()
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
func inspectADTS(ctx context.Context, f *os.File, size int64) error {
	if size < 8 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
	var config [3]byte
	frames := 0
	for left := size; left > 0; frames++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var h [7]byte
		if _, e := io.ReadFull(r, h[:]); e != nil {
			return errMediaHeld
		}
		if h[0] != 0xff || h[1]&0xf6 != 0xf0 || h[2]>>2&15 >= 13 {
			return errMediaHeld
		}
		channels := (h[2]&1)<<2 | h[3]>>6
		if channels == 0 || channels > 7 {
			return errMediaHeld
		}
		current := [3]byte{h[1] & 8, h[2] & 0xfd, h[3] & 0xc0}
		if frames != 0 && config != current {
			return errMediaHeld
		}
		config = current
		n := int64(h[3]&3)<<11 | int64(h[4])<<3 | int64(h[5]>>5)
		header := int64(7)
		if h[1]&1 == 0 {
			header = 9
		}
		if n <= header || n > left {
			return errMediaHeld
		}
		if _, e := io.CopyN(io.Discard, r, n-7); e != nil {
			return errMediaHeld
		}
		left -= n
	}
	if frames == 0 {
		return errMediaHeld
	}
	return nil
}
