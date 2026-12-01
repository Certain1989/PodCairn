package podcairn

import (
	"bufio"
	"context"
	"io"
	"os"
)

// RFC 4867 single-channel AMR storage. The magic, frame type, padding
// and complete frame extents give structural evidence, not a full speech
// decode. Mode changes and valid SID/no-data frames are ordinary input.
func inspectAMR(ctx context.Context, f *os.File, size int64, wide bool) error {
	magic := "#!AMR\n"
	if wide {
		magic = "#!AMR-WB\n"
	}
	if size <= int64(len(magic)) || size > maxEpisodeBytes {
		return errMediaHeld
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
	var header [9]byte
	if _, e := io.ReadFull(r, header[:len(magic)]); e != nil || string(header[:len(magic)]) != magic {
		return errMediaHeld
	}
	// Speech and codec-native SID frame sizes, in bits. Reserved modes cannot
	// be inferred from payload length. WB also defines speech-lost (14).
	narrow := [16]int{95, 103, 118, 134, 148, 159, 204, 244, 39, -1, -1, -1, -1, -1, -1, 0}
	broad := [16]int{132, 177, 253, 285, 317, 365, 397, 461, 477, 40, -1, -1, -1, -1, 0, 0}
	table := narrow
	if wide {
		table = broad
	}
	var payload [60]byte
	speech := false
	for left := size - int64(len(magic)); left > 0; {
		if e := ctx.Err(); e != nil {
			return e
		}
		h, e := r.ReadByte()
		if e != nil || h&0x83 != 0 {
			return errMediaHeld
		}
		bits := table[(h>>3)&15]
		if bits < 0 {
			return errMediaCodec
		}
		n := (bits + 7) / 8
		if int64(n)+1 > left {
			return errMediaHeld
		}
		if n > 0 {
			if _, e = io.ReadFull(r, payload[:n]); e != nil {
				return errMediaHeld
			}
			if pad := n*8 - bits; pad > 0 && payload[n-1]&byte((1<<pad)-1) != 0 {
				return errMediaHeld
			}
			speech = true
		}
		left -= int64(n) + 1
	}
	if !speech {
		return errMediaHeld
	}
	return nil
}
