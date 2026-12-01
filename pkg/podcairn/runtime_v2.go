package podcairn

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// The checked client still sends unconditional requests. Record the actual
// effective resource, never a caller-invented redirect scope. An unsolicited
// 304 is rejected rather than acknowledging a prior generation.
func fetchCatalogueSnapshot(client HTTPClient, locator string) (*RSSFeed, string, FeedValidators, error) {
	return fetchScopedCatalogueSnapshot(client, locator, FeedValidators{})
}
func fetchScopedCatalogueSnapshot(client HTTPClient, locator string, sent FeedValidators) (*RSSFeed, string, FeedValidators, error) {
	req, e := http.NewRequest(http.MethodGet, locator, nil)
	if e != nil {
		return nil, "", FeedValidators{}, errOutboundPolicy
	}
	var resp *http.Response
	if checked, ok := client.(*checkedClient); ok {
		resp, e = checked.doScoped(req, 2*time.Minute, sent)
	} else {
		if sent.ETag != "" {
			req.Header.Set("If-None-Match", sent.ETag)
		}
		if sent.LastModified != "" {
			req.Header.Set("If-Modified-Since", sent.LastModified)
		}
		resp, e = client.Do(req)
	}
	if e != nil {
		return nil, "", FeedValidators{}, errOutboundFetch
	}
	defer resp.Body.Close()
	effective := locator
	if resp.Request != nil && resp.Request.URL != nil {
		effective = resp.Request.URL.String()
	} else if _, ok := client.(*checkedClient); ok {
		return nil, "", FeedValidators{}, errOutboundPolicy
	}
	if !validNewLocator(effective) {
		return nil, "", FeedValidators{}, errOutboundPolicy
	}
	validators := FeedValidators{ETag: boundedValidator(resp.Header.Get("ETag")), LastModified: usableLastModified(resp.Header.Get("Last-Modified"), effective)}
	if resp.StatusCode == http.StatusNotModified {
		if sent.ETag == "" && sent.LastModified == "" || effective != locator || resp.Request == nil || resp.Request.Header.Get("If-None-Match") != sent.ETag || resp.Request.Header.Get("If-Modified-Since") != sent.LastModified || resp.Body.Close() != nil {
			return nil, "", FeedValidators{}, errOutboundFetch
		}
		return nil, effective, validators, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", FeedValidators{}, upstreamHTTPFailure(resp)
	}
	var body io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" && !resp.Uncompressed {
		gz, e := gzip.NewReader(resp.Body)
		if e != nil {
			return nil, "", FeedValidators{}, errBodyRead
		}
		defer gz.Close()
		body = gz
	} else if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" && !resp.Uncompressed {
		return nil, "", FeedValidators{}, errBodyRead
	}
	raw, e := readBounded(body, maxFeedSize)
	if e != nil {
		return nil, "", FeedValidators{}, e
	}
	if resp.Body.Close() != nil {
		return nil, "", FeedValidators{}, errBodyRead
	}
	feed, e := ParseFeed(raw)
	if e != nil {
		return nil, "", FeedValidators{}, e
	}
	for i := range feed.Channel.Items {
		item := &feed.Channel.Items[i]
		if item.Enclosure.URL != "" && !validNewLocator(item.Enclosure.URL) {
			if loc := companionURL(effective, item.Enclosure.URL); loc != "" {
				item.Enclosure.URL = loc
			}
		}
	}
	return feed, effective, FeedValidators{ETag: boundedValidator(resp.Header.Get("ETag")), LastModified: usableLastModified(resp.Header.Get("Last-Modified"), effective)}, nil
}

func catalogueMeta(ctx context.Context, q catalogueQuery, id string) (PodcastMeta, error) {
	var m PodcastMeta
	var filter, changed, held string
	var generation, source int64
	e := q.QueryRowContext(ctx, `SELECT podcast_id,source_url,title,author,description,image_url,paused,generation,source_generation,filters,coalesce(last_changed_at,''),metadata_history_unknown OR index_history_unknown OR `+mediaProtectionIncompleteSQL+`,coalesce(held_reason,'') FROM podcasts p WHERE podcast_id=?`, id).Scan(&m.Slug, &m.FeedURL, &m.Title, &m.Author, &m.Description, &m.ImageURL, &m.Paused, &generation, &source, &filter, &changed, &m.MetadataHistoryUnknown, &held)
	if e != nil {
		return m, e
	}
	m.Invalid = held != ""
	m.Deleting = held == "deletion-in-progress"
	m.Generation = uint64(generation)
	m.SourceGeneration = uint64(source)
	m.LastChangedAt, _ = time.Parse(time.RFC3339Nano, changed)
	f, e := decodeCatalogueFilters(filter)
	if e != nil {
		return m, e
	}
	m.Retired = f.Retired
	m.descriptiveMetadata = !f.StrictMetadata
	m.MetadataContextRestricted, e = contextRestricted(ctx, q, id)
	if e != nil {
		return m, e
	}
	if m.Retired && !m.Paused {
		return m, errCatalogue
	}
	m.SkipPatterns = f.SkipPatterns
	m.DownloadAfter = f.DownloadAfter
	return m, nil
}
func loadCatalogueMeta(ctx context.Context, c *catalogue, id string) (PodcastMeta, error) {
	var m PodcastMeta
	e := c.read(ctx, func(conn *sql.Conn) error { var e error; m, e = catalogueMeta(ctx, conn, id); return e })
	return m, e
}
func catalogueIDs(ctx context.Context, c *catalogue) ([]string, error) {
	var ids []string
	e := c.read(ctx, func(conn *sql.Conn) error {
		rows, e := conn.QueryContext(ctx, `SELECT podcast_id FROM podcasts ORDER BY podcast_id LIMIT ?`, maxSubscriptions+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if len(ids) > maxSubscriptions {
		return nil, errBudget
	}
	return ids, e
}
func resolveCatalogue(ctx context.Context, c *catalogue, id string) (string, error) {
	ids, e := catalogueIDs(ctx, c)
	if e != nil {
		return "", e
	}
	for _, p := range ids {
		if publicID(p) == id {
			return p, nil
		}
	}
	return "", errArchiveNotFound
}

func refreshCatalogue(ctx context.Context, r *archiveRoots, client HTTPClient, id string, expected *legacyJob) error {
	p, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil || p.Paused || p.Deleting {
		return errAcquisitionHeld
	}
	// Reconcile physical evidence before checking eligibility, including a
	// previously unavailable folder. Never hold the podcast lock over I/O
	// to the upstream server.
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return errWriterBusy
	}
	e = inventoryPodcastClaims(ctx, r, id)
	unlock()
	if e != nil {
		return e
	}
	p, e = loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil || p.Paused || p.Invalid {
		return errAcquisitionHeld
	}
	if expected != nil && (p.Generation != expected.generation || p.SourceGeneration != expected.sourceGeneration) {
		return errAcquisitionHeld
	}
	var control feedControl
	var limited, scanned bool
	if e = r.catalogue.read(ctx, func(conn *sql.Conn) error {
		var e error
		control, e = loadFeedControl(ctx, conn, id)
		if e != nil {
			return e
		}
		limited, e = capacityLimited(ctx, conn, id)
		if e != nil {
			return e
		}
		scanned = true
		if r.catalogue.version >= 4 {
			return conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_scans WHERE podcast_id=?)`, id).Scan(&scanned)
		}
		return nil
	}); e != nil {
		return e
	}
	scope := feedScope{requested: p.FeedURL, effective: p.FeedURL, source: int64(p.SourceGeneration), generation: int64(p.Generation)}
	var sent FeedValidators
	if scanned && !limited && control.current(scope) && control.accepted(scope) {
		sent = FeedValidators{ETag: control.etag, LastModified: control.lastModified}
	}
	episode, e := scheduledRequalification(ctx, r.catalogue, id, time.Now())
	if e != nil {
		return e
	}
	if episode != "" {
		sent = FeedValidators{}
	}
	feed, effective, validators, e := fetchScopedCatalogueSnapshot(client, p.FeedURL, sent)
	if e != nil {
		return e
	}
	unlock, ok = tryLockPodcast(id)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	scope.effective = effective
	scope.validators = validators
	if feed == nil {
		return acceptCatalogueNotModified(ctx, r.catalogue, id, scope, sent)
	}
	if e = mergeCatalogueFeed(ctx, r.catalogue, id, scope, feed); e != nil {
		if episode != "" && errors.Is(e, errIdentityCapacity) {
			re := requalifyCapacityLimited(ctx, r, legacyJob{slug: id, episode: episode}, scope, feed)
			if re != nil && !errors.Is(re, errAcquisitionHeld) && !errors.Is(re, sql.ErrNoRows) && !errors.Is(re, errOccupied) {
				return re
			}
		}
		return e
	}
	if episode != "" {
		e = requalifyAccepted(ctx, r, legacyJob{slug: id, episode: episode}, scope, feed)
		if e != nil && !errors.Is(e, errAcquisitionHeld) && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, errOccupied) {
			return e
		}
	}
	return nil
}

func createCatalogueSubscription(ctx context.Context, r *archiveRoots, client HTTPClient, locator string) (string, error) {
	return createCatalogueSubscriptionWithPrivacy(ctx, r, client, locator, false)
}

func createCatalogueSubscriptionWithPrivacy(ctx context.Context, r *archiveRoots, client HTTPClient, locator string, strictMetadata bool) (string, error) {
	if !validNewLocator(locator) {
		return "", errOutboundPolicy
	}
	feed, effective, validators, e := fetchCatalogueSnapshot(client, locator)
	if e != nil {
		return "", e
	}
	if _, _, _, e = validatedFeedObservations(feed); e != nil {
		return "", e
	}
	release, e := reserveSharedDisk(r.media, 64<<10)
	if e != nil {
		return "", e
	}
	defer release()
	ids, e := catalogueIDs(ctx, r.catalogue)
	if e != nil || len(ids) >= maxSubscriptions {
		return "", errBudget
	}
	var duplicate bool
	if e = r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE source_url=?)`, locator).Scan(&duplicate)
	}); e != nil || duplicate {
		return "", errOccupied
	}
	id, e := randomName("")
	if e != nil {
		return "", e
	}
	meta := &PodcastMeta{Title: feed.Channel.Title, FeedURL: locator, ImageURL: feed.Channel.ImageURL(), descriptiveMetadata: !strictMetadata}
	idx := &EpisodeIndex{}
	for _, item := range feed.Channel.Items {
		ep, e := observe(item)
		if e != nil {
			return "", e
		}
		idx.Episodes = append(idx.Episodes, ep, EpisodeEntry{EnclosureURL: item.ITunesImage.Href})
	}
	for _, v := range []string{effective, feed.Channel.Image.URL, feed.Channel.ITunesImage} {
		idx.Episodes = append(idx.Episodes, EpisodeEntry{EnclosureURL: v})
	}
	classifyMetadata(meta, idx)
	base := publicFolderName(meta)
	name := ""
	// Reserve all existing physical names (including unowned directories,
	// files and symlinks) through the bounded inventory before allocation.
	if e = inventoryRootClaims(ctx, r); e != nil {
		return "", e
	}
	for i := 0; i < 32; i++ {
		candidate := base
		if i == 1 {
			candidate = base + "-" + id[:16]
		} else if i > 1 {
			candidate = fmt.Sprintf("%s-%s-%d", base, id[:12], i)
		}
		if len(candidate) > 100 {
			candidate = candidate[:100]
		}
		var exists bool
		if e = r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM folder_claims WHERE claim_key=?)`, foldName(candidate)).Scan(&exists)
		}); e != nil {
			return "", e
		}
		if !exists && !pathExistsAt(r.media, candidate) {
			name = candidate
			break
		}
	}
	if name == "" || name == archivePrivate {
		return "", errOccupied
	}
	// Exclusive directory creation precedes the catalogue claim. A crash
	// here leaves an unknown directory and the next inventory reserves it.
	if unix.Mkdirat(int(r.media.Fd()), name, 0750) != nil || r.media.Sync() != nil {
		return "", errAcquisitionHeld
	}
	filters, e := json.Marshal(catalogueFilters{Version: 1, StrictMetadata: strictMetadata})
	if e != nil {
		return "", e
	}
	e = commitCatalogueFeed(ctx, r.catalogue, id, feedScope{requested: locator, effective: effective, validators: validators}, feed, func(tx *sql.Tx) error {
		var occupied bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE source_url=?) OR (SELECT count(*) FROM podcasts)>=?`, locator, maxSubscriptions).Scan(&occupied); e != nil {
			return e
		}
		if occupied {
			return errOccupied
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title,author,description,image_url,added_at,filters) VALUES(?,?,?,?,?,?,?,?,?,?)`, id, name, foldName(name), locator, feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, feed.Channel.ImageURL(), time.Now().UTC().Format(time.RFC3339Nano), string(filters)); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES(?,?,?,'owned')`, foldName(name), name, id); e != nil {
			return e
		}
		return retainPrivateLocators(ctx, tx, id, map[string]bool{locator: true, effective: true})
	})
	if e != nil {
		return "", e
	}
	return id, nil
}

func editCatalogueMeta(ctx context.Context, r *archiveRoots, id string, change func(*PodcastMeta) bool) error {
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if m.Deleting || m.Generation >= math.MaxInt64 {
		return errSettings
	}
	old := m
	old.SkipPatterns = append([]string(nil), m.SkipPatterns...)
	if !change(&m) || !validFilters(m.SkipPatterns) || m.Retired && !m.Paused {
		return errSettings
	}
	if m.FeedURL != old.FeedURL {
		return rotateCatalogueSource(ctx, r.catalogue, id, m.FeedURL)
	}
	f, e := json.Marshal(catalogueFilters{Version: 1, Retired: m.Retired, StrictMetadata: !m.descriptiveMetadata, SkipPatterns: m.SkipPatterns, DownloadAfter: m.DownloadAfter})
	if e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var busy bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=? AND i.held_reason IS NULL)`, id).Scan(&busy); e != nil || busy {
			return errWriterBusy
		}
		// Invalidate the accepted snapshot, not the previous identity
		// evidence. Scheduling waits for the newly accepted generation.

		if _, e := tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, id); e != nil {
			return e
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET paused=?,filters=?,generation=generation+1,accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL WHERE podcast_id=? AND generation=?`, m.Paused, string(f), id, old.Generation))
	})
}

func (s *legacyScheduler) refreshV2(id string, budget *passBudget, expected *legacyJob) bool {
	if e := s.loadNativeRetries(); e != nil {
		return false
	}
	if s.retryBlocked(id, "feed", s.retryNow()) || !budget.attempt() {
		return false
	}
	ctx, done := s.begin(id)
	defer done()
	e := refreshCatalogue(ctx, s.app.Roots, scopedClient(ctx, s.app.Client, budget), id, expected)
	if e != nil {
		s.app.Heartbeat.Fail(id)
		s.recordRetry(id, "feed", e)
		slog.Warn("feed refresh incomplete", "reason", failureReason(e), "podcast", publicID(id))
		delete(s.mediaReady, id)
		if errors.Is(e, errIdentityCapacity) {
			if _, proofErr := nextCatalogueJob(ctx, s.app.Roots.catalogue, id); proofErr == nil {
				s.mediaReady[id] = true
				s.mediaDue = true
			}
		}
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	s.app.Heartbeat.Mark(id, time.Now().UTC())
	s.clearRetry(id, "feed")
	if !s.retryNow().Before(s.serverRetries[id].next) {
		s.clearRetry(id, "server")
	}
	return true
}

// Keep a feed pass's ordered IDs, cursor and budget across scheduler turns.
// A tick is coalesced while a pass is active, never restarts it mid-scan.
type nativePollPass struct {
	ids                   []string
	start, pos, attempted int
	budget                *passBudget
	started               time.Time
}

func (s *legacyScheduler) startPollV2() *nativePollPass {
	r := s.app.Roots
	if e := s.loadNativeRetries(); e != nil {
		slog.Warn("retry state unavailable")
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, min(max(s.pollInterval, time.Second), verificationTimeout))
	s.retryHeldDeletion(ctx)
	cancel()
	if e := inventoryRootClaims(s.ctx, r); e != nil {
		slog.Warn("root inventory incomplete", "reason", failureReason(e))
	}
	ctx, cancel = context.WithTimeout(s.ctx, verificationTimeout)
	s.retryArtworkIntent(ctx)
	cancel()
	ctx, cancel = context.WithTimeout(s.ctx, verificationTimeout)
	s.retryCompanionFileIntent(ctx)
	cancel()
	ctx, cancel = context.WithTimeout(s.ctx, verificationTimeout)
	s.retryCompanionFileRepair(ctx)
	cancel()
	ctx, cancel = context.WithTimeout(s.ctx, verificationTimeout)
	s.retryProtectedPromotion(ctx)
	cancel()
	if e := recoverStagingInventory(s.ctx, r); e != nil {
		slog.Warn("staging inventory incomplete", "reason", failureReason(e))
	} else {
		ctx, cancel := context.WithTimeout(s.ctx, verificationTimeout)
		s.retryHeldJournal(ctx)
		cancel()
	}
	ids, e := catalogueIDs(s.ctx, r.catalogue)
	if e != nil {
		slog.Warn("catalogue unavailable")
		return nil
	}
	if len(ids) == 0 {
		clear(s.mediaReady)
		clear(s.mediaRetries)
		clear(s.retries)
		clear(s.coverRetries)
		clear(s.serverRetries)
		clear(s.mediaAfter)
		s.mu.Lock()
		clear(s.mediaState)
		s.mu.Unlock()
		s.app.Heartbeat.Retain(map[string]struct{}{})
		return nil
	}
	keep := map[string]struct{}{}
	for _, id := range ids {
		keep[id] = struct{}{}
	}
	s.app.Heartbeat.Retain(keep)
	for id := range s.mediaReady {
		if _, ok := keep[id]; !ok {
			delete(s.mediaReady, id)
		}
	}
	for _, states := range []map[string]retryState{s.retries, s.mediaRetries, s.coverRetries, s.serverRetries} {
		for id := range states {
			if _, ok := keep[id]; !ok {
				delete(states, id)
			}
		}
	}
	for id := range s.mediaAfter {
		if _, ok := keep[id]; !ok {
			delete(s.mediaAfter, id)
		}
	}
	s.mu.Lock()
	for id := range s.mediaState {
		if _, ok := keep[id]; !ok {
			delete(s.mediaState, id)
		}
	}
	s.mu.Unlock()
	start := s.cursor % len(ids)
	ids = append(append([]string(nil), ids[start:]...), ids[:start]...)
	return &nativePollPass{ids: ids, start: start, budget: newPassBudget(anchorDir(r.media)), started: time.Now()}
}

// At most one feed request per turn, including failed requests. Skipped
// entries advance the cursor too, so the next pass resumes at the real
// boundary even if many entries are paused or backed off.
func (s *legacyScheduler) stepPollV2(p *nativePollPass) bool {
	r := s.app.Roots
	for p.pos < len(p.ids) && p.attempted < 25 {
		if s.ctx.Err() != nil || r.catalogue.recoveryRequired() {
			return true
		}
		id := p.ids[p.pos]
		p.pos++
		s.cursor = (p.start + p.pos) % len(p.ids)
		m, e := loadCatalogueMeta(s.ctx, r.catalogue, id)
		if e != nil || m.Deleting {
			delete(s.mediaReady, id)
			continue
		}
		// Local ownership evidence is independent of permission to poll the
		// publisher. A paused/retired or backed-off subscription still needs
		// reconciliation after a physical namespace obstruction disappears.
		backedOff := s.retryBlocked(id, "feed", s.retryNow())
		if m.Paused || backedOff {
			if m.Paused {
				delete(s.mediaReady, id)
			}
			if unlock, ok := tryLockPodcast(id); ok {
				ctx, cancel := context.WithTimeout(s.ctx, verificationTimeout)
				e = inventoryPodcastClaims(ctx, r, id)
				cancel()
				unlock()
				if e != nil {
					slog.Warn("local inventory incomplete", "reason", failureReason(e), "podcast", publicID(id))
				}
			}
			return p.pos == len(p.ids) || p.attempted == 25
		}
		p.attempted++
		if s.refreshV2(id, p.budget, nil) {
			s.clearRetry(id, "feed")
			s.mediaReady[id] = true
		}
		return p.pos == len(p.ids) || p.attempted == 25
	}
	return true
}

func (s *legacyScheduler) pollV2() {
	if p := s.startPollV2(); p != nil {
		for !s.stepPollV2(p) {
		}
		s.acquireReadyV2(p.budget)
	}
}

func advanceRetryFor(old retryState, e error) retryState { return advanceRetryAt(old, e, time.Now()) }
func advanceRetryAt(old retryState, e error, now time.Time) retryState {
	old.failures = min(old.failures+1, 7)
	old.next = now.Add(min(time.Hour, time.Minute*time.Duration(1<<(old.failures-1))))
	var failure *mediaHTTPFailure
	if errors.As(e, &failure) && failure.retryAt.After(old.next) {
		old.next = minTime(failure.retryAt, now.Add(time.Hour))
	}
	return old
}
func advanceRetry(old retryState) retryState { return advanceRetryAt(old, nil, time.Now()) }

func (s *legacyScheduler) setMediaState(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mediaState[id] = state
}
func (s *legacyScheduler) mediaStatus(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.mediaState[id] {
	case "episode-archived":
		return "Episode archived"
	case "http-status":
		return "Upstream returned an unsuccessful HTTP status"
	case "network-or-upstream":
		return "Network or upstream request failed"
	case "length-mismatch":
		return "Response length did not match"
	case "resource-budget":
		return "Deferred by resource limits"
	case "incomplete-response":
		return "Incomplete response"
	case "outbound-policy":
		return "Destination rejected by outbound policy"
	case "unrecognized-audio-format":
		return "Audio representation not recognized; validity not established; held"
	case "unqualified-media-metadata":
		return "Publisher metadata field not qualified; held"
	case "unqualified-embedded-artwork":
		return "Embedded artwork not qualified; held"
	case "unqualified-media-codec":
		return "Codec configuration not qualified; held"
	case "unqualified-media-disclosure":
		return "Metadata disclosure not qualified; held"
	case "media-inspection-limit":
		return "Media inspection limit exceeded; held"
	case "unqualified-media":
		return "Media structure or metadata not qualified; held"
	case "unsupported-content-type":
		return "Media content type not qualified; held"
	case "unsupported-content-encoding":
		return "Media content encoding not qualified; held"
	case "unexpected-content-range":
		return "Unexpected partial response; held"
	case "name-occupied":
		return "Archive name occupied; held"
	case "":
		return ""
	default:
		return "Acquisition incomplete; see sanitized service logs"
	}
}
func (s *legacyScheduler) hasQueued() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue) != 0
}

// One coordinator serializes native acquisition, repair and verification.
// One episode per ready podcast per round, up to the shared pass budget.
// A failed episode advances the ordinal cursor and backs off its podcast;
// it cannot permanently block newer eligible episodes. The next pass wraps.
type nativeMediaPass struct {
	ids                                            []string
	pos                                            int
	progress                                       bool
	blocked, coverDone, inventoried, companionDone map[string]bool
	budget                                         *passBudget
}

func (s *legacyScheduler) startMediaV2(budget *passBudget) *nativeMediaPass {
	r := s.app.Roots
	if r == nil || r.catalogue.recoveryRequired() || len(s.mediaReady) == 0 {
		return nil
	}
	ids, e := catalogueIDs(s.ctx, r.catalogue)
	if e != nil || len(ids) == 0 {
		return nil
	}
	i := s.mediaRound % len(ids)
	ids = append(append([]string(nil), ids[i:]...), ids[:i]...)
	// Rotate each pass even when resource pressure prevents any success.
	s.mediaRound = (i + 1) % len(ids)
	return &nativeMediaPass{ids: ids, budget: budget, blocked: map[string]bool{}, coverDone: map[string]bool{}, inventoried: map[string]bool{}, companionDone: map[string]bool{}}
}

// One ready podcast per turn, keeping the same pass budget and round state
// across intervening queued jobs and feed polls. No locks survive a turn.
func (s *legacyScheduler) stepMediaV2(p *nativeMediaPass) bool {
	r := s.app.Roots
	for {
		if s.ctx.Err() != nil || r.catalogue.recoveryRequired() {
			return true
		}
		if p.pos == len(p.ids) {
			if !p.progress {
				return true
			}
			p.pos = 0
			p.progress = false
		}
		id := p.ids[p.pos]
		p.pos++
		if p.blocked[id] || !s.mediaReady[id] {
			continue
		}
		m, e := loadCatalogueMeta(s.ctx, r.catalogue, id)
		if e != nil {
			p.blocked[id] = true
			return false
		}
		if m.Paused || m.Invalid {
			delete(s.mediaReady, id)
			return false
		}
		if !p.coverDone[id] && !s.retryBlocked(id, "cover", s.retryNow()) {
			done, err := s.acquireCoverV2(id, p.budget)
			p.coverDone[id] = done
			if err != nil {
				s.recordRetry(id, "cover", err)
				slog.Warn("cover acquisition incomplete", "reason", failureReason(err), "podcast", publicID(id))
			} else if done {
				s.clearRetry(id, "cover")
			}
		}
		if !p.companionDone[id] {
			done, err := acquireCompanion(s.ctx, r, scopedClient(s.ctx, s.app.Client, p.budget), id, p.budget)
			if err != nil {
				slog.Warn("companion acquisition incomplete", "reason", failureReason(err), "podcast", publicID(id))
			}
			p.companionDone[id] = done || err != nil
			if !done && err == nil {
				p.progress = true
			}
		}
		if s.retryBlocked(id, "media", s.retryNow()) {
			// Media-specific retry does not stop successful companion work.
			p.blocked[id] = p.companionDone[id]
			return false
		}
		// Avoid reserving worst-case disk space when there is no eligible episode.
		_, e = nextCatalogueJob(s.ctx, r.catalogue, id)
		if errors.Is(e, sql.ErrNoRows) {
			s.clearRetry(id, "media")
			delete(s.mediaAfter, id)
			p.blocked[id] = p.companionDone[id]
			if p.coverDone[id] && p.companionDone[id] {
				delete(s.mediaReady, id)
			}
			return false
		}
		if e != nil {
			p.blocked[id] = true
			return false
		}
		if !p.budget.attempt() {
			return true
		}
		release, e := reserveCatalogueJob(r)
		if e != nil {
			s.setMediaState(id, failureReason(e))
			logAcquisitionFailure(id, "", e)
			s.recordRetry(id, "media", e)
			p.blocked[id] = p.companionDone[id]
			return false
		}
		unlock, ok := tryLockPodcast(id)
		if !ok {
			release()
			p.blocked[id] = true
			return false
		}
		ctx, done := s.begin(id)
		if !p.inventoried[id] {
			e = inventoryPodcastClaims(ctx, r, id)
			p.inventoried[id] = e == nil
		}
		var j catalogueJob
		if e == nil {
			j, e = nextCatalogueJobAfter(ctx, r.catalogue, id, s.mediaAfter[id])
			if errors.Is(e, sql.ErrNoRows) && s.mediaAfter[id] != 0 {
				s.mediaAfter[id] = 0
				j, e = nextCatalogueJob(ctx, r.catalogue, id)
			}
		}
		if e == nil {
			e = ingestCatalogueEpisode(ctx, r, scopedClient(ctx, s.app.Client, p.budget), j)
		}
		done()
		unlock()
		release()
		if errors.Is(e, sql.ErrNoRows) {
			s.clearRetry(id, "media")
			delete(s.mediaAfter, id)
			p.blocked[id] = p.companionDone[id]
			if p.coverDone[id] && p.companionDone[id] {
				delete(s.mediaReady, id)
			}
			return false
		}
		if j.ordinal != 0 {
			s.mediaAfter[id] = j.ordinal
		}
		if e == nil {
			s.clearRetry(id, "media")
			s.setMediaState(id, "episode-archived")
			slog.Info("episode archived", "podcast", publicID(id), "episode", j.id)
			p.progress = true
			return false
		}
		s.setMediaState(id, failureReason(e))
		logAcquisitionFailure(id, j.id, e)
		if errors.Is(e, errCatalogueUncertain) || errors.Is(e, errBudget) {
			return true
		}
		// A terminal hold is already recorded; proceed to other ordinals.
		if j.ordinal != 0 && (errors.Is(e, errMediaHeld) || errors.Is(e, errOccupied)) {
			p.progress = true
			return false
		}
		s.recordRetry(id, "media", e)
		p.blocked[id] = p.companionDone[id]
		return false
	}
}

func (s *legacyScheduler) acquireReadyV2(budget *passBudget) {
	if p := s.startMediaV2(budget); p != nil {
		for !s.hasQueued() && !s.stepMediaV2(p) {
		}
	}
}

func catalogueFolder(ctx context.Context, c *catalogue, id string) (string, error) {
	var folder string
	e := c.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT folder_name FROM podcasts WHERE podcast_id=?`, id).Scan(&folder)
	})
	return folder, e
}
func catalogueCover(ctx context.Context, r *archiveRoots, id string) ([]byte, error) {
	var owned bool
	var hash string
	var size int64
	if e := r.catalogue.read(ctx, func(c *sql.Conn) error {
		meta, e := catalogueMeta(ctx, c, id)
		if e != nil {
			return e
		}
		if e = classifyCatalogue(ctx, c, id, &meta); e != nil {
			return e
		}
		if meta.MetadataHistoryUnknown || meta.MetadataContextRestricted {
			return errCover
		}
		if r.catalogue.version >= 4 {
			owned = true
			return c.QueryRowContext(ctx, `SELECT a.sha256,a.size FROM path_claims p JOIN artwork_evidence a ON a.podcast_id=p.podcast_id AND a.claim_key=p.claim_key WHERE p.podcast_id=?1 AND p.exact_name=?2 AND p.reason='sidecar' AND NOT EXISTS(SELECT 1 FROM artwork_intents i WHERE i.podcast_id=p.podcast_id)`, id, coverFilename).Scan(&hash, &size)
		}
		return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM path_claims WHERE podcast_id=? AND exact_name=? AND reason='sidecar')`, id, coverFilename).Scan(&owned)
	}); e != nil || !owned {
		return nil, errCover
	}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return nil, e
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return nil, errCover
	}
	dir, e := openChildDir(r.media, folder)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	if r.catalogue.version >= 4 {
		if e = checkFinalNames(ctx, dir, coverFilename, true); e != nil {
			return nil, errCover
		}
		f, e := inspectIntentFile(dir, coverFilename)
		if e != nil || f == nil {
			f.close()
			return nil, errCover
		}
		defer f.close()
		if f.links != 1 || f.size != size || size <= 0 || size > maxCoverBytes {
			return nil, errCover
		}
		data, e := readBounded(f.file, maxCoverBytes)
		if e != nil || int64(len(data)) != size || catalogueDigest(data) != hash {
			return nil, errCover
		}
		return safeCover(data)
	}
	data, e := readRegularAt(dir, coverFilename, maxCoverBytes)
	if e != nil {
		return nil, e
	}
	return safeCover(data)
}

// Inventory reserves observed root names. Only v4 observations with explicit
// inventory provenance may be released after a stable complete inventory.
// Check the reserved folder at each publication, including recovery. A
// differently spelled portable alias is never an alternate owner.
func folderNamePresent(ctx context.Context, root *os.File, folder string) (bool, error) {
	if !safeComponent(folder) {
		return false, errUnsafePath
	}
	d, e := openArchiveDir(anchorDir(root))
	if e != nil {
		return false, e
	}
	defer d.Close()
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF || len(entries) > maxDirectoryEntries {
		return false, errBudget
	}
	found := false
	for _, entry := range entries {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if inventoryComparisonKey(entry.Name()) != foldName(folder) {
			continue
		}
		if entry.Name() != folder || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return false, errUnsafePath
		}
		found = true
	}
	return found, nil
}

func checkFolderName(ctx context.Context, root *os.File, folder string) error {
	found, e := folderNamePresent(ctx, root, folder)
	if e != nil {
		return e
	}
	if !found {
		return errUnsafePath
	}
	return nil
}

func inventoryRootClaims(ctx context.Context, r *archiveRoots) (result error) {
	// In-memory diagnostics reflect the current bound directory. Restart
	// inventories reconstruct this evidence without writing per-attempt rows.
	defer func() {
		if result == nil {
			r.rootInventoryIncomplete.Store(false)
		} else if errors.Is(result, errDirectoryInventoryBudget) {
			r.rootInventoryIncomplete.Store(true)
		}
	}()
	d, e := openArchiveDir(anchorDir(r.media))
	if e != nil {
		return e
	}
	defer d.Close()
	var before, after unix.Stat_t
	if unix.Fstat(int(d.Fd()), &before) != nil {
		return errInspectionUncertain
	}
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF {
		return errInspectionUncertain
	}
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	if len(entries) > maxDirectoryEntries {
		return errDirectoryInventoryBudget
	}
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		present[inventoryComparisonKey(inventoryName(entry.Name()))] = true
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
			return errInspectionUncertain
		}
		if r.catalogue.version >= 4 {
			rows, e := tx.QueryContext(ctx, `SELECT f.claim_key FROM folder_claims f WHERE f.reason='unknown' AND f.podcast_id IS NULL AND NOT EXISTS(SELECT 1 FROM podcasts p WHERE p.folder_claim_key=f.claim_key) ORDER BY f.claim_key LIMIT ?`, maxDirectoryEntries+512)
			if e != nil {
				return e
			}
			var absent []string
			for rows.Next() {
				var key string
				if e = rows.Scan(&key); e != nil {
					rows.Close()
					return e
				}
				if !present[key] && len(absent) < 512 {
					absent = append(absent, key)
				}
			}
			if e = rows.Err(); e != nil {
				rows.Close()
				return e
			}
			if e = rows.Close(); e != nil {
				return e
			}
			for _, key := range absent {
				if _, e = tx.ExecContext(ctx, `DELETE FROM folder_aliases WHERE claim_key=? AND EXISTS(SELECT 1 FROM folder_claims f WHERE f.claim_key=? AND f.reason='unknown' AND f.podcast_id IS NULL AND NOT EXISTS(SELECT 1 FROM podcasts p WHERE p.folder_claim_key=f.claim_key))`, key, key); e != nil {
					return e
				}
				if _, e = tx.ExecContext(ctx, `DELETE FROM folder_claims WHERE claim_key=? AND reason='unknown' AND podcast_id IS NULL AND NOT EXISTS(SELECT 1 FROM podcasts p WHERE p.folder_claim_key=folder_claims.claim_key)`, key); e != nil {
					return e
				}
			}
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == archivePrivate {
				continue
			}
			name = inventoryName(name)
			key := foldName(name)
			var exact, reason string
			var owner sql.NullString
			e := tx.QueryRowContext(ctx, `SELECT exact_name,reason,podcast_id FROM folder_claims WHERE claim_key=?`, key).Scan(&exact, &reason, &owner)
			if errors.Is(e, sql.ErrNoRows) {
				if _, e = tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES(?,?,NULL,'unknown')`, key, name); e != nil {
					return e
				}
				continue
			}
			if e != nil {
				return e
			}
			if exact != name {
				if _, e = tx.ExecContext(ctx, `INSERT INTO folder_aliases(claim_key,exact_name) VALUES(?,?) ON CONFLICT DO NOTHING`, key, name); e != nil {
					return e
				}
				if owner.Valid {
					if _, e = tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-alias') WHERE podcast_id=?`, owner.String); e != nil {
						return e
					}
				}
			}
			if owner.Valid && (!entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
				if _, e = tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-unavailable') WHERE podcast_id=?`, owner.String); e != nil {
					return e
				}
			}
		}
		if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
			return errInspectionUncertain
		}
		return nil
	})
}

func catalogueMediaPath(r *archiveRoots, folder string) string {
	return filepath.Join(anchorDir(r.media), folder)
}

// Inventory physical names without interpreting an unknown file as an owned
// episode. A case/stem alias of a reserved name holds that claim and preserves
// the exact observed name separately. Missing archived files keep ownership.
func inventoryPodcastClaims(ctx context.Context, r *archiveRoots, id string) error {
	e := inventoryPodcastClaimsChecked(ctx, r, id)
	// A failed bounded inventory cannot release claims or authorize a write.
	// Isolate a directory-local obstruction rather than abort all subscriptions.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(e, errBudget) || errors.Is(e, errInspectionUncertain) || errors.Is(e, errUnsafePath) {
		if r.catalogue.recoveryRequired() {
			return e
		}
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-unavailable') WHERE podcast_id=?`, id))
		})
	}
	return e
}

func inventoryPodcastClaimsChecked(ctx context.Context, r *archiveRoots, id string) error {
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		if !errors.Is(e, errUnsafePath) {
			return e
		}
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-unavailable') WHERE podcast_id=?`, id))
		})
	}
	d, e := openChildDir(r.media, folder)
	if e != nil {
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-unavailable') WHERE podcast_id=?`, id))
		})
	}
	defer d.Close()
	var before, after unix.Stat_t
	if unix.Fstat(int(d.Fd()), &before) != nil {
		return errInspectionUncertain
	}
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF {
		return errInspectionUncertain
	}
	if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	if len(entries) > maxDirectoryEntries {
		return errDirectoryInventoryBudget
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return e
	}
	current, e := openChildDir(r.media, folder)
	if e != nil {
		return e
	}
	defer current.Close()
	if unix.Fstat(int(current.Fd()), &after) != nil || !statStable(before, after) {
		return errInspectionUncertain
	}
	present := make(map[string]bool, len(entries))
	for _, v := range entries {
		present[inventoryName(v.Name())] = true
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		// These records describe current physical aliases, not ownership.
		// A complete anchored inventory is required before pruning them.
		if _, e := tx.ExecContext(ctx, `DELETE FROM folder_aliases WHERE claim_key IN (SELECT claim_key FROM folder_claims WHERE podcast_id=? AND reason='owned' AND exact_name=?)`, id, folder); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=NULL WHERE podcast_id=? AND held_reason IN ('folder-alias','folder-unavailable') AND EXISTS(SELECT 1 FROM folder_claims WHERE podcast_id=? AND reason='owned' AND exact_name=?) `, id, id, folder); e != nil {
			return e
		}
		rows, e := tx.QueryContext(ctx, `SELECT exact_name FROM path_aliases WHERE podcast_id=? UNION SELECT exact_name FROM path_claims WHERE podcast_id=? AND reason='unknown' AND episode_id IS NULL LIMIT ?`, id, id, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		var absent []string
		count := 0
		for rows.Next() {
			var name string
			if e = rows.Scan(&name); e != nil {
				rows.Close()
				return e
			}
			count++
			if count > maxDirectoryEntries {
				rows.Close()
				return errBudget
			}
			if !present[name] {
				absent = append(absent, name)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		for _, name := range absent {
			if _, e = tx.ExecContext(ctx, `DELETE FROM path_aliases WHERE podcast_id=? AND exact_name=?`, id, name); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `DELETE FROM path_claims WHERE podcast_id=? AND exact_name=? AND reason='unknown' AND episode_id IS NULL`, id, name); e != nil {
				return e
			}
		}
		for _, v := range entries {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			name := v.Name()
			if !safeComponent(name) {
				// Opaque evidence is an alias record, never an owned or
				// openable path. Keep a comparable valid stem for collision
				// checks, including a foreign extension on an owned stem.
				key, stem := inventoryName(name), inventoryStemKey(name)
				if _, e = tx.ExecContext(ctx, `INSERT INTO path_aliases VALUES(?,?,?,?,'nonportable-name') ON CONFLICT(podcast_id,exact_name) DO NOTHING`, id, inventoryName(name), key, stem); e != nil {
					return e
				}
				continue
			}
			key, stem := foldName(name), claimStem(name)
			var exact, reason string
			var owner sql.NullString
			e := tx.QueryRowContext(ctx, `SELECT exact_name,reason,episode_id FROM path_claims WHERE podcast_id=? AND (claim_key=? OR (stem_key=? AND reason='owned')) ORDER BY claim_key=? DESC LIMIT 1`, id, key, stem, key).Scan(&exact, &reason, &owner)
			if errors.Is(e, sql.ErrNoRows) {
				if _, e = tx.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'unknown')`, id, name, key, stem); e != nil {
					return e
				}
				continue
			}
			if e != nil {
				return e
			}
			protected := false
			if r.catalogue.version >= 4 && owner.Valid {
				if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=? AND NOT EXISTS(SELECT 1 FROM protected_promotions WHERE episode_id=?))`, owner.String, owner.String).Scan(&protected); e != nil {
					return e
				}
			}
			if exact != name || protected {
				if _, e = tx.ExecContext(ctx, `INSERT INTO path_aliases VALUES(?,?,?,?,'portable-alias') ON CONFLICT DO NOTHING`, id, name, key, stem); e != nil {
					return e
				}
				if owner.Valid {
					if _, e = tx.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase IN ('archived','skipped') THEN phase ELSE 'held' END,error_code=coalesce(error_code,'physical-name-alias'),verification_status=CASE WHEN phase='archived' THEN 'ambiguous' ELSE verification_status END WHERE episode_id=? AND phase NOT IN ('prepared','acquiring')`, owner.String); e != nil {
						return e
					}
				}
			}
		}
		if unix.Fstat(int(d.Fd()), &after) != nil || !statStable(before, after) {
			return errInspectionUncertain
		}
		// For archived files, clearing the namespace diagnostic is not a
		// successful digest check. Verification must re-establish integrity.
		// Never change an owned path, phase or immutable digest here.
		_, e = tx.ExecContext(ctx, `UPDATE episodes SET error_code=NULL,verification_status=CASE WHEN phase='archived' THEN 'unknown' ELSE verification_status END WHERE podcast_id=? AND phase IN ('archived','skipped') AND error_code='physical-name-alias' AND (NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id) OR (phase='archived' AND EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id AND kind='repair'))) AND EXISTS(SELECT 1 FROM path_claims n WHERE n.episode_id=episodes.episode_id AND n.reason='owned' AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=n.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key)))`, id)
		return e
	})
}
