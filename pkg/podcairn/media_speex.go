/*
Speex 1.2.1 framing and in-band signalling reference (BSD-3-Clause):
https://github.com/xiph/speex/tree/Speex-1.2.1/libspeex
Consulted modes.c, modes_wb.c, nb_celp.c, speex_callbacks.c and bits.c.
The frame-size tables and signalling rules inform this bounded Go inspector.
The following upstream notice applies to reference-derived portions;
PodCairn's original code remains MIT-licensed.

Copyright 2002-2008 	Xiph.org Foundation
Copyright 2002-2008 	Jean-Marc Valin
Copyright 2005-2007	Analog Devices Inc.
Copyright 2005-2008	Commonwealth Scientific and Industrial Research
                        Organisation (CSIRO)
Copyright 1993, 2002, 2006 David Rowe
Copyright 2003 		EpicGames
Copyright 1992-1994	Jutta Degener, Carsten Bormann

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions
are met:

- Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.

- Redistributions in binary form must reproduce the above copyright
notice, this list of conditions and the following disclaimer in the
documentation and/or other materials provided with the distribution.

- Neither the name of the Xiph.org Foundation nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
``AS IS'' AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED.  IN NO EVENT SHALL THE FOUNDATION OR
CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL,
EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO,
PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR
PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF
LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING
NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE OF THIS
SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
*/

package podcairn

import (
	"bytes"
	"encoding/binary"
)

// Speex's Ogg mapping carries a fixed identification header, Vorbis-style
// comments and packets of one or more 20 ms frames. Inspect the framing,
// including the optional high-band layers, without decoding the speech.
type speexStream struct {
	rate, layers, frames int
	extra                int
}

func parseSpeexHead(p *passthroughMetadata, b []byte) (*speexStream, error) {
	if len(b) < 80 || !bytes.Equal(b[:8], []byte("Speex   ")) {
		return nil, errMediaHeld
	}
	field := func(i int) int { return int(int32(binary.LittleEndian.Uint32(b[28+4*i:]))) }
	version, headerBytes := field(0), field(1)
	rateHz, mode := field(2), field(3)
	if version != 1 || headerBytes != len(b) {
		return nil, errMediaCodec
	}
	// Validate mode before using it as a shift count.
	if mode < 0 || mode > 2 || rateHz != 8000<<mode {
		return nil, errMediaCodec
	}
	bitstreamVersion, channels := field(4), field(5)
	if bitstreamVersion != 4 || channels < 1 || channels > 2 {
		return nil, errMediaCodec
	}
	frameSamples, vbr := field(7), field(8)
	framesPerPacket, extraHeaders := field(9), field(10)
	if frameSamples != rateHz/50 || vbr < 0 || vbr > 1 || framesPerPacket < 1 || framesPerPacket > 100 {
		return nil, errMediaCodec
	}
	if extraHeaders < 0 || extraHeaders > 32 || field(11) != 0 || field(12) != 0 {
		return nil, errMediaCodec
	}
	if e := p.budget(len(b)); e != nil {
		return nil, e
	}
	if !p.meta.retentionOnly && (!p.text(string(bytes.TrimRight(b[8:28], "\x00"))) || len(b) != 80 || extraHeaders != 0) {
		return nil, errMediaMetadata
	}
	return &speexStream{rate: rateHz, layers: mode, frames: framesPerPacket, extra: extraHeaders}, nil
}

func (s *speexStream) packet(p *passthroughMetadata, b []byte) (uint64, error) {
	// Bit counts include the 5-bit narrowband or 4-bit enhancement header.
	nb := [9]int{5, 43, 119, 160, 220, 300, 364, 492, 79}
	wb := [5]int{4, 36, 112, 192, 352}
	pos, frames, layers, controls := 0, 0, 0, 0
	n := len(b) * 8
	read := func(k int) (int, bool) {
		if k < 0 || k > n-pos {
			return 0, false
		}
		v := 0
		for i := 0; i < k; i++ {
			v = v<<1 | int((b[pos/8]>>uint(7-pos%8))&1)
			pos++
		}
		return v, true
	}
	skip := func(k int) bool {
		if k < 0 || k > n-pos {
			return false
		}
		pos += k
		return true
	}
	for n-pos >= 5 {
		flag, _ := read(1)
		if flag == 1 {
			m, ok := read(3)
			if !ok || m >= len(wb) || frames == 0 || layers >= s.layers || !skip(wb[m]-4) {
				return 0, errMediaHeld
			}
			layers++
			continue
		}
		m, _ := read(4)
		if m == 15 { // terminating/padding bits, not an audio frame
			pos -= 5
			break
		}
		if m == 14 || m == 13 {
			controls++
			if controls > 1000 {
				return 0, errMediaInspectionLimit
			}
			id, ok := read(4)
			if !ok {
				return 0, errMediaHeld
			}
			k := 0
			if m == 13 {
				k = 5 + 8*id
			} else {
				k = [16]int{1, 1, 4, 4, 4, 4, 4, 4, 8, 8, 16, 16, 32, 32, 64, 64}[id]
			}
			if !skip(k) {
				return 0, errMediaHeld
			}
			// Stereo intensity control (request 9) is codec data. Other in-band
			// application requests are retained privately, not disclosed blindly.
			if (m != 14 || id != 9) && !p.meta.retentionOnly {
				return 0, errMediaMetadata
			}
			continue
		}
		if m >= len(nb) || frames >= s.frames || !skip(nb[m]-5) {
			return 0, errMediaHeld
		}
		frames++
		layers = 0
	}
	// Ogg Speex uses a zero followed by ones to terminate a partial byte;
	// encoders may pad an incomplete final packet with more terminators.
	if n-pos > 5*(s.frames-frames)+7 {
		return 0, errMediaHeld
	}
	for n-pos >= 5 {
		v, _ := read(5)
		if v != 15 {
			return 0, errMediaHeld
		}
	}
	if n-pos > 0 {
		k := n - pos
		v, _ := read(k)
		if v != (1<<(k-1))-1 && v != (1<<k)-1 {
			return 0, errMediaHeld
		}
	}
	if frames == 0 {
		return 0, errMediaHeld
	}
	return uint64(frames * s.rate / 50), nil
}
