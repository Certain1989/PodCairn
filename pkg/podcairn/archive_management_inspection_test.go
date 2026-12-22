package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProblemOverviewClearsRecordedFaults(t *testing.T) {
	ctx := t.Context()
	roots, _, episode, path, _, original, _ := upstreamRepairFixture(t)
	app := &App{Roots: roots, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	c := roots.catalogue
	status, _, e := verifyCatalogueEpisode(ctx, roots, testPodcastID, episode, 1<<30)
	catMust(t, e)
	if status != "missing" {
		t.Fatal(status)
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO upstream_retry VALUES(?,'feed',1,?)`, testPodcastID, time.Now().Add(time.Hour).UnixMilli())
		return e
	}))
	app.Heartbeat.Fail(testPodcastID, "network-or-upstream")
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
	if v.Affected != 1 || v.Matching != 1 || len(v.rows()) != 1 || count(v, "missing") != 1 || count(v, "refresh") != 1 {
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
	if count(v, "refresh") != 1 || !v.rows()[0].FeedRetry || v.rows()[0].Polled {
		t.Fatal("lost recorded retry after restart")
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	response := request(h, protectedRequest("GET", "/problems?issue=missing", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), "Missing audio") || !strings.Contains(response.Body.String(), "/repair/"+episode) || strings.Contains(response.Body.String(), "synthetic-private-value") {
		t.Fatal(response.Code, response.Body.String())
	}
	// Restore the exact original on the synthetic test filesystem and verify it.
	catMust(t, os.WriteFile(path, original, os.FileMode(roots.permissions.fileMode(false))))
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
	ctx := t.Context()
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
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,'notes',?,'text/html','',0,0,'retained','inline',?,?)`, fmt.Sprintf("%064x", i), testPodcastID, testEpisodeID, fmt.Sprintf("inline:notes:description:%d", i), body, catalogueDigest(body)); e != nil {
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
	for _, text := range []string{`id="episode-evidence"`, `Technical details`, `Episode ID`, testEpisodeID, `id="associated-material"`, `Extras by kind`} {
		if !strings.Contains(r.Body.String(), text) {
			t.Fatalf("inspection evidence missing %s", text)
		}
	}
	catMust(t, exportLogical(ctx, c, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) || len(app.scheduler.queue) != 0 {
		t.Fatal("inspection mutated archive")
	}
}

func TestProblemDetailExactCompanionAndRecoveryObservations(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	otherPodcast := strings.Repeat("a", 32)
	otherEpisode := strings.Repeat("b", 32)
	secondEpisode := strings.Repeat("c", 32)
	asset := func(i int) string { return fmt.Sprintf("%064x", i) }
	locator := "https://example.invalid/transcript?token=synthetic-private-problem"
	checked := time.Now().UTC()
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,'Other','other','https://other.invalid/feed','Other')`, otherPodcast); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO folder_claims VALUES('other','Other',?,'owned')`, otherPodcast); e != nil {
			return e
		}
		for _, pair := range [][2]string{{secondEpisode, testPodcastID}, {otherEpisode, otherPodcast}} {
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase) VALUES(?,?,1767225600000,'guid',?,'Synthetic episode','pending')`, pair[0], pair[1], pair[0]); e != nil {
				return e
			}
		}
		for i := 1; i <= 26; i++ {
			podcast, episode := testPodcastID, any(testEpisodeID)
			if i == 2 {
				episode = nil
			}
			if i == 3 {
				episode = secondEpisode
			}
			if i == 26 {
				podcast, episode = otherPodcast, otherEpisode
			}
			body := []byte("Synthetic transcript")
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,?,'transcript',?,'text/plain','',0,0,'retained','file',?)`, asset(i), podcast, episode, locator, catalogueDigest(body)); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, asset(i), len(body)); e != nil {
				return e
			}
			if i <= 3 || i == 26 {
				observed, status, when := catalogueDigest(body), "verified", checked.Add(-8*24*time.Hour)
				if i == 1 || i == 26 {
					observed, status, when = strings.Repeat("f", 64), "mismatch", checked
				}
				if _, e := tx.Exec(`INSERT INTO companion_file_observations VALUES(?,?,?,?)`, asset(i), observed, status, when.UnixMilli()); e != nil {
					return e
				}
			}
		}
		if _, e := tx.Exec(`INSERT INTO companion_limits VALUES(?)`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO observations(observation_id,podcast_id,episode_id,source_generation,kind,fingerprint,private_data,reason,identity_locator) VALUES(?,?,?,0,'conflict',?,X'','synthetic-private-problem',?)`, strings.Repeat("d", 32), testPodcastID, secondEpisode, strings.Repeat("d", 64), locator); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET phase='held' WHERE episode_id=?`, secondEpisode); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO intents(txn_id,episode_id,kind,phase,source_generation,generation,staged_basename,held_reason) VALUES(?,?,'acquire','acquiring',0,0,'synthetic-stage','synthetic-private-problem')`, strings.Repeat("e", 32), secondEpisode); e != nil {
			return e
		}
		return nil
	}))
	slug := publicID(testPodcastID)
	for _, tc := range []struct {
		issue string
		n     int64
	}{{"companion-damaged", 1}, {"companion-stale", 2}, {"companion-unchecked", 22}, {"incomplete", 2}, {"conflict", 1}, {"recovery", 1}, {"unknown", 0}, {"protected", 0}} {
		t.Run(tc.issue, func(t *testing.T) {
			v, e := readProblemDetail(ctx, app, slug, tc.issue, 0)
			catMust(t, e)
			if v.Total != tc.n || int64(len(v.Rows)) != min(tc.n, int64(problemPageSize)) {
				t.Fatalf("wrong observation inventory: %+v", v)
			}
			for _, r := range v.Rows {
				if strings.Contains(fmt.Sprint(r), "synthetic-private-problem") || r.Episode == otherEpisode {
					t.Fatal("wrong scope or private data", r)
				}
			}
			if tc.n > problemPageSize {
				next, e := readProblemDetail(ctx, app, slug, tc.issue, problemPageSize)
				catMust(t, e)
				if int64(len(next.Rows)) != tc.n-problemPageSize || v.Next == "" || next.Next != "" || next.Previous == "" {
					t.Fatal("wrong pagination")
				}
				seen := map[string]bool{}
				for _, r := range append(v.Rows, next.Rows...) {
					if seen[r.Asset] {
						t.Fatal("duplicate asset")
					}
					seen[r.Asset] = true
				}
			}
		})
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	overview := request(h, protectedRequest("GET", "/problems?issue=companion-damaged", nil))
	if overview.Code != 200 || !strings.Contains(overview.Body.String(), "archive="+slug+"&amp;issue=companion-damaged") {
		t.Fatal("no category detail link", overview.Code)
	}
	detail := request(h, protectedRequest("GET", problemDetailLink(slug, "companion-damaged", 0), nil))
	if detail.Code != 200 || !strings.Contains(detail.Body.String(), "?asset="+asset(1)) || strings.Contains(detail.Body.String(), "synthetic-private-problem") || strings.Contains(detail.Body.String(), asset(26)) {
		t.Fatal("incorrect detail document", detail.Code, detail.Body.String())
	}
	episode := request(h, protectedRequest("GET", "/podcasts/"+slug+"/episode/"+testEpisodeID+"?asset="+asset(1), nil))
	if episode.Code != 200 || !strings.Contains(episode.Body.String(), asset(1)) || strings.Contains(episode.Body.String(), asset(4)) {
		t.Fatal("wrong asset selection", episode.Code)
	}
	for _, target := range []string{asset(26), asset(3)} {
		response := request(h, protectedRequest("GET", "/podcasts/"+slug+"/episode/"+testEpisodeID+"?asset="+target, nil))
		if response.Code != 404 {
			t.Fatal("cross-episode asset admitted", response.Code)
		}
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM companion_file_observations WHERE asset_id=?`, asset(1))
		return e
	}))
	resolved, e := readProblemDetail(ctx, app, slug, "companion-damaged", 0)
	catMust(t, e)
	if resolved.Total != 0 {
		t.Fatal("obsolete observation remains")
	}
}

// The page must not call an original unchanged when the last check says
// something else.
func TestOriginalFileFollowsTheLastCheck(t *testing.T) {
	for integrity, unchanged := range map[string]bool{"Verified": true, "Stale": true, "Unchecked": false, "Missing": false, "Damaged": false, "Unreadable": false, "Ambiguous": false, "Held": false, "": false} {
		if got := originalFile(integrity); got == "" || strings.HasPrefix(got, "Unchanged") != unchanged {
			t.Errorf("%s: %q", integrity, got)
		}
	}
}

// The page stays available while the archive works. A busy writer used to make
// it start over until its time was up.
func TestProblemOverviewWhileCatalogueChanges(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	const podcasts = 70
	labelFixtureArchives(t, c, 2, podcasts)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO upstream_retry(podcast_id,operation,failures,retry_at) SELECT podcast_id,'feed',1,42 FROM podcasts`)
		return e
	}))
	app := &App{Roots: r, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	stop, written := make(chan struct{}), make(chan error, 1)
	writes := 0
	go func() {
		for at := int64(1767312000000); ; at++ {
			select {
			case <-stop:
				written <- nil
				return
			case <-time.After(5 * time.Millisecond):
			}
			if e := c.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `UPDATE podcasts SET last_changed_at=? WHERE podcast_id=?`, at, testPodcastID)
				return e
			}); e != nil && !errors.Is(e, errWriterBusy) {
				written <- e
				return
			}
			writes++
		}
	}()
	v, e := readProblemOverview(ctx, app, "refresh", "")
	close(stop)
	catMust(t, <-written)
	catMust(t, e)
	if writes < 3 || v.Total != podcasts || v.Matching != podcasts || len(v.rows()) == 0 {
		t.Fatalf("%d writes, %d of %d podcasts, %d rows", writes, v.Matching, v.Total, len(v.rows()))
	}
}
