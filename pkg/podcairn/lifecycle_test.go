package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeRetirementAndEmptyRemoval(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if !m.Retired || !m.Paused {
		t.Fatal("retirement not durable")
	}
	if e = editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.Paused = false; return true }); !errors.Is(e, errSettings) {
		t.Fatal("ordinary resume bypassed retirement")
	}
	opml, e := buildCatalogueOPML(ctx, r.catalogue)
	catMust(t, e)
	if strings.Contains(string(opml), "example.invalid") {
		t.Fatal("retired feed exported as active subscription")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if !m.Retired || !m.Paused {
		t.Fatal("retirement lost on reopen")
	}
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, false) }))
	m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if m.Retired || m.Paused {
		t.Fatal("resubscribe failed")
	}
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	m, e = loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if e = removeEmptySubscription(ctx, r, testPodcastID, m.Generation-1); !errors.Is(e, errSettings) {
		t.Fatal("stale removal confirmation accepted")
	}
	foreign := filepath.Join(media, "Example", "unknown.bin")
	catMust(t, os.WriteFile(foreign, []byte("unowned"), 0600))
	if e = removeEmptySubscription(ctx, r, testPodcastID, m.Generation); !errors.Is(e, errOccupied) {
		t.Fatal("nonempty removal accepted")
	}
	b, e := os.ReadFile(foreign)
	catMust(t, e)
	if string(b) != "unowned" {
		t.Fatal("foreign bytes changed")
	}
	catMust(t, os.Remove(foreign))
	// Even absent claimed files are not an empty subscription.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,'unknown.mp3','unknown.mp3','unknown','unknown')`, testPodcastID)
		return e
	}))
	if e = removeEmptySubscription(ctx, r, testPodcastID, m.Generation); !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("owned or unknown path claim removal accepted")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM path_claims WHERE reason='unknown'`); return e }))
	scratch := filepath.Join(media, archivePrivate, archiveStaging, "unrelated-scratch")
	catMust(t, os.WriteFile(scratch, []byte("unknown"), 0600))
	catMust(t, inventoryStagingHolds(ctx, r))
	catMust(t, removeEmptySubscription(ctx, r, testPodcastID, m.Generation))
	repairBytes(t, scratch, []byte("unknown"))
	catalogueCount(t, r.catalogue, "podcasts", 0)
	catalogueCount(t, r.catalogue, "episodes", 0)
	var reason string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT reason FROM folder_claims WHERE exact_name='Example'`).Scan(&reason)
	}))
	if reason != "unknown" {
		t.Fatal("directory claim released")
	}
	if _, e = os.Stat(filepath.Join(media, "Example")); e != nil {
		t.Fatal("directory mutated")
	}
	catMust(t, inventoryRootClaims(ctx, r))
	catalogueCount(t, r.catalogue, "folder_claims", 1)
	catMust(t, os.Remove(filepath.Join(media, "Example")))
	catMust(t, inventoryRootClaims(ctx, r))
	catalogueCount(t, r.catalogue, "folder_claims", 0)
}

func TestNativeSubscriptionManagementAndJobNavigation(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	id := publicID(testPodcastID)
	base := "/podcasts/" + id
	for _, action := range []string{"refresh", "verify"} {
		w := request(h, postRequest(base+"/"+action, s, url.Values{"from": {"home"}}))
		if w.Code != 202 || !strings.Contains(w.Body.String(), `href="/"`) || strings.Contains(w.Body.String(), `class="feed-url"`) {
			t.Fatalf("wrong job navigation %s: %d", action, w.Code)
		}
	}
	w := request(h, postRequest(base+"/unsubscribe", s, currentPauseForm(t, app.Roots.catalogue, testPodcastID, nil)))
	if w.Code != 303 {
		t.Fatalf("unsubscribe %d", w.Code)
	}
	for _, action := range []string{"pause", "resume"} {
		w = request(h, postRequest(base+"/"+action, s, url.Values{}))
		if w.Code != 400 {
			t.Fatal("ordinary acquisition control accepted retired archive")
		}
	}
	w = request(h, postRequest(base+"/resubscribe", s, currentPauseForm(t, app.Roots.catalogue, testPodcastID, nil)))
	if w.Code != 303 {
		t.Fatalf("resubscribe %d", w.Code)
	}
}
