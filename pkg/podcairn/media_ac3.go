package podcairn

import (
	"bufio"
	"context"
	"io"
	"os"
)

// ATSC A/52:2018, sections 5.4.1, 5.4.2, 7.10 and Annex E.
// This is an extent and checksum proof, not an audio decoder. AC-3 and
// E-AC-3 may carry arbitrary auxiliary/skip data within a valid syncframe.
// Until disclosure of that data can be qualified, retain these profiles
// privately, even when the confined decoder accepts the complete stream.
// No audio samples, metadata or padding are rewritten.
type ac3Frame struct {
	size, rate, samples, channels        int
	bsid, bsmod, acmod, lfe, bitrateCode uint32
	enhanced                             bool
}

var ac3Rates = [...]int{48000, 44100, 32000}
var ac3Bitrates = [...]int{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640}
var ac3Channels = [...]int{2, 1, 2, 3, 3, 4, 4, 5}

func parseAC3Frame(b []byte) (f ac3Frame, ok bool) {
	if len(b) < 7 || b[0] != 0x0b || b[1] != 0x77 {
		return f, false
	}
	f.bsid = uint32(b[5] >> 3)
	r := aacBits{b: b, pos: 16}
	if f.bsid <= 8 {
		r.take(16) // crc1
		code, frame := r.take(2), r.take(6)
		if code >= uint32(len(ac3Rates)) || frame/2 >= uint32(len(ac3Bitrates)) {
			return f, false
		}
		f.rate, f.samples, f.bitrateCode = ac3Rates[code], 1536, frame/2
		// Frame sizes are whole 16-bit words. 44.1 kHz alternates
		// adjacent word counts; the low bit selects the larger size.
		kbps := ac3Bitrates[f.bitrateCode]
		f.size = 2 * (kbps * 96000 / f.rate)
		if code == 1 {
			f.size += 2 * int(frame&1)
		}
		r.take(5) // bsid, already read
		f.bsmod, f.acmod = r.take(3), r.take(3)
		if f.acmod&1 != 0 && f.acmod != 1 {
			r.take(2)
		}
		if f.acmod&4 != 0 {
			r.take(2)
		}
		if f.acmod == 2 {
			r.take(2)
		}
		f.lfe = r.take(1)
	} else if f.bsid >= 11 && f.bsid <= 16 {
		f.enhanced = true
		// Ordinary independent substream zero only. No claims about
		// dependent, converted, or multiple independent substream sets.
		if r.take(2) != 0 || r.take(3) != 0 {
			return f, false
		}
		f.size = 2 * (int(r.take(11)) + 1)
		code := r.take(2)
		if code == 3 {
			low := r.take(2)
			if low >= uint32(len(ac3Rates)) {
				return f, false
			}
			f.rate, f.samples = ac3Rates[low]/2, 1536
		} else {
			f.rate = ac3Rates[code]
			f.samples = [...]int{256, 512, 768, 1536}[r.take(2)]
		}
		f.acmod, f.lfe = r.take(3), r.take(1)
	} else {
		return f, false
	}
	f.channels = ac3Channels[f.acmod] + int(f.lfe)
	return f, !r.bad && f.size >= 8 && f.size <= 4096
}

var ac3CRCTable = func() (table [256]uint16) {
	for i := range table {
		v := uint16(i) << 8
		for range 8 {
			if v&0x8000 != 0 {
				v = v<<1 ^ 0x8005
			} else {
				v <<= 1
			}
		}
		table[i] = v
	}
	return table
}()

func ac3CRC(b []byte) uint16 {
	var crc uint16
	for _, v := range b {
		crc = crc<<8 ^ ac3CRCTable[byte(crc>>8)^v]
	}
	return crc
}

func checkAC3Frame(b []byte) (ac3Frame, bool) {
	f, ok := parseAC3Frame(b)
	if !ok || f.size != len(b) || ac3CRC(b[2:]) != 0 {
		return f, false
	}
	if !f.enhanced {
		// AC-3 has an additional CRC at 5/8 of the frame (rounded
		// down in 16-bit words). Neither CRC includes the syncword.
		part := 2 * (f.size/4 + f.size/16)
		if ac3CRC(b[2:part]) != 0 {
			return f, false
		}
	}
	return f, true
}

func inspectRawAC3(ctx context.Context, src *os.File, size int64, enhanced bool) error {
	r := bufio.NewReaderSize(io.NewSectionReader(src, 0, size), 64<<10)
	var previous ac3Frame
	var frame [4096]byte
	for left := size; left > 0; {
		if e := ctx.Err(); e != nil {
			return e
		}
		if left < 7 {
			return errMediaCodec
		}
		if _, e := io.ReadFull(r, frame[:7]); e != nil {
			return errBodyRead
		}
		f, ok := parseAC3Frame(frame[:7])
		if !ok || f.enhanced != enhanced || int64(f.size) > left || previous.rate != 0 && (f.rate != previous.rate || f.channels != previous.channels) {
			return errMediaCodec
		}
		if _, e := io.ReadFull(r, frame[7:f.size]); e != nil {
			return errBodyRead
		}
		if _, ok := checkAC3Frame(frame[:f.size]); !ok {
			return errMediaCodec
		}
		previous = f
		left -= int64(f.size)
	}
	if previous.rate == 0 {
		return errMediaCodec
	}
	return nil
}

// ISO-BMFF dac3: exact technical fields only, no unqualified bytes. Compare
// them with every individual AC-3 syncframe, not merely the first sample.
func parseDAC3(b []byte) (f ac3Frame, ok bool) {
	if len(b) != 3 {
		return f, false
	}
	r := aacBits{b: b}
	rate := r.take(2)
	f.bsid, f.bsmod, f.acmod, f.lfe, f.bitrateCode = r.take(5), r.take(3), r.take(3), r.take(1), r.take(5)
	if rate >= uint32(len(ac3Rates)) || f.bsid > 8 || f.bitrateCode >= uint32(len(ac3Bitrates)) || r.take(5) != 0 || r.bad {
		return f, false
	}
	f.rate, f.samples, f.channels = ac3Rates[rate], 1536, ac3Channels[f.acmod]+int(f.lfe)
	return f, true
}

func (t mp4Track) inspectAC3At(f *os.File, offset int64, size uint32) error {
	var packet [4096]byte
	if size == 0 || size > uint32(len(packet)) {
		return errMediaCodec
	}
	if _, e := f.ReadAt(packet[:size], offset); e != nil {
		return errBodyRead
	}
	got, ok := checkAC3Frame(packet[:size])
	got.size = 0
	if !ok || got != t.ac3 {
		return errMediaCodec
	}
	return nil
}
