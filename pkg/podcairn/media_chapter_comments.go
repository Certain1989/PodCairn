package podcairn

import (
	"sort"
	"strconv"
	"strings"
)

// The conventional Vorbis-comment chapter representation is shared by
// FLAC, Vorbis and Opus. Retain the publisher's bytes, not a synthesized
// chapter list. Only complete, non-conflicting timestamp associations pass.
type chapterComment struct {
	millis           uint64
	time, name, note bool
}

func chapterMillis(value string) (uint64, bool) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 || len(parts[0]) < 2 || len(parts[0]) > 4 || len(parts[1]) != 2 || len(parts[2]) != 6 || parts[2][2] != '.' {
		return 0, false
	}
	parse := func(s string) (uint64, bool) {
		if !decimalIdentifier(s) {
			return 0, false
		}
		n, e := strconv.ParseUint(s, 10, 32)
		return n, e == nil
	}
	h, a := parse(parts[0])
	m, b := parse(parts[1])
	sec, c := parse(parts[2][:2])
	ms, d := parse(parts[2][3:])
	return ((h*60+m)*60+sec)*1000 + ms, a && b && c && d && m < 60 && sec < 60
}

func (p *passthroughMetadata) chapterComment(key, value string) error {
	if len(key) < 10 || !decimalIdentifier(key[7:10]) {
		return errMediaHeld
	}
	index, e := strconv.Atoi(key[7:10])
	if e != nil {
		return errMediaHeld
	}
	if p.chapters == nil {
		p.chapters = make(map[int]chapterComment)
	}
	c, exists := p.chapters[index]
	if !exists && len(p.chapters) >= maxID3Chapters {
		return errMediaHeld
	}
	switch key[10:] {
	case "":
		ms, ok := chapterMillis(value)
		if c.time || !ok || !p.text(value) {
			return errMediaHeld
		}
		c.millis, c.time = ms, true
	case "NAME":
		if c.name || !p.text(value) {
			return errMediaHeld
		}
		c.name = true
	case "COMMENT", "DESCRIPTION":
		if c.note || !p.notes(value) {
			return errMediaHeld
		}
		c.note = true
	default:
		return errMediaHeld
	}
	p.chapters[index] = c
	return nil
}

func (p *passthroughMetadata) validateChapters(samples, rate uint64) error {
	if len(p.chapters) == 0 {
		return nil
	}
	if rate == 0 || samples == 0 {
		return errMediaHeld
	}
	indices := make([]int, 0, len(p.chapters))
	for n := range p.chapters {
		indices = append(indices, n)
	}
	sort.Ints(indices)
	var prior uint64
	for i, n := range indices {
		c := p.chapters[n]
		// Compare with actual stream duration without overflowing a sample
		// count or rounding a valid millisecond timestamp past the end.
		seconds, remainder := c.millis/1000, c.millis%1000
		if !c.time || i > 0 && c.millis <= prior || seconds > samples/rate || seconds == samples/rate && remainder*rate >= (samples%rate)*1000 {
			return errMediaHeld
		}
		prior = c.millis
	}
	return nil
}
