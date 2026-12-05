package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

const flacMaskKey = "WAVEFORMATEXTENSIBLE_CHANNEL_MASK="

// Generate actual encoded audio independently of the parser and the runtime
// decoder. In Matroska the encoder writes the layout in FLAC CodecPrivate.
func encodedFLACLayout(t *testing.T, name, channels, mask string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1", "-ac", channels, "-c:a", "flac", "-metadata", flacMaskKey + mask}
	if filepath.Ext(name) == ".mka" {
		// Negative controls edit the technical comment without changing its
		// length; omit optional EBML CRC so they exercise the mask itself.
		args = append(args, "-write_crc32", "0")
	}
	mediaTool(t, "ffmpeg", append(args, path)...)
	b, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Contains(b, []byte(flacMaskKey+mask)) {
		t.Fatal("fixture missing FLAC mask")
	}
	if filepath.Ext(name) == ".mka" {
		// Confirm the mask is in the actual FLAC configuration, not merely
		// in a separate Matroska text tag. Negative controls edit this block.
		at := bytes.Index(b, []byte("fLaC"))
		if at < 0 {
			t.Fatal("fixture missing FLAC CodecPrivate")
		}
		blocks := b[at+4:]
		found := false
		for len(blocks) >= 4 {
			kind := blocks[0]
			n := int(blocks[1])<<16 | int(blocks[2])<<8 | int(blocks[3])
			blocks = blocks[4:]
			if n > len(blocks) {
				t.Fatal("truncated CodecPrivate fixture")
			}
			if kind&127 == 4 && bytes.Contains(blocks[:n], []byte(flacMaskKey+mask)) {
				found = true
			}
			blocks = blocks[n:]
			if kind&128 != 0 {
				break
			}
		}
		if !found {
			t.Fatal("fixture missing mask inside FLAC CodecPrivate")
		}
	}
	return b
}

func changeFLACMask(t *testing.T, raw []byte, name, old, replacement string) []byte {
	t.Helper()
	if len(old) != len(replacement) {
		t.Fatal("mask length changed")
	}
	b := bytes.Replace(raw, []byte(flacMaskKey+old), []byte(flacMaskKey+replacement), 1)
	if bytes.Equal(b, raw) {
		t.Fatal("mask not changed")
	}
	if filepath.Ext(name) == ".oga" {
		for pos := 0; pos < len(b); {
			end := pos + 27 + int(b[pos+26])
			for _, lace := range b[pos+27 : end] {
				end += int(lace)
			}
			clear(b[pos+22 : pos+26])
			binary.LittleEndian.PutUint32(b[pos+22:], oggCRC(b[pos:end]))
			pos = end
		}
	}
	return b
}

func TestFLACContainerLayoutPublication(t *testing.T) {
	for _, format := range []struct{ name, mime string }{
		{"surround.flac", "audio/flac"},
		{"surround.oga", "audio/ogg"},
		{"surround.mka", "audio/x-matroska"},
	} {
		t.Run(format.name, func(t *testing.T) {
			raw := encodedFLACLayout(t, format.name, "6", "0x3f")
			for _, tc := range []struct {
				name, mask string
				protected  bool
			}{
				{"valid", "0x3f", false},
				{"wrong-count", "0x03", true},
				{"malformed", "0xzz", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					data := raw
					if tc.protected {
						data = changeFLACMask(t, raw, format.name, "0x3f", tc.mask)
					}
					checkFLACLayoutPublication(t, format.name, format.mime, data, tc.protected)
				})
			}
		})
	}
}

func checkFLACLayoutPublication(t *testing.T, name, mime string, raw []byte, protected bool) {
	t.Helper()
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("layout", "Synthetic layout", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+name)
	item.Enclosure.Type = mime
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, mime), nil }), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected != protected {
		t.Fatalf("protected=%t want %t", v.protected, protected)
	}
	out := filepath.Join(media, v.folder, v.name)
	if protected {
		out = filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
	}
	repairBytes(t, out, raw)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	scope := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, scope, "enable", "", 303)
	cred := g.action(t, scope, "create", "", 200)
	resource := "/archive/" + testPodcastID + "/media/" + j.id
	if protected {
		summary, e := summarizeCatalogue(ctx, r.catalogue, testPodcastID, true)
		catMust(t, e)
		if len(summary.rows) != 1 || summary.rows[0].ProtectedReason != "unqualified-media-metadata" {
			t.Fatal("unexpected private retention evidence")
		}
		g.feed(t, testPodcastID, cred, 0)
		code, _, body := g.exchange(t, "GET", resource, cred, nil, nil)
		if code != 404 || bytes.Equal(body, raw) {
			t.Fatalf("protected audio response: %d", code)
		}
		return
	}
	input := filepath.Join(t.TempDir(), name)
	catMust(t, os.WriteFile(input, raw, 0600))
	pcm := decodedPCM(t, input)
	if len(pcm) == 0 || !bytes.Equal(pcm, decodedPCM(t, out)) {
		t.Fatal("decoded audio changed")
	}
	g.feed(t, testPodcastID, cred, 1)
	code, _, body := g.exchange(t, "GET", resource, cred, nil, nil)
	if code != 200 || !bytes.Equal(body, raw) {
		t.Fatalf("qualified audio response: %d", code)
	}
	code, _, _ = g.exchange(t, "GET", resource, rssTestCredential{}, nil, nil)
	if code != 401 {
		t.Fatalf("unauthenticated audio response: %d", code)
	}
}

func TestFLACLogicalStreamLayoutEvidence(t *testing.T) {
	six := encodedFLACLayout(t, "six.oga", "6", "0x3f")
	stereo := encodedFLACLayout(t, "two.oga", "2", "0x03")
	// Distinct serial numbers are a required part of chained Ogg framing.
	if bytes.Equal(six[14:18], stereo[14:18]) {
		t.Fatal("duplicate synthetic Ogg serial")
	}
	for _, tc := range []struct {
		name   string
		second []byte
		want   error
	}{
		{"per-stream-layout", stereo, nil},
		{"cannot-reuse-first-layout", changeFLACMask(t, stereo, "two.oga", "0x03", "0x3f"), errMediaMetadata},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append(bytes.Clone(six), tc.second...)
			path := filepath.Join(t.TempDir(), "chained.oga")
			catMust(t, os.WriteFile(path, raw, 0600))
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
			_, e = inspectOgg(context.Background(), f, int64(len(raw)), &meta)
			if !errors.Is(e, tc.want) {
				t.Fatalf("stream qualification: %v want %v", e, tc.want)
			}
		})
	}
	// A non-FLAC comment must not become qualified just because an earlier
	// FLAC block used this same valid layout.
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	p := passthroughMetadata{ctx: context.Background(), meta: &meta}
	catMust(t, p.comment("WAVEFORMATEXTENSIBLE_CHANNEL_MASK", "0x3f", 6))
	if !errors.Is(p.comment("WAVEFORMATEXTENSIBLE_CHANNEL_MASK", "0x3f", 0), errMediaMetadata) {
		t.Fatal("non-FLAC technical mask admitted")
	}
	// Six set bits, but one is outside the defined speaker layout. A
	// matching population count alone is not sufficient disclosure evidence.
	if !errors.Is(p.comment("WAVEFORMATEXTENSIBLE_CHANNEL_MASK", "0x4001f", 6), errMediaMetadata) {
		t.Fatal("unknown speaker position admitted")
	}
}
