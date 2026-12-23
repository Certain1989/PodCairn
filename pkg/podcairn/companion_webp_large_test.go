package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"image"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestLargeWebPCompanionNative(t *testing.T) {
	ctx := t.Context()
	// A deterministic noise image gives a genuinely large, independently
	// encoded lossless WebP, not an arbitrary payload appended to an image.
	dir := t.TempDir()
	ppm := filepath.Join(dir, "noise.ppm")
	encoded := filepath.Join(dir, "noise.webp")
	pixels := make([]byte, 2048*2048*3)
	_, e := rand.New(rand.NewSource(42)).Read(pixels)
	catMust(t, e)
	catMust(t, os.WriteFile(ppm, append([]byte("P6\n2048 2048\n255\n"), pixels...), 0600))
	mediaTool(t, "ffmpeg", "-v", "error", "-i", ppm, "-frames:v", "1", "-c:v", "libwebp", "-lossless", "1", "-compression_level", "0", encoded)
	original, e := os.ReadFile(encoded)
	catMust(t, e)
	if int64(len(original)) <= maxCompanionBytes {
		t.Fatalf("fixture is not large: %d", len(original))
	}
	decoded := mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", encoded, "-frames:v", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	if !bytes.Equal(decoded, pixels) {
		t.Fatal("independent WebP decoder disagrees")
	}
	r, media := companionPendingFixture(t, `<itunes:image xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" href="https://example.invalid/art.webp"/>`)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		return syntheticResponse(req, original, "image/webp"), nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	catalogueCount(t, r.catalogue, "companion_files", 1)
	var id, hash string
	var size int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256,f.size FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.kind='artwork'`).Scan(&id, &hash, &size)
	}))
	repairBytes(t, filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id)), original)
	if size != int64(len(original)) || hash != catalogueDigest(original) {
		t.Fatal("wrong original proof")
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || !bytes.Contains(body, []byte("/asset/"+id+`"`)) {
		t.Fatal("artwork not advertised", code)
	}
	code, header, shown := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
	im, kind, e := image.Decode(bytes.NewReader(shown))
	if code != 200 || header.Get("Content-Type") != "image/jpeg" || e != nil || kind != "jpeg" || im.Bounds().Dx() != 2048 {
		t.Fatal("no clean copy of the WebP artwork", code, kind, e)
	}
	// Framing and declared extents are checked without allocating the body.
	for _, b := range [][]byte{original[:len(original)-1], append([]byte(nil), original...)} {
		if len(b) == len(original) {
			binary.LittleEndian.PutUint32(b[16:20], 0xffffffff)
		}
		if inspectWebPStillReader(ctx, bytes.NewReader(b), int64(len(b))) == nil {
			t.Fatal("invalid WebP extent accepted")
		}
	}
}
