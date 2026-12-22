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

type audioScan struct{ known, recorded string }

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
	s, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if s != nil {
		if a, b, duration, ok := parseAudioScan(s.known); ok && a == start && b == end {
			for k := range offsets {
				offsets[k] = true
			}
			return duration, ctx.Err()
		}
	}
	duration, e := scan()
	if e != nil || s == nil {
		return duration, e
	}
	for _, found := range offsets {
		if !found {
			return duration, nil
		}
	}
	s.recorded = formatAudioScan(start, end, duration)
	return duration, nil
}
