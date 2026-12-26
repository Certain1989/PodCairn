package podcairn

import (
	"context"
	"fmt"
)

// The result of reading through a recording's audio frames depends on nothing
// but its bytes, while the checks of its tags and pictures also depend on what
// is private at the moment. Keeping the first with the archived digest lets a
// feed repeat the second in full without reading hours of audio again.
//
// A result may only be reused for bytes that were just matched with the digest
// it is stored under, see archiveProof. Raise the revision when a frame scanner
// becomes stricter; results of another revision are ignored.
const audioScanRevision = 1

type audioScanKey struct{}

type audioScan struct {
	known, recorded string
	length          int64 // milliseconds, 0 when the format's inspection does not measure it
	findings        []string
	assessed        bool // the file reached the inspectors
	undecided       bool // no result about the file, for example without a decoder
}

// noteAudioLength records the playing time an inspector established from the
// bytes: units at rate per second, rounded to the nearest millisecond.
func noteAudioLength(ctx context.Context, units, rate uint64) {
	s, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if s == nil || rate == 0 || units/rate > maxAudioSeconds {
		return
	}
	s.length = int64(units/rate*1000 + (units%rate*1000+rate/2)/rate)
}

const maxAudioSeconds = 10 * 365 * 24 * 3600

// withAudioScan offers an earlier result to the inspectors, or collects a new
// one when there is none.
func withAudioScan(ctx context.Context, known string) (context.Context, *audioScan) {
	s := &audioScan{known: known}
	return context.WithValue(ctx, audioScanKey{}, s), s
}

func parseAudioScan(v string) (start, end int64, duration uint64, ok bool) {
	var revision int
	n, e := fmt.Sscanf(v, "%d:%d:%d:%d", &revision, &start, &end, &duration)
	return start, end, duration, e == nil && n == 4 && v == formatAudioScan(start, end, duration)
}

func formatAudioScan(start, end int64, duration uint64) string {
	return fmt.Sprintf("%d:%d:%d:%d", audioScanRevision, start, end, duration)
}

// scanAudioOnce runs scan for the frames between start and end unless their
// result is known. offsets are the frame positions named by the file itself; a
// result is only kept when all of them were found.
func scanAudioOnce(ctx context.Context, start, end int64, offsets map[uint32]bool, scan func() (uint64, error)) (uint64, error) {
	if duration, ok := knownAudioScan(ctx, start, end); ok {
		for k := range offsets {
			offsets[k] = true
		}
		return duration, ctx.Err()
	}
	duration, e := scan()
	if e != nil {
		return duration, e
	}
	for _, found := range offsets {
		if !found {
			return duration, nil
		}
	}
	recordAudioScan(ctx, start, end, duration)
	return duration, nil
}

func knownAudioScan(ctx context.Context, start, end int64) (duration uint64, ok bool) {
	s, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if s == nil {
		return 0, false
	}
	a, b, duration, ok := parseAudioScan(s.known)
	return duration, ok && a == start && b == end
}

func recordAudioScan(ctx context.Context, start, end int64, duration uint64) {
	if s, _ := ctx.Value(audioScanKey{}).(*audioScan); s != nil {
		s.recorded = formatAudioScan(start, end, duration)
	}
}

// playingTime formats milliseconds as h:mm:ss, empty when unknown.
func playingTime(ms int64) string {
	if ms <= 0 {
		return ""
	}
	seconds := (ms + 500) / 1000
	return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}
