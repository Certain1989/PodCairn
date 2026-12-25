package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A management page waits for a short catalogue transaction held by archive
// work, and only a catalogue that stays busy beyond the bounded wait yields
// the themed, retryable unavailable page instead of plain text.
func TestManagementReadWaitsForBusyCatalogue(t *testing.T) {
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	c := app.Roots.catalogue
	if w := request(h, protectedRequest("GET", "/backup", nil)); w.Code != 200 {
		t.Fatalf("idle storage page: %d", w.Code)
	}
	c.mu.Lock()
	released := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		c.mu.Unlock()
		close(released)
	}()
	if w := request(h, protectedRequest("GET", "/backup", nil)); w.Code != 200 {
		t.Fatalf("page failed during a short catalogue transaction: %d", w.Code)
	}
	<-released
	if c.requestWait != catalogueRequestWait {
		t.Fatalf("requests wait %s", c.requestWait)
	}
	c.requestWait = time.Second
	c.mu.Lock()
	start := time.Now()
	w := request(h, protectedRequest("GET", "/backup", nil))
	waited := time.Since(start)
	c.mu.Unlock()
	body := w.Body.String()
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("busy catalogue status %d headers %v", w.Code, w.Header())
	}
	if !strings.Contains(body, "Management temporarily unavailable") || !strings.Contains(body, "retry shortly") || !strings.Contains(body, `href="/backup"`) || !strings.Contains(body, `<nav`) {
		t.Fatal("busy catalogue did not render the themed recovery page")
	}
	if waited < c.requestWait || waited > c.requestWait+3*time.Second {
		t.Fatalf("unbounded or missing wait: %s", waited)
	}
	if w := request(h, protectedRequest("GET", "/backup", nil)); w.Code != 200 {
		t.Fatalf("page did not recover: %d", w.Code)
	}
}

// A new episode of a very large podcast is recorded in one transaction. A page
// that was interrupted by a write reads again, and the time it waits for the
// next long one does not count as its own.
func TestInterruptedPageOutlastsLongWrite(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	first := true
	n, e := captureStable(t.Context(), r.catalogue, func(ctx context.Context, s *managementCapture) (int, error) {
		if first {
			first = false
			r.catalogue.mu.Lock()
			time.AfterFunc(managementHold+time.Second, r.catalogue.mu.Unlock)
			return 0, errManagementChanged
		}
		var n int
		return n, s.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, `SELECT 1`).Scan(&n) })
	})
	if e != nil || n != 1 {
		t.Fatal(n, e)
	}
}
