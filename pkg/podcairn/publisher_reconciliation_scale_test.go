package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Feed parsing, refresh, explicit offline confirmation and selection are real.
// Historical files are independent synthetic copies with recorded hashes, not
// thousands of claimed decoder invocations. New recordings use native ingest.
func TestPublisherReconciliationScale1000(t *testing.T)  { testPublisherReconciliationScale(t, 1000) }
func TestPublisherReconciliationScale5000(t *testing.T)  { testPublisherReconciliationScale(t, 5000) }
func TestPublisherReconciliationScale10000(t *testing.T) { testPublisherReconciliationScale(t, 10000) }

func testPublisherReconciliationScale(t *testing.T, n int) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	raw, err := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, err)
	const source = "https://example.invalid/feed"
	const rotated = "https://example.invalid/rotated"
	ambiguous, fresh := 20, 25
	if n == maxFeedItems {
		fresh = 0
	}
	fixture := func(migrated bool, count int) []byte {
		var b strings.Builder
		b.WriteString(`<rss><channel><title>Synthetic archive</title>`)
		for i := 0; i < count; i++ {
			title := fmt.Sprintf("Recording %05d", i)
			edition := "old"
			locator := "old"
			if migrated {
				edition = "new"
				locator = "new"
				if i < n && i >= n-ambiguous {
					title += " revised"
					locator = "old"
				}
			}
			date := time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC1123Z)
			fmt.Fprintf(&b, `<item><guid>%s-%05d</guid><title>%s</title><pubDate>%s</pubDate><enclosure url="https://example.invalid/%s/%05d.mp3" length="%d" type="audio/mpeg"/></item>`, edition, i, title, date, locator, i, len(raw))
		}
		b.WriteString(`</channel></rss>`)
		return []byte(b.String())
	}
	body := fixture(false, n)
	requests := map[string]int{}
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		requests[req.URL.Path]++
		if req.URL.String() == source || req.URL.String() == rotated {
			return syntheticResponse(req, body, "application/rss+xml"), nil
		}
		if strings.HasPrefix(req.URL.Path, "/new/") {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		t.Fatal("unexpected upstream acquisition", req.URL.Path)
		return nil, nil
	})
	started := time.Now()
	id, err := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, err)
	t.Logf("initial parse/admission: %s", time.Since(started))
	folder, err := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, err)
	old := seedReconciliationScaleFiles(t, r, id, media, folder, raw, n)
	hash := catalogueDigest(raw)
	body = fixture(true, n+fresh)
	started = time.Now()
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	t.Logf("migration refresh: %s", time.Since(started))
	catalogueCount(t, r.catalogue, "episodes", n+fresh)
	catalogueCount(t, r.catalogue, "publisher_deferrals", n)
	assertScaleNotificationProjection(t, r, id, true)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
	preview := func(locator string) string {
		t.Helper()
		var out bytes.Buffer
		started := time.Now()
		catMust(t, runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-preview", Locator: locator}, &out))
		t.Logf("preview: %s", time.Since(started))
		var v struct {
			Token                           string `json:"confirmation_token"`
			Proposed, Ambiguous, Known, New int
			Rows                            []json.RawMessage
		}
		catMust(t, json.Unmarshal(out.Bytes(), &v))
		if v.Proposed != n-ambiguous || v.Ambiguous != ambiguous || v.Known+v.New != fresh || len(v.Rows) != reconciliationPageSize || v.Token == "" {
			t.Fatalf("unexpected preview counts: proposed=%d ambiguous=%d known=%d new=%d rows=%d", v.Proposed, v.Ambiguous, v.Known, v.New, len(v.Rows))
		}
		return v.Token
	}
	token := preview(rotated)
	if token != preview(rotated) {
		t.Fatal("identical prospective feed changed confirmation")
	}
	started = time.Now()
	catMust(t, runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-confirm", Locator: rotated, Token: token, Confirm: true}, &bytes.Buffer{}))
	t.Logf("confirmation: %s", time.Since(started))
	catalogueCount(t, r.catalogue, "episodes", n+fresh)
	catalogueCount(t, r.catalogue, "publisher_deferrals", ambiguous)
	assertScaleNotificationProjection(t, r, id, true)
	catalogueCount(t, r.catalogue, "publisher_identity_links", n-ambiguous)
	if e := runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-confirm", Locator: rotated, Token: token, Confirm: true}, &bytes.Buffer{}); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("replay accepted", e)
	}
	for i := 0; i < fresh; i++ {
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		if !strings.HasPrefix(j.ep.EnclosureURL, "https://example.invalid/new/") {
			t.Fatal("deferred acquisition selected")
		}
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	}
	if _, e := nextCatalogueJob(ctx, r.catalogue, id); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("unexpected duplicate acquisition", e)
	}
	for i := n; i < n+fresh; i++ {
		if requests[fmt.Sprintf("/new/%05d.mp3", i)] != 1 {
			t.Fatal("new recording not acquired exactly once", i)
		}
	}
	for p, c := range requests {
		if strings.HasPrefix(p, "/new/") && c != 1 {
			t.Fatal("duplicate acquisition", p, c)
		}
	}
	// The original opaque identities, owned paths and full hashes survive.
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		for _, o := range old {
			var name, digest string
			var size int
			if e := q.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.final_size FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id WHERE e.episode_id=? AND e.podcast_id=?`, o.id, id).Scan(&name, &digest, &size); e != nil {
				return e
			}
			if name != o.name || digest != hash || size != len(raw) {
				t.Fatal("original identity or evidence changed")
			}
		}
		return nil
	}))
	for _, o := range old {
		b, e := os.ReadFile(filepath.Join(media, folder, o.name))
		catMust(t, e)
		if !bytes.Equal(b, raw) {
			t.Fatal("original file changed")
		}
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	if n == 5000 {
		verifyReconciledScaleRSS(t, r, id, n+fresh, old[0].id, raw, defaultResourceBudgets())
	}
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	for i := 0; i < 10; i++ {
		started = time.Now()
		catMust(t, refreshCatalogue(ctx, r, client, id, nil))
		t.Logf("quiet refresh %d: %s", i+1, time.Since(started))
	}
	if n == maxFeedItems {
		body = fixture(true, n+1)
		// Reproduce the historical 10k input limit as an explicit deployment
		// setting; the default is now larger. Use the same synthetic transport
		// and actual checked response/parser/catalogue admission path.
		low := defaultResourceBudgets()
		low.FeedItems = n
		limited := &checkedClient{ctx: ctx, http: &http.Client{Transport: roundTripFunc(client.Do)}, budgets: low}
		if e = refreshCatalogue(ctx, r, limited, id, nil); !errors.Is(e, errFeedCapacity) {
			t.Fatal("configured cap+1 admitted or misclassified", e)
		}
		body = fixture(true, n)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	after, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if before.Generation != after.Generation || before.SourceGeneration != after.SourceGeneration || after.FeedURL != rotated {
		t.Fatal("quiet/refused refresh changed authority")
	}
	catalogueCount(t, r.catalogue, "episodes", n+fresh)
	catalogueCount(t, r.catalogue, "publisher_deferrals", ambiguous)
	catalogueCount(t, r.catalogue, "publisher_identity_links", n-ambiguous)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	t.Logf("preserved %d seeded recordings; confirmed %d; deferred %d; newly acquired %d", n, n-ambiguous, ambiguous, fresh)
}

type reconciliationScaleOriginal struct{ id, name string }

func seedReconciliationScaleFiles(t *testing.T, r *archiveRoots, id, media, folder string, raw []byte, n int) []reconciliationScaleOriginal {
	t.Helper()
	ctx := t.Context()
	old := make([]reconciliationScaleOriginal, 0, n)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT episode_id,ordinal FROM episodes WHERE podcast_id=? ORDER BY ordinal`, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var ep string
			var ord int
			if e = rows.Scan(&ep, &ord); e != nil {
				return e
			}
			old = append(old, reconciliationScaleOriginal{ep, fmt.Sprintf("synthetic-%05d.mp3", ord)})
		}
		return rows.Err()
	}))
	if len(old) != n {
		t.Fatal("wrong original count", len(old))
	}
	hash := catalogueDigest(raw)
	for _, o := range old {
		catMust(t, os.WriteFile(filepath.Join(media, folder, o.name), raw, 0640))
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE episodes SET phase='archived',format='mp3',tag_status='passthrough',raw_sha256=?,final_size=?,final_sha256=?,hash_origin='acquired_final',verification_status='verified' WHERE podcast_id=?`, hash, len(raw), hash, id); e != nil {
			return e
		}
		for _, o := range old {
			if _, e := tx.ExecContext(ctx, `INSERT INTO path_claims VALUES(?,?,?,?,?,'owned')`, id, o.name, foldName(o.name), claimStem(o.name), o.id); e != nil {
				return e
			}
		}
		return nil
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
	return old
}

// A bounded selection spans five independently accepted publisher snapshots.
// This exceeds one feed's admission limit without weakening that limit or
// manufacturing the historical publisher identities by SQL.
func TestPublisherReconciliationAccumulatedHistory(t *testing.T) {
	if os.Getenv("PODCAIRN_RECONCILIATION_HISTORY_STRESS") != "1" {
		t.Skip("opt-in accumulated publisher history stress")
	}
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	fixture := func(first, count int, migrated bool) []byte {
		var b strings.Builder
		b.WriteString(`<rss><channel><title>Synthetic accumulated history</title>`)
		for i := 0; i < count; i++ {
			index := first + i
			if migrated {
				index = (i/1000)*10000 + i%1000
			}
			edition := "old"
			if migrated {
				edition = "new"
			}
			fmt.Fprintf(&b, `<item><guid>%s-%05d</guid><title>Recording %05d</title><pubDate>%s</pubDate><enclosure url="https://example.invalid/%s/%05d.mp3" length="%d" type="audio/mpeg"/></item>`, edition, index, index, time.Date(2026, 1, 1, 0, 0, index, 0, time.UTC).Format(time.RFC1123Z), edition, index, len(raw))
		}
		b.WriteString(`</channel></rss>`)
		return []byte(b.String())
	}
	const source = "https://example.invalid/history"
	body := fixture(0, maxFeedItems, false)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != source {
			t.Fatal("unexpected acquisition during accumulated history test")
		}
		return syntheticResponse(req, body, "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	for i := 1; i < 5; i++ {
		body = fixture(i*maxFeedItems, maxFeedItems, false)
		start := time.Now()
		catMust(t, refreshCatalogue(ctx, r, client, id, nil))
		catalogueCount(t, r.catalogue, "episodes", (i+1)*maxFeedItems)
		t.Logf("accepted history page %d: %s", i+1, time.Since(start))
	}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	old := seedReconciliationScaleFiles(t, r, id, media, folder, raw, 5*maxFeedItems)
	body = fixture(0, 5000, true)
	var out bytes.Buffer
	start := time.Now()
	catMust(t, runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-preview"}, &out))
	t.Logf("50,000 history, 5,000 item preview: %s", time.Since(start))
	var preview struct {
		Token                    string `json:"confirmation_token"`
		Proposed, Ambiguous, New int
	}
	catMust(t, json.Unmarshal(out.Bytes(), &preview))
	if preview.Proposed != 5000 || preview.Ambiguous != 0 || preview.New != 0 {
		t.Fatal("unexpected history proposal", preview.Proposed, preview.Ambiguous, preview.New)
	}
	start = time.Now()
	catMust(t, runLocalReconciliation(ctx, r.catalogue, client, id, localRequest{Action: "reconcile-confirm", Token: preview.Token, Confirm: true}, &bytes.Buffer{}))
	t.Logf("50,000 history, 5,000 item confirm: %s", time.Since(start))
	catalogueCount(t, r.catalogue, "episodes", 5*maxFeedItems)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 5000)
	catalogueCount(t, r.catalogue, "publisher_deferrals", 0)
	catalogueCount(t, r.catalogue, "path_claims", 5*maxFeedItems)
	assertScaleNotificationProjection(t, r, id, false)
	for _, o := range old {
		b, e := os.ReadFile(filepath.Join(media, folder, o.name))
		catMust(t, e)
		if !bytes.Equal(b, raw) {
			t.Fatal("history file changed")
		}
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	budgets := defaultResourceBudgets()
	if os.Getenv("PODCAIRN_RECONCILIATION_LOW_BUDGET") == "1" {
		// Use the documented constrained-host delivery profile against the
		// same accumulated history. Smaller caches must not truncate it.
		budgets.FeedBytes, budgets.FeedItems = 10<<20, 10000
		budgets.EpisodeMiB, budgets.CompanionMiB, budgets.PassMiB, budgets.PollFeeds = 512, 64, 1024, 10
		budgets.QueueJobs, budgets.OPMLFeeds = 100, 100
		budgets.RSSRequests, budgets.RSSStreams, budgets.RSSLongAssemblies, budgets.RSSProofWorkers = 8, 4, 1, 1
		budgets.RSSCacheEntries, budgets.RSSPartialEntries = 16384, 8
		budgets.ManagementRequests, budgets.ManagementHashWorkers, budgets.HTTPConnections = 4, 1, 32
	}
	_, e = budgets.checked()
	catMust(t, e)
	t.Logf("historical RSS admission: requests=%d streams=%d assemblies=%d proofs=%d cache=%d partial=%d", budgets.RSSRequests, budgets.RSSStreams, budgets.RSSLongAssemblies, budgets.RSSProofWorkers, budgets.RSSCacheEntries, budgets.RSSPartialEntries)
	verifyReconciledScaleRSS(t, r, id, 5*maxFeedItems, old[0].id, raw, budgets)
}

// Stream complete RSS beyond the upstream parser's per-representation cap.
// Both credential types must return all distinct local identities and allow
// the same representative original resource. No capability is logged.
func verifyReconciledScaleRSS(t *testing.T, r *archiveRoots, id string, count int, ep string, raw []byte, budgets resourceBudgets) {
	t.Helper()
	g := newRSSNativeTLSWithBudgets(t, r, budgets, nil)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, path, "enable", "", 303)
	basic := g.action(t, path, "create", "", 200)
	capability := issueURLGrant(t, g, id, "")
	for _, entry := range []struct {
		path string
		cred rssTestCredential
	}{{"/archive/" + id, basic}, {rssURLPath(capability, id, ""), rssTestCredential{}}} {
		started := time.Now()
		client := *g.server.Client()
		client.Timeout = 90 * time.Second
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		var res *http.Response
		for {
			req, e := http.NewRequest("GET", g.server.URL+entry.path+"/feed.xml", nil)
			catMust(t, e)
			if entry.cred.user != "" {
				req.SetBasicAuth(entry.cred.user, entry.cred.secret)
			}
			res, e = client.Do(req)
			if e != nil {
				t.Fatal("archive feed transport failed")
			}
			if res.StatusCode == 200 {
				break
			}
			res.Body.Close()
			if (res.StatusCode != 503 && res.StatusCode != 429) || time.Since(started) > 90*time.Second {
				t.Fatal("archive feed not available", res.StatusCode)
			}
			time.Sleep(250 * time.Millisecond)
		}
		func() {
			defer res.Body.Close()
			dec := xml.NewDecoder(res.Body)
			seen := map[string]bool{}
			items := 0
			for {
				tok, e := dec.Token()
				if e == io.EOF {
					break
				}
				catMust(t, e)
				v, ok := tok.(xml.StartElement)
				if !ok {
					continue
				}
				if v.Name.Local == "item" {
					items++
				}
				if v.Name.Local == "enclosure" {
					for _, a := range v.Attr {
						if a.Name.Local == "url" {
							prefix := g.server.URL + entry.path + "/media/"
							if !strings.HasPrefix(a.Value, prefix) || seen[a.Value] {
								t.Fatal("wrong or duplicate archive enclosure")
							}
							seen[a.Value] = true
						}
					}
				}
			}
			if items != count || len(seen) != count || dec.InputOffset() != res.ContentLength {
				t.Fatal("incomplete archive RSS", items, len(seen), count)
			}
		}()
		code, _, data := rssProofExchange(t, g, "GET", entry.path+"/media/"+ep, entry.cred, nil)
		if code != 200 || !bytes.Equal(data, raw) {
			t.Fatal("original resource unavailable", code)
		}
		t.Logf("complete authenticated archive feed: %d items in %s", count, time.Since(started))
	}
}

// Exercise actual notification queries against the same large, qualified
// history, without introducing any receiver or per-episode event queue.
func assertScaleNotificationProjection(t *testing.T, r *archiveRoots, id string, impaired bool) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	c := r.catalogue
	w := newNotificationWorker(ctx, &App{Roots: r})
	start := time.Now()
	catMust(t, w.reconcile(now, id))
	firstDuration := time.Since(start)
	var first string
	check := func() {
		t.Helper()
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			var n int
			if e := q.QueryRowContext(ctx, `SELECT count(*) FROM notification_incidents WHERE scope=? AND rule='identity'`, id).Scan(&n); e != nil {
				return e
			}
			if impaired != (n == 1) || n > 1 {
				t.Fatalf("unexpected incident cardinality: %d", n)
			}
			if n == 1 {
				var v string
				if e := q.QueryRowContext(ctx, `SELECT occurrence FROM notification_incidents WHERE scope=? AND rule='identity'`, id).Scan(&v); e != nil {
					return e
				}
				if first != "" && v != first {
					t.Fatal("unstable occurrence")
				}
				first = v
			}
			return nil
		}))
	}
	check()
	start = time.Now()
	for i := 0; i < 5; i++ {
		catMust(t, w.reconcile(now.Add(time.Duration(i)*time.Second), id))
	}
	check()
	t.Logf("notification projection first=%s five steady probes=%s identity=%t", firstDuration, time.Since(start), impaired)
}
