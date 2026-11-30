package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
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

func TestRecoveryAcquisitionJournalRechecked(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	path := filepath.Join(media, "Example", testFinalName)
	foreign := []byte("foreign obstruction")
	catMust(t, os.WriteFile(path, foreign, 0640))
	if e := finishAcquisition(ctx, r, id, nil); !errors.Is(e, errAcquisitionHeld) {
		t.Fatal(e)
	}
	for range 2 {
		catMust(t, reconcileJournal(ctx, r, id))
		repairBytes(t, path, foreign)
		catalogueCount(t, r.catalogue, "intents", 1)
	}
	catMust(t, os.Remove(path))
	s := newScheduler(ctx, &App{Roots: r})
	s.retryHeldJournal(ctx)
	repairBytes(t, path, data)
	catalogueCount(t, r.catalogue, "intents", 0)
	catMust(t, r.Close())
	for range 2 {
		var e error
		r, e = acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, r))
		repairBytes(t, path, data)
		phase, hash := acquisitionState(t, r)
		if phase != "archived" || hash != catalogueDigest(data) {
			t.Fatal(phase, hash)
		}
		catMust(t, r.Close())
	}
}

func TestRecoveryStaleAcquisitionPreAndPost(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprint(linked), func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			id := seedAcquisition(t, r, media)
			data := syntheticPrepared(t, r, id)
			path := filepath.Join(media, "Example", testFinalName)
			v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
			catMust(t, e)
			if linked {
				catMust(t, os.Link(filepath.Join(media, archivePrivate, archiveStaging, v.stage), path))
			}
			if e = holdAcquisition(ctx, r.catalogue, v, "reconciliation-incomplete"); !errors.Is(e, errAcquisitionHeld) {
				t.Fatal(e)
			}
			catMust(t, rotateCatalogueSource(ctx, r.catalogue, testPodcastID, "https://example.invalid/new-feed"))
			catMust(t, reconcileJournal(ctx, r, id))
			catalogueCount(t, r.catalogue, "intents", 0)
			catalogueCount(t, r.catalogue, "path_claims", 1)
			if linked {
				repairBytes(t, path, data)
				phase, hash := acquisitionState(t, r)
				if phase != "archived" || hash != catalogueDigest(data) {
					t.Fatal(phase, hash)
				}
			} else {
				repairAbsent(t, path)
				phase, hash := acquisitionState(t, r)
				if phase != "held" || hash != "" {
					t.Fatal(phase, hash)
				}
			}
		})
	}
}

func TestRecoveryApprovedRepairRechecked(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint(stale), func(t *testing.T) {
			ctx := context.Background()
			r, cfg, backup, path, data := missingRepairFixture(t)
			p, e := previewMissingRepair(ctx, r, testPodcastID, testEpisodeID, backup, nil)
			catMust(t, e)
			interrupted := errors.New("synthetic approval interruption")
			e = confirmMissingRepair(ctx, r, testPodcastID, testEpisodeID, p.Transaction, p.Token, func(step string) error {
				if step == "after-repair-approval" {
					return interrupted
				}
				return nil
			})
			if !errors.Is(e, interrupted) {
				t.Fatal(e)
			}
			catMust(t, r.Close())
			catMust(t, os.WriteFile(path, []byte("foreign"), 0640))
			r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer r.Close()
			catMust(t, recoverAcquisitions(ctx, r))
			catMust(t, reconcileJournal(ctx, r, p.Transaction))
			repairBytes(t, path, []byte("foreign"))
			catalogueCount(t, r.catalogue, "repair_history", 0)
			if stale {
				catMust(t, rotateCatalogueSource(ctx, r.catalogue, testPodcastID, "https://example.invalid/new-feed"))
			}
			catMust(t, os.Remove(path))
			catMust(t, reconcileJournal(ctx, r, p.Transaction))
			catalogueCount(t, r.catalogue, "intents", 0)
			if stale {
				repairAbsent(t, path)
				catalogueCount(t, r.catalogue, "repair_history", 0)
			} else {
				repairBytes(t, path, data)
				assertExactHistory(t, r, p.Transaction, data)
			}
		})
	}
}

func TestRecoveryIdentityCurrentEvidence(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("recoverable", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a.mp3")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
	var id string
	var ordinal int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT episode_id,ordinal FROM episodes WHERE guid=?`, a.GUID).Scan(&id, &ordinal)
	}))
	b := a
	b.Title = "Contradiction"
	b.Enclosure.URL = "https://example.invalid/b.mp3"
	for i := int64(1); i <= 5; i++ {
		b.Description = fmt.Sprint(i)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(i), feedWith(a, b)))
		catalogueCount(t, r.catalogue, "observations", 1)
	}
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(6), feedWith(b)))
	var phase string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT phase FROM episodes WHERE episode_id=?`, id).Scan(&phase)
	}))
	if phase != "held" {
		t.Fatal(phase)
	}
	a.Enclosure.URL = "https://example.invalid/a.mp3?token=synthetic-new"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(7), feedWith(a)))
	var actualOrdinal int
	var locator string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT phase,ordinal,current_locator FROM episodes WHERE episode_id=?`, id).Scan(&phase, &actualOrdinal, &locator)
	}))
	if phase != "pending" || ordinal != actualOrdinal || locator != a.Enclosure.URL {
		t.Fatal("identity not recovered")
	}
	catalogueCount(t, r.catalogue, "observations", 0)
}

func TestRecoveryUnallocatedIdentityCapacity(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("unallocated-overflow", "Ambiguous", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a.mp3")
	// The old two-byte summary really would conflate these identities.
	oldBucket := func(g string) uint16 {
		h := sha256.Sum256([]byte("guid\x00" + g))
		return binary.BigEndian.Uint16(h[:2])
	}
	var other string
	for i := 0; i < 1000000; i++ {
		g := fmt.Sprintf("synthetic-collision-%d", i)
		if oldBucket(g) == oldBucket(a.GUID) {
			other = g
			break
		}
	}
	if other == "" {
		t.Fatal("no deterministic old collision")
	}
	b := sampleItem(other, "Other", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/b.mp3")
	c := a
	c.Title = "Independent corroboration"
	for range 20 {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return insertFeedObservationBounded(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", a, 0, 0)
		}))
	}
	// Contradictory independent evidence must remain held, not a collision.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return insertFeedObservationBounded(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", c, 0, 0)
	}))
	catalogueCount(t, r.catalogue, "identity_overflow", 1)
	catalogueCount(t, r.catalogue, "observations", 0)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a, b)))
	var found int
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE guid=?`, b.GUID).Scan(&found)
	}))
	if found != 1 {
		t.Fatal("unrelated identity collision persisted")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE guid=?`, a.GUID).Scan(&found)
	}))
	if found != 0 {
		t.Fatal("contradictory identity admitted")
	}
	catalogueCount(t, r.catalogue, "accepted_items", 2)
}

func TestRecoveryCompactEvidenceResolvesAndReleasesCapacity(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("compact-one", "First", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a.mp3")
	b := sampleItem("compact-two", "Second", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/b.mp3")
	// A one-record capacity test, not a production limit change.
	remember := func(item RSSItem) error {
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return rememberCompactIdentity(ctx, tx, testPodcastID, 0, item, &observationBudget{}, 1)
		})
	}
	catMust(t, remember(a))
	catMust(t, remember(a))
	partial := a
	partial.PubDate = ""
	catMust(t, remember(partial))
	if e := remember(b); !errors.Is(e, errBudget) {
		t.Fatal("capacity not enforced", e)
	}
	catalogueCount(t, r.catalogue, "identity_overflow", 1)
	catMust(t, r.Close())
	var e error
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
	catalogueCount(t, r.catalogue, "identity_overflow", 0)
	catMust(t, remember(b))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(a, b)))
	catalogueCount(t, r.catalogue, "identity_overflow", 0)
	catalogueCount(t, r.catalogue, "episodes", 3)
	var unknown bool
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT index_history_unknown FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&unknown)
	}))
	if unknown {
		t.Fatal("ordinary capacity became sticky")
	}
}

func TestRecoveryRetryStateRestart(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	now := time.Now()
	requests := 0
	status := 429
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		requests++
		body := ""
		if status == 200 {
			body = `<rss><channel><title>Example</title><item><guid>new</guid><title>Episode</title><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/new.mp3" length="100" type="audio/mpeg"/></item></channel></rss>`
		}
		return &http.Response{StatusCode: status, Request: req, ContentLength: int64(len(body)), Header: http.Header{"Retry-After": {"600"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	makeScheduler := func() *legacyScheduler {
		s := newScheduler(ctx, &App{Roots: r, Client: client, Heartbeat: NewPollHeartbeat()})
		s.retryClock = func() time.Time { return now }
		return s
	}
	s := makeScheduler()
	for i := 0; i < 20; i++ {
		if s.refreshV2(testPodcastID, newPassBudget(media), nil) {
			t.Fatal("unexpected success")
		}
		for range 3 {
			s.refreshV2(testPodcastID, newPassBudget(media), nil)
		}
		if requests != i+1 {
			t.Fatal("backoff requests", requests, i)
		}
		if !s.retryBlocked(testPodcastID, "media", now) || !s.retryBlocked(testPodcastID, "cover", now) {
			t.Fatal("shared limit missing")
		}
		catalogueCount(t, r.catalogue, "upstream_retry", 2)
		now = now.Add(61 * time.Minute)
		status = 503
	}
	catMust(t, r.Close())
	var e error
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	// Restart while the last deadline still applies.
	now = now.Add(-60 * time.Minute)
	s = makeScheduler()
	catMust(t, s.loadNativeRetries())
	if !s.retryBlocked(testPodcastID, "feed", now) {
		t.Fatal("retry deadline lost")
	}
	s.refreshV2(testPodcastID, newPassBudget(media), nil)
	if requests != 20 {
		t.Fatal("restart storm")
	}
	now = now.Add(61 * time.Minute)
	status = 200
	if !s.refreshV2(testPodcastID, newPassBudget(media), nil) {
		t.Fatal("corrected server not recovered")
	}
	if requests != 21 {
		t.Fatal(requests)
	}
	catalogueCount(t, r.catalogue, "upstream_retry", 0)
}

func TestRecoveryQuietIdentityEvidence(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("quiet", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a.mp3")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(a)))
	// Model an episode whose independent operational hold delayed clearing
	// a conflict after the corrected snapshot had already been committed.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var id string
		if e := tx.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid=?`, a.GUID).Scan(&id); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `UPDATE episodes SET phase='held',error_code='identity-conflict' WHERE episode_id=?`, id); e != nil {
			return e
		}
		return insertFeedObservation(ctx, tx, testPodcastID, id, 0, "conflict", "identity-conflict", a)
	}))
	scope := testCatalogueFeedScope(1)
	catMust(t, acceptCatalogueNotModified(ctx, r.catalogue, testPodcastID, scope, scope.validators))
	catalogueCount(t, r.catalogue, "observations", 0)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if j.ep.EnclosureURL != a.Enclosure.URL {
		t.Fatal("wrong recovered locator")
	}
}
