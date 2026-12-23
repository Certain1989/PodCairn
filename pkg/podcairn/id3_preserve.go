package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	maxID3Chapters   = 4096
	maxID3GraphDepth = 16
	// Chapter artwork is ordinary in chaptered episodes: one picture per
	// chapter plus a small number of episode pictures.
	maxID3Pictures       = maxID3Chapters + 16
	unknownChapterOffset = math.MaxUint32
)

type id3Chapter struct {
	id, normalized, kind string
	times                [2]uint32
	offsets              [2]uint32
	flags                byte
	children             []string
	nested               []byte
}

func id3Element(data []byte) (string, []byte, error) {
	at := bytes.IndexByte(data, 0)
	if at <= 0 || at > 255 {
		return "", nil, errMediaHeld
	}
	return string(data[:at]), data[at+1:], nil
}

func validID3Disc(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) > 2 {
		return false
	}
	var prev uint64
	for _, part := range parts {
		if len(part) > 5 || !decimalIdentifier(part) {
			return false
		}
		n, e := strconv.ParseUint(part, 10, 16)
		if e != nil || n == 0 || n < prev {
			return false
		}
		prev = n
	}
	return true
}
func validReplayGain(name, s string) bool {
	peak := strings.HasSuffix(name, "PEAK")
	v := strings.TrimSpace(s)
	if !peak {
		if !strings.HasSuffix(v, " dB") {
			return false
		}
		v = strings.TrimSuffix(v, " dB")
	}
	if len(v) > 16 || v == "" {
		return false
	}
	for _, r := range v {
		if !(r >= '0' && r <= '9' || r == '.' || r == '+' || r == '-') {
			return false
		}
	}
	x, e := strconv.ParseFloat(v, 64)
	return e == nil && !math.IsNaN(x) && !math.IsInf(x, 0) && ((peak && x >= 0 && x <= 100) || (!peak && x >= -100 && x <= 100))
}

// Chapter times are the publisher's hints and are kept unchanged. A chapter
// that ends after the audio is common when an introduction was cut after the
// chapters were made; it says nothing about the audio itself.
func validateChapterGraph(chapters []id3Chapter, ids map[string]int) error {
	states := make([]byte, len(chapters))
	starts := make([]uint32, len(chapters))
	ends := make([]uint32, len(chapters))
	heights := make([]int, len(chapters))
	tops := 0
	parents := make([]int, len(chapters))
	var visit func(int, int) error
	visit = func(i, depth int) error {
		if depth > maxID3GraphDepth || states[i] == 1 {
			return errMediaHeld
		}
		if states[i] == 2 {
			if depth+heights[i] > maxID3GraphDepth {
				return errMediaHeld
			}
			return nil
		}
		states[i] = 1
		c := chapters[i]
		if c.kind == "CHAP" {
			starts[i], ends[i] = c.times[0], c.times[1]
		} else {
			starts[i] = math.MaxUint32
			var last uint32
			for j, child := range c.children {
				k, ok := ids[child]
				if !ok {
					return errMediaHeld
				}
				if e := visit(k, depth+1); e != nil {
					return e
				}
				if c.flags&1 != 0 && j > 0 && starts[k] < last {
					return errMediaHeld
				}
				last = starts[k]
				heights[i] = max(heights[i], heights[k]+1)
				starts[i] = min(starts[i], starts[k])
				ends[i] = max(ends[i], ends[k])
			}
		}
		states[i] = 2
		return nil
	}
	for i, c := range chapters {
		if c.kind == "CTOC" && c.flags&2 != 0 {
			tops++
			if tops > 1 {
				return errMediaHeld
			}
		}
		for _, child := range c.children {
			k, ok := ids[child]
			if !ok {
				return errMediaHeld
			}
			parents[k]++
			if parents[k] > 1 {
				return errMediaHeld
			}
		}
		if e := visit(i, 0); e != nil {
			return e
		}
	}
	for i, c := range chapters {
		if c.kind == "CTOC" && c.flags&2 != 0 && parents[i] != 0 {
			return errMediaHeld
		}
	}
	return nil
}

// maxStrayZeros is the longest padding slot of any MPEG layer.
const maxStrayZeros = 4

// Some encoders write a zero padding slot that the frame header does not
// announce. Such bytes carry nothing and decoders skip them, so up to one slot
// is accepted between two frames, never at the end. Longer runs may be lost
// audio.
func scanMPEGAudio(ctx context.Context, src *os.File, start, end int64, offsets map[uint32]bool, layer int) (uint64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(src, start, end-start), 64<<10)
	var h [4]byte
	var samples uint64
	var rate int
	var version byte
	for pos := start; pos < end; {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if _, ok := offsets[uint32(pos)]; ok {
			offsets[uint32(pos)] = true
		}
		skipped := false
		for stray := 0; rate != 0 && pos < end && stray < maxStrayZeros; stray++ {
			b, e := r.Peek(1)
			if e != nil {
				return 0, errMediaFrames
			}
			if b[0] != 0 {
				break
			}
			_, _ = r.Discard(1)
			skipped = true
			pos++
			// A chapter may name the frame behind the slot.
			if _, ok := offsets[uint32(pos)]; ok {
				offsets[uint32(pos)] = true
			}
		}
		if end-pos < 4 {
			return 0, errMediaFrames
		}
		if _, e := io.ReadFull(r, h[:]); e != nil {
			return 0, errMediaFrames
		}
		n := mpegFrameLength(h[:], layer)
		if n < 4 {
			return 0, errMediaFrames
		}
		if skipped {
			noteFinding(ctx, findingStrayZeros)
		}
		if int64(n) > end-pos {
			// Publishers cut recordings without regard to frames. Only the
			// acquisition can tell this from a broken-off transfer.
			if samples < minPlausibleFrames*1152 {
				return 0, errMediaFrames
			}
			noteFinding(ctx, findingCutFrame)
			break
		}
		v := (h[1] >> 3) & 3
		sampleRate := [3]int{44100, 48000, 32000}[(h[2]>>2)&3]
		num := uint64(1152)
		if v != 3 {
			if layer == 3 {
				num = 576
			}
			sampleRate /= 2
			if v == 0 {
				sampleRate /= 2
			}
		}
		if layer == 1 {
			num = 384
		}
		if rate != 0 && (rate != sampleRate || v != version) {
			return 0, errMediaFrames
		}
		rate, version = sampleRate, v
		samples += num
		if _, e := io.CopyN(io.Discard, r, int64(n-4)); e != nil {
			return 0, errMediaFrames
		}
		pos += int64(n)
	}
	if _, ok := offsets[uint32(end)]; ok {
		offsets[uint32(end)] = true
	}
	if rate == 0 {
		return 0, errMediaFrames
	}
	return (samples*1000 + uint64(rate) - 1) / uint64(rate), nil
}
