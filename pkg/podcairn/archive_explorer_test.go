package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestArchiveExplorerSafeSearchAndPagination(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET title='Example Publisher',source_url='https://example.invalid/feed?token=synthetic-secret',next_ordinal=80 WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE episodes SET title='Zürich',description='Ordinary note',published=1767312000000 WHERE episode_id=?`, testEpisodeID); e != nil {
			return e
		}
		for i := 3; i <= 70; i++ {
			title, description := "Épisode", "<p>Music and history</p>"
			var date any = int64(1767312000000)
			if i == 3 {
				title, description = "Hidden synthetic-secret", "Private synthetic-secret"
			}
			if i == 4 {
				date = nil
			}
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,description,published,phase,ordinal,availability) VALUES(?,?,1767225600000,'guid',?,?,?,?,?,'pending',?,'present')`, fmt.Sprintf("%032x", i), testPodcastID, fmt.Sprintf("test-guid-%d", i), title, title, description, date, i); e != nil {
				return e
			}
		}
		return nil
	}))
	read := func(values url.Values) explorerView {
		t.Helper()
		f, e := parseExplorer(values)
		catMust(t, e)
		v, e := readArchiveExplorer(ctx, c, f)
		catMust(t, e)
		return v
	}
	v := read(url.Values{"q": {"éPISODE"}, "sort": {"title"}, "from": {"2026-01-02"}, "to": {"2026-01-02"}, "phase": {"pending"}})
	if v.Total != 66 || len(v.Rows) != 50 || v.Next == "" {
		t.Fatal(v.Total, len(v.Rows), v.Next)
	}
	next, e := url.Parse(v.Next)
	catMust(t, e)
	w := read(next.Query())
	if w.Total != 66 || w.Before != 50 || len(w.Rows) != 16 || w.Next != "" {
		t.Fatal(w.Total, w.Before, len(w.Rows), w.Next)
	}
	seen := map[string]bool{}
	for _, p := range []explorerView{v, w} {
		for _, r := range p.Rows {
			if seen[r.ID] || r.Title != "Épisode" {
				t.Fatal("unstable or unsafe result", r)
			}
			seen[r.ID] = true
		}
	}
	if got := read(url.Values{"q": {"synthetic-secret"}}); got.Total != 0 {
		t.Fatal("search disclosed private content", got.Total)
	}
	if got := read(url.Values{"q": {"music and HISTORY"}}); got.Total != 67 {
		t.Fatal("description search", got.Total)
	}
	if got := read(url.Values{"q": {"example publisher"}, "archive": {publicID(testPodcastID)}}); got.Total != 69 {
		t.Fatal("archive search", got.Total)
	}
	if got := read(url.Values{"q": {"ZÜRICH"}}); got.Total != 1 || got.Rows[0].ID != testEpisodeID {
		t.Fatal("Unicode search", got.Total)
	}
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	r := protectedRequest("GET", v.First, nil)
	r.AddCookie(s.cookie)
	response := request(h, r)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "66 matching episodes") || strings.Contains(response.Body.String(), "synthetic-secret") {
		t.Fatal("explorer document", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `id="explorer-advanced" open`) || !strings.Contains(response.Body.String(), `name="from" value="2026-01-02"`) || !strings.Contains(response.Body.String(), `value="pending" selected`) {
		t.Fatal("applied advanced filters are not visibly retained")
	}
	unfiltered := request(h, protectedRequest("GET", "/explorer", nil))
	if unfiltered.Code != 200 || !strings.Contains(unfiltered.Body.String(), `id="explorer-advanced">`) {
		t.Fatal("unfiltered explorer should start with compact controls")
	}
	r = protectedRequest("GET", v.Rows[0].Detail, nil)
	r.AddCookie(s.cookie)
	response = request(h, r)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "Back to explorer results") || strings.Contains(response.Body.String(), "synthetic-secret") {
		t.Fatal("inspection navigation", response.Code, response.Body.String())
	}
	for _, path := range []string{"/explorer?sort=raw", "/explorer?q=a&q=b", "/explorer?from=2026-01-03&to=2026-01-02", "/explorer?unknown=1", "/explorer?after=abc"} {
		if got := request(h, protectedRequest("GET", path, nil)); got.Code != 400 {
			t.Fatal("invalid filter accepted", path, got.Code)
		}
	}
	var before, after bytes.Buffer
	catMust(t, exportLogical(ctx, c, &before))
	_ = read(url.Values{"sort": {"status"}})
	catMust(t, exportLogical(ctx, c, &after))
	if !bytes.Equal(before.Bytes(), after.Bytes()) || len(app.scheduler.queue) != 0 {
		t.Fatal("explorer changed state")
	}
}

func TestManagementCaptureRejectsAnyCommittedChange(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	s, releaseCapture := beginManagementCapture(c)
	defer releaseCapture()
	catMust(t, s.check(ctx))
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET checked_at=? WHERE episode_id=?`, time.Now().UnixMilli(), testEpisodeID)
		return e
	}))
	if e := s.check(ctx); e != errManagementChanged {
		t.Fatal("mixed observation accepted", e)
	}
}

func TestArchiveExplorerLargeCatalogue(t *testing.T) {
	ctx := context.Background()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=32771 WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`WITH RECURSIVE seq(i) AS (SELECT 3 UNION ALL SELECT i+1 FROM seq WHERE i<32770) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,description,published,phase,ordinal,availability) SELECT printf('%032x',i),?,1767225600000,'guid',printf('synthetic-%d',i),'Episode','Episode','Music history',1767312000000,'pending',i,'present' FROM seq`, testPodcastID)
		if e != nil {
			return e
		}
		// One retained declaration per episode, with one recorded retry.
		// Exercise the indexed relationship as well as a large audio history.
		body := []byte("Synthetic transcript")
		if _, e = tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) SELECT 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'||episode_id,podcast_id,episode_id,'transcript','https://example.invalid/text','text/plain','',0,0,'retained','file',? FROM episodes WHERE ordinal>=3`, catalogueDigest(body)); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO companion_files(asset_id,size) SELECT asset_id,? FROM companion_assets WHERE storage_kind='file'`, len(body)); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO companion_declarations(declaration_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,current_id,retry_at) SELECT 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'||episode_id,'cccccccccccccccccccccccccccccccc'||episode_id,podcast_id,episode_id,kind,locator,mime,language,0,0,asset_id,CASE WHEN episode_id=printf('%032x',3) THEN 1 ELSE 0 END FROM companion_assets`); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO companion_version_links(declaration_id,asset_id,podcast_id,role_scope,mime,language) SELECT declaration_id,current_id,podcast_id,role_scope,mime,language FROM companion_declarations`); e != nil {
			return e
		}
		_, e = tx.Exec(`INSERT INTO companion_versions SELECT declaration_id,current_id,podcast_id,0,locator,0,0 FROM companion_declarations`)
		return e
	}))
	f, e := parseExplorer(url.Values{"q": {"music history"}, "sort": {"title"}})
	catMust(t, e)
	start := time.Now()
	// The exhaustive race suite instruments SQLite and is much slower than
	// the ordinary build. Bound the regression independently of the unchanged
	// eight-second HTTP admission window.
	viewCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	v, e := readArchiveExplorer(viewCtx, c, f)
	catMust(t, e)
	t.Logf("complete explorer scan of 32769 episodes and 32768 retained declarations: %s", time.Since(start))
	if v.Total != 32768 || len(v.Rows) != 50 || v.Next == "" {
		t.Fatal(v.Total, len(v.Rows), v.Next)
	}
	f.Material = "incomplete"
	v, e = readArchiveExplorer(ctx, c, f)
	catMust(t, e)
	if v.Total != 1 || v.Rows[0].ID != fmt.Sprintf("%032x", 3) {
		t.Fatal("missed declaration retry", v.Total)
	}
}
