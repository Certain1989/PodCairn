package podcairn

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// queryTrace records every statement that the catalogue really executes, so
// that the plans below belong to production queries, not to copies of them.
type queryTrace struct {
	mu   sync.Mutex
	seen map[string]*tracedQuery
}
type tracedQuery struct {
	args []driver.NamedValue
	runs int
	max  time.Duration
	sum  time.Duration
}

func (q *queryTrace) note(text string, args []driver.NamedValue, took time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	v := q.seen[text]
	if v == nil {
		v = &tracedQuery{args: args}
		q.seen[text] = v
	}
	v.runs++
	v.max = max(v.max, took)
	v.sum += took
}

// longest names the statements that took most of the time so far.
func (q *queryTrace) longest() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	texts := slices.SortedFunc(maps.Keys(q.seen), func(a, b string) int { return cmp.Compare(q.seen[b].sum, q.seen[a].sum) })
	var out strings.Builder
	for _, text := range texts[:min(4, len(texts))] {
		v := q.seen[text]
		fmt.Fprintf(&out, "\n%s in %d runs, at most %s: %.120q", v.sum, v.runs, v.max, text)
	}
	return out.String()
}

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
	driver.ConnPrepareContext
	driver.SessionResetter
	driver.Validator
	sqlite.AuthorizerRegisterer
	sqlite.HookRegisterer
	NewBackup(string) (*sqlite.Backup, error)
}
type tracedConn struct {
	sqliteConn
	trace *queryTrace
}
type tracedRows struct {
	driver.Rows
	done func()
}

func (r tracedRows) Close() error { e := r.Rows.Close(); r.done(); return e }
func (c tracedConn) QueryContext(ctx context.Context, text string, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	rows, e := c.sqliteConn.QueryContext(ctx, text, args)
	if e != nil {
		return nil, e
	}
	return tracedRows{rows, func() { c.trace.note(text, args, time.Since(start)) }}, nil
}
func (c tracedConn) ExecContext(ctx context.Context, text string, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	defer func() { c.trace.note(text, args, time.Since(start)) }()
	return c.sqliteConn.ExecContext(ctx, text, args)
}

type tracedConnector struct {
	uri   string
	trace *queryTrace
}

func (c tracedConnector) Driver() driver.Driver { return &sqlite.Driver{} }
func (c tracedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, e := c.Driver().Open(c.uri)
	if e != nil {
		return nil, e
	}
	return tracedConn{conn.(sqliteConn), c.trace}, nil
}

// planArchive adds podcasts with episodes and companion files beside the one
// archive that has real files. Only rows matter for query plans.
func planArchive(t *testing.T, c *catalogue, podcasts, episodes int) {
	t.Helper()
	ctx := t.Context()
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		for _, text := range []string{
			`CREATE TEMP TABLE plan_podcasts AS WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<` + fmt.Sprint(podcasts) + `) SELECT i,printf('d%031x',i) AS id FROM s`,
			`CREATE TEMP TABLE plan_episodes AS WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<` + fmt.Sprint(episodes) + `) SELECT p.id AS podcast,printf('e%023x%08x',p.i,s.i) AS id,s.i AS i,p.i*100000+s.i AS n FROM plan_podcasts p CROSS JOIN s`,
			`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title,next_ordinal,added_at,accepted_generation,accepted_source_generation,snapshot_sha256,validator_requested,validator_effective,validator_representation,validator_auth_generation) SELECT id,'plan-'||i,'plan-'||i,'https://example.invalid/plan/'||i,'Synthetic podcast '||i,` + fmt.Sprint(episodes+1) + `,1767225600000,0,0,'` + strings.Repeat("a", 64) + `','https://example.invalid/plan/'||i,'https://example.invalid/plan/'||i,'feed',0 FROM plan_podcasts`,
			`INSERT INTO folder_claims SELECT 'plan-'||i,'plan-'||i,id,'owned' FROM plan_podcasts`,
			`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,first_published,published,phase,ordinal,format,final_size,final_sha256,hash_origin,verification_status,checked_at,archived_at,availability) SELECT id,podcast,1767225600000,'guid','plan-'||n,'Synthetic episode '||i,'Synthetic episode '||i,1700000000000+i*86400000,1700000000000+i*86400000,'archived',i,'mp3',1000,printf('%064x',n),'acquired_final','verified',1767225600000+n,1767225600000,'present' FROM plan_episodes`,
			`INSERT INTO path_claims SELECT podcast,'plan-'||n||'.mp3','plan-'||n||'.mp3','plan-'||n,id,'owned' FROM plan_episodes`,
			`INSERT INTO private_locators SELECT podcast,'https://media.example.invalid/plan/'||n||'.mp3','locator' FROM plan_episodes`,
			`INSERT INTO observations(observation_id,podcast_id,episode_id,source_generation,kind,fingerprint,reason,identity_guid,private_data) SELECT printf('f%031x',n),podcast,id,0,'unresolved',printf('%064x',n),'identity-uncertain','plan-'||n,x'7b7d' FROM plan_episodes WHERE i%50=0`,
			`INSERT INTO publisher_episode_projection SELECT podcast,id,0,0,'Synthetic episode '||i,'',NULL,0 FROM plan_episodes`,
			`CREATE TEMP TABLE plan_assets AS SELECT printf('a%055x%08x',e.n,k.k) AS id,e.podcast,e.id AS episode,k.kind,k.mime,CASE WHEN k.kind='notes' THEN 'inline:notes:description:' ELSE 'https://media.example.invalid/plan/' END||e.n||'/'||k.k AS locator,'Synthetic text '||e.n||'/'||k.k AS body FROM plan_episodes e CROSS JOIN (SELECT 1 AS k,'transcript' AS kind,'text/plain' AS mime UNION ALL SELECT 2,'notes','text/plain' UNION ALL SELECT 3,'chapters','application/json+chapters') k`,
			`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256,effective) SELECT id,podcast,episode,kind,locator,mime,'',0,0,'retained',iif(kind='notes','inline','file'),iif(kind='notes',cast(body AS BLOB),NULL),'` + strings.Repeat("a", 64) + `',locator FROM plan_assets`,
			`INSERT INTO companion_files(asset_id,size) SELECT id,20 FROM plan_assets WHERE kind!='notes'`,
			`INSERT INTO companion_declarations(declaration_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,current_id,next_at) SELECT 'b'||substr(id,2),id,podcast,episode,kind,locator,mime,'',0,0,id,9000000000000 FROM plan_assets WHERE kind!='notes'`,
			`INSERT INTO companion_version_links(declaration_id,asset_id,podcast_id,role_scope,mime,language) SELECT declaration_id,current_id,podcast_id,role_scope,mime,language FROM companion_declarations WHERE podcast_id IN (SELECT id FROM plan_podcasts)`,
			`INSERT INTO companion_versions SELECT declaration_id,current_id,podcast_id,source_generation,locator,generation,generation FROM companion_declarations WHERE podcast_id IN (SELECT id FROM plan_podcasts)`,
			`DROP TABLE plan_assets`, `DROP TABLE plan_episodes`, `DROP TABLE plan_podcasts`,
		} {
			if _, e := tx.ExecContext(ctx, text); e != nil {
				return fmt.Errorf("%.60s: %w", text, e)
			}
		}
		for _, check := range catalogueInvariantQueries() {
			if e := checkCatalogueInvariant(ctx, tx, check, check.query); e != nil {
				return fmt.Errorf("fixture violates %.300s", check.query)
			}
		}
		return nil
	}))
}

func TestCatalogueQueryPlansAtScale(t *testing.T) {
	own, podcasts, episodes := 12, 3, 10
	if os.Getenv("PODCAIRN_PLAN_STRESS") == "1" {
		own, podcasts, episodes = 2000, 1000, 200
	}
	ctx := t.Context()
	r, _ := rssScaleArchive(t, own, 2)
	c := r.catalogue
	start := time.Now()
	planArchive(t, c, podcasts, episodes)
	t.Logf("fixture of %d episodes: %s", own+podcasts*episodes, time.Since(start))
	trace := &queryTrace{seen: map[string]*tracedQuery{}}
	uri := catalogueURI(filepath.Join(anchorDir(c.dir), catalogueName), "rw")
	catMust(t, errors.Join(c.db.Close(), c.reads.Close()))
	c.db, c.reads = sql.OpenDB(tracedConnector{uri, trace}), sql.OpenDB(tracedConnector{uri, trace})
	for idle, db := range []*sql.DB{c.db, c.reads} {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(idle)
	}
	// The fixture's temporary tables made this handle fall back to complete
	// checks; ordinary writes check what they changed.
	c.scopeDisabled = false

	var app *App
	g := newRSSNativeTLSConfigured(t, r, func(_ *httptest.Server, a *App) { app = a })
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		var b strings.Builder
		b.WriteString(`<rss version="2.0"><channel><title>Synthetic archive</title>`)
		for i := 1; i <= own+1; i++ {
			fmt.Fprintf(&b, `<item><guid>%d</guid><title>Synthetic episode</title><pubDate>Thu, 01 Jan 2026 00:00:00 GMT</pubDate><description>Synthetic notes %d</description><enclosure url="https://media.invalid/audio/%d.mp3" length="1000" type="audio/mpeg"/></item>`, i, i, i)
		}
		b.WriteString(`</channel></rss>`)
		return syntheticResponse(req, []byte(b.String()), "application/rss+xml"), nil
	})
	app.Client = client
	app.scheduler = newScheduler(ctx, app)
	app.notifications = newNotificationWorker(ctx, app)
	g.action(t, "/settings/distribution", "enable", "", 303)
	show := "/podcasts/" + publicID(testPodcastID)
	g.action(t, show+"/distribution", "enable", "", 303)
	cred := g.action(t, show+"/distribution", "create", "", 200)
	admin := rssTestCredential{"test", "synthetic-password-long"}
	step := func(name string, run func()) {
		t.Helper()
		start := time.Now()
		run()
		t.Logf("%-46s %s", name, time.Since(start).Round(time.Millisecond))
	}
	for _, path := range []string{
		"/", "/subscriptions/after/" + publicID(fmt.Sprintf("d%031x", podcasts-1)), "/labels", "/bulk",
		"/explorer", "/explorer?q=synthetic+episode+7&sort=title", "/explorer?q=episode", "/problems", "/storage", "/activity", "/activity/live",
		"/settings/backups", "/settings/notifications", "/settings/resources", "/settings/storage", "/settings/distribution",
		show, show + "/episodes/after/" + fmt.Sprintf("%032x", 5), show + "/episode/" + fmt.Sprintf("%032x", 5), show + "/distribution", show + "/labels", show + "/filters", show + "/leaving",
		"/podcasts/" + publicID(fmt.Sprintf("d%031x", 2)), "/status.json", "/healthz", "/readyz",
	} {
		step("GET "+path, func() {
			start := time.Now()
			code, _, b := g.exchangeWithin(t, "GET", path, admin, nil, nil, time.Minute)
			if spent := time.Since(start); code == http.StatusServiceUnavailable && spent >= expensivePageTime {
				// A slow machine can use up the page's time limit. The page
				// asks for one more try, which must then succeed.
				t.Logf("%s ran out of time after %s; trying once more; statements of all pages so far:%s", path, spent, trace.longest())
				code, _, b = g.exchangeWithin(t, "GET", path, admin, nil, nil, time.Minute)
			}
			if code != 200 {
				t.Errorf("%s: %d %.200s%s", path, code, b, trace.longest())
			}
		})
	}
	step("RSS feed, first", func() { readRSSScaleFeed(t, g, cred, own, 2, "") })
	step("RSS feed, again", func() { readRSSScaleFeed(t, g, cred, own, 2, "") })
	_, _, feed := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	for _, m := range regexp.MustCompile(`url="(https://[^"]+/archive/[^"]+)"`).FindAllSubmatch(feed, 3) {
		u, e := url.Parse(string(m[1]))
		catMust(t, e)
		step("RSS file", func() {
			if code, _, _ := g.exchange(t, "GET", u.EscapedPath(), cred, nil, nil); code != 200 {
				t.Error("file", code)
			}
		})
	}
	step("feed poll, first", func() { catMust(t, refreshCatalogue(ctx, r, client, testPodcastID, nil)) })
	step("feed poll, unchanged", func() { catMust(t, refreshCatalogue(ctx, r, client, testPodcastID, nil)) })
	step("notifications, one podcast", func() { catMust(t, app.notifications.reconcile(time.Now(), testPodcastID)) })
	step("OPML", func() { g.exchange(t, "POST", "/distribution/opml", rssTestCredential{}, nil, url.Values{}) })
	step("scheduler, three seconds", func() {
		quiet, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})
		s := newScheduler(quiet, app)
		s.runNative(time.Hour, time.Second)
	})
	checkPlans(t, c, trace)
}

var (
	planScan     = regexp.MustCompile(`^SCAN (\S+)(?: .*INDEX (\S+))?`)
	partialIndex = regexp.MustCompile(`(?m)^CREATE (?:UNIQUE )?INDEX (\w+) ON [^;]* WHERE `)
)

// Tables that grow with the archive. A statement of ordinary operation must
// find their rows by key, or walk a partial index that holds only exceptions.
var growingTables = []string{"episodes", "observations", "accepted_items", "path_claims", "private_locators", "publisher_episode_projection", "publisher_identity_links", "companion_assets", "companion_files", "companion_declarations", "companion_version_links", "companion_versions", "companion_verifications", "companion_file_observations", "artwork_roles", "supplement_roles", "audio_changes"}

func planTable(text, alias string) string {
	if regexp.MustCompile(`\b(eligible|singles|selected) ` + regexp.QuoteMeta(alias) + `\b`).MatchString(text) {
		return "" // a bounded intermediate result, not a table
	}
	for _, table := range growingTables {
		if alias == table || regexp.MustCompile(`\b`+table+` (AS )?`+regexp.QuoteMeta(alias)+`\b`).MatchString(text) {
			return table
		}
	}
	return ""
}

func checkPlans(t *testing.T, c *catalogue, trace *queryTrace) {
	t.Helper()
	exceptions := map[string]bool{}
	for _, m := range partialIndex.FindAllStringSubmatch(catalogueBaseline, -1) {
		exceptions[m[1]] = true
	}
	db, e := sql.Open("sqlite", catalogueURI(filepath.Join(anchorDir(c.dir), catalogueName), "ro"))
	catMust(t, e)
	defer db.Close()
	statement := regexp.MustCompile(`(?i)^\s*(SELECT|WITH|UPDATE|INSERT|DELETE)`)
	planned := 0
	for text, q := range trace.seen {
		if !statement.MatchString(text) {
			continue
		}
		args := make([]any, len(q.args))
		for i, a := range q.args {
			args[i] = a.Value
			if a.Name != "" {
				args[i] = sql.Named(a.Name, a.Value)
			}
		}
		rows, e := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+text, args...)
		if e != nil {
			t.Fatalf("no plan for %.200s: %v", text, e)
		}
		planned++
		short := strings.Join(strings.Fields(text), " ")
		for rows.Next() {
			var a, b, n int
			var line string
			catMust(t, rows.Scan(&a, &b, &n, &line))
			if m := planScan.FindStringSubmatch(line); m != nil && !exceptions[m[2]] && planTable(text, m[1]) != "" {
				t.Errorf("walks all of %s (%s): %.500s", planTable(text, m[1]), line, short)
			}
		}
		catMust(t, rows.Err())
		catMust(t, rows.Close())
		if q.max > 100*time.Millisecond {
			t.Logf("%s in %d runs: %.500s", q.max.Round(time.Millisecond), q.runs, short)
		}
	}
	if planned < 100 {
		t.Fatal("too few statements observed", planned)
	}
}
