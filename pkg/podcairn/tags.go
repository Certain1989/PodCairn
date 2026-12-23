package podcairn

import "errors"

// One item of publisher metadata inside an audio file: a text, a picture, a
// container header with its sample tables. The tables of a very long episode
// and an uncompressed cover both take many megabytes, and an episode is not
// worth losing over them.
const maxTagBytes = 32 << 20

// A whole ID3v2 tag is read for inspection. Chaptered episodes embed one
// picture per chapter, which commonly makes the tag tens of megabytes; each
// picture, frame and text field keeps its own smaller bound.
const maxID3TagBytes = 64 << 20

var errMediaHeld = errors.New("media format or metadata not qualified for publication")

func syncSafe(b []byte) (int64, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var n int64
	for _, v := range b {
		if v&0x80 != 0 {
			return 0, false
		}
		n = n<<7 | int64(v)
	}
	return n, true
}

// Check a complete MPEG Layer III frame sequence, rejecting arbitrary trailing
// containers/tags and free-format or truncated frames. This is structural
// plausibility, not a full audio decode or a guarantee about ancillary data.
func mp3FrameLength(h []byte) int {
	if len(h) != 4 || h[0] != 0xff || h[1]&0xe0 != 0xe0 || h[1]&0x06 != 0x02 {
		return 0
	}
	version := (h[1] >> 3) & 3
	rateIdx := (h[2] >> 2) & 3
	bitIdx := (h[2] >> 4) & 15
	if version == 1 || rateIdx == 3 || bitIdx == 0 || bitIdx == 15 || h[3]&3 == 2 {
		return 0
	}
	rates := [3]int{44100, 48000, 32000}
	rate := rates[rateIdx]
	br1 := [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	br2 := [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	factor, bitrate := 144000, br1[bitIdx]
	if version != 3 {
		factor, bitrate = 72000, br2[bitIdx]
		rate /= 2
		if version == 0 {
			rate /= 2
		}
	}
	return factor*bitrate/rate + int((h[2]>>1)&1)
}
