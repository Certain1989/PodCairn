package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"os"
	"time"
)

// Collect complete results only in tests. Production paths use bounded
// iteration or a staged stream instead.
func catalogueIDs(ctx context.Context, c *catalogue) ([]string, error) {
	var ids []string
	e := c.read(ctx, func(conn *sql.Conn) error {
		return eachCatalogueID(ctx, conn, false, func(id string) error {
			ids = append(ids, id)
			return nil
		})
	})
	return ids, e
}

func buildCatalogueOPML(ctx context.Context, c *catalogue) ([]byte, error) {
	spool, e := stageCatalogueOPML(ctx, c, "")
	if e != nil {
		return nil, e
	}
	defer spool.close()
	r, e := spool.reader()
	if e != nil {
		return nil, e
	}
	return io.ReadAll(r)
}

// Record physical ownership immediately after exclusive create, before writes.
// A crash in the gap leaves an empty file, see scratch.
func createAcquisitionStage(ctx context.Context, r *archiveRoots, id string) (*os.File, error) {
	return createAcquisitionStageWithFault(ctx, r, id, nil)
}

// Normal open never recreates missing local settings.
func openConfiguredArchive(ctx context.Context, cfg Config, requireMount bool) (*archiveRoots, Config, error) {
	return openConfiguredArchiveMode(ctx, cfg, requireMount, false)
}

func openConfiguredArchiveMode(ctx context.Context, cfg Config, requireMount, readOnly bool) (*archiveRoots, Config, error) {
	return openConfiguredArchivePolicy(ctx, cfg, requireMount, readOnly, false)
}

func openConfiguredArchivePolicy(ctx context.Context, cfg Config, requireMount, readOnly, refuseJournal bool) (*archiveRoots, Config, error) {
	r, e := acquireConfiguredRoots(ctx, cfg, requireMount, readOnly, refuseJournal)
	if e != nil {
		return nil, cfg, e
	}
	return r, r.configuration, nil
}

// Normal writer open never creates locks, directories, sentinel or catalogue.
// It also refuses pending initialization/restore; recovery is explicit.
func acquireArchiveRoots(ctx context.Context, configPath, mediaPath string, requireMount bool) (*archiveRoots, error) {
	return acquireArchiveRootsMode(ctx, configPath, mediaPath, requireMount, false)
}

func acquireArchiveRootsMode(ctx context.Context, configPath, mediaPath string, requireMount, readOnly bool) (*archiveRoots, error) {
	return acquireArchiveRootsPolicy(ctx, configPath, mediaPath, requireMount, readOnly, false)
}

func acquireArchiveRootsPolicy(ctx context.Context, configPath, mediaPath string, requireMount, readOnly, refuseJournal bool) (*archiveRoots, error) {
	return acquireConfiguredRoots(ctx, Config{ConfigDir: configPath, MediaDir: mediaPath, ManagementMode: "headless"}, requireMount, readOnly, refuseJournal)
}

// Explicit initialization for a verified empty pair of roots only. No
// retry automatically adopts partial state. Pending or partial initialization
// is preserved, and ordinary startup refuses it.
func initializeEmptyArchive(ctx context.Context, configPath, mediaPath string, requireMount bool, permissions archivePermissions) (*archiveRoots, error) {
	r, err := openDistinctRoots(configPath, mediaPath, requireMount)
	if err != nil {
		return nil, err
	}
	if !emptyDir(r.config) || !emptyDir(r.media) {
		_ = r.Close()
		return nil, errOccupied
	}
	return initializeVerifiedEmptyRoots(ctx, r, permissions)
}

func preflightBackupConfig(ctx context.Context, d *os.File, cfg Config, m backupManifest) (settingsRecord, int64, archivePermissions, error) {
	return preflightBackupConfigMode(ctx, d, cfg, m, nil)
}

func backupArchive(ctx context.Context, cfg Config, dir string, requireMount bool) error {
	return backupArchiveCore(ctx, cfg, dir, requireMount, "")
}

func (l *diskLedger) reserve(space diskSpace, n int64) (func(), error) {
	return l.reserveDevice(0, space, n)
}

// Complete collection for callers explicitly asking for the full due set.
// The production scheduler uses the page API and yields between pages.
func dueCompanionPodcasts(ctx context.Context, c *catalogue, now time.Time) ([]string, error) {
	var ids []string
	after := ""
	for {
		page, next, e := dueCompanionPodcastPage(ctx, c, now, after)
		if e != nil {
			return nil, e
		}
		ids = append(ids, page...)
		if next == "" {
			return ids, nil
		}
		after = next
	}
}

// Caller holds the podcast lock. Reserve an intent before creating scratch;
// an uncertain commit or a crash cannot authorize adopting unknown bytes.
func retainCompanionFile(ctx context.Context, r *archiveRoots, a companionAsset, p feedControl, effective string, body io.Reader, length int64, closeBody func() error, validators FeedValidators, fault acquisitionFault) error {
	return retainCompanionFileWithLimit(ctx, r, a, p, effective, body, length, length >= 0, closeBody, validators, fault, maxLargeCompanionBytes)
}

func safeCover(data []byte) ([]byte, error) {
	return safeCoverBounded(context.Background(), data, maxCoverBytes)
}

// Retention of a qualified original does not require the derivative encoder
// to fit its output budget. Unrenderable originals remain private.
func qualifyCoverOriginal(data []byte, inputLimit int64) error {
	if !coverDecode.TryLock() {
		return errBudget
	}
	defer coverDecode.Unlock()
	if int64(len(data)) > inputLimit {
		return errCover
	}
	if isWebP(bytes.NewReader(data), int64(len(data))) {
		return inspectWebPStill(data)
	}
	_, err := decodeCoverReader(context.Background(), bytes.NewReader(data), int64(len(data)))
	return err
}

// Inspect still-image WebP framing before decoding, and for the retention of
// originals that are too large to decode. The RIFF size, chunk extents,
// key-frame header and canvas are checked.
// See https://developers.google.com/speed/webp/docs/riff_container.
func inspectWebPStill(b []byte) error {
	return inspectWebPStillReader(context.Background(), bytes.NewReader(b), int64(len(b)))
}

func loadDeletionPlan(ctx context.Context, c *catalogue, id string) (deletionPlan, error) {
	return loadDeletionPlanView(ctx, c, id, false)
}

func beginDeletion(ctx context.Context, r *archiveRoots, id string, generation uint64, owned int) error {
	return beginConfirmedDeletion(ctx, r, id, generation, owned, false)
}

func nextDeletion(ctx context.Context, c *catalogue) (string, error) {
	return nextDeletionAfter(ctx, c, "")
}

// ParseFeed parses RSS XML bytes into an RSSFeed.
func ParseFeed(data []byte) (*RSSFeed, error) {
	return parseFeedEncoded(data, nil)
}

func parseFeedEncoded(data []byte, header http.Header) (*RSSFeed, error) {
	return parseFeedScoped(data, header, "")
}

func parseFeedScoped(data []byte, header http.Header, effective string) (*RSSFeed, error) {
	return parseFeedScopedWithBudgets(data, header, effective, defaultResourceBudgets())
}

func catalogueFilename(ctx context.Context, r *archiveRoots, j catalogueJob) (string, error) {
	return qualifiedCatalogueFilename(ctx, r, j, mediaForFormat("mp3"))
}

// Keep config/journal and media/scratch reservations in the same conservative
// ledger when they share a physical device. Independent devices have
// independent capacity and reserved counters.
func reserveCatalogueJob(ctx context.Context, r *archiveRoots) (func(), error) {
	return reserveCatalogueJobWithLimit(ctx, r, maxEpisodeBytes)
}

// Only a new pending catalogue may receive an import. The restore caller
// must hold original in-flight identities before activating a copied archive.
func importLogical(ctx context.Context, c *catalogue, reader io.Reader) error {
	return importLogicalBounded(ctx, c, reader, 64<<20)
}

// ParseOPML reads an OPML document and extracts all RSS feed URLs.
// It handles nested outlines (grouped feeds).
func ParseOPML(r io.Reader) ([]string, error) {
	return parseOPMLWithBudgets(r, defaultResourceBudgets())
}

func newCheckedClient(ctx context.Context) *checkedClient {
	return newPolicyCheckedClient(ctx, nil)
}

func newCatalogueCheckedClient(ctx context.Context, c *catalogue) *checkedClient {
	return newCatalogueCheckedClientWithBudgets(ctx, c, defaultResourceBudgets())
}

func planMissingRepair(ctx context.Context, r *archiveRoots, podcast, episode, root string) (repairReport, verificationTarget, error) {
	return planExactRepair(ctx, r, podcast, episode, root, "missing-exact", qualifiedRepairExchange)
}

func confirmMissingRepair(ctx context.Context, r *archiveRoots, podcast, episode, id, token string, fault acquisitionFault) error {
	return confirmExactRepair(ctx, r, podcast, episode, id, token, "missing-exact", qualifiedRepairExchange, fault)
}

func confirmExactRepair(ctx context.Context, r *archiveRoots, podcast, episode, id, token, mode string, qualify exchangeQualification, fault acquisitionFault) error {
	return confirmRepair(ctx, r, podcast, episode, id, token, mode, localRepairAuthority(), qualify, fault)
}

func newRSSDelivery(ctx context.Context, roots *archiveRoots, origin string) *rssDelivery {
	return newRSSDeliveryWithBudgets(ctx, roots, origin, defaultResourceBudgets())
}

func eachCatalogueID(ctx context.Context, q catalogueQuery, archivesOnly bool, fn func(string) error) error {
	after := ""
	for {
		ids, e := catalogueIDPage(ctx, q, after, archivesOnly, subscriptionPageSize)
		if e != nil {
			return e
		}
		for _, id := range ids {
			if e = ctx.Err(); e != nil {
				return e
			}
			if e = fn(id); e != nil {
				return e
			}
			after = id
		}
		if len(ids) < subscriptionPageSize {
			return nil
		}
	}
}

func (s *archiveScheduler) pollArchive() {
	if p := s.startPoll(); p != nil {
		for !s.stepPoll(p) {
		}
		s.acquireReady(p.budget)
	}
}

func (s *archiveScheduler) hasQueued() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue) != 0
}

func (s *archiveScheduler) acquireReady(budget *passBudget) {
	if p := s.startMedia(budget); p != nil {
		for !s.hasQueued() && !s.stepMedia(p) {
		}
	}
}

// lockPodcast waits for exclusive access and returns the function that ends
// it. The returned function ignores every call after the first, so a repeated
// release cannot end another holder's access.
func lockPodcast(id string) func() {
	unlock, _ := waitPodcast(context.Background(), id, podcastExclusive)
	return unlock
}

// podcastLockCount reports how many per-podcast locks are currently tracked.
// Used by tests to assert the map does not grow without bound.
func podcastLockCount() int {
	podcastLocks.mu.Lock()
	defer podcastLocks.mu.Unlock()
	return len(podcastLocks.m)
}

func (q *verificationHintQueue) peek(now time.Time) (verificationHint, bool) {
	return q.peekWithin(now, verificationHintByteCap)
}

func (q *verificationHintQueue) clear() {
	q.mu.Lock()
	q.entries = nil
	q.order = nil
	q.byPodcast = nil
	q.mu.Unlock()
}
