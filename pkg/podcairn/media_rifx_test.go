package podcairn

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func rifxPCM8Fixture(channels uint16, data []byte) []byte {
	fmt := make([]byte, 16)
	binary.BigEndian.PutUint16(fmt[0:], 1)
	binary.BigEndian.PutUint16(fmt[2:], channels)
	binary.BigEndian.PutUint32(fmt[4:], 44100)
	binary.BigEndian.PutUint32(fmt[8:], uint32(channels)*44100)
	binary.BigEndian.PutUint16(fmt[12:], channels)
	fmt[14] = 0
	fmt[15] = 8
	out := make([]byte, 12, 12+8+len(fmt)+8+len(data)+1)
	copy(out, "RIFX")
	copy(out[8:], "WAVE")
	out = append(out, "fmt "...)
	chunk := make([]byte, 4)
	binary.BigEndian.PutUint32(chunk, uint32(len(fmt)))
	out = append(out, chunk...)
	out = append(out, fmt...)
	out = append(out, "data"...)
	binary.BigEndian.PutUint32(chunk, uint32(len(data)))
	out = append(out, chunk...)
	out = append(out, data...)
	if len(data)%2 != 0 {
		out = append(out, 0)
	}
	binary.BigEndian.PutUint32(out[4:], uint32(len(out)-8))
	return out
}

func TestInspectRIFXPCM8BoundedProfile(t *testing.T) {
	valid := rifxPCM8Fixture(1, []byte{128, 128, 128, 128})
	wrongCodec := append([]byte(nil), valid...)
	binary.BigEndian.PutUint16(wrongCodec[20:], 3)
	binary.BigEndian.PutUint32(wrongCodec[4:], uint32(len(wrongCodec)-8))
	badExtent := append([]byte(nil), valid...)
	binary.BigEndian.PutUint32(badExtent[4:], uint32(len(badExtent)))
	extraChunk := append([]byte(nil), valid[:len(valid)-4]...)
	extraChunk = append(extraChunk, []byte("JUNK\x00\x00\x00\x00")...)
	binary.BigEndian.PutUint32(extraChunk[4:], uint32(len(extraChunk)-8))
	oddData := rifxPCM8Fixture(2, []byte{128, 128, 128})

	cases := []struct {
		name string
		data []byte
		want bool
	}{{"valid", valid, true}, {"wrong_codec", wrongCodec, false}, {"inconsistent_riff_extent", badExtent, false}, {"extra_chunk", extraChunk, false}, {"channel_misaligned_data", oddData, false}, {"truncated", valid[:len(valid)-1], false}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audio.rifx")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			err = inspectRIFXPCM8(context.Background(), f, int64(len(tc.data)))
			if tc.want && err != nil {
				t.Fatalf("valid profile rejected: %v", err)
			}
			if !tc.want && err == nil {
				t.Fatal("unsafe or unsupported profile accepted")
			}
		})
	}
}
