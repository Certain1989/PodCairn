package podcairn

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
)

// TTA1 file framing: https://tta.sourceforge.net/en/tta-format-description/.
// This checks the identification header, complete seek table, encoded frame
// extents and their CRCs, not the decoded residuals. ID3 metadata is retained
// privately unless qualified, and the shared APEv2 inspector handles tail tags.
func hasTTAHeader(f *os.File, size int64) bool {
	var h [10]byte
	if size < 22 || size > maxEpisodeBytes {
		return false
	}
	if _, e := f.ReadAt(h[:], 0); e != nil {
		return false
	}
	if string(h[:4]) == "TTA1" {
		return true
	}
	if string(h[:3]) != "ID3" {
		return false
	}
	n, ok := syncSafe(h[6:])
	if !ok || n > maxTagBytes {
		return false
	}
	start := n + 10
	if h[3] == 4 && h[5]&0x10 != 0 {
		start += 10
	}
	if size-start < 22 {
		return false
	}
	var magic [4]byte
	_, e := f.ReadAt(magic[:], start)
	return e == nil && string(magic[:]) == "TTA1"
}

func inspectTTA(ctx context.Context, f *os.File, size int64, meta *PodcastMeta) error {
	start, end, _, e := inspectMP3Tag(f, size)
	if e != nil || end-start < 31 {
		return errMediaHeld
	}
	if (start != 0 || end != size) && !meta.retentionOnly {
		return errMediaMetadata
	}
	var h [22]byte
	if _, e = f.ReadAt(h[:], start); e != nil {
		return errBodyRead
	}
	channels := binary.LittleEndian.Uint16(h[6:])
	bits := binary.LittleEndian.Uint16(h[8:])
	rate := uint64(binary.LittleEndian.Uint32(h[10:]))
	samples := uint64(binary.LittleEndian.Uint32(h[14:]))
	if string(h[:4]) != "TTA1" || binary.LittleEndian.Uint16(h[4:]) != 1 || channels == 0 || channels > 64 || bits < 8 || bits > 24 || rate < 1 || rate > 768000 || samples == 0 || crc32.ChecksumIEEE(h[:18]) != binary.LittleEndian.Uint32(h[18:]) {
		return errMediaHeld
	}
	frameSamples := rate * 256 / 245
	frames := (samples + frameSamples - 1) / frameSamples
	if frames > 2_000_000 || frames*4+4 > uint64(end-start-22) {
		return errMediaInspectionLimit
	}
	// Eight MiB maximum for the seek table; the payload itself is streamed.
	table := make([]byte, frames*4+4)
	if _, e = f.ReadAt(table, start+22); e != nil {
		return errBodyRead
	}
	if crc32.ChecksumIEEE(table[:len(table)-4]) != binary.LittleEndian.Uint32(table[len(table)-4:]) {
		return errMediaHeld
	}
	pos := start + 22 + int64(len(table))
	buf := make([]byte, 64<<10)
	for i := uint64(0); i < frames; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n := int64(binary.LittleEndian.Uint32(table[i*4:]))
		if n <= 4 || n > end-pos {
			return errMediaHeld
		}
		sum := crc32.NewIEEE()
		rd := io.NewSectionReader(f, pos, n-4)
		if copied, e := io.CopyBuffer(sum, backupContextReader{ctx, rd}, buf); e != nil || copied != n-4 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errBodyRead
		}
		var tail [4]byte
		if _, e = f.ReadAt(tail[:], pos+n-4); e != nil {
			return errBodyRead
		}
		if sum.Sum32() != binary.LittleEndian.Uint32(tail[:]) {
			return errMediaHeld
		}
		pos += n
	}
	if pos == end {
		return ctx.Err()
	}
	if end-pos > maxTagBytes {
		return errMediaInspectionLimit
	}
	tail := make([]byte, end-pos)
	if _, e = f.ReadAt(tail, pos); e != nil {
		return errBodyRead
	}
	p := passthroughMetadata{ctx: ctx, meta: meta}
	return p.apeTag(tail)
}
