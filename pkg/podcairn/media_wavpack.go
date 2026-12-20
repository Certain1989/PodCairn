/*
WavPack 5.8.1 block structure, hybrid profile and checksum reference (BSD-3-Clause):
https://github.com/dbry/WavPack/tree/5.8.1
Consulted include/wavpack.h, src/entropy_utils.c, src/open_utils.c and
src/pack_utils.c. The reference rules inform this bounded Go inspector.
The following upstream notice applies to reference-derived portions;
PodCairn's original code remains MIT-licensed.

                  Copyright (c) 1998 - 2025 David Bryant
                          All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

    * Redistributions of source code must retain the above copyright notice,
      this list of conditions and the following disclaimer.
    * Redistributions in binary form must reproduce the above copyright notice,
      this list of conditions and the following disclaimer in the
      documentation and/or other materials provided with the distribution.
    * Neither the name of the copyright holder nor the names of its
      contributors may be used to endorse or promote products derived from
      this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
ARE DISCLAIMED. IN NO EVENT SHALL THE REGENTS OR CONTRIBUTORS BE LIABLE FOR
ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR
SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER
CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY,
OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
*/

package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"strings"
)

// WavPack blocks carry lengths, sample indices and a sequence of typed
// word-aligned metadata records. Check every block and the complete sample
// group envelope. The compressed sample payload is not decoded here.
func inspectWavPack(ctx context.Context, f *os.File, size int64, m *PodcastMeta) error {
	return inspectWavPackStream(ctx, f, size, m, false, nil)
}

// A structural envelope pairs the declared hybrid base and correction block
// sequences without pretending to decode or verify their joint PCM payload.
// The two streams have different lengths and decoded-block CRCs; all the
// remaining header fields must match, in order, for every block.
func wavPackEnvelope(ctx context.Context, f io.ReaderAt, size int64, correction bool) (string, error) {
	var h [32]byte
	if size < 32 {
		return "", errMediaHeld
	}
	if _, e := f.ReadAt(h[:], 0); e != nil {
		return "", errBodyRead
	}
	if string(h[:4]) != "wvpk" {
		return "", errMediaHeld
	}
	if binary.LittleEndian.Uint32(h[24:])&8 == 0 {
		if correction {
			return "", errMediaHeld
		}
		return "", nil // independently qualified ordinary lossless base
	}
	digest := sha256.New()
	meta := PodcastMeta{retentionOnly: true}
	if e := inspectWavPackStream(ctx, f, size, &meta, correction, digest); e != nil {
		return "", e
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func inspectWavPackStream(ctx context.Context, f io.ReaderAt, size int64, m *PodcastMeta, correction bool, envelope io.Writer) error {
	p := passthroughMetadata{ctx: ctx, meta: m}
	return inspectWavPackFramedStream(&p, f, size, correction, envelope)
}

// Keep a single disclosure budget across native blocks or independently
// delimited blocks in a containing format.
func inspectWavPackFramedStream(p *passthroughMetadata, f io.ReaderAt, size int64, correction bool, envelope io.Writer) error {
	ctx, m := p.ctx, p.meta
	if size < 32 || size > maxEpisodeBytes {
		return errMediaHeld
	}
	var pos int64
	var total, expected, groupSamples uint64
	var grouped bool
	var blocks int
	var rateFlags uint32
	var hybrid bool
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
		if samples == 0 || samples > 1<<20 || flags&0x80000000 != 0 || correction && flags&8 == 0 {
			return errMediaHeld
		}
		initial, final := flags&0x800 != 0, flags&0x1000 != 0
		if blocks == 1 {
			expected = count
			hybrid = flags&8 != 0
			rateFlags = flags & 0x07800000
		}
		if count != 0 && count != 0xffffffff && expected != 0xffffffff && count != expected || flags&0x07800000 != rateFlags || (flags&8 != 0) != hybrid {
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
		if envelope != nil {
			if _, e := envelope.Write(h[8:28]); e != nil {
				return e
			}
		}
		var stream, profile, checksum bool
		for at := pos + 32; at < pos+n; {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			recordStart := at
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
				if correction || stream || length == 0 {
					return errMediaHeld
				}
				stream = true
			case 0x06: // hybrid profile: accumulator and optional delta per coded channel
				channels := int64(2)
				if flags&0x40000004 != 0 {
					channels = 1
				}
				minimum := 2 * channels
				if flags&0x200 != 0 {
					minimum += 2 * channels
				}
				if correction || !hybrid || profile || length != minimum && length != minimum+2*channels {
					return errMediaCodec
				}
				profile = true
			case 0x0b: // correction stream is not the self-contained audio enclosure
				if !correction || stream || length == 0 {
					return errMediaCodec
				}
				stream = true
			case 0x07: // hybrid shaping parameters are private on the correction path
				if !correction || length == 0 || length > 1024 {
					if !m.retentionOnly || length > maxTagBytes {
						return errMediaHeld
					}
					if e := p.budget(int(length)); e != nil {
						return e
					}
				}
			case 0x25: // numeric encoder configuration
				if length < 3 || length > 5 {
					return errMediaCodec
				}
			case 0x2a: // version-five marker or basic format configuration
				if length != 0 && length != 2 {
					if !m.retentionOnly {
						return errMediaMetadata
					}
					if e := p.budget(int(length)); e != nil {
						return e
					}
				}
			case 0x21: // optional RIFF header; qualify only standard structural fields
				if length > maxTagBytes {
					return errMediaInspectionLimit
				}
				if e := p.budget(int(length)); e != nil {
					return e
				}
				if !m.retentionOnly {
					wrapper := make([]byte, length)
					if _, e := f.ReadAt(wrapper, at); e != nil {
						return errBodyRead
					}
					if !wavPackRIFFHeader(wrapper) {
						return errMediaMetadata
					}
				}
			case 0x2f: // checksum covers the entire preceding encoded block
				if checksum || typ != 0x2f || length != 2 && length != 4 || at+width != pos+n {
					return errMediaHeld
				}
				if e := verifyWavPackChecksum(ctx, f, pos, recordStart, at, length); e != nil {
					return e
				}
				checksum = true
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
		if !stream || !correction && profile != hybrid || (flags&0x10000000 != 0 && !checksum) {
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
				if !p.meta.retentionOnly && !p.ownerOpaque(value) {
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
			// An external locator is a link: it follows the link checks of
			// publisher notes under the owner rule.
			if !p.meta.retentionOnly && !(p.ownerRule() && p.notes(string(value))) {
				return errMediaHeld
			}
		}
	}
	if len(b) != 0 {
		return errMediaHeld
	}
	return p.ctx.Err()
}

// A WavPack wrapper can carry publisher metadata. A plain RIFF header with
// only numerical format fields and zero padding is safe to keep public; any
// other bounded wrapper is preserved in the protected original instead.
func wavPackRIFFHeader(b []byte) bool {
	if len(b) < 20 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return false
	}
	riffSize := uint64(binary.LittleEndian.Uint32(b[4:])) + 8
	headerSize := uint64(len(b))
	b = b[12:]
	var format wavFormat
	for len(b) >= 8 {
		kind := string(b[:4])
		n := uint64(binary.LittleEndian.Uint32(b[4:]))
		b = b[8:]
		if kind == "data" {
			return len(b) == 0 && format.block > 0 && n > 0 && n%format.block == 0 && riffSize == headerSize+n+(n&1)
		}
		if n+(n&1) > uint64(len(b)) {
			return false
		}
		switch kind {
		case "fmt ":
			if format.block != 0 {
				return false
			}
			var e error
			format, e = parseWAVFormat(b[:n])
			if e != nil || format.kind == 0x55 {
				return false
			}
		case "JUNK", "junk", "PAD ":
			if !mp4Zero(b[:n]) {
				return false
			}
		default:
			return false
		}
		if n&1 != 0 && b[n] != 0 {
			return false
		}
		b = b[n+(n&1):]
	}
	return false
}

// WavPack's optional encoded-block checksum folds little-endian 16-bit words
// modulo 2^32, with a folded 16-bit representation for short checksums.
// This validates encoded bytes, not a decoded PCM checksum.
func verifyWavPackChecksum(ctx context.Context, f io.ReaderAt, start, end, at, length int64) error {
	if end < start || (end-start)&1 != 0 {
		return errMediaHeld
	}
	sum := ^uint32(0)
	var buf [64 << 10]byte
	for pos := start; pos < end; {
		if e := ctx.Err(); e != nil {
			return e
		}
		n := min(int64(len(buf)), end-pos)
		if _, e := f.ReadAt(buf[:n], pos); e != nil {
			return errBodyRead
		}
		for i := int64(0); i < n; i += 2 {
			sum = sum*3 + uint32(binary.LittleEndian.Uint16(buf[i:i+2]))
		}
		pos += n
	}
	var got [4]byte
	if _, e := f.ReadAt(got[:length], at); e != nil {
		return errBodyRead
	}
	if length == 2 {
		if uint16(sum^(sum>>16)) != binary.LittleEndian.Uint16(got[:]) {
			return errMediaHeld
		}
	} else if sum != binary.LittleEndian.Uint32(got[:]) {
		return errMediaHeld
	}
	return nil
}
