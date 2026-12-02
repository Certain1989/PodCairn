package podcairn

import (
	"bufio"
	"context"
	"io"
	"os"
)

// LOAS AudioSyncStream framing carrying LATM AudioMuxElements. The ordinary
// single-program, single-layer AAC form is supported, including repeated
// StreamMuxConfig and reuse of the most recently verified configuration.
// This is structural qualification, not an AAC decoder. Multiplexed streams,
// opaque otherData and unsupported config versions are not inferred as audio.
func inspectLOAS(ctx context.Context, f *os.File, size int64) error {
	if size < 4 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
	var h [3]byte
	var frame [8191]byte
	var config aacConfiguration
	subframes := 0
	for left := size; left > 0; {
		if e := ctx.Err(); e != nil {
			return e
		}
		if left < 3 {
			return errMediaHeld
		}
		if _, e := io.ReadFull(r, h[:]); e != nil {
			return errBodyRead
		}
		n := int(h[1]&31)<<8 | int(h[2])
		if h[0] != 0x56 || h[1]&0xe0 != 0xe0 || n == 0 || int64(n) > left-3 {
			return errMediaHeld
		}
		if _, e := io.ReadFull(r, frame[:n]); e != nil {
			return errBodyRead
		}
		b := aacBits{b: frame[:n]}
		if b.take(1) == 0 {
			// audioMuxVersion 0; allStreamsSameTimeFraming; one program/layer.
			if b.take(1) != 0 || b.take(1) != 1 {
				return errMediaCodec
			}
			count := int(b.take(6)) + 1
			if b.take(4) != 0 || b.take(3) != 0 {
				return errMediaCodec
			}
			c, ok := latmAACConfig(&b)
			if !ok {
				return errMediaCodec
			}
			if config.rate != 0 && config != c {
				return errMediaCodec
			}
			config = c
			subframes = count
			if b.take(3) != 0 {
				return errMediaCodec
			} // frameLengthType=0
			b.take(8) // latmBufferFullness
			if b.take(1) != 0 || b.take(1) != 0 || b.bad {
				return errMediaCodec
			} // otherData / CRC unsupported
		} else if config.rate == 0 {
			return errMediaCodec
		}
		for range subframes {
			length := 0
			for {
				v := int(b.take(8))
				length += v
				if b.bad || length > 8191 {
					return errMediaCodec
				}
				if v != 255 {
					break
				}
			}
			if length == 0 || length > b.left()/8 {
				return errMediaHeld
			}
			b.pos += length * 8
		}
		if b.bad || b.left() > 7 || b.take(b.left()) != 0 || b.bad {
			return errMediaHeld
		}
		left -= int64(n) + 3
	}
	if config.rate == 0 {
		return errMediaHeld
	}
	return ctx.Err()
}

// LATM version 0 embeds an ASC without its own byte-length prefix. Walk
// its bounded known grammar, then use the same AAC configuration validator
// as the ISO BMFF/Matroska paths. Do not consume mux fields as ASC padding.
func latmAACConfig(b *aacBits) (aacConfiguration, bool) {
	start := b.pos
	object := b.take(5)
	b.take(4)
	b.take(4)
	if object == 5 || object == 29 {
		b.take(4)
		object = b.take(5)
	}
	if object != 2 {
		return aacConfiguration{}, false
	}
	b.take(1) // frameLengthFlag
	if b.take(1) != 0 || b.take(1) != 0 || b.bad {
		return aacConfiguration{}, false
	}
	end := b.pos
	asc := make([]byte, (end-start+7)/8)
	for i := start; i < end; i++ {
		asc[(i-start)/8] |= ((b.b[i/8] >> uint(7-i%8)) & 1) << uint(7-(i-start)%8)
	}
	return parseAACConfiguration(asc)
}
