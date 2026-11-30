package podcairn

import (
	"bytes"
	"encoding/binary"
)

// Native FLAC CUESHEET has fixed-width catalog/ISRC identifiers, track and
// index sample offsets. Qualify its structure and all descriptive bytes.
func (p *passthroughMetadata) flacCueSheet(b []byte, total uint64) (uint64, error) {
	if len(b) < 396 {
		return 0, errMediaHeld
	}
	label := func(v []byte) bool {
		at := bytes.IndexByte(v, 0)
		if at < 0 {
			at = len(v)
		}
		return mp4Zero(v[at:]) && p.text(string(v[:at]))
	}
	if !label(b[:128]) || b[136]&127 != 0 || !mp4Zero(b[137:395]) {
		return 0, errMediaHeld
	}
	cd := b[136]&128 != 0
	lead := binary.BigEndian.Uint64(b[128:])
	n := int(b[395])
	b = b[396:]
	if n < 2 || n > maxID3Chapters || cd && (n > 100 || lead < 88200 || lead%588 != 0) {
		return 0, errMediaHeld
	}
	var last, lastIndex uint64
	var previous byte
	for i := 0; i < n; i++ {
		if len(b) < 36 {
			return 0, errMediaHeld
		}
		off := binary.BigEndian.Uint64(b)
		number := b[8]
		flags := b[21]
		count := int(b[35])
		if (i > 0 && off <= last) || i > 0 && off <= lastIndex || total != 0 && off > total || cd && off%588 != 0 || !label(b[9:21]) || flags&63 != 0 || !mp4Zero(b[22:35]) {
			return 0, errMediaHeld
		}
		b = b[36:]
		if i == n-1 {
			want := byte(255)
			if cd {
				want = 170
			}
			if number != want || count != 0 || len(b) != 0 || total != 0 && off != total {
				return 0, errMediaHeld
			}
			return off, nil
		}
		if number == 0 || number <= previous || cd && number > 99 || count < 1 || count > 100 || len(b) < 12*count {
			return 0, errMediaHeld
		}
		last = off
		previous = number
		var indexOff uint64
		var indexNum byte
		for j := 0; j < count; j++ {
			d := b[:12]
			b = b[12:]
			pos := binary.BigEndian.Uint64(d)
			num := d[8]
			if !mp4Zero(d[9:]) || j == 0 && num > 1 || j > 0 && (num != indexNum+1 || pos <= indexOff) || cd && pos%588 != 0 || pos > ^uint64(0)-off || total != 0 && pos+off >= total {
				return 0, errMediaHeld
			}
			indexOff = pos
			indexNum = num
			lastIndex = pos + off
		}
	}
	return 0, errMediaHeld
}
