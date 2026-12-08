package podcairn

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
)

// A decoder may accept a valid first image without consuming the entire
// representation. Walk the bounded container to its first actual terminator,
// independently of pixel decoding and without rejecting private APP or
// ancillary metadata just because it is not eligible for public disclosure.
func completeRasterExtent(ctx context.Context, input io.Reader, kind string) error {
	r := bufio.NewReaderSize(input, 32<<10)
	var err error
	switch kind {
	case "jpeg":
		err = completeJPEGExtent(r)
	case "png":
		err = completePNGExtent(r)
	default:
		err = errCover
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errCover
	}
	if _, err = r.ReadByte(); err != io.EOF {
		return errCover
	}
	return ctx.Err()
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

func completeJPEGExtent(r *bufio.Reader) error {
	var word [2]byte
	if _, err := io.ReadFull(r, word[:]); err != nil || word != [2]byte{0xff, 0xd8} {
		return errCover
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
					return errCover
				}
				break
			}
		} else if b, err := r.ReadByte(); err != nil || b != 0xff {
			return errCover
		}
		marker, err := r.ReadByte()
		for err == nil && marker == 0xff {
			marker, err = r.ReadByte()
		}
		if err != nil {
			return errCover
		}
		if scanning && (marker == 0 || marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		scanning = false
		switch marker {
		case 0xd9:
			if !seenScan {
				return errCover
			}
			return nil
		case 0, 0xd8, 0x01:
			return errCover
		case 0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7:
			return errCover
		}
		if _, err := io.ReadFull(r, word[:]); err != nil {
			return errCover
		}
		n := int64(binary.BigEndian.Uint16(word[:]))
		if n < 2 {
			return errCover
		}
		if _, err := io.CopyN(io.Discard, r, n-2); err != nil {
			return errCover
		}
		if marker == 0xda {
			scanning, seenScan = true, true
		}
	}
}
