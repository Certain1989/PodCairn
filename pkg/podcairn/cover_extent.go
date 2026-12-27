package podcairn

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// A decoder may accept a valid first image without consuming the entire
// representation. Walk the bounded container to its first actual terminator,
// independently of pixel decoding and without rejecting private APP or
// ancillary metadata just because it is not eligible for public disclosure.
//
// It also counts the blocks that decoding visits: a JPEG can pass over its
// pixels any number of times, so its dimensions alone don't bound the work.
func completeRasterExtent(ctx context.Context, input io.Reader, kind string) (blocks int64, err error) {
	r := bufio.NewReaderSize(input, 32<<10)
	switch kind {
	case "jpeg":
		blocks, err = completeJPEGExtent(r)
	case "png":
		err = completePNGExtent(r)
	default:
		err = errCover
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, errCover
	}
	if _, err = r.ReadByte(); err != io.EOF {
		return 0, errCover
	}
	return blocks, ctx.Err()
}

// maxRasterBlocks is what the largest picture that is decoded here takes with
// four colours and the six passes for each that progressive JPEG commonly has.
// A picture that takes more is archived without a derivative.
const maxRasterBlocks = 25_000_000

var errCoverWork = fmt.Errorf("picture takes too much work to decode: %w", errCover)

// jpegFrame is what the header of a JPEG says about the size of its passes.
type jpegFrame struct {
	blocks map[byte]int64 // For each component
}

func (f *jpegFrame) read(b []byte) {
	if len(b) < 6 || len(b) < 6+3*int(b[5]) {
		return
	}
	part := b[6 : 6+3*int(b[5])]
	h, v := int64(1), int64(1)
	for i := 0; i < len(part); i += 3 {
		h, v = max(h, int64(part[i+1]>>4)), max(v, int64(part[i+1]&15))
	}
	height := (int64(binary.BigEndian.Uint16(b[1:])) + 8*v - 1) / (8 * v)
	width := (int64(binary.BigEndian.Uint16(b[3:])) + 8*h - 1) / (8 * h)
	f.blocks = map[byte]int64{}
	for i := 0; i < len(part); i += 3 {
		f.blocks[part[i]] = width * height * int64(part[i+1]>>4) * int64(part[i+1]&15)
	}
}

// pass is how many blocks one scan visits.
func (f *jpegFrame) pass(b []byte) (n int64) {
	if len(b) == 0 || len(b) < 1+2*int(b[0]) {
		return 0
	}
	for i := range int(b[0]) {
		n += f.blocks[b[1+2*i]]
	}
	return n
}

func completePNGExtent(r *bufio.Reader) error {
	var head [8]byte
	if _, err := io.ReadFull(r, head[:]); err != nil || string(head[:]) != "\x89PNG\r\n\x1a\n" {
		return errCover
	}
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return errCover
		}
		n := int64(binary.BigEndian.Uint32(head[:4]))
		end := string(head[4:]) == "IEND"
		if n > 0x7fffffff || end && n != 0 {
			return errCover
		}
		// The independent full PNG decoder checks chunk ordering and CRCs.
		// Here each payload and its CRC must actually be present.
		if _, err := io.CopyN(io.Discard, r, n+4); err != nil {
			return errCover
		}
		if end {
			return nil
		}
	}
}

func completeJPEGExtent(r *bufio.Reader) (blocks int64, _ error) {
	var frame jpegFrame
	var word [2]byte
	if _, err := io.ReadFull(r, word[:]); err != nil || word != [2]byte{0xff, 0xd8} {
		return 0, errCover
	}
	scanning, seenScan := false, false
	for {
		if scanning {
			// Search entropy data in bounded buffered spans, not an allocated
			// copy of the complete image. Stuffed bytes and restart markers
			// remain within the scan; an actual marker ends it.
			for {
				_, err := r.ReadSlice(0xff)
				if errors.Is(err, bufio.ErrBufferFull) {
					continue
				}
				if err != nil {
					return 0, errCover
				}
				break
			}
		} else if b, err := r.ReadByte(); err != nil || b != 0xff {
			return 0, errCover
		}
		marker, err := r.ReadByte()
		for err == nil && marker == 0xff {
			marker, err = r.ReadByte()
		}
		if err != nil {
			return 0, errCover
		}
		if scanning && (marker == 0 || marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		scanning = false
		switch marker {
		case 0xd9:
			if !seenScan {
				return 0, errCover
			}
			return blocks, nil
		case 0, 0xd8, 0x01:
			return 0, errCover
		case 0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7:
			return 0, errCover
		}
		if _, err := io.ReadFull(r, word[:]); err != nil {
			return 0, errCover
		}
		n := int64(binary.BigEndian.Uint16(word[:]))
		if n < 2 {
			return 0, errCover
		}
		if marker == 0xda || marker >= 0xc0 && marker <= 0xc2 {
			header := make([]byte, n-2)
			if _, err := io.ReadFull(r, header); err != nil {
				return 0, errCover
			}
			if marker != 0xda {
				frame.read(header)
			} else if work := frame.pass(header); blocks <= maxRasterBlocks {
				blocks += work
			}
		} else if _, err := io.CopyN(io.Discard, r, n-2); err != nil {
			return 0, errCover
		}
		if marker == 0xda {
			scanning, seenScan = true, true
		}
	}
}
