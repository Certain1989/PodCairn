package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
)

// Sun/NeXT AU consists of a fixed big-endian header, optional annotation,
// and an interleaved sample stream. Only fixed-width audio encodings are
// qualified here; an unknown encoding is not evidence of valid audio.
func inspectAU(ctx context.Context, f io.ReaderAt, size int64, m *PodcastMeta) error {
	var h [24]byte
	if size <= 24 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	if _, e := f.ReadAt(h[:], 0); e != nil {
		return errBodyRead
	}
	if string(h[:4]) != ".snd" {
		return errMediaHeld
	}
	u := func(i int) uint64 { return uint64(binary.BigEndian.Uint32(h[i:])) }
	offset, n, enc, rate, channels := u(4), u(8), u(12), u(16), u(20)
	if offset < 24 || offset >= uint64(size) || offset-24 > maxTagBytes || rate == 0 || rate > 768000 || channels == 0 || channels > 64 {
		return errMediaHeld
	}
	if n == 0xffffffff {
		n = uint64(size) - offset
	}
	if n == 0 || n != uint64(size)-offset {
		return errMediaHeld
	}
	var width uint64
	switch enc {
	case 1, 2, 27:
		width = 1
	case 3:
		width = 2
	case 4:
		width = 3
	case 5, 6:
		width = 4
	case 7:
		width = 8
	default:
		return errMediaHeld
	}
	if n%(channels*width) != 0 {
		return errMediaHeld
	}
	if offset > 24 {
		b := make([]byte, offset-24)
		if _, e := f.ReadAt(b, 24); e != nil {
			return errBodyRead
		}
		p := passthroughMetadata{ctx: ctx, meta: m}
		if !p.notes(string(bytes.TrimRight(b, "\x00"))) && !m.retentionOnly {
			return errMediaHeld
		}
	}
	return ctx.Err()
}
