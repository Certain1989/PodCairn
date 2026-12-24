package podcairn

import (
	"io"
)

type fragmentDefaults struct{ track, duration, size, flags uint32 }
type fragmentPoint struct {
	time   uint64
	offset int64
}

func (p *mp4Inspector) fragmentDefaults(b []byte) error {
	boxes, e := p.boxes(b)
	if e != nil || len(boxes) != 1 || boxes[0].kind != "trex" {
		return errMediaHeld
	}
	d := boxes[0].data
	if len(d) != 24 || !mp4Full(d, 0) || mp4U32(d[4:]) == 0 || mp4U32(d[8:]) != 1 {
		return errMediaHeld
	}
	p.defaults = fragmentDefaults{mp4U32(d[4:]), mp4U32(d[12:]), mp4U32(d[16:]), mp4U32(d[20:])}
	return nil
}

// A self-contained, audio-only fragmented file with exactly one track and
// complete local sample ranges. No network references or opaque free data.
func (p *mp4Inspector) fragment(f io.ReaderAt, b []byte, offset int64) error {
	if !p.fragmented || len(p.tracks) != 1 || p.tracks[0].kind != "soun" || p.tracks[0].id != p.defaults.track || p.indexed {
		return errMediaHeld
	}
	boxes, e := p.boxes(b)
	if e != nil || len(boxes) != 2 || boxes[0].kind != "mfhd" || boxes[1].kind != "traf" {
		return errMediaHeld
	}
	h := boxes[0].data
	if len(h) != 8 || !mp4Full(h, 0) || uint64(mp4U32(h[4:])) != uint64(len(p.fragments))+1 {
		return errMediaHeld
	}
	boxes, e = p.boxes(boxes[1].data)
	if e != nil || len(boxes) < 3 || boxes[0].kind != "tfhd" || boxes[1].kind != "tfdt" {
		return errMediaHeld
	}
	d := boxes[0].data
	if len(d) < 8 || d[0] != 0 || mp4U32(d[4:]) != p.defaults.track {
		return errMediaHeld
	}
	flags := mp4U32(d[:4])
	if flags & ^uint32(0x02003b) != 0 || flags&0x020001 == 0 || flags&0x020001 == 0x020001 {
		return errMediaHeld
	}
	d = d[8:]
	def := p.defaults
	take := func() (uint32, bool) {
		if len(d) < 4 {
			return 0, false
		}
		v := mp4U32(d)
		d = d[4:]
		return v, true
	}
	if flags&1 != 0 {
		if len(d) < 8 || mp4U64(d) != uint64(offset) {
			return errMediaHeld
		}
		d = d[8:]
	}
	if flags&2 != 0 {
		v, ok := take()
		if !ok || v != 1 {
			return errMediaHeld
		}
	}
	for i, dst := range []*uint32{&def.duration, &def.size, &def.flags} {
		if flags&(8<<i) != 0 {
			v, ok := take()
			if !ok {
				return errMediaHeld
			}
			*dst = v
		}
	}
	if len(d) != 0 {
		return errMediaHeld
	}
	d = boxes[1].data
	var stamp uint64
	if len(d) == 12 && mp4Full(d, 1) {
		stamp = mp4U64(d[4:])
	} else if len(d) == 8 && mp4Full(d, 0) {
		stamp = uint64(mp4U32(d[4:]))
	} else {
		return errMediaHeld
	}
	if stamp != p.fragmentDuration {
		return errMediaHeld
	}
	p.fragments = append(p.fragments, fragmentPoint{stamp, offset})
	var end int64
	for _, box := range boxes[2:] {
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if box.kind != "trun" {
			return errMediaHeld
		}
		d = box.data
		if len(d) < 8 || d[0] > 1 {
			return errMediaHeld
		}
		flags := mp4U32(d[:4]) & 0xffffff
		if flags & ^uint32(0x000f05) != 0 || flags&0x404 == 0x404 {
			return errMediaHeld
		}
		count := uint64(mp4U32(d[4:]))
		d = d[8:]
		if count == 0 || count > maxMP4Samples-p.fragmentSamples {
			return errMediaHeld
		}
		p.fragmentSamples += count
		if flags&1 != 0 {
			v, ok := take()
			if !ok {
				return errMediaHeld
			}
			end = offset + int64(int32(v))
		} else if end == 0 {
			return errMediaHeld
		}
		if end < offset || end > maxEpisodeBytes {
			return errMediaHeld
		}
		start := end
		if flags&4 != 0 {
			if _, ok := take(); !ok {
				return errMediaHeld
			}
		}
		for range count {
			if p.ctx.Err() != nil {
				return p.ctx.Err()
			}
			duration, size := def.duration, def.size
			if flags&0x100 != 0 {
				v, ok := take()
				if !ok {
					return errMediaHeld
				}
				duration = v
			}
			if flags&0x200 != 0 {
				v, ok := take()
				if !ok {
					return errMediaHeld
				}
				size = v
			}
			if flags&0x400 != 0 {
				if _, ok := take(); !ok {
					return errMediaHeld
				}
			}
			if flags&0x800 != 0 {
				v, ok := take()
				if !ok || v != 0 {
					return errMediaHeld
				}
			}
			t := p.tracks[0]
			if duration == 0 || duration > t.frameLimit || t.amrFrames > 0 && duration != t.frameLimit || size == 0 || t.frameBytes != 0 && size > t.frameBytes || int64(size) > maxEpisodeBytes-end || uint64(duration) > ^uint64(0)-p.fragmentDuration {
				return errMediaHeld
			}
			if t.amrFrames > 0 {
				if e := t.inspectAMRAt(f, end, size); e != nil {
					return e
				}
			}
			if t.mpegObject != 0 {
				// Fragment sample clocks describe complete MPEG frames.
				if e := t.inspectMPEGAt(f, end, size, duration, false); e != nil {
					return e
				}
			}
			end += int64(size)
			p.fragmentDuration += uint64(duration)
		}
		if len(d) != 0 {
			return errMediaHeld
		}
		p.spans = append(p.spans, mp4Span{start, end, false})
	}
	return nil
}

// FFmpeg and other muxers append a random-access index. Verify that every
// entry refers to an actual fragment, not merely an arbitrary file offset.
func (p *mp4Inspector) fragmentIndex(b []byte, boxSize int64) error {
	if !p.fragmented || p.indexed || len(p.fragments) == 0 {
		return errMediaHeld
	}
	p.indexed = true
	boxes, e := p.boxes(b)
	if e != nil || len(boxes) != 2 || boxes[0].kind != "tfra" || boxes[1].kind != "mfro" {
		return errMediaHeld
	}
	d := boxes[1].data
	if len(d) != 8 || !mp4Full(d, 0) || uint64(mp4U32(d[4:])) != uint64(boxSize) {
		return errMediaHeld
	}
	d = boxes[0].data
	if len(d) < 16 || d[0] > 1 || !mp4Zero(d[1:4]) || mp4U32(d[4:]) != p.defaults.track {
		return errMediaHeld
	}
	width := 4
	if d[0] == 1 {
		width = 8
	}
	sizes := mp4U32(d[8:])
	if sizes > 63 {
		return errMediaHeld
	}
	a, bw, c := int(sizes>>4&3)+1, int(sizes>>2&3)+1, int(sizes&3)+1
	n := int(mp4U32(d[12:]))
	d = d[16:]
	stride := 2*width + a + bw + c
	if n != len(p.fragments) || len(d) != n*stride {
		return errMediaHeld
	}
	read := func(n int) uint64 {
		var v uint64
		for _, x := range d[:n] {
			v = v<<8 | uint64(x)
		}
		d = d[n:]
		return v
	}
	for _, f := range p.fragments {
		stamp, off := read(width), read(width)
		if stamp != f.time || off != uint64(f.offset) || read(a) != 1 || read(bw) != 1 || read(c) != 1 {
			return errMediaHeld
		}
	}
	return nil
}
func (p *mp4Inspector) validateFragments(f io.ReaderAt, mdats []mp4Span) error {
	if len(p.fragments) == 0 || p.fragmentSamples == 0 || len(p.tracks) != 1 || p.tracks[0].count != 0 || p.tracks[0].duration != 0 || p.duration != 0 || p.chpl || len(p.tracks[0].edits) != 0 || p.tracks[0].ref != 0 {
		return errMediaHeld
	}
	return p.validateSpans(f, mdats)
}
