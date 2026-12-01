package podcairn

import (
	"context"
	"encoding/binary"
	"os"
)

// Sony Wave64 uses 128-bit chunk identifiers, 64-bit sizes including the
// header, and eight-byte alignment. The WAVEFORMAT payload is the same as
// RIFF/WAVE. Inspect the complete container, preserving its original bytes.
const wave64RIFF = "riff\x2e\x91\xcf\x11\xa5\xd6\x28\xdb\x04\xc1\x00\x00"
const wave64Suffix = "\xf3\xac\xd3\x11\x8c\xd1\x00\xc0\x4f\x8e\xdb\x8a"

func inspectWave64(ctx context.Context, f *os.File, size int64, m *PodcastMeta) error {
	if size < 104 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	var head [40]byte
	if _, e := f.ReadAt(head[:], 0); e != nil {
		return errBodyRead
	}
	if string(head[:16]) != wave64RIFF || binary.LittleEndian.Uint64(head[16:24]) != uint64(size) || string(head[24:]) != "wave"+wave64Suffix {
		return errMediaHeld
	}
	var w wavFormat
	var gotData, gotFact bool
	var fact, capacity uint64
	p := passthroughMetadata{ctx: ctx, meta: m}
	for pos, count := int64(40), 0; pos < size; count++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if count >= maxID3Frames || size-pos < 24 {
			return errMediaHeld
		}
		var h [24]byte
		if _, e := f.ReadAt(h[:], pos); e != nil {
			return errBodyRead
		}
		length := binary.LittleEndian.Uint64(h[16:])
		if length < 24 || length > uint64(size-pos) {
			return errMediaHeld
		}
		n := int64(length) - 24
		pad := (8 - int64(length)%8) % 8
		pos += 24
		if n+pad > size-pos {
			return errMediaHeld
		}
		switch string(h[:16]) {
		case "fmt " + wave64Suffix:
			if w.block != 0 || gotData || n < 16 || n > 1024 {
				return errMediaHeld
			}
			d := make([]byte, n)
			if _, e := f.ReadAt(d, pos); e != nil {
				return errBodyRead
			}
			// Some publishers include zero alignment bytes in the chunk
			// length itself. Derive the actual WAVEFORMATEX extent from cbSize,
			// never blindly strip audio or arbitrary metadata.
			actual := 16
			if len(d) >= 18 {
				actual = 18 + int(binary.LittleEndian.Uint16(d[16:18]))
			}
			if actual > len(d) || len(d)-actual > 7 || (!m.retentionOnly && !allZero(d[actual:])) {
				return errMediaHeld
			}
			var e error
			w, e = parseWAVFormat(d[:actual])
			if e != nil {
				return e
			}
		case "data" + wave64Suffix:
			if w.block == 0 || gotData {
				return errMediaHeld
			}
			if e := w.checkBlocks(ctx, f, pos, n); e != nil {
				return e
			}
			capacity = uint64(n) / w.block * w.samples
			gotData = true
		case "fact" + wave64Suffix:
			if gotFact || n != 8 {
				return errMediaHeld
			}
			var b [8]byte
			if _, e := f.ReadAt(b[:], pos); e != nil {
				return errBodyRead
			}
			fact = binary.LittleEndian.Uint64(b[:])
			gotFact = true
		default:
			// Preserve bounded unfamiliar metadata privately, not as evidence
			// of safe consumer exposure. No metadata is discarded.
			if n > maxTagBytes || !m.retentionOnly {
				return errMediaMetadata
			}
			if e := p.budget(int(n)); e != nil {
				return e
			}
		}
		if pad != 0 && !m.retentionOnly {
			var b [7]byte
			if _, e := f.ReadAt(b[:pad], pos+n); e != nil || !allZero(b[:pad]) {
				return errMediaHeld
			}
		}
		pos += n + pad
	}
	if !gotData || gotFact && (fact == 0 || fact > capacity || capacity-fact >= w.samples) {
		return errMediaHeld
	}
	return ctx.Err()
}
