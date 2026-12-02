package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Synthetic independent libwavpack 5.8.1 encoder output: 1 second of two
// sine tones (440/731 Hz), 24 kHz mono signed 16-bit, 2.5 bits/sample hybrid
// and optional correction stream. No downloaded publisher material.
func TestHybridWavPackNative(t *testing.T) {
	ctx := context.Background()
	read := func(name string) []byte {
		t.Helper()
		b, e := os.ReadFile("testdata/media/" + name + ".b64")
		catMust(t, e)
		raw, e := base64.StdEncoding.DecodeString(string(b))
		catMust(t, e)
		return raw
	}
	raw := read("hybrid.wv")
	correction := read("hybrid.wvc")
	input := filepath.Join(t.TempDir(), "hybrid.wv")
	catMust(t, os.WriteFile(input, raw, 0600))
	pcm := decodedPCM(t, input)
	if len(pcm) != 48000 {
		t.Fatalf("decoded sample length %d", len(pcm))
	}
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("hybrid", "Hybrid WavPack", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/hybrid.wv")
	item.Enclosure.Type = "audio/x-wavpack"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/hybrid.wv" {
			t.Fatal("guessed undeclared companion")
		}
		return syntheticResponse(req, raw, "audio/x-wavpack"), nil
	})
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("ordinary hybrid enclosure protected")
	}
	out := filepath.Join(media, v.folder, v.name)
	repairBytes(t, out, raw)
	if !bytes.Equal(pcm, decodedPCM(t, out)) {
		t.Fatal("audio changed")
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	code, _, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
	if code != 200 || !bytes.Equal(delivered, raw) {
		t.Fatal("delivery changed", code)
	}
	catMust(t, os.Remove(out))
	preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
	catMust(t, e)
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, out, raw)
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)-32] ^= 1
	for _, b := range [][]byte{correction, corrupt, raw[:len(raw)-1]} {
		catMust(t, os.WriteFile(input, b, 0600))
		f, e := os.Open(input)
		catMust(t, e)
		for _, protected := range []bool{false, true} {
			m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, retentionOnly: protected}
			if e = inspectWavPack(ctx, f, int64(len(b)), &m); e == nil {
				t.Fatal("invalid or correction-only stream admitted")
			}
		}
		catMust(t, f.Close())
	}
}
