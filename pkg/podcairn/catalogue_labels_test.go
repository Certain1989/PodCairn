package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCatalogueLabelProjectionMatchesFull(t *testing.T) {
	ctx, closeScope := withMetadataScope(context.Background())
	defer closeScope()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return retainPrivateLocators(ctx, tx, testPodcastID, map[string]bool{
			"synthetic-guid": true,
			"https://example.invalid/audio?episode=42":                     true,
			"https://example.invalid/token/synthetic%2520marker":           true,
			"https://example.invalid/audio?token=gr%C3%BC%C3%9Fe":          true,
			"https://example.invalid/audio?key=xy&sig=prefix123456789long": true,
		})
	}))
	check := func(ctx context.Context, conn *sql.Conn, text string) error {
		m, e := catalogueMeta(ctx, conn, testPodcastID)
		if e != nil {
			return e
		}
		m.Title, m.Author = text, text
		full := m
		if e = classifyCatalogue(ctx, conn, testPodcastID, &full); e != nil {
			return e
		}
		want := publicMeta(full)
		got, e := cataloguePublicMeta(ctx, conn, testPodcastID, &m)
		if e != nil {
			return e
		}
		if got.Title != want.Title || got.Author != want.Author || m.metadataClassified || m.metadataIndex != nil || len(m.privateMetadata) != 0 || m.MetadataContextRestricted != full.MetadataContextRestricted {
			t.Fatalf("label projection differs for synthetic fixture %q: title %q vs %q, author %q vs %q", text, got.Title, want.Title, got.Author, want.Author)
		}
		return nil
	}
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		for _, v := range []string{"ordinary narration", "synthetic marker", "synthetic%20marker", "synthetic-guid", "before xy after", "prefix123456789long", "prefix123456789", "GRÜßE", "gr%C3%BC%C3%9Fe", "Episode 42", "https://example.invalid/audio", "www.example.invalid", "control\x01", strings.Repeat("a", 1025)} {
			if e := check(ctx, conn, v); e != nil {
				return e
			}
		}
		return nil
	}))
	// Evidence that cannot be classified must invalidate even an unrelated
	// otherwise ordinary label, just as in the full reusable classifier.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return retainPrivateLocators(ctx, tx, testPodcastID, map[string]bool{"https://example.invalid/invalid?query=a;b": true})
	}))
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error { return check(ctx, conn, "ordinary narration") }))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error { return check(ctx, conn, "ordinary narration") }))
}

// A short request budget yields after a complete archive. The continuation
// must start at the following archive, not at the last prefetched key.
func TestCatalogueOverviewResumesAtLastComplete(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	var ids []string
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 3; i++ {
			id, folder := fmt.Sprintf("%032x", i), fmt.Sprintf("synthetic-%d", i)
			ids = append(ids, id)
			if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title) VALUES(?,?,?,?,?)`, id, folder, folder, "https://example.invalid/"+folder, "Readable "+folder); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO folder_claims VALUES(?,?,?,'owned')`, folder, folder, id); e != nil {
				return e
			}
		}
		return nil
	}))
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(short)
	w := httptest.NewRecorder()
	app.catalogueHome(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `data-podcast="`+publicID(ids[0])+`"`) || !strings.Contains(w.Body.String(), `href="/subscriptions/after/`+publicID(ids[0])+`"`) || strings.Contains(w.Body.String(), `data-podcast="`+publicID(ids[1])+`"`) {
		t.Fatal("wrong bounded overview page")
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("after", publicID(ids[0]))
	w = httptest.NewRecorder()
	app.catalogueHome(w, req)
	if w.Code != 200 || strings.Contains(w.Body.String(), `data-podcast="`+publicID(ids[0])+`"`) || strings.Contains(w.Body.String(), `href="/subscriptions/after/`) {
		t.Fatal("wrong continuation")
	}
	for _, id := range ids[1:] {
		if !strings.Contains(w.Body.String(), `data-podcast="`+publicID(id)+`"`) {
			t.Fatal("archive missing from continuation")
		}
	}
}
