package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The explicitly ordered declaration deletion is only catalogue finalization.
// A failure after that statement must roll back every affected association;
// the durable journal still authorizes a restart, not an unrelated archive.
func TestDeletionDeclarationCascadeRollback(t *testing.T) {
	ctx := context.Background()
	r, media := rssScaleArchive(t, 3, 2)
	config := filepath.Join(filepath.Dir(media), "config")
	c := r.catalogue
	// One pending episode declaration and one pending show declaration in
	// addition to the six retained, physically present transcript versions.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		for i, ep := range []any{fmt.Sprintf("%032x", 1), nil} {
			asset := fmt.Sprintf("%064x", 80000+i)
			key := fmt.Sprintf("%064x", 90000+i)
			kind := "transcript"
			mime := "text/plain"
			if ep == nil {
				kind, mime = "artwork", "image/png"
			}
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state) VALUES(?,?,?,?,?,?, '',0,0,'pending')`, asset, testPodcastID, ep, kind, "https://example.invalid/pending", mime); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO companion_declarations(declaration_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation) VALUES(?,?,?,?,?,?,?,'',0,0)`, asset, key, testPodcastID, ep, kind, "https://example.invalid/pending", mime); e != nil {
				return e
			}
		}
		return nil
	}))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	text := []byte("Unrelated original transcript.\n")
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/other-feed":
			return syntheticResponse(req, []byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Other archive</title><item><title>Other episode</title><guid>other-episode</guid><enclosure url="https://example.invalid/other.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/other.txt" type="text/plain"/></item></channel></rss>`), "application/rss+xml"), nil
		case "/other.mp3":
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		case "/other.txt":
			return syntheticResponse(req, text, "text/plain"), nil
		}
		return nil, errors.New("unexpected synthetic request")
	})
	other, e := createCatalogueSubscription(ctx, r, client, "https://example.invalid/other-feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, c, other)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	_, e = acquireCompanion(ctx, r, client, other, newPassBudget(media))
	catMust(t, e)
	var otherAsset string
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_assets WHERE podcast_id=? AND state='retained' AND kind='transcript'`, other).Scan(&otherAsset)
	}))
	counts := func(c *catalogue, id string) []int {
		t.Helper()
		var out []int
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			for _, table := range []string{"episodes", "companion_assets", "companion_declarations", "companion_version_links", "companion_versions"} {
				var n int
				if e := q.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE podcast_id=?`, id).Scan(&n); e != nil {
					return e
				}
				out = append(out, n)
			}
			var n int
			if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=?`, id).Scan(&n); e != nil {
				return e
			}
			out = append(out, n)
			return nil
		}))
		return out
	}
	before, otherBefore := counts(c, testPodcastID), counts(c, other)
	if !slices.Equal(before, []int{3, 8, 8, 6, 6, 6}) || otherBefore[0] != 1 || otherBefore[5] != 1 {
		t.Fatal("fixture did not exercise retained and pending relationships", before, otherBefore)
	}
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	if e = beginConfirmedDeletion(ctx, r, testPodcastID, m.Generation, 3, false, 5); !errors.Is(e, errSettings) {
		t.Fatal("wrong companion count accepted", e)
	}
	catMust(t, beginConfirmedDeletion(ctx, r, testPodcastID, m.Generation, 3, false, 6))
	interrupted := errors.New("synthetic final catalogue interruption")
	done, e := processDeletion(ctx, r, testPodcastID, func(step string) error {
		if step == "deletion-declarations-removed" {
			return interrupted
		}
		return nil
	})
	if done || !errors.Is(e, interrupted) {
		t.Fatal("final catalogue interruption was not reached", done, e)
	}
	if !slices.Equal(counts(c, testPodcastID), before) || !slices.Equal(counts(c, other), otherBefore) {
		t.Fatal("partial cascade committed")
	}
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		var phase string
		var n int
		if e := q.QueryRowContext(ctx, `SELECT phase FROM deletion_intents WHERE podcast_id=?`, testPodcastID).Scan(&phase); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, `SELECT count(*) FROM deletion_files WHERE podcast_id=? AND phase='removed'`, testPodcastID).Scan(&n); e != nil {
			return e
		}
		if phase != "catalogue" || n != 9 {
			return fmt.Errorf("durable deletion authorization: %s %d", phase, n)
		}
		return nil
	}))
	catMust(t, c.fullIntegrity(ctx))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	c = r.catalogue
	done, e = processDeletion(ctx, r, testPodcastID, nil)
	catMust(t, e)
	if !done {
		t.Fatal("restart did not complete authorized deletion")
	}
	if !slices.Equal(counts(c, testPodcastID), []int{0, 0, 0, 0, 0, 0}) || !slices.Equal(counts(c, other), otherBefore) {
		t.Fatal("deletion incomplete or crossed archive scope")
	}
	catalogueCount(t, c, "podcasts", 1)
	catalogueCount(t, c, "deletion_intents", 0)
	catalogueCount(t, c, "deletion_files", 0)
	if _, e = os.Stat(filepath.Join(media, "Example")); !os.IsNotExist(e) {
		t.Fatal("approved public directory remains", e)
	}
	if _, e = os.Stat(filepath.Join(media, archivePrivate, protectedFolder(testPodcastID))); !os.IsNotExist(e) {
		t.Fatal("approved private directory remains", e)
	}
	// The unrelated archive remains byte-identical and qualified.
	status, n, e := verifyCatalogueEpisode(ctx, r, other, j.id, 1<<30)
	catMust(t, e)
	if status != "verified" || n != int64(len(raw)) {
		t.Fatal("unrelated original changed", status, n)
	}
	status, n, e = verifyCompanion(ctx, r, other, otherAsset, 1<<30)
	catMust(t, e)
	if status != "verified" || n != int64(len(text)) {
		t.Fatal("unrelated companion changed", status, n)
	}
	catMust(t, c.fullIntegrity(ctx))
}
