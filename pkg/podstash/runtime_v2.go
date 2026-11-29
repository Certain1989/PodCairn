package podstash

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
		return nil, "", FeedValidators{}, errOutboundFetch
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
	return feed, effective, FeedValidators{ETag: boundedValidator(resp.Header.Get("ETag")), LastModified: usableLastModified(resp.Header.Get("Last-Modified"), effective)}, nil
}

func catalogueMeta(ctx context.Context, q catalogueQuery, id string) (PodcastMeta, error) {
	var m PodcastMeta
	var filter, changed string
	var generation, source int64
	e := q.QueryRowContext(ctx, `SELECT podcast_id,source_url,title,author,description,image_url,paused,generation,source_generation,filters,coalesce(last_changed_at,''),metadata_history_unknown OR index_history_unknown,held_reason IS NOT NULL FROM podcasts WHERE podcast_id=?`, id).Scan(&m.Slug, &m.FeedURL, &m.Title, &m.Author, &m.Description, &m.ImageURL, &m.Paused, &generation, &source, &filter, &changed, &m.MetadataHistoryUnknown, &m.Invalid)
	if e != nil {
		return m, e
	}
	m.Generation = uint64(generation)
	m.SourceGeneration = uint64(source)
	m.LastChangedAt, _ = time.Parse(time.RFC3339Nano, changed)
	f, e := decodeCatalogueFilters(filter)
	if e != nil {
		return m, e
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
	if e != nil || p.Paused || p.Invalid {
		return errAcquisitionHeld
	}
	if expected != nil && (p.Generation != expected.generation || p.SourceGeneration != expected.sourceGeneration) {
		return errAcquisitionHeld
	}
	var control feedControl
	if e = r.catalogue.read(ctx, func(conn *sql.Conn) error { var e error; control, e = loadFeedControl(ctx, conn, id); return e }); e != nil {
		return e
	}
	scope := feedScope{requested: p.FeedURL, effective: p.FeedURL, source: int64(p.SourceGeneration), generation: int64(p.Generation)}
	var sent FeedValidators
	if control.current(scope) && control.accepted(scope) {
		sent = FeedValidators{ETag: control.etag, LastModified: control.lastModified}
	}
	feed, effective, validators, e := fetchScopedCatalogueSnapshot(client, p.FeedURL, sent)
	if e != nil {
		return e
	}
	unlock, ok := tryLockPodcast(id)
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
	return mergeCatalogueFeed(ctx, r.catalogue, id, scope, feed)
}

func createCatalogueSubscription(ctx context.Context, r *archiveRoots, client HTTPClient, locator string) (string, error) {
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
	meta := &PodcastMeta{Title: feed.Channel.Title, FeedURL: locator, ImageURL: feed.Channel.ImageURL()}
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
	e = commitCatalogueFeed(ctx, r.catalogue, id, feedScope{requested: locator, effective: effective, validators: validators}, feed, func(tx *sql.Tx) error {
		var occupied bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE source_url=?) OR (SELECT count(*) FROM podcasts)>=?`, locator, maxSubscriptions).Scan(&occupied); e != nil {
			return e
		}
		if occupied {
			return errOccupied
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title,author,description,image_url,added_at) VALUES(?,?,?,?,?,?,?,?,?)`, id, name, foldName(name), locator, feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, feed.Channel.ImageURL(), time.Now().UTC().Format(time.RFC3339Nano)); e != nil {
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
	if m.Generation >= math.MaxInt64 {
		return errSettings
	}
	old := m
	old.SkipPatterns = append([]string(nil), m.SkipPatterns...)
	if !change(&m) || !validFilters(m.SkipPatterns) {
		return errSettings
	}
	if m.FeedURL != old.FeedURL {
		return rotateCatalogueSource(ctx, r.catalogue, id, m.FeedURL)
	}
	f, e := json.Marshal(catalogueFilters{Version: 1, SkipPatterns: m.SkipPatterns, DownloadAfter: m.DownloadAfter})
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
	if !budget.attempt() {
		return false
	}
	ctx, done := s.begin(id)
	defer done()
	e := refreshCatalogue(ctx, s.app.Roots, scopedClient(ctx, s.app.Client, budget), id, expected)
	if e != nil {
		s.app.Heartbeat.Fail(id)
		slog.Warn("feed refresh incomplete")
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	s.app.Heartbeat.Mark(id, time.Now().UTC())
	return true
}
func (s *legacyScheduler) pollV2() {
	r := s.app.Roots
	ids, e := catalogueIDs(s.ctx, r.catalogue)
	if e != nil {
		slog.Warn("catalogue unavailable")
		return
	}
	if len(ids) == 0 {
		return
	}
	keep := map[string]struct{}{}
	for _, id := range ids {
		keep[id] = struct{}{}
	}
	s.app.Heartbeat.Retain(keep)
	i := s.cursor % len(ids)
	ids = append(append([]string(nil), ids[i:]...), ids[:i]...)
	s.cursor = (s.cursor + min(25, len(ids))) % len(ids)
	budget := newPassBudget(anchorDir(r.media))
	var ready []string
	attempted := 0
	for _, id := range ids {
		if s.ctx.Err() != nil {
			return
		}
		m, e := loadCatalogueMeta(s.ctx, r.catalogue, id)
		if e != nil || m.Invalid || m.Paused || time.Now().Before(s.retries[id].next) {
			continue
		}
		attempted++
		if s.refreshV2(id, budget, nil) {
			delete(s.retries, id)
			ready = append(ready, id)
		} else {
			old := s.retries[id]
			old.failures = min(old.failures+1, 7)
			old.next = time.Now().Add(min(time.Hour, time.Minute*time.Duration(1<<(old.failures-1))))
			s.retries[id] = old
		}
		if attempted >= 25 {
			break
		}
	}
	// A single media worker keeps config/media admission bounded, even when
	// the configured maximum allows two. Revisit each ready podcast fairly.
	// No DB transaction is held across fetch, hashing, or tag work.
	for _, id := range ready {
		if s.ctx.Err() != nil || !budget.attempt() {
			return
		}
		if time.Now().Before(s.mediaRetries[id].next) {
			continue
		}
		release, e := reserveCatalogueJob(r)
		if e != nil {
			continue
		}
		unlock, ok := tryLockPodcast(id)
		if !ok {
			release()
			continue
		}
		ctx, done := s.begin(id)
		e = inventoryPodcastClaims(ctx, r, id)
		var j catalogueJob
		if e == nil {
			j, e = nextCatalogueJob(ctx, r.catalogue, id)
		}
		if e == nil {
			e = ingestCatalogueEpisode(ctx, r, scopedClient(ctx, s.app.Client, budget), j)
		}
		done()
		unlock()
		release()
		if e == nil || errors.Is(e, sql.ErrNoRows) {
			delete(s.mediaRetries, id)
		} else {
			old := s.mediaRetries[id]
			old.failures = min(old.failures+1, 7)
			old.next = time.Now().Add(min(time.Hour, time.Minute*time.Duration(1<<(old.failures-1))))
			s.mediaRetries[id] = old
			slog.Warn("media acquisition incomplete")
		}
		if errors.Is(e, errCatalogueUncertain) {
			return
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
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return nil, e
	}
	dir, e := openChildDir(r.media, folder)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	data, e := readRegularAt(dir, coverFilename, maxCoverBytes)
	if e != nil {
		return nil, e
	}
	return safeCover(data)
}

// Only observed unknown root names are added. Never delete or free a claim
// on disappearance, and preserve exact aliases separately.
// Check the reserved folder at each publication, including recovery. A
// differently spelled portable alias is never an alternate owner.
func checkFolderName(ctx context.Context, root *os.File, folder string) error {
	if !safeComponent(folder) {
		return errUnsafePath
	}
	d, e := openArchiveDir(anchorDir(root))
	if e != nil {
		return e
	}
	defer d.Close()
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF || len(entries) > maxDirectoryEntries {
		return errBudget
	}
	found := false
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if foldName(entry.Name()) != foldName(folder) {
			continue
		}
		if entry.Name() != folder || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return errUnsafePath
		}
		found = true
	}
	if !found {
		return errUnsafePath
	}
	return nil
}

func inventoryRootClaims(ctx context.Context, r *archiveRoots) error {
	d, e := openArchiveDir(anchorDir(r.media))
	if e != nil {
		return e
	}
	defer d.Close()
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF || len(entries) > maxDirectoryEntries {
		return errBudget
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, entry := range entries {
			name := entry.Name()
			if name == archivePrivate {
				continue
			}
			if !safeComponent(name) {
				return errUnsafePath
			}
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
	entries, e := d.ReadDir(maxDirectoryEntries + 1)
	if e != nil && e != io.EOF || len(entries) > maxDirectoryEntries {
		return errBudget
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, v := range entries {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			name := v.Name()
			if !safeComponent(name) {
				return errUnsafePath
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
			if exact != name {
				if _, e = tx.ExecContext(ctx, `INSERT INTO path_aliases VALUES(?,?,?,?,'portable-alias') ON CONFLICT DO NOTHING`, id, name, key, stem); e != nil {
					return e
				}
				if owner.Valid {
					if _, e = tx.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase='archived' THEN phase ELSE 'held' END,error_code=coalesce(error_code,'physical-name-alias') WHERE episode_id=? AND phase NOT IN ('prepared','acquiring')`, owner.String); e != nil {
						return e
					}
				}
			}
		}
		return nil
	})
}
