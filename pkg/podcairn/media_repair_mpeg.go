package podcairn

import (
	"context"
	"encoding/binary"
	"io"
)

// frameWindow reads a file mostly forwards in large steps.
type frameWindow struct {
	src  io.ReaderAt
	size int64
	at   int64
	buf  []byte
	err  error
}

const frameWindowBytes = 256 << 10

// peek returns up to n bytes at pos, fewer at the end of the file.
func (w *frameWindow) peek(pos int64, n int) []byte {
	n = int(min(int64(n), w.size-pos))
	if n <= 0 || w.err != nil {
		return nil
	}
	if pos < w.at || pos+int64(n) > w.at+int64(len(w.buf)) {
		if w.buf == nil {
			w.buf = make([]byte, frameWindowBytes)
		}
		w.buf = w.buf[:min(int64(frameWindowBytes), w.size-pos)]
		w.at = pos
		if _, e := w.src.ReadAt(w.buf, pos); e != nil {
			w.err = errBodyRead
			return nil
		}
	}
	return w.buf[pos-w.at:][:n]
}

type frameKind struct {
	format string
	id     [2]byte
}

// frame returns the length of the frame at pos, or 0.
func (w *frameWindow) frame(pos int64) (int64, frameKind) {
	h := w.peek(pos, 7)
	if len(h) < 7 {
		return 0, frameKind{}
	}
	format, n, id := plausibleFrame(h)
	if n <= 7 || format != "mp1" && format != "mp2" && format != "mp3" && format != "aac" {
		return 0, frameKind{}
	}
	return int64(n), frameKind{format, id}
}

// next skips the padding slot that the inspector accepts behind a frame.
func (w *frameWindow) next(pos int64, kind frameKind) int64 {
	if kind.format == "aac" {
		return pos
	}
	for i := int64(0); i <= maxStrayZeros; i++ {
		b := w.peek(pos+i, 1)
		if len(b) == 0 {
			return pos
		}
		if b[0] != 0 {
			return pos + i
		}
	}
	return pos
}

// chain counts the frames of one kind that follow each other from pos on, up
// to a limit.
func (w *frameWindow) chain(pos int64, limit int) (int, frameKind) {
	n, kind := w.frame(pos)
	count := 0
	for n > 0 && pos+n <= w.size {
		if count++; count == limit {
			break
		}
		pos = w.next(pos+n, kind)
		var k frameKind
		if n, k = w.frame(pos); k != kind {
			break
		}
	}
	return count, kind
}

// minFrameChain is the number of consecutive frames that is not taken for
// other data any more once the kind of the stream is known.
const minFrameChain = 3

// audioStart finds the first frame of a run that is certainly audio.
func (w *frameWindow) audioStart(ctx context.Context, pos int64) (int64, frameKind, error) {
	for steps := 0; pos < w.size; pos++ {
		if steps++; steps%4096 == 0 && ctx.Err() != nil {
			return 0, frameKind{}, ctx.Err()
		}
		if count, kind := w.chain(pos, minPlausibleFrames); count == minPlausibleFrames {
			return pos, kind, nil
		}
		if w.err != nil {
			return 0, frameKind{}, w.err
		}
	}
	return 0, frameKind{}, errMediaFrames
}

// repairFrames keeps every complete frame of an MPEG or ADTS stream and leaves
// out what lies between them: foreign bytes, frames that lost a part, tags in
// the middle and a last frame that is cut off. A longer run of another
// kind of frame is audio that a copy without re-encoding cannot contain, so
// such a file is refused instead of losing it silently.
func repairFrames(ctx context.Context, src io.ReaderAt, start, size int64) (*deliveryRecipe, string, error) {
	w := &frameWindow{src: src, size: size}
	first, kind, e := w.audioStart(ctx, start)
	if e != nil {
		return nil, "", e
	}
	r := &deliveryRecipe{}
	reservoir := mp3Reservoir{known: true}
	gap := func() { reservoir = mp3Reservoir{} }
	if first != start {
		gap()
	}
	linked := true
	for pos, steps := first, 0; pos < size; steps++ {
		if steps%4096 == 0 {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			if len(r.parts) > maxRecipeParts {
				return nil, "", errMediaInspectionLimit
			}
		}
		if !linked {
			count, k := w.chain(pos, minPlausibleFrames)
			if w.err != nil {
				return nil, "", w.err
			}
			if k != kind || count < minFrameChain {
				if count == minPlausibleFrames && k != kind {
					return nil, "", errMediaFrames
				}
				pos++
				continue
			}
			linked = true
			gap()
		}
		n, k := w.frame(pos)
		if w.err != nil {
			return nil, "", w.err
		}
		if n == 0 || k != kind || pos+n > size {
			linked = false
			continue
		}
		end := pos + n
		next := w.next(end, kind)
		if following, k := w.frame(next); next < size && (following == 0 || k != kind) {
			// The chain ends here. The frame is complete unless the audio goes
			// on before its stated end.
			for at := pos + 1; at < end; at++ {
				if count, k := w.chain(at, minFrameChain); k == kind && count == minFrameChain {
					end = at
					break
				}
			}
			if w.err != nil {
				return nil, "", w.err
			}
			if linked = false; end != pos+n {
				pos = end
				continue
			}
			next = end
		}
		if kind.format == "mp3" && !reservoir.known {
			head := w.peek(pos, 38)
			if silent := reservoir.advance(head, n); silent != nil {
				r.literal(silent)
				pos += int64(len(silent))
			}
		}
		r.keep(pos, next)
		pos = next
	}
	if r.kept() < (size-start)/4*3 {
		return nil, "", errMediaFrames
	}
	return r, kind.format, nil
}

// mp3Reservoir follows the bytes that a Layer III frame borrows from the ones
// before it. Behind a gap these are missing or belong to other audio, which
// would be heard as a short noise. Such a frame is kept in its place, silent,
// because later frames may borrow from it in turn.
type mp3Reservoir struct {
	known     bool
	available int
}

// advance takes the first bytes of the frame of length n. For a frame that
// lacks borrowed bytes it returns their silent replacement.
func (v *mp3Reservoir) advance(head []byte, n int64) []byte {
	if len(head) < 6 {
		return nil
	}
	side, limit := 32, 511
	mono := head[3]>>6 == 3
	if head[1]>>3&3 == 3 {
		if mono {
			side = 17
		}
	} else {
		side, limit = 17, 255
		if mono {
			side = 9
		}
	}
	at := 4
	if head[1]&1 == 0 {
		at += 2
	}
	if len(head) < at+side || int64(at+side) > n {
		return nil
	}
	borrowed := int(head[at])
	if limit == 511 {
		borrowed = borrowed<<1 | int(head[at+1]>>7)
	}
	lacking := borrowed > v.available
	v.available += int(n) - at - side
	v.known = v.available >= limit
	if !lacking {
		return nil
	}
	silent := append([]byte(nil), head[:at+side]...)
	clear(silent[at:])
	if at == 6 {
		crc := mpegCRC(0xffff, silent[2:4])
		binary.BigEndian.PutUint16(silent[4:], mpegCRC(crc, silent[at:]))
	}
	return silent
}

// mpegCRC is the checksum of the frame header and side information.
func mpegCRC(crc uint16, b []byte) uint16 {
	for _, v := range b {
		crc ^= uint16(v) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
