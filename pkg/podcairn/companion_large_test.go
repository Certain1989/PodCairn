package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A document that exceeds the old 5 MiB limit must survive actual acquisition,
// hashing, physical and logical backups and restoration without truncation.
func TestLargeCompanionBackupRestore(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>large-transcript</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain" language="en"/></item></channel></rss>`
	feed, e := ParseFeed([]byte(xml))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	// Exercise the former exact inline limit through the owned-file lifecycle.
	line := []byte("Ordinary synthetic transcript text.\n")
	original := bytes.Repeat(line, int(maxCompanionBytes)/len(line)+1)[:maxCompanionBytes]
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/transcript.txt" {
			return syntheticResponse(req, original, "text/plain"), nil
		}
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		t.Fatal("unexpected request")
		return nil, nil
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if done {
		t.Fatal("transcript not acquired")
	}
	check := func(r *archiveRoots) {
		t.Helper()
		var id, hash, state string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT asset_id,sha256,state FROM companion_assets WHERE kind='transcript' AND storage_kind='file'`).Scan(&id, &hash, &state)
		}))
		if state != "retained" || hash != catalogueDigest(original) || !bytes.Equal(testCompanionOriginal(t, r, id), original) {
			t.Fatal("companion lost or truncated")
		}
	}
	check(r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		check(rest)
		catMust(t, rest.Close())
	}
}

// The RSS working-set ceiling is not a lifetime storage quota. A large
// historical catalogue must not discard new publisher material, nor make
// an otherwise small feed fail because of non-deliverable episodes.
func TestCompanionRetentionBeyondRSSWorkingSet(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	body := []byte("Synthetic historical note")
	latest := []byte("New show notes")
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?) INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) SELECT printf('%064x',n),?,?,'notes',printf('inline:synthetic-%d',n),'text/plain','',0,0,'retained','inline',?,? FROM seq`, maxRSSCompanionRefs, testPodcastID, testEpisodeID, body, catalogueDigest(body))
		if e != nil {
			return e
		}
		return recordCompanion(ctx, tx, newCompanionBatch(), testPodcastID, "", 0, 0, "https://example.invalid/feed", companionDeclaration{Kind: "notes", MIME: "text/plain"}, "", latest)
	}))
	catalogueCount(t, r.catalogue, "companion_assets", maxRSSCompanionRefs+1)
	catalogueCount(t, r.catalogue, "companion_limits", 0)
	refs, e := loadCompanionRSSRefs(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if len(refs) != 1 || len(refs[""]) != 1 || refs[""][0].hash != catalogueDigest(latest) {
		t.Fatal("ineligible historic rows blocked the current RSS working set")
	}
}
