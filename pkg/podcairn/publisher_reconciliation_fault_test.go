package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"
)

func reconciliationLogicalProof(t *testing.T, r *archiveRoots) []byte {
	t.Helper()
	var b bytes.Buffer
	catMust(t, exportLogical(context.Background(), r.catalogue, &b))
	return b.Bytes()
}

// A prospective rotation and its mappings have one transaction boundary.
// A real reservation refusal and a SQLite busy COMMIT cannot leave half a
// source switch, released deferrals or an unconfirmed alias behind.
func TestPublisherReconciliationAtomicFailures(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	media, e := os.Readlink(anchorDir(r.media))
	catMust(t, e)
	feed := feedWith(regeneratedItems(items, "relocated", true)...)
	scope, plan, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	if plan.proposed != 12 {
		t.Fatal("wrong proposal")
	}
	before := reconciliationLogicalProof(t, r)
	check := func() {
		t.Helper()
		if !bytes.Equal(before, reconciliationLogicalProof(t, r)) {
			t.Fatal("refused confirmation changed durable catalogue")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if e = commitCatalogueFeedReconciled(canceled, r.catalogue, testPodcastID, scope, feed, nil, confirm); e == nil {
		t.Fatal("canceled confirmation committed")
	}
	check()
	catMust(t, sharedDisk.setDeploymentPolicy(diskReservePolicy{absolute: math.MaxInt64}))
	defer func() { catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve())) }()
	e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm)
	catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve()))
	if !errors.Is(e, errBudget) {
		t.Fatal("expected actual reservation refusal", e)
	}
	check()
	reader, e := cataloguePool(filepath.Join(config, catalogueName))
	catMust(t, e)
	defer reader.Close()
	conn, e := checkedCatalogueConn(ctx, reader)
	catMust(t, e)
	defer conn.Close()
	tx, e := conn.BeginTx(ctx, nil)
	catMust(t, e)
	defer tx.Rollback()
	var count int
	catMust(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&count))
	e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm)
	if !errors.Is(e, errCatalogueUncertain) || !r.catalogue.recoveryRequired() {
		t.Fatal("uncertain commit did not hold writer", e)
	}
	catMust(t, tx.Rollback())
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check()
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	catalogueCount(t, r.catalogue, "episodes", 12)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestPublisherReconciliationPreparedAcquisition(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	media, e := os.Readlink(anchorDir(r.media))
	catMust(t, e)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, os.Mkdir(filepath.Join(media, folder), 0750))
	job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	id, e := beginAcquisition(ctx, r.catalogue, job.id, job.source, job.generation)
	catMust(t, e)
	data := syntheticPrepared(t, r, id) // ownership/publication protocol fixture, not a decoder test
	intent, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	feed := feedWith(regeneratedItems(items, "rotated", true)...)
	scope, _, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	before := reconciliationLogicalProof(t, r)
	if e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm); !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("rotation with prepared acquisition", e)
	}
	if !bytes.Equal(before, reconciliationLogicalProof(t, r)) {
		t.Fatal("refused rotation changed durable evidence")
	}
	staged, e := os.ReadFile(filepath.Join(media, archivePrivate, archiveStaging, intent.stage))
	catMust(t, e)
	if !bytes.Equal(staged, data) {
		t.Fatal("prepared bytes changed")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	actual, e := os.ReadFile(filepath.Join(media, folder, testFinalName))
	catMust(t, e)
	if !bytes.Equal(actual, data) {
		t.Fatal("prepared bytes lost at restart")
	}
	if e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm); !errors.Is(e, errStaleReconciliation) {
		t.Fatal("old proposal accepted after acquisition changed evidence", e)
	}
	scope, _, confirm = reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	actual, e = os.ReadFile(filepath.Join(media, folder, testFinalName))
	catMust(t, e)
	if !bytes.Equal(actual, data) {
		t.Fatal("rotation changed publication")
	}
	catalogueCount(t, r.catalogue, "episodes", 12)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
	catalogueCount(t, r.catalogue, "intents", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// A previously accepted companion's prepared bytes remain historical if a
// source is reconciled while its publication is interrupted.
func TestPublisherReconciliationPreparedCompanion(t *testing.T) {
	ctx := context.Background()
	r, media := companionPendingFixture(t, `<pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	stopped := errors.New("synthetic interruption")
	if e = runCompanionBoundary(t, r, func(step string) error {
		if step == "companion-prepared" {
			return stopped
		}
		return nil
	}); !errors.Is(e, stopped) {
		t.Fatal("prepared boundary", e)
	}
	intent, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	raw := largeCompanionFixture()
	feed, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>new-episode</guid><pubDate>Mon, 05 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/new-transcript.txt" type="text/plain"/></item></channel></rss>`))
	catMust(t, e)
	scope, plan, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	if plan.proposed != 1 {
		t.Fatal("missing independently supported proposal", plan.proposed)
	}
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 1)
	catalogueCount(t, r.catalogue, "companion_files", 1)
	target, e := protectedDirectory(ctx, r, testPodcastID, false)
	catMust(t, e)
	defer target.Close()
	f, e := inspectIntentFile(target, companionFilename(intent.asset))
	catMust(t, e)
	if f == nil {
		t.Fatal("prepared companion lost")
	}
	defer f.close()
	actual, e := io.ReadAll(f.file)
	catMust(t, e)
	if !bytes.Equal(actual, raw) {
		t.Fatal("historical companion changed")
	}
	var current string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(current_id,'') FROM companion_declarations WHERE locator=?`, "https://example.invalid/new-transcript.txt").Scan(&current)
	}))
	if current != "" {
		t.Fatal("old prepared bytes asserted as the new declaration")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// Competing accepted snapshots and confirmations cannot consume the same
// generation or leave a stale proposal partially applied. Either serialized
// writer may win; the losing proposal must be recomputed against durable state.
func TestPublisherReconciliationConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	migrated := regeneratedItems(items, "relocated", true)
	proposal := feedWith(migrated...)
	scope, _, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", proposal)
	// The ordinary refresh changes accepted metadata without changing identities.
	refreshed := append([]RSSItem(nil), items...)
	refreshed[0].Description = "New synthetic description"
	refresh := feedWith(refreshed...)
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		results <- commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, proposal, nil, confirm)
	}()
	go func() {
		<-start
		results <- mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), refresh)
	}()
	close(start)
	successes := 0
	for range 2 {
		e := <-results
		if e == nil {
			successes++
			continue
		}
		if !errors.Is(e, errStaleReconciliation) && !errors.Is(e, errAcquisitionHeld) && !errors.Is(e, errWriterBusy) {
			t.Fatal("unexpected concurrent outcome", e)
		}
	}
	if successes != 1 {
		t.Fatal("same generation consumed more or less than once", successes)
	}
	meta, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if meta.FeedURL == scope.requested {
		catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
	} else {
		catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
		if e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, proposal, nil, confirm); !errors.Is(e, errStaleReconciliation) {
			t.Fatal("losing preview remained authoritative", e)
		}
		scope, _, confirm = reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", proposal)
		catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, proposal, nil, confirm))
	}
	catalogueCount(t, r.catalogue, "episodes", 12)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// A confirmed alias can authorize a fresh exact-repair candidate, not an
// assertion that the publisher's new response has the archived bytes.
func TestPublisherReconciliationAliasRepair(t *testing.T) {
	ctx := context.Background()
	r, _, episode, path, raw, final, item := upstreamRepairFixture(t)
	item.GUID = "synthetic-repair-alias"
	feed := feedWith(item)
	scope, plan, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	if plan.proposed != 1 {
		t.Fatal("missing repair identity proposal", plan.proposed)
	}
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	p, e := previewRepair(ctx, r, testPodcastID, episode, "", "missing-exact", "upstream", localRepairAuthority(), repairFixtureClient(t, item.Enclosure.URL, raw), qualifiedRepairExchange, nil)
	catMust(t, e)
	if p.Mode != "missing-exact" || p.Candidate != catalogueDigest(final) {
		t.Fatal("alias repair did not prove exact bytes")
	}
	repairAbsent(t, path)
	catMust(t, confirmExactRepair(ctx, r, testPodcastID, episode, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
	repairBytes(t, path, final)
	catalogueCount(t, r.catalogue, "episodes", 1)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 1)
	catalogueCount(t, r.catalogue, "intents", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// A deletion approval and prospective identity confirmation cannot both
// authorize changes from the same generation. Neither commit itself removes
// archive bytes; a separately approved deletion journal owns that operation.
func TestPublisherReconciliationConcurrentDeletion(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	media, e := os.Readlink(anchorDir(r.media))
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, os.Mkdir(filepath.Join(media, folder), 0750))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	old := seedReconciliationScaleFiles(t, r, testPodcastID, media, folder, raw, 12)
	meta, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	feed := feedWith(regeneratedItems(items, "rotated", true)...)
	scope, _, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	start := make(chan struct{})
	confirmed, deleted := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		confirmed <- commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm)
	}()
	go func() {
		<-start
		deleted <- beginConfirmedDeletion(ctx, r, testPodcastID, meta.Generation, 12, true)
	}()
	close(start)
	a, b := <-confirmed, <-deleted
	if (a == nil) == (b == nil) {
		t.Fatal("expected exactly one same-generation approval", a, b)
	}
	if a == nil {
		if !errors.Is(b, errSettings) && !errors.Is(b, errWriterBusy) {
			t.Fatal("unexpected refused deletion", b)
		}
		catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
		catalogueCount(t, r.catalogue, "deletion_intents", 0)
	} else {
		if !errors.Is(a, errStaleReconciliation) && !errors.Is(a, errAcquisitionHeld) && !errors.Is(a, errWriterBusy) {
			t.Fatal("unexpected refused confirmation", a)
		}
		catalogueCount(t, r.catalogue, "publisher_identity_links", 0)
		catalogueCount(t, r.catalogue, "deletion_intents", 1)
	}
	catalogueCount(t, r.catalogue, "episodes", 12)
	for _, o := range old {
		assertUpgradeBytes(t, filepath.Join(media, folder, o.name), raw)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// Exercise a real SQLITE_FULL result while the new generation, mappings and
// metadata are being committed, not just an earlier reservation refusal.
// The page cap is on the isolated test database, not the host filesystem.
func TestPublisherReconciliationFullRollback(t *testing.T) {
	ctx := context.Background()
	r, items := reconciliationFixture(t, 12)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	media, e := os.Readlink(anchorDir(r.media))
	catMust(t, e)
	changed := regeneratedItems(items, "rotated", true)
	changed[0].Description = strings.Repeat("synthetic description ", 16000)
	feed := feedWith(changed...)
	scope, _, confirm := reconciliationProposal(t, r, testPodcastID, "https://example.invalid/rotated", feed)
	before := reconciliationLogicalProof(t, r)
	e = commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, func(tx *sql.Tx) error {
		var pages int
		if e := tx.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", pages))
		return e
	}, confirm)
	var se *sqlite.Error
	if !errors.As(e, &se) || se.Code()&255 != 13 || !errors.Is(e, errCatalogueUncertain) || !r.catalogue.recoveryRequired() {
		t.Fatal("expected actual FULL and held writer", e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	if !bytes.Equal(before, reconciliationLogicalProof(t, r)) {
		t.Fatal("full reconciliation left partial catalogue mutation")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catMust(t, commitCatalogueFeedReconciled(ctx, r.catalogue, testPodcastID, scope, feed, nil, confirm))
	catalogueCount(t, r.catalogue, "episodes", 12)
	catalogueCount(t, r.catalogue, "publisher_identity_links", 12)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
