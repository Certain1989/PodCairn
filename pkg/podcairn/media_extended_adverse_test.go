package podcairn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestExtendedMediaRejectsMalformedOriginals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		mutate func([]byte) []byte
	}{
		{"truncated-rf64.wav", []string{"-c:a", "pcm_s16le", "-rf64", "always"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"truncated.w64", []string{"-c:a", "pcm_s16le", "-f", "w64"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"oversized-chunk.w64", []string{"-c:a", "pcm_s16le", "-f", "w64"}, func(b []byte) []byte { binary.LittleEndian.PutUint64(b[56:64], ^uint64(0)); return b }},
		{"wrong-guid.w64", []string{"-c:a", "pcm_s16le", "-f", "w64"}, func(b []byte) []byte { b[31] ^= 1; return b }},
		{"corrupt.tta", []string{"-c:a", "tta"}, func(b []byte) []byte {
			// Damage encoded frame bytes, not just an optional metadata tag.
			b[100] ^= 1
			return b
		}},
		{"truncated.mp2", []string{"-c:a", "mp2"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"truncated.au", []string{"-c:a", "pcm_mulaw"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"corrupt.oga", []string{"-c:a", "flac", "-f", "ogg"}, func(b []byte) []byte { b[len(b)-1] ^= 1; return b }},
		{"truncated.wv", []string{"-c:a", "wavpack"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"truncated.webm", []string{"-c:a", "libopus"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"corrupt.mka", []string{"-c:a", "libopus"}, func(b []byte) []byte { b[len(b)-1] ^= 1; return b }},
		{"corrupt-flac.mka", []string{"-c:a", "flac"}, func(b []byte) []byte { b[len(b)-1] ^= 1; return b }},
		{"truncated-pcm.mka", []string{"-c:a", "pcm_s16le"}, func(b []byte) []byte { return b[:len(b)-1] }},
		{"corrupt.wav", []string{"-c:a", "adpcm_ima_wav"}, func(b []byte) []byte {
			at := bytes.Index(b, []byte("data"))
			if at < 0 || at+12 > len(b) {
				return nil
			}
			b[at+10] = 255
			return b
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, tc.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1"}, tc.args...)
			mediaTool(t, "ffmpeg", append(args, input)...)
			b, e := os.ReadFile(input)
			catMust(t, e)
			b = tc.mutate(b)
			if len(b) == 0 {
				t.Fatal("fixture mutation failed")
			}
			catMust(t, os.WriteFile(input, b, 0600))
			f, e := os.Open(input)
			catMust(t, e)
			defer f.Close()
			for _, protected := range []bool{false, true} {
				m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, retentionOnly: protected}
				if q, e := inspectCatalogueMedia(context.Background(), f, int64(len(b)), mediaGeneric, catalogueJob{meta: m}); e == nil {
					t.Fatalf("malformed media admitted: %+v, protected=%t", q, protected)
				}
			}
		})
	}
}

func TestExtendedMediaMetadataProtection(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"indexed.m4a", []string{"-c:a", "aac", "-movflags", "use_metadata_tags"}},
		{"tagged.wv", []string{"-c:a", "wavpack"}},
		{"tagged.webm", []string{"-c:a", "libopus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), tc.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1"}, tc.args...)
			mediaTool(t, "ffmpeg", append(args, "-metadata", "title=synthetic-private-token", input)...)
			f, e := os.Open(input)
			catMust(t, e)
			defer f.Close()
			st, e := f.Stat()
			catMust(t, e)
			m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"synthetic-private-token"}}
			if _, e = inspectCatalogueMedia(context.Background(), f, st.Size(), mediaGeneric, catalogueJob{meta: m}); e == nil {
				t.Fatal("known private metadata exposed")
			}
			m.retentionOnly = true
			if _, e = inspectCatalogueMedia(context.Background(), f, st.Size(), mediaGeneric, catalogueJob{meta: m}); e != nil {
				t.Fatal("valid original not retained privately", e)
			}
		})
	}
}

func TestMediaQualificationDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{errMediaMetadata, "unqualified-media-metadata"},
		{errMediaPicture, "unqualified-embedded-artwork"},
		{errMediaCodec, "unqualified-media-codec"},
		{errMediaPrivacy, "unqualified-media-disclosure"},
		{errMediaInspectionLimit, "media-inspection-limit"},
	} {
		if !errors.Is(tc.err, errMediaHeld) || failureReason(tc.err) != tc.code || !requalifiable(tc.code) {
			t.Fatalf("diagnostic cannot be safely requalified: %s", tc.code)
		}
	}
}
