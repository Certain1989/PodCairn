package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"strings"
)

// WavPack blocks carry lengths, sample indices and a sequence of typed
// word-aligned metadata records. Check every block and the complete sample
// group envelope. The compressed sample payload is not decoded here.
func inspectWavPack(ctx context.Context, f *os.File, size int64, m *PodcastMeta) error {
	if size < 32 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	p := passthroughMetadata{ctx: ctx, meta: m}
	var pos int64
	var total, expected, groupSamples uint64
	var grouped bool
	var blocks int
	var rateFlags uint32
	for pos < size {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var h [32]byte
		if size-pos < 32 {
			return errMediaHeld
		}
		if _, e := f.ReadAt(h[:], pos); e != nil {
			return errBodyRead
		}
		if string(h[:4]) != "wvpk" {
			break
		}
		if blocks >= 2_000_000 {
			return errMediaHeld
		}
		blocks++
		u := func(i int) uint32 { return binary.LittleEndian.Uint32(h[i:]) }
		n := int64(u(4)) + 8
		version := binary.LittleEndian.Uint16(h[8:])
		if n < 32 || n > size-pos || n > 16<<20 || n%2 != 0 || version < 0x402 || version > 0x410 || h[10] != 0 || h[11] != 0 {
			return errMediaHeld
		}
		count, index, samples, flags := uint64(u(12)), uint64(u(16)), uint64(u(20)), u(24)
		if samples == 0 || samples > 1<<20 || flags&0x80000000 != 0 || flags&8 != 0 {
			return errMediaHeld
		} // hybrid is not a self-contained lossless stream
		initial, final := flags&0x800 != 0, flags&0x1000 != 0
		if blocks == 1 {
			expected = count
			rateFlags = flags & 0x07800000
		}
		if count != 0 && count != 0xffffffff && expected != 0xffffffff && count != expected || flags&0x07800000 != rateFlags {
			return errMediaHeld
		}
		if initial == grouped || index != total {
			return errMediaHeld
		}
		if initial {
			grouped = true
			groupSamples = samples
		} else if samples != groupSamples {
			return errMediaHeld
		}
		var stream bool
		for at := pos + 32; at < pos+n; {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var r [4]byte
			if pos+n-at < 2 {
				return errMediaHeld
			}
			if _, e := f.ReadAt(r[:2], at); e != nil {
				return errBodyRead
			}
			at += 2
			typ := r[0]
			words := int64(r[1])
			if typ&128 != 0 {
				if pos+n-at < 2 {
					return errMediaHeld
				}
				if _, e := f.ReadAt(r[2:], at); e != nil {
					return errBodyRead
				}
				at += 2
				words += int64(binary.LittleEndian.Uint16(r[2:])) << 8
			}
			width := words * 2
			length := width
			if typ&64 != 0 {
				length--
			}
			if length < 0 || width > pos+n-at {
				return errMediaHeld
			}
			kind := typ & 63
			switch kind {
			case 0x0a:
				if stream || length == 0 {
					return errMediaHeld
				}
				stream = true
			case 0x02, 0x03, 0x04, 0x05, 0x09, 0x0c, 0x0d, 0x0e:
				// Codec parameters and auxiliary codec bitstreams.
				if length == 0 || kind != 0x0c && length > 1024 {
					return errMediaHeld
				}
			case 0x27: // explicit sample rate
				if length != 3 {
					return errMediaHeld
				}
			case 0x26: // MD5 of decoded samples
				if length != 16 {
					return errMediaHeld
				}
			default:
				// Unknown bounded metadata, including wrappers, is not public-safe.
				if !m.retentionOnly || length > maxTagBytes {
					return errMediaHeld
				}
				if e := p.budget(int(length)); e != nil {
					return e
				}
			}
			if typ&64 != 0 {
				var pad [1]byte
				if _, e := f.ReadAt(pad[:], at+length); e != nil {
					return errBodyRead
				}
				if pad[0] != 0 {
					return errMediaHeld
				}
			}
			at += width
		}
		if !stream {
			return errMediaHeld
		}
		if final {
			grouped = false
			total += groupSamples
			if expected != 0xffffffff && total > expected {
				return errMediaHeld
			}
		}
		pos += n
	}
	if grouped || blocks == 0 || total == 0 || expected != 0xffffffff && total != expected {
		return errMediaHeld
	}
	if pos == size {
		return nil
	}
	if size-pos > maxTagBytes {
		return errMediaHeld
	}
	b := make([]byte, size-pos)
	if _, e := f.ReadAt(b, pos); e != nil {
		return errBodyRead
	}
	return p.apeTag(b)
}

// Inspect APEv2 text and ordinary cover artwork, including its optional
// header. Never accept arbitrary external references or trailing containers.
func (p *passthroughMetadata) apeTag(b []byte) error {
	if len(b) < 32 {
		return errMediaHeld
	}
	if e := p.budget(len(b)); e != nil {
		return e
	}
	footer := b[len(b)-32:]
	if string(footer[:8]) != "APETAGEX" || binary.LittleEndian.Uint32(footer[8:]) != 2000 || !mp4Zero(footer[24:]) {
		return errMediaHeld
	}
	n, count, flags := uint64(binary.LittleEndian.Uint32(footer[12:])), binary.LittleEndian.Uint32(footer[16:]), binary.LittleEndian.Uint32(footer[20:])
	if n < 32 || n > uint64(len(b)) || count > maxID3Frames || flags&^uint32(0x80000001) != 0 {
		return errMediaHeld
	}
	if flags&0x80000000 != 0 {
		if uint64(len(b)) != n+32 || !bytes.Equal(b[:20], footer[:20]) || binary.LittleEndian.Uint32(b[20:]) != flags|0x20000000 || !mp4Zero(b[24:32]) {
			return errMediaHeld
		}
		b = b[32:]
	} else if uint64(len(b)) != n {
		return errMediaHeld
	}
	b = b[:len(b)-32]
	seen := map[string]bool{}
	for range count {
		if len(b) < 10 {
			return errMediaHeld
		}
		length, typ := uint64(binary.LittleEndian.Uint32(b)), binary.LittleEndian.Uint32(b[4:])
		b = b[8:]
		i := bytes.IndexByte(b, 0)
		if i < 2 || i > 255 || length > uint64(len(b)-i-1) || typ&^uint32(7) != 0 {
			return errMediaHeld
		}
		key := string(b[:i])
		for _, v := range b[:i] {
			if v < 32 || v > 126 {
				return errMediaHeld
			}
		}
		upper := strings.ToUpper(key)
		if seen[upper] || !p.text(key) {
			return errMediaHeld
		}
		seen[upper] = true
		b = b[i+1:]
		value := b[:length]
		b = b[length:]
		switch typ & 6 {
		case 0:
			for _, s := range bytes.Split(value, []byte{0}) {
				if !p.notes(string(s)) {
					return errMediaHeld
				}
			}
		case 2:
			if !strings.HasPrefix(upper, "COVER ART (") {
				if !p.meta.retentionOnly {
					return errMediaHeld
				}
				continue
			}
			sep := bytes.IndexByte(value, 0)
			if sep < 1 || !p.text(string(value[:sep])) {
				return errMediaHeld
			}
			img := value[sep+1:]
			mime := "image/jpeg"
			if bytes.HasPrefix(img, []byte("\x89PNG\r\n\x1a\n")) {
				mime = "image/png"
			}
			if e := p.picture(mime, img, 0, 0); e != nil {
				return e
			}
		default:
			if !p.meta.retentionOnly {
				return errMediaHeld
			}
		}
	}
	if len(b) != 0 {
		return errMediaHeld
	}
	return p.ctx.Err()
}
