package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise the actual native admission and output paths with more than the
// former lifetime limit. Long escaped source URLs also cross the old export
// byte limit; those URLs must never occur in the local archive export.
func TestNativeSubscriptionRegistryBeyondHistoricalLimit(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	const oldLimit = 200
	const title = "Publisher"
	source := func(i int) string {
		return fmt.Sprintf("https://example.invalid/%d?q=", i) + strings.Repeat("a&", 3500)
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= oldLimit; i++ {
			id, folder := fmt.Sprintf("%032x", i), fmt.Sprintf("archive-%03d", i)
			if e := os.Mkdir(filepath.Join(media, folder), 0750); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,?,?,?,?)`, id, folder, folder, source(i), title); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, folder, folder, id); e != nil {
				return e
			}
		}
		return nil
	}))
	locator := "https://example.invalid/new-feed"
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, nativeTestFeed(0), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, locator)
	catMust(t, e)
	if _, e = createCatalogueSubscription(ctx, r, client, locator); e == nil {
		t.Fatal("duplicate accepted")
	}
	ids, e := catalogueIDs(ctx, r.catalogue)
	catMust(t, e)
	if len(ids) != oldLimit+1 {
		t.Fatal("registry count", len(ids))
	}
	got, e := resolveCatalogue(ctx, r.catalogue, publicID(ids[len(ids)-1]))
	catMust(t, e)
	if got != ids[len(ids)-1] {
		t.Fatal("late route resolution")
	}
	if publicID(got) != "p-"+got {
		t.Fatal("route identity is not the stored opaque key")
	}
	for _, invalid := range []string{got, "p-" + strings.ToUpper(got), "p-" + strings.Repeat("f", 32), "p-folder-name", "p-" + got + "0"} {
		if _, e := resolveCatalogue(ctx, r.catalogue, invalid); !errors.Is(e, errArchiveNotFound) {
			t.Fatal("invalid or absent subscription resolved", e)
		}
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var a, b, parent int
		var plan string
		if e := q.QueryRowContext(ctx, `EXPLAIN QUERY PLAN SELECT podcast_id FROM podcasts WHERE podcast_id=?`, got).Scan(&a, &b, &parent, &plan); e != nil {
			return e
		}
		if !strings.Contains(plan, "SEARCH podcasts") || !strings.Contains(plan, "(podcast_id=?)") {
			t.Fatal("route lookup does not use indexed equality", plan)
		}
		return nil
	}))

	// Real durable retry rows exceed the former 800-row startup ceiling.
	now := time.Now().Truncate(time.Second)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO rss_global VALUES(1,?)`, testPodcastID); e != nil {
			return e
		}
		for _, p := range ids {
			if _, e := tx.Exec(`INSERT INTO rss_podcasts VALUES(?,?)`, p, p); e != nil {
				return e
			}
			for _, op := range []string{"feed", "media", "cover", "server"} {
				if e := writeRetry(ctx, tx, p, op, retryState{1, now.Add(time.Minute)}); e != nil {
					return e
				}
			}
		}
		return nil
	}))
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: client, Heartbeat: NewPollHeartbeat(), Tmpl: loadTemplates()}
	s := newScheduler(ctx, app)
	if !s.retryBlocked(ids[len(ids)-1], "media", now) {
		t.Fatal("late retry lost")
	}

	if len(s.retries)+len(s.mediaRetries)+len(s.coverRetries)+len(s.serverRetries) != 0 {
		t.Fatal("durable retry lookup populated a registry-sized cache")
	}

	// Bounded management pages include each archive exactly once.
	seen := map[string]bool{}
	after := ""
	for {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("after", after)
		out := httptest.NewRecorder()
		app.catalogueHome(out, req)
		if out.Code != 200 {
			t.Fatalf("page returned %d", out.Code)
		}
		page := out.Body.String()
		var last string
		count := 0
		for _, p := range ids {
			key := publicID(p)
			if strings.Contains(page, `data-podcast="`+key+`"`) {
				if seen[key] {
					t.Fatal("repeated page record")
				}
				seen[key] = true
				last = key
				count++
			}
		}
		if count > subscriptionPageSize {
			t.Fatal("unbounded page")
		}
		if !strings.Contains(page, `href="/subscriptions/after/`) {
			break
		}
		if last == "" || after == last {
			t.Fatal("cursor stalled")
		}
		after = last
	}
	if len(seen) != len(ids) {
		t.Fatal("missing page records", len(seen))
	}

	// Native source export has no aggregate XML byte/count ceiling and
	// actually uses anonymous file staging when it exceeds memory budget.
	spool, e := stageCatalogueOPML(ctx, r.catalogue, "")
	catMust(t, e)
	if spool.file == nil || spool.size <= maxOPMLSize {
		spool.close()
		t.Fatal("did not cross old export byte limit")
	}
	read, e := spool.reader()
	catMust(t, e)
	var doc OPML
	catMust(t, xml.NewDecoder(read).Decode(&doc))
	spool.close()
	if len(doc.Body.Outlines) != len(ids) {
		t.Fatal("truncated export")
	}
	found := false
	for _, o := range doc.Body.Outlines {
		if o.XMLURL == locator {
			found = true
		}
	}
	if !found {
		t.Fatal("new source not exported")
	}

	// Scope changes remain authoritative, and the archive export uses
	// only local archive URLs rather than upstream locators or credentials.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM rss_podcasts WHERE podcast_id=?`, id)
		return e
	}))
	spool, e = stageCatalogueOPML(ctx, r.catalogue, "https://archive.invalid")
	catMust(t, e)
	read, e = spool.reader()
	catMust(t, e)
	body, e := io.ReadAll(read)
	spool.close()
	catMust(t, e)
	if bytes.Contains(body, []byte("example.invalid")) || bytes.Contains(body, []byte("/archive/"+id+"/")) {
		t.Fatal("out-of-scope export")
	}
	doc = OPML{}
	catMust(t, xml.Unmarshal(body, &doc))
	if len(doc.Body.Outlines) != oldLimit {
		t.Fatal("archive scope count")
	}
	g := newRSSNativeTLS(t, r)
	for _, endpoint := range []struct {
		path  string
		count int
	}{{"/opml/export", len(ids)}, {"/distribution/opml", oldLimit}} {
		code, h, body := g.exchange(t, "POST", endpoint.path, rssTestCredential{}, nil, url.Values{})
		if code != 200 || h.Get("Cache-Control") != "no-store" {
			t.Fatal("export", endpoint.path, code)
		}
		var exported OPML
		catMust(t, xml.Unmarshal(body, &exported))
		if len(exported.Body.Outlines) != endpoint.count {
			t.Fatal("HTTP export incomplete", endpoint.path)
		}
		if endpoint.path == "/distribution/opml" && bytes.Contains(body, []byte("example.invalid")) {
			t.Fatal("archive export leaked upstream")
		}
	}
	var list bytes.Buffer
	catMust(t, runCatalogueLocal(ctx, r, client, localRequest{Action: "list"}, nil, &list))
	var summaries []localSummary
	catMust(t, json.Unmarshal(list.Bytes(), &summaries))
	if len(summaries) != len(ids) {
		t.Fatal("local list count")
	}
}
