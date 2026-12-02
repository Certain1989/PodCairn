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
	var payload [60]byte
	speech := false
	for left := size - int64(len(magic)); left > 0; {
		if e := ctx.Err(); e != nil {
			return e
		}
		h, e := r.ReadByte()
		if e != nil {
			return errMediaHeld
		}
		bits, ok := amrFrameBits(h, wide)
		if !ok {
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

// Return the payload bit extent of one octet-aligned frame, shared by raw
// storage and ISO-BMFF AMR samples.
func amrFrameBits(h byte, wide bool) (int, bool) {
	if h&0x83 != 0 {
		return 0, false
	}
	// Speech and codec-native SID frame sizes, in bits. Reserved modes cannot
	// be inferred from payload length. WB also defines speech-lost (14).
	narrow := [16]int{95, 103, 118, 134, 148, 159, 204, 244, 39, -1, -1, -1, -1, -1, -1, 0}
	broad := [16]int{132, 177, 253, 285, 317, 365, 397, 461, 477, 40, -1, -1, -1, -1, 0, 0}
	table := narrow
	if wide {
		table = broad
	}

	bits := table[(h>>3)&15]
	return bits, bits >= 0
}

func inspectAMRSample(b []byte, wide bool, frames int, modeSet uint16) bool {
	for range frames {
		if len(b) == 0 {
			return false
		}
		h := b[0]
		bits, ok := amrFrameBits(h, wide)
		if !ok {
			return false
		}
		mode := (h >> 3) & 15
		if (wide && mode < 9 || !wide && mode < 8) && modeSet&(1<<mode) == 0 {
			return false
		}
		n := (bits + 7) / 8
		if len(b) < 1+n {
			return false
		}
		if pad := n*8 - bits; pad > 0 && b[n]&byte((1<<pad)-1) != 0 {
			return false
		}
		b = b[1+n:]
	}
	return len(b) == 0
}

// Both ordinary and fragmented ISO-BMFF sample maps use the same bounded
// AMR frame validation. The caller also proves the sample is within an mdat.
func (t mp4Track) inspectAMRAt(f *os.File, offset int64, size uint32) error {
	var sample [50 * 61]byte // max frames per sample times max octet-aligned frame size
	if size == 0 || size > uint32(len(sample)) || size > t.frameBytes {
		return errMediaCodec
	}
	if _, e := f.ReadAt(sample[:size], offset); e != nil {
		return errBodyRead
	}
	if !inspectAMRSample(sample[:size], t.codec == "amr-wb", t.amrFrames, t.amrModes) {
		return errMediaCodec
	}
	return nil
}
