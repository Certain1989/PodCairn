package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A fetch has already durably armed its disclosure barrier. Temporary
// contention from unrelated catalogue work must not discard the known
// context or require a restart merely because ordinary admission is busy.
func TestAncillaryProtectionCompletionContention(t *testing.T) {
	for _, success := range []bool{false, true} {
		name := "failed-fetch"
		if success {
			name = "retained-locator"
		}
		t.Run(name, func(t *testing.T) {
			r, _, _ := syntheticArchive(t)
			c := r.catalogue
			seedCatalogue(t, c)
			ctx := context.WithValue(t.Context(), schedulerCatalogueContext{}, true)
			const original = "https://example.invalid/original"
			const effective = "https://example.invalid/final?token=synthetic-private"
			fetchFailure := errors.New("synthetic upstream failure")
			released := make(chan struct{})
			called := false
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				// The test transport executes only after the durable hold was armed.
				called = true
				c.mu.Lock()
				time.AfterFunc(700*time.Millisecond, func() { c.mu.Unlock(); close(released) })
				if !success {
					return nil, fetchFailure
				}
				final, e := http.NewRequest(http.MethodGet, effective, nil)
				catMust(t, e)
				return syntheticResponse(final, []byte("synthetic"), "application/octet-stream"), nil
			})
			resp, e := fetchAncillary(ctx, c, client, testPodcastID, original, time.Second)
			if !called {
				t.Fatalf("fetch did not begin: %v", e)
			}
			<-released
			if resp != nil {
				defer resp.Body.Close()
			}
			if success {
				catMust(t, e)
				if resp == nil {
					t.Fatal("missing response")
				}
			} else if !errors.Is(e, fetchFailure) {
				t.Fatalf("fetch error lost: %v", e)
			}
			if c.recoveryRequired() {
				t.Fatal("temporary contention poisoned catalogue")
			}
			catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
				var held, restricted, retained bool
				e := q.QueryRowContext(t.Context(), `SELECT held_reason IS NOT NULL, EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=?1), EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=?1 AND value=?2) FROM podcasts WHERE podcast_id=?1`, testPodcastID, effective).Scan(&held, &restricted, &retained)
				if e == nil && (held || restricted || retained != success) {
					t.Fatalf("incorrect evidence: held=%v restricted=%v retained=%v", held, restricted, retained)
				}
				return e
			}))
		})
	}
}

func TestProtectionCompletionAdmissionBound(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	c.requestWait = time.Second // the length of the wait is not the subject
	c.mu.Lock()
	defer c.mu.Unlock()
	ordinary := t.Context()
	if e := c.write(ordinary, func(*sql.Tx) error { t.Fatal("ordinary admission bypassed"); return nil }); !errors.Is(e, errWriterBusy) {
		t.Fatal(e)
	}
	// Completion must respect cancellation even if a caller carries the
	// separate deletion-worker queue marker.
	ctx, stop := protectionCompletionContext(context.WithValue(ordinary, catalogueQueuedContext{}, true))
	defer stop()
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if e := c.write(short, func(*sql.Tx) error { t.Fatal("expired completion executed"); return nil }); !errors.Is(e, errWriterBusy) || short.Err() == nil {
		t.Fatalf("completion deadline not observed: %v", e)
	}
	if c.recoveryRequired() {
		t.Fatal("pre-transaction admission refusal poisoned catalogue")
	}
}

// A cancelled admitted worker must return without waiting for an unrelated
// transaction to finish or consuming the next available catalogue token.
func TestQueuedCatalogueAdmissionCancellation(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	c.mu.Lock()
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), catalogueQueuedContext{}, true), 30*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.read(ctx, func(*sql.Conn) error { return errors.New("cancelled admission executed") })
	}()
	select {
	case e := <-done:
		c.mu.Unlock()
		if !errors.Is(e, errWriterBusy) || ctx.Err() == nil {
			t.Fatalf("cancelled admission: %v", e)
		}
	case <-time.After(time.Second):
		c.mu.Unlock()
		<-done
		t.Fatal("queued cancellation waited for catalogue owner")
	}
	catMust(t, c.read(t.Context(), func(*sql.Conn) error { return nil }))
}
