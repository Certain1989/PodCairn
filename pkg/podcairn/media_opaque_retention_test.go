package podcairn

import (
	"bytes"
	"database/sql"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A valid audio stream with bounded metadata must not require every metadata
// field or image type to be understood merely to retain the original. Under
// the owner rule, publisher artwork in another image type and unknown
// attributes are delivered; over-long notes are still retained privately.
func TestOpaquePublisherMetadataNative(t *testing.T) {
	for _, tc := range []struct {
		file, mime, reason string
		public             bool
	}{
		{"long.flac", "audio/flac", "unqualified-media-metadata", false},
		{"picture.flac", "audio/flac", "", true},
		{"long.m4a", "audio/mp4", "unqualified-media-metadata", false},
		{"opaque.wma", "audio/x-ms-wma", "", true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			input := filepath.Join(dir, tc.file)
			notes := strings.Repeat("Ordinary synthetic long publisher notes. ", maxMediaTextBytes/40)
			// More text than one command argument can hold.
			described := filepath.Join(dir, "notes.txt")
			catMust(t, os.WriteFile(described, []byte(";FFMETADATA1\ndescription="+notes+"\n"), 0600))
			if tc.file == "picture.flac" {
				mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "flac", input)
				art := filepath.Join(dir, "art.gif")
				f, e := os.Create(art)
				catMust(t, e)
				catMust(t, gif.Encode(f, image.NewPaletted(image.Rect(0, 0, 8, 8), color.Palette{color.Black, color.White}), nil))
				catMust(t, f.Close())
				mediaTool(t, "metaflac", "--import-picture-from="+art, input)
			} else if tc.file == "opaque.wma" {
				mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "wmav2", "-metadata", "synthetic-opaque=Ordinary publisher value", input)
			} else if tc.file == "long.flac" {
				mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-i", described, "-map_metadata", "1", "-c:a", "flac", input)
			} else {
				mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-i", described, "-map_metadata", "1", "-c:a", "aac", input)
			}
			raw, e := os.ReadFile(input)
			catMust(t, e)
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			// The item GUID is a private identifier; keep it out of the tags.
			item := sampleItem("retention-item", "Opaque metadata", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.file)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected == tc.public {
				t.Fatalf("protected=%t, want %t", v.protected, !tc.public)
			}
			if tc.public {
				repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
				return
			}
			out := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
				t.Fatal("audio changed")
			}
			summary, e := summarizeCatalogue(ctx, r.catalogue, testPodcastID, true)
			catMust(t, e)
			if len(summary.rows) != 1 || summary.rows[0].ProtectedReason != tc.reason {
				t.Fatalf("missing qualification diagnostic: %+v", summary.rows)
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/settings/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 0)
			code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code == 200 {
				t.Fatal("protected bytes distributed")
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
		})
	}
}
