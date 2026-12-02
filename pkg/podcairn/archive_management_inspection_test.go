package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProblemOverviewClearsRecordedFaults(t *testing.T) {
	ctx := context.Background()
	roots, _, episode, path, _, original, _ := upstreamRepairFixture(t)
	app := &App{Roots: roots, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	c := roots.catalogue
	status, _, e := verifyCatalogueEpisode(ctx, roots, testPodcastID, episode, 1<<30)
	catMust(t, e)
	if status != "missing" {
		t.Fatal(status)
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO upstream_retry VALUES(?,'feed',1,?)`, testPodcastID, time.Now().Add(time.Hour).Unix())
		return e
	}))
	app.Heartbeat.Fail(testPodcastID)
	view := func(issue string) problemOverview {
		t.Helper()
		v, e := readProblemOverview(ctx, app, issue, "")
		catMust(t, e)
		return v
	}
	count := func(v problemOverview, key string) int {
		t.Helper()
		for _, x := range v.Counters {
			if x.Key == key {
				return x.Count
			}
		}
		t.Fatalf("missing category %s", key)
		return -1
	}
	v := view("missing")
	if v.Affected != 1 || v.Matching != 1 || len(v.Rows) != 1 || count(v, "missing") != 1 || count(v, "refresh") != 1 {
		t.Fatalf("incorrect current problems: %+v", v)
	}
	f, e := parseExplorer(url.Values{"integrity": {"Missing"}})
	catMust(t, e)
	x, e := readArchiveExplorer(ctx, c, f)
	catMust(t, e)
	if x.Total != count(v, "missing") || len(x.Rows) != 1 || x.Rows[0].ID != episode {
		t.Fatal("drill-down count mismatch")
	}
	// The process-local failure is not durable, but retry evidence is.
	app.Heartbeat = NewPollHeartbeat()
	v = view("refresh")
	if count(v, "refresh") != 1 || !v.Rows[0].FeedRetry || v.Rows[0].Polled {
		t.Fatal("lost recorded retry after restart")
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	response := request(h, protectedRequest("GET", "/problems?issue=missing", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), "Missing audio") || !strings.Contains(response.Body.String(), "integrity=Missing") || strings.Contains(response.Body.String(), "synthetic-private-value") {
		t.Fatal(response.Code, response.Body.String())
	}
	// Restore the exact original on the synthetic test filesystem and verify it.
	catMust(t, os.WriteFile(path, original, 0600))
	status, _, e = verifyCatalogueEpisode(ctx, roots, testPodcastID, episode, 1<<30)
	catMust(t, e)
	if status != "verified" {
		t.Fatal(status)
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM upstream_retry WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	app.Heartbeat.Mark(testPodcastID, time.Now().UTC())
	v = view("missing")
	if count(v, "missing") != 0 || v.Matching != 0 || count(v, "refresh") != 0 {
		t.Fatal("resolved conditions still active", v)
	}
}

func TestEpisodeInspectionMaterialEvidenceAndPrivacy(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	safe := []byte("<p>Music and history</p><script>unsafe-script</script>")
	private := []byte("Private synthetic-secret")
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET source_url='https://example.invalid/feed?token=synthetic-secret' WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET title='Episode inspection',description='<p>Public description</p>' WHERE episode_id=?`, testEpisodeID); e != nil {
			return e
		}
		for i := 1; i <= 22; i++ {
			body := safe
			if i == 2 {
				body = private
			}
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,body,sha256) VALUES(?,?,?,'notes',?,'text/html','',0,0,'retained',?,?)`, fmt.Sprintf("%064x", i), testPodcastID, testEpisodeID, fmt.Sprintf("inline:notes:description:%d", i), body, catalogueDigest(body)); e != nil {
				return e
			}
		}
		// Retained note with an inconsistent digest must not be presented as qualified.
		_, e := tx.Exec(`UPDATE companion_assets SET body=CAST('damaged synthetic note' AS BLOB) WHERE asset_id=?`, fmt.Sprintf("%064x", 3))
		return e
	}))
	var before, after bytes.Buffer
	catMust(t, exportLogical(ctx, c, &before))
	v, e := readEpisodeInspection(ctx, c, testPodcastID, testEpisodeID, "")
	catMust(t, e)
	if len(v.Materials) != 20 || v.Next == "" || v.Materials[0].Note != "Music and history" || v.Materials[1].Note != "" || v.Materials[2].Note != "" || !strings.Contains(v.Materials[2].Integrity, "Digest mismatch") {
		t.Fatalf("unexpected material evidence: %+v", v.Materials[:3])
	}
	w, e := readEpisodeInspection(ctx, c, testPodcastID, testEpisodeID, v.Next)
	catMust(t, e)
	if len(w.Materials) != 2 || w.Next != "" {
		t.Fatal("inventory truncated", len(w.Materials), w.Next)
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	path := "/podcasts/" + publicID(testPodcastID) + "/episode/" + testEpisodeID
	r := request(h, protectedRequest("GET", path, nil))
	if r.Code != 200 || !strings.Contains(r.Body.String(), "Music and history") || strings.Contains(r.Body.String(), "synthetic-secret") || strings.Contains(r.Body.String(), "unsafe-script") || strings.Contains(r.Body.String(), "damaged synthetic note") {
		t.Fatal(r.Code, r.Body.String())
	}
	catMust(t, exportLogical(ctx, c, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) || len(app.scheduler.queue) != 0 {
		t.Fatal("inspection mutated archive")
	}
}
