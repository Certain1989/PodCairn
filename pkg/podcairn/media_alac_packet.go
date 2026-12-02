package podcairn

// A mono/stereo ALAC access unit contains a channel element and an end
// element. Validate the header, explicit sample count, bounded extent and
// terminal marker. Compressed entropy data is not fully decoded here.
func alacContainerPacket(packet []byte, maxFrames, maxBytes, depth uint32, channels int) bool {
	if len(packet) < 4 || maxBytes != 0 && uint64(len(packet)) > uint64(maxBytes) || channels < 1 || channels > 2 {
		return false
	}
	r := aacBits{b: packet}
	if r.take(3) != uint32(channels-1) {
		return false
	}
	r.take(4) // element instance
	if r.take(12) != 0 {
		return false
	}
	explicit := r.take(1) != 0
	wasted := r.take(2) * 8
	raw := r.take(1) != 0
	frames := maxFrames
	if explicit {
		frames = r.take(32)
	}
	if r.bad || frames == 0 || frames > maxFrames || wasted >= depth {
		return false
	}
	if raw {
		// Uncompressed samples have an exactly accountable extent.
		if wasted != 0 || uint64(frames)*uint64(channels)*uint64(depth) > uint64(r.left()) {
			return false
		}
		r.pos += int(frames) * channels * int(depth)
		return r.take(3) == 7 && !r.bad && r.left() < 8 && r.take(r.left()) == 0
	}
	// Interlacing, per-channel prediction parameters and coefficients must
	// all fit before the entropy-coded samples and the end element.
	shift, weight := r.take(8), r.take(8)
	if weight != 0 && shift > 31 {
		return false
	}
	for range channels {
		kind, quant := r.take(4), r.take(4)
		r.take(3) // Rice parameter modifier
		coefficients := r.take(5)
		if kind != 0 && kind != 15 || quant == 0 || coefficients >= maxFrames {
			return false
		}
		for range coefficients {
			r.take(16)
		}
	}
	if r.bad || uint64(r.left()) < uint64(frames)*uint64(channels)*uint64(wasted)+4 {
		return false
	}
	// End element is 111 followed by up to seven zero padding bits. This
	// is deliberately structural evidence, not a full ALAC decoder.
	tail := uint16(packet[len(packet)-2])<<8 | uint16(packet[len(packet)-1])
	for i := 0; i < 8; i++ {
		if tail&((1<<i)-1) == 0 && (tail>>i)&7 == 7 {
			return true
		}
	}
	return false
}
