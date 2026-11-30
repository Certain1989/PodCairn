package podcairn

import (
	"context"
	"math/bits"
)

// Vorbis I setup is bit-packed least-significant bit first. Validate the
// configuration without constructing decoder tables or decoding audio.
// https://xiph.org/vorbis/doc/Vorbis_I_spec.html sections 3, 4 and 6–9.
type vorbisBits struct {
	b   []byte
	pos uint64
	bad bool
}

func (r *vorbisBits) take(n int) uint32 {
	if n < 0 || n > 32 || uint64(n) > r.left() || r.bad {
		r.bad = true
		return 0
	}
	var v uint32
	for i := 0; i < n; i++ {
		v |= uint32((r.b[r.pos/8]>>(r.pos%8))&1) << i
		r.pos++
	}
	return v
}
func (r *vorbisBits) left() uint64 { return uint64(len(r.b))*8 - r.pos }
func (r *vorbisBits) skip(n uint64) {
	if n > r.left() {
		r.bad = true
		return
	}
	r.pos += n
}

type vorbisBook struct {
	dimension uint32
	lookup    uint32
}
type vorbisSetup struct {
	long         []bool
	small, large uint64
	previous     uint64
}

// Integer root for lookup type 1, avoiding floating point rounding and
// overflow. All dimensions and entries have already been bounded.
func vorbisLookupValues(entries, dimension uint32) uint32 {
	fits := func(base uint32) bool {
		v := uint64(1)
		for range dimension {
			if v > uint64(entries)/uint64(base) {
				return false
			}
			v *= uint64(base)
		}
		return true
	}
	lo, hi := uint32(1), entries
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if fits(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

func parseVorbisSetup(ctx context.Context, data []byte, channels uint32, small, large uint64) (*vorbisSetup, bool) {
	if channels == 0 || channels > 8 || len(data) == 0 || len(data) > maxTagBytes {
		return nil, false
	}
	r := vorbisBits{b: data}
	books := make([]vorbisBook, int(r.take(8))+1)
	var entriesTotal uint64
	for i := range books {
		if ctx.Err() != nil || r.take(24) != 0x564342 {
			return nil, false
		}
		dim, entries := r.take(16), r.take(24)
		entriesTotal += uint64(entries)
		if dim == 0 || dim > 256 || entries == 0 || entries > 1<<20 || entriesTotal > 4<<20 {
			return nil, false
		}
		var counts [33]uint32
		if r.take(1) == 1 {
			length := r.take(5) + 1
			for done := uint32(0); done < entries; length++ {
				if r.bad || length > 32 {
					return nil, false
				}
				n := r.take(bits.Len32(entries - done))
				if n > entries-done {
					return nil, false
				}
				counts[length] += n
				done += n
			}
		} else {
			sparse := r.take(1) == 1
			for j := uint32(0); j < entries; j++ {
				if r.bad || j%4096 == 0 && ctx.Err() != nil {
					return nil, false
				}
				if !sparse || r.take(1) == 1 {
					counts[r.take(5)+1]++
				}
			}
		}
		// Verify a complete prefix tree, allowing the specified one-entry
		// exception only for a one-bit codeword.
		var used uint64
		slots := uint64(1)
		for l := 1; l <= 32; l++ {
			slots *= 2
			if uint64(counts[l]) > slots {
				return nil, false
			}
			slots -= uint64(counts[l])
			used += uint64(counts[l])
		}
		if used == 0 || slots != 0 && !(used == 1 && counts[1] == 1) {
			return nil, false
		}
		lookup := r.take(4)
		if lookup > 2 {
			return nil, false
		}
		if lookup != 0 {
			r.skip(64) // packed minimum and delta
			width := uint64(r.take(4) + 1)
			r.skip(1)
			values := uint64(entries) * uint64(dim)
			if lookup == 1 {
				values = uint64(vorbisLookupValues(entries, dim))
			}
			r.skip(values * width)
		}
		if r.bad {
			return nil, false
		}
		books[i] = vorbisBook{dim, lookup}
	}
	times := r.take(6) + 1
	for range times {
		if r.take(16) != 0 {
			return nil, false
		}
	}
	floors := r.take(6) + 1
	for range floors {
		switch r.take(16) {
		case 0:
			order, rate, bark := r.take(8), r.take(16), r.take(16)
			amp := r.take(6)
			r.skip(8)
			if order == 0 || rate == 0 || bark == 0 || amp == 0 || amp > 32 {
				return nil, false
			}
			count := r.take(4) + 1
			for range count {
				b := r.take(8)
				if b >= uint32(len(books)) || books[b].lookup == 0 {
					return nil, false
				}
			}
		case 1:
			partitions := r.take(5)
			var classes [31]uint32
			var dimensions [16]uint32
			var classCount uint32
			for i := uint32(0); i < partitions; i++ {
				classes[i] = r.take(4)
				classCount = max(classCount, classes[i]+1)
			}
			for c := uint32(0); c < classCount; c++ {
				dimensions[c] = r.take(3) + 1
				sub := r.take(2)
				if sub > 0 && r.take(8) >= uint32(len(books)) {
					return nil, false
				}
				for range uint32(1) << sub {
					v := r.take(8)
					if v > 0 && v-1 >= uint32(len(books)) {
						return nil, false
					}
				}
			}
			r.skip(2)
			width := int(r.take(4))
			seen := map[uint32]bool{0: true, 1 << width: true}
			points := 2
			for i := uint32(0); i < partitions; i++ {
				for range dimensions[classes[i]] {
					points++
					if points > 65 {
						return nil, false
					}
					x := r.take(width)
					if r.bad || seen[x] {
						return nil, false
					}
					seen[x] = true
				}
			}
		default:
			return nil, false
		}
		if r.bad {
			return nil, false
		}
	}
	residues := r.take(6) + 1
	for range residues {
		kind := r.take(16)
		begin, end := r.take(24), r.take(24)
		partition := r.take(24) + 1
		classes := r.take(6) + 1
		classbook := r.take(8)
		if kind > 2 || begin > end || classbook >= uint32(len(books)) {
			return nil, false
		}
		var cascade [64]uint32
		for i := uint32(0); i < classes; i++ {
			cascade[i] = r.take(3)
			if r.take(1) == 1 {
				cascade[i] |= r.take(5) << 3
			}
		}
		for i := uint32(0); i < classes; i++ {
			for j := uint32(0); j < 8; j++ {
				if cascade[i]&(1<<j) != 0 {
					b := r.take(8)
					if b >= uint32(len(books)) || books[b].lookup == 0 || kind == 0 && partition%books[b].dimension != 0 {
						return nil, false
					}
				}
			}
		}
		if r.bad {
			return nil, false
		}
	}
	mappings := r.take(6) + 1
	for range mappings {
		if r.take(16) != 0 {
			return nil, false
		}
		submaps := uint32(1)
		if r.take(1) == 1 {
			submaps = r.take(4) + 1
		}
		if r.take(1) == 1 {
			coupling := r.take(8) + 1
			width := bits.Len32(channels - 1)
			for range coupling {
				mag, angle := r.take(width), r.take(width)
				if mag == angle || mag >= channels || angle >= channels {
					return nil, false
				}
			}
		}
		if r.take(2) != 0 {
			return nil, false
		}
		if submaps > 1 {
			for range channels {
				if r.take(4) >= submaps {
					return nil, false
				}
			}
		}
		for range submaps {
			if r.take(8) != 0 || r.take(8) >= floors || r.take(8) >= residues {
				return nil, false
			}
		}
	}
	modes := r.take(6) + 1
	result := &vorbisSetup{long: make([]bool, modes), small: small, large: large}
	for i := range result.long {
		result.long[i] = r.take(1) == 1
		if r.take(16) != 0 || r.take(16) != 0 || r.take(8) >= mappings {
			return nil, false
		}
	}
	if r.take(1) != 1 || r.bad || r.left() > 7 || r.take(int(r.left())) != 0 {
		return nil, false
	}
	return result, !r.bad
}

// Each adjacent pair contributes a quarter of both transform windows. The
// first packet establishes overlap only; EOS may trim the final page.
func (s *vorbisSetup) packetSamples(packet []byte) (uint64, bool) {
	if s == nil || len(packet) == 0 {
		return 0, false
	}
	r := vorbisBits{b: packet}
	if r.take(1) != 0 {
		return 0, false
	}
	mode := r.take(bits.Len(uint(len(s.long) - 1)))
	if mode >= uint32(len(s.long)) {
		return 0, false
	}
	block := s.small
	if s.long[mode] {
		block = s.large
		r.take(2)
	}
	if r.bad || r.left() == 0 {
		return 0, false
	}
	var n uint64
	if s.previous != 0 {
		n = (s.previous + block) / 4
	}
	s.previous = block
	return n, true
}
