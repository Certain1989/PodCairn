package podcairn

import "os"

// MPEG Layer I and II use the same frame header as Layer III, but different
// bitrate tables, frame sizes and sample counts. Preserve the legacy MP3
// validator unchanged for reproduction of historical normalized baselines.
func mpegFrameLength(h []byte, layer int) int {
	if layer == 3 {
		return mp3FrameLength(h)
	}
	if layer < 1 || layer > 2 || len(h) != 4 || h[0] != 0xff || h[1]&0xe0 != 0xe0 || int((h[1]>>1)&3) != 4-layer {
		return 0
	}
	v, ri, bi := (h[1]>>3)&3, (h[2]>>2)&3, h[2]>>4
	if v == 1 || ri == 3 || bi == 0 || bi == 15 || h[3]&3 == 2 {
		return 0
	}
	rate := [3]int{44100, 48000, 32000}[ri]
	var table [16]int
	if v == 3 {
		if layer == 1 {
			table = [16]int{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448, 0}
		} else {
			table = [16]int{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0}
		}
	} else {
		rate /= 2
		if v == 0 {
			rate /= 2
		}
		if layer == 1 {
			table = [16]int{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0}
		} else {
			table = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
		}
	}
	pad := int((h[2] >> 1) & 1)
	if layer == 1 {
		return (12000*table[bi]/rate + pad) * 4
	}
	return 144000*table[bi]/rate + pad
}

func originalMPEGLayer(f *os.File, size int64) (int, error) {
	start, _, _, e := inspectMP3Tag(f, size)
	if e != nil {
		return 0, e
	}
	var h [4]byte
	if _, e = f.ReadAt(h[:], start); e != nil {
		return 0, errBodyRead
	}
	layer := 4 - int((h[1]>>1)&3)
	if mpegFrameLength(h[:], layer) == 0 {
		return 0, errMediaHeld
	}
	return layer, nil
}
