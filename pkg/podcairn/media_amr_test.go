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

// Synthetic independent libopencore-amrnb 0.1.6 and libvo-amrwbenc 0.1.3
// encodings of one second of 440 Hz mono signed PCM, 8/16 kHz, cycling every
// ordinary speech mode on successive 20 ms frames, DTX disabled. The fixture
// is not a hand-built valid header around arbitrary payload.
func TestAMRNative(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		wide       bool
		size       int
	}{{"speech.amr", "audio/amr", false, 16000}, {"speech.awb", "audio/amr-wb", true, 32000}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			encoded, e := os.ReadFile("testdata/media/" + tc.name + ".b64")
			catMust(t, e)
			raw, e := base64.StdEncoding.DecodeString(string(encoded))
			catMust(t, e)
			input := filepath.Join(t.TempDir(), tc.name)
			catMust(t, os.WriteFile(input, raw, 0600))
			pcm := decodedPCM(t, input)
			if len(pcm) != tc.size {
				t.Fatal("wrong decoded duration", len(pcm))
			}
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("amr", "Speech", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.name)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("metadata-free AMR unnecessarily protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(pcm, decodedPCM(t, out)) {
				t.Fatal("decoded speech changed")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, h, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || h.Get("Content-Type") != tc.mime || !bytes.Equal(b, raw) {
				t.Fatal("original delivery", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
			corrupt := bytes.Clone(raw)
			n := 6
			if tc.wide {
				n = 9
			}
			corrupt[n] = 0x7c // no data cannot consume speech bytes
			for _, b := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), 0x80), corrupt, append(bytes.Clone(raw[:n]), 0x7c)} {
				catMust(t, os.WriteFile(input, b, 0600))
				f, e := os.Open(input)
				catMust(t, e)
				e = inspectAMR(ctx, f, int64(len(b)), tc.wide)
				catMust(t, f.Close())
				if e == nil {
					t.Fatal("invalid AMR stream qualified")
				}
			}
		})
	}
}
