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
	ctx := recording(context.WithValue(ordinary, catalogueQueuedContext{}, true))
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

// A catalogue that is busy for a moment refuses nothing. Whoever asked has its
// turn again, without a retry time or a lasting result.
func TestBusyCatalogueIsNoRefusal(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	ctx := context.WithValue(t.Context(), schedulerCatalogueContext{}, true)
	const id = "00000000000000000000000000000000"
	tries := map[string]func() error{
		"feed": func() error { return refreshCatalogue(ctx, r, nil, id, nil) },
		"held": func() error {
			return requalifyAccepted(ctx, r, schedulerJob{podcastID: id, episode: id}, feedScope{}, acceptedFeed{})
		},
		"stage":   func() error { _, e := createAcquisitionStageWithFault(ctx, r, id, nil); return e },
		"raw":     func() error { _, e := createAcquisitionRawWithFault(ctx, r, id, nil); return e },
		"clear":   func() error { return clearAcquisitionRawWithFault(ctx, r, id, nil) },
		"prepare": func() error { return prepareQualifiedAcquisition(ctx, r, id, "", "", qualifiedMedia{}, nil) },
	}
	holding, release, done := make(chan bool), make(chan bool), make(chan error)
	go func() {
		done <- r.catalogue.write(t.Context(), func(*sql.Tx) error { close(holding); <-release; return nil })
	}()
	<-holding
	for name, try := range tries {
		if e := try(); !errors.Is(e, errWriterBusy) || errors.Is(e, errAcquisitionHeld) {
			t.Errorf("%s while busy: %v", name, e)
		}
	}
	close(release)
	catMust(t, <-done)
	for name, try := range tries {
		if e := try(); e == nil || errors.Is(e, errWriterBusy) {
			t.Errorf("%s of something unknown: %v", name, e)
		}
	}
}
