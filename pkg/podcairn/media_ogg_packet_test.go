package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestOpusPacketEnvelope(t *testing.T) {
	for _, tc := range []struct {
		b       []byte
		samples uint64
	}{
		{[]byte{0, 1}, 480}, {[]byte{1, 1, 2}, 960}, {[]byte{2, 1, 1, 2}, 960}, {[]byte{3, 2, 1, 2}, 960}, {[]byte{3, 0x82, 1, 1, 2}, 960}, {[]byte{3, 0x42, 1, 1, 2, 0}, 960},
		{nil, 0}, {[]byte{1, 1}, 0}, {[]byte{2, 252}, 0}, {[]byte{2, 9, 1}, 0}, {[]byte{3, 0}, 0}, {[]byte{27, 3}, 0}, {[]byte{3, 0x42, 1, 1, 2, 9}, 0}, {[]byte{3, 0x42, 255}, 0},
	} {
		got, ok := opusPacketSamples(tc.b)
		if got != tc.samples || ok != (tc.samples != 0) {
			t.Fatalf("packet %x: got %d %v, want %d", tc.b, got, ok, tc.samples)
		}
	}
}

func FuzzOpusPacketEnvelope(f *testing.F) {
	f.Add([]byte{3, 0x82, 1, 1, 2})
	f.Add([]byte{3, 0x42, 255})
	f.Add([]byte{0})
	f.Fuzz(func(t *testing.T, b []byte) {
		n, ok := opusPacketSamples(b)
		if ok && (n == 0 || n > 5760 || n%120 != 0) {
			t.Fatal("invalid duration")
		}
	})
}

func TestOpusCRCValidInvalidGranule(t *testing.T) {
	b, e := os.ReadFile("testdata/media/audio.opus")
	catMust(t, e)
	// Change the EOS granule and recompute the checksum, so CRC alone cannot
	// qualify the file. All other page and packet bytes remain untouched.
	for pos := 0; pos < len(b); {
		n := int(b[pos+26])
		end := pos + 27 + n
		for _, l := range b[pos+27 : end] {
			end += int(l)
		}
		if b[pos+5]&4 != 0 {
			binary.LittleEndian.PutUint64(b[pos+6:], binary.LittleEndian.Uint64(b[pos+6:])+10000000)
			clear(b[pos+22 : pos+26])
			binary.LittleEndian.PutUint32(b[pos+22:], oggCRC(b[pos:end]))
			break
		}
		pos = end
	}
	p := filepath.Join(t.TempDir(), "bad.opus")
	catMust(t, os.WriteFile(p, b, 0600))
	file, e := os.Open(p)
	catMust(t, e)
	defer file.Close()
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	if _, e := inspectOgg(context.Background(), file, int64(len(b)), &meta); e == nil {
		t.Fatal("impossible granule admitted")
	}
}

func TestMP4ChapterOutOfDuration(t *testing.T) {
	b, e := os.ReadFile("testdata/media/chapters.m4b")
	catMust(t, e)
	at := bytes.Index(b, []byte("chpl"))
	if at < 0 {
		t.Fatal("chapter fixture missing")
	}
	p := at + 8
	if b[at+4] == 1 {
		p += 4
	}
	if b[p] == 0 {
		t.Fatal("empty chapter fixture")
	}
	count := int(b[p])
	p++
	for range count - 1 {
		p += 9 + int(b[p+8])
	}
	binary.BigEndian.PutUint64(b[p:], ^uint64(0))
	path := filepath.Join(t.TempDir(), "bad.m4b")
	catMust(t, os.WriteFile(path, b, 0600))
	f, e := os.Open(path)
	catMust(t, e)
	defer f.Close()
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	if _, e := inspectMP4(context.Background(), f, int64(len(b)), &meta); e == nil {
		t.Fatal("impossible chapter admitted")
	}
}
