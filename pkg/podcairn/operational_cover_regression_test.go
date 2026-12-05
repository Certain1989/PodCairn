package podcairn

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOperationalBackupStatusRequiresEvidence(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	app := &App{Roots: r}
	h := testGate(t, app).middleware(app.routes())
	check := func(code int, readiness, backup string) {
		t.Helper()
		w := request(h, protectedRequest("GET", "/status.json", nil))
		var status operationalStatus
		catMust(t, json.Unmarshal(w.Body.Bytes(), &status))
		if w.Code != code || status.Readiness != readiness || status.Backup != backup || (status.Recorded != nil) != (readiness == "ready") {
			t.Fatalf("status=%d readiness=%s backup=%s recorded=%t", w.Code, status.Readiness, status.Backup, status.Recorded != nil)
		}
	}
	check(200, "ready", "not-configured")
	busy := func() {
		r.catalogue.mu.Lock()
		defer r.catalogue.mu.Unlock()
		check(503, "unavailable", "unknown")
	}
	busy()
	s := newSnapshotScheduler(ctx, r, filepath.Join(t.TempDir(), "backup"), false)
	policy := defaultSnapshotPolicy()
	catMust(t, s.configure(ctx, policy, time.Now(), currentSnapshotPolicyToken(t, r.catalogue)))
	check(200, "ready", "disabled")
	policy.Enabled = true
	catMust(t, s.configure(ctx, policy, time.Now(), currentSnapshotPolicyToken(t, r.catalogue)))
	check(200, "ready", "never")
	busy()
	check(200, "ready", "never")
	marker := filepath.Join(media, archivePrivate, archiveSentinel)
	catMust(t, os.Rename(marker, marker+".unavailable"))
	check(503, "unavailable", "unknown")
	catMust(t, os.Rename(marker+".unavailable", marker))
	check(200, "ready", "never")
}

func TestManagementCoverCatalogueContention(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	var count atomic.Int32
	count.Store(1)
	var reject atomic.Bool
	client := nativeTestClient(t, ctx, &count, &reject)
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget(anchorDir(r.media)))
	catMust(t, e)
	app := &App{Roots: r, coverSlots: make(chan struct{}, 2)}
	h := testGate(t, app).middleware(app.routes())
	path := "/podcasts/" + publicID(id) + "/cover.jpg"
	cover := func() []byte {
		t.Helper()
		w := request(h, protectedRequest("GET", path, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("qualified cover: %d %v", w.Code, w.Header())
		}
		return w.Body.Bytes()
	}
	before := cover()
	checkUnknown := func(slug string) {
		t.Helper()
		if w := request(h, protectedRequest("GET", "/podcasts/"+slug+"/cover.jpg", nil)); w.Code != 404 {
			t.Fatalf("unknown cover: %d", w.Code)
		}
	}
	checkUnknown(publicID(strings.Repeat("0", 32)))
	func() {
		r.catalogue.mu.Lock()
		defer r.catalogue.mu.Unlock()
		w := request(h, protectedRequest("GET", path, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml" || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Body.String(), "<svg ") || bytes.Equal(before, w.Body.Bytes()) {
			t.Fatalf("uncertain cover: %d %v", w.Code, w.Header())
		}
		checkUnknown("invalid")
		anon := protectedRequest(http.MethodGet, path, nil)
		anon.Header.Del("Authorization")
		if w := request(h, anon); w.Code != 401 {
			t.Fatalf("anonymous cover: %d", w.Code)
		}
	}()
	if !bytes.Equal(before, cover()) {
		t.Fatal("cover did not recover unchanged")
	}
	checkUnknown(publicID(strings.Repeat("0", 32)))
}
