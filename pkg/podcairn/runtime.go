package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Initial snapshots are unconditional. Scoped refreshes may send validators
// from the accepted generation; a redirect or unsolicited 304 cannot confirm
// that generation. Record the effective resource from the checked response.
// A successful non-nil result owns the input slot through its last use;
// callers defer releaseCapacity immediately, including on later errors.
func fetchCatalogueSnapshot(client HTTPClient, locator string) (*RSSFeed, string, FeedValidators, error) {
	return fetchScopedCatalogueSnapshot(client, locator, FeedValidators{})
}
func fetchScopedCatalogueSnapshot(client HTTPClient, locator string, sent FeedValidators) (*RSSFeed, string, FeedValidators, error) {
	return fetchScopedCatalogueSnapshotObserved(client, locator, sent, nil)
}

func fetchCatalogueSnapshotForPodcast(ctx context.Context, c *catalogue, podcast string, client HTTPClient, locator string, sent FeedValidators) (*RSSFeed, string, FeedValidators, error) {
	// The enclosure choice is part of how the snapshot is interpreted; never
	// fall back to another edition because the setting could not be read.
	var format string
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(audio_format,'') FROM podcasts WHERE podcast_id=?`, podcast).Scan(&format)
	}); e != nil {
		return nil, "", FeedValidators{}, e
	}
	var protectionErr error
	feed, effective, validators, err := fetchScopedCatalogueSnapshotObserved(client, locator, sent, func(refs *feedReferenceEvidence) error {
		protectionErr = retainObservedFeedRedirects(ctx, c, podcast, refs)
		return protectionErr
	})
	if protectionErr != nil {
		feed.releaseCapacity()
		return nil, "", FeedValidators{}, protectionErr
	}
	feed.logNotes(podcast)
	if err == nil {
		if e := applyAudioFormat(feed, format); e != nil {
			feed.releaseCapacity()
			return nil, "", FeedValidators{}, e
		}
	}
	return feed, effective, validators, err
}

func fetchScopedCatalogueSnapshotObserved(client HTTPClient, locator string, sent FeedValidators, retain func(*feedReferenceEvidence) error) (*RSSFeed, string, FeedValidators, error) {
	return fetchFeedPages(client, locator, sent, maxFeedPages, retain)
}

// fetchFeedPages reads a feed and up to limit pages of it in one input slot.
func fetchFeedPages(client HTTPClient, locator string, sent FeedValidators, limit int, retain func(*feedReferenceEvidence) error) (*RSSFeed, string, FeedValidators, error) {
	budget, release, e := feedRequestBudget(client)
	if e != nil {
		return nil, "", FeedValidators{}, e
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	page, e := fetchFeedPage(client, budget, locator, sent, retain)
	if e != nil {
		return nil, "", FeedValidators{}, e
	}
	if page.feed == nil {
		return nil, page.effective, page.validators, nil
	}
	page.feed.redirectRefs = page.redirects
	if e = appendFeedPages(client, budget, page.feed, locator, page.effective, page.size, limit, retain); e != nil {
		return nil, "", FeedValidators{}, e
	}
	// An entry that one page leaves out may be repeated on another one.
	if len(page.feed.left) > 0 && !page.feed.leaveOutUnusable(page.feed.left) {
		return nil, "", FeedValidators{}, errAmbiguousIdentity
	}
	page.feed.releaseInput = release
	release = nil
	return page.feed, page.effective, page.validators, nil
}

// feedPage is one response. A nil feed is a confirmed 304.
type feedPage struct {
	feed       *RSSFeed
	redirects  *feedReferenceEvidence
	effective  string
	validators FeedValidators
	size       int
}

func fetchFeedPage(client HTTPClient, budget resourceBudgets, locator string, sent FeedValidators, retain func(*feedReferenceEvidence) error) (feedPage, error) {
	req, e := http.NewRequest(http.MethodGet, locator, nil)
	if e != nil {
		return feedPage{}, errOutboundPolicy
	}
	var resp *http.Response
	redirects := &feedReferenceEvidence{}
	if checked, ok := client.(*checkedClient); ok {
		resp, e = observeFeedRedirects(checked, redirects, retain).doScoped(req, 2*time.Minute, sent)
	} else {
		req.Header.Set("Accept-Encoding", "gzip, identity")
		if sent.ETag != "" {
			req.Header.Set("If-None-Match", sent.ETag)
		}
		if sent.LastModified != "" {
			req.Header.Set("If-Modified-Since", sent.LastModified)
		}
		resp, e = client.Do(req)
	}
	if e != nil {
		return feedPage{}, safeFetchFailure(e)
	}
	defer resp.Body.Close()
	effective := locator
	if resp.Request != nil && resp.Request.URL != nil {
		effective = resp.Request.URL.String()
	} else if _, ok := client.(*checkedClient); ok {
		return feedPage{}, errOutboundPolicy
	}
	if !validNewLocator(effective) {
		return feedPage{}, errOutboundPolicy
	}
	validators := FeedValidators{ETag: boundedValidator(resp.Header.Get("ETag")), LastModified: usableLastModified(resp.Header.Get("Last-Modified"), effective)}
	if resp.StatusCode == http.StatusNotModified {
		if sent.ETag == "" && sent.LastModified == "" || effective != locator || resp.Request == nil || resp.Request.Header.Get("If-None-Match") != sent.ETag || resp.Request.Header.Get("If-Modified-Since") != sent.LastModified || resp.Body.Close() != nil {
			return feedPage{}, errOutboundFetch
		}
		return feedPage{effective: effective, validators: validators}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return feedPage{}, upstreamHTTPFailure(resp)
	}
	raw, e := readFeedBody(resp, budget.FeedBytes)
	if e != nil {
		if errors.Is(e, errBodyLimit) {
			e = errors.Join(errFeedCapacity, e)
		}
		return feedPage{}, e
	}
	feed, e := parseFeedScopedWithBudgets(raw, resp.Header, effective, budget)
	if e != nil {
		if errors.Is(e, errBodyLimit) {
			e = errors.Join(errFeedCapacity, e)
		}
		return feedPage{}, e
	}
	return feedPage{feed, redirects, effective, validators, len(raw)}, nil
}

// managementMeta reads a podcast for the operator's own pages. A request in
// progress temporarily withholds the redaction context until a redirect has
// been recorded; that is ordinary work, not a held archive or an unknown
// history, and must not hide the titles already qualified. Delivery and
// acquisition keep using catalogueMeta.
func managementMeta(ctx context.Context, q catalogueQuery, id string) (PodcastMeta, error) {
	m, e := catalogueMeta(ctx, q, id)
	if e != nil || !m.fetching {
		return m, e
	}
	m.managementView = true
	var held bool
	e = q.QueryRowContext(ctx, `SELECT metadata_history_unknown OR index_history_unknown,coalesce(held_reason,'') NOT IN ('','ancillary-fetch') FROM podcasts WHERE podcast_id=?`, id).Scan(&m.MetadataHistoryUnknown, &held)
	m.Invalid = held
	return m, e
}

func catalogueMeta(ctx context.Context, q catalogueQuery, id string) (PodcastMeta, error) {
	var m PodcastMeta
	var held string
	var changed sql.NullInt64
	var generation, source int64
	e := q.QueryRowContext(ctx, `SELECT podcast_id,source_url,title,author,description,image_url,paused,generation,source_generation,last_changed_at,metadata_history_unknown OR index_history_unknown,`+mediaProtectionIncompleteSQL+`,coalesce(held_reason,''),plain_http,coalesce(audio_format,''),coalesce(audio_formats_offered,''),coalesce(poll_minutes,0),extra_audio,EXISTS(SELECT 1 FROM supplement_roles s WHERE s.podcast_id=p.podcast_id AND s.role='alternate'),feed_pages,EXISTS(SELECT 1 FROM feed_credentials f WHERE f.podcast_id=p.podcast_id),coalesce((SELECT substr(max(a.sha256),1,12) FROM artwork_evidence a WHERE a.podcast_id=p.podcast_id),'') FROM podcasts p WHERE podcast_id=?`, id).Scan(&m.Slug, &m.FeedURL, &m.Title, &m.Author, &m.Description, &m.ImageURL, &m.Paused, &generation, &source, &changed, &m.MetadataHistoryUnknown, &m.fetching, &held, &m.PlainHTTP, &m.AudioFormat, &m.OfferedAudioFormats, &m.PollMinutes, &m.ExtraAudio, &m.OtherVersions, &m.FeedPages, &m.FeedLogin, &m.CoverVersion)
	if e != nil {
		return m, e
	}
	m.MetadataHistoryUnknown = m.MetadataHistoryUnknown || m.fetching
	m.Invalid = held != ""
	m.Deleting = held == "deletion-in-progress"
	m.Generation = uint64(generation)
	m.SourceGeneration = uint64(source)
	m.LastChangedAt = catalogueTime(changed)
	f, e := loadCatalogueFilters(ctx, q, id)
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
	m.RuleIDs = f.RuleIDs
	m.DownloadAfter = f.DownloadAfter
	return m, nil
}
func loadCatalogueMeta(ctx context.Context, c *catalogue, id string) (PodcastMeta, error) {
	var m PodcastMeta
	e := c.read(ctx, func(conn *sql.Conn) error { var e error; m, e = catalogueMeta(ctx, conn, id); return e })
	return m, e
}

// Keyset pages bound enumeration without making the page size a lifetime
// subscription limit. Close each cursor before calling another query on q.
const subscriptionPageSize = 64

func catalogueIDPage(ctx context.Context, q catalogueQuery, after string, archivesOnly bool, limit int) ([]string, error) {
	query := `SELECT p.podcast_id FROM podcasts p WHERE p.podcast_id>?`
	if archivesOnly {
		query += ` AND ` + rssScopeSQL
	}
	rows, e := q.QueryContext(ctx, query+` ORDER BY p.podcast_id LIMIT ?`, after, limit)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Use separate read scopes when the visitor itself needs catalogue access.
// This also permits a cancelled startup or local listing to stop between pages.
func visitCatalogueIDs(ctx context.Context, c *catalogue, fn func(string) error) error {
	after := ""
	for {
		var ids []string
		e := c.read(ctx, func(conn *sql.Conn) error {
			var e error
			ids, e = catalogueIDPage(ctx, conn, after, false, subscriptionPageSize)
			return e
		})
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

// Resolve the stable opaque public ID through the catalogue primary key.
func resolveCatalogue(ctx context.Context, c *catalogue, id string) (string, error) {
	key, ok := strings.CutPrefix(id, "p-")
	if !ok || !validRootBinding(key) {
		return "", errArchiveNotFound
	}
	var found string
	e := c.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT podcast_id FROM podcasts WHERE podcast_id=?`, key).Scan(&found)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return "", errArchiveNotFound
	}
	if e != nil {
		return "", e
	}
	return found, nil
}

func refreshCatalogue(ctx context.Context, r *archiveRoots, client HTTPClient, id string, expected *schedulerJob) error {
	if e := pollCatalogue(ctx, r, client, id, expected); e != nil {
		return e
	}
	if e := confirmAudioChanges(ctx, r.catalogue, id, time.Now()); e != nil {
		return e
	}
	return forgetUnusedLocators(ctx, r, id, time.Now())
}

func pollCatalogue(ctx context.Context, r *archiveRoots, client HTTPClient, id string, expected *schedulerJob) (result error) {
	p, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil || p.Paused || p.Deleting {
		return unlessBusy(e, errAcquisitionHeld)
	}
	// Reconcile physical evidence before checking eligibility, including a
	// previously unavailable folder. Never hold the podcast lock over I/O
	// to the upstream server.
	unlock, ok := claimPodcast(ctx, id)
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
		return unlessBusy(e, errAcquisitionHeld)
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
		scanned, e = companionScanComplete(ctx, conn, id)
		return e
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
	// The first check after a start retries the held episodes together: an
	// update may have changed what PodCairn accepts.
	held, heldLeft, e := startupRequalifications(ctx, r, id)
	if e != nil {
		return e
	}
	held = slices.DeleteFunc(held, func(v string) bool { return v == episode })
	if episode != "" || len(held) > 0 || p.FeedPages > 1 && r.olderPagesDue(id, time.Now()) {
		sent = FeedValidators{}
	}
	if _, read := r.catalogue.factsRead.Load(id); !read {
		if e = fillFeedFacts(ctx, r.catalogue, id); e != nil && !errors.Is(e, errManagementChanged) {
			return e
		}
		var missing bool
		if e = r.catalogue.read(ctx, func(q *sql.Conn) (e error) {
			missing, e = feedFactsMissing(ctx, q, id)
			return e
		}); e != nil {
			return e
		}
		if missing {
			sent = FeedValidators{}
		} else {
			r.catalogue.factsRead.Store(id, true)
		}
	}
	// A conflict about an ID may be one that this version can settle. That
	// takes the entries of the feed, so read it in full once after a start.
	if _, read := r.conflictsRead.Load(id); !read && sent != (FeedValidators{}) {
		var conflict bool
		if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE podcast_id=? AND kind='conflict' AND reason='identity-conflict')`, id).Scan(&conflict)
		}); e != nil {
			return e
		}
		if conflict {
			sent = FeedValidators{}
		}
	}
	if expected != nil && expected.full {
		sent = FeedValidators{}
	}
	// Failure evidence begins only at an actual fetch, not at local admission.
	defer func() {
		if result != nil && notificationActualFailure(result) && ctx.Err() == nil {
			result = errors.Join(result, recordSubscriptionFailure(ctx, r.catalogue, id, "feed", int64(p.SourceGeneration), int64(p.Generation), result, time.Now()))
		}
	}()
	feed, effective, validators, e := fetchCatalogueSnapshotForPodcast(ctx, r.catalogue, id, client, p.FeedURL, sent)
	defer feed.releaseCapacity()
	if e != nil {
		return e
	}
	unlock, ok = claimPodcast(ctx, id)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.conflictsRead.Store(id, true)
	scope.effective = effective
	scope.validators = validators
	if feed == nil {
		return acceptCatalogueNotModified(ctx, r.catalogue, id, scope, sent)
	}
	if e = mergeCatalogueFeed(ctx, r.catalogue, id, scope, feed); e != nil {
		if episode != "" && errors.Is(e, errIdentityCapacity) {
			re := requalifyCapacityLimited(ctx, r, schedulerJob{podcastID: id, episode: episode}, scope, feed)
			if re != nil && !errors.Is(re, errAcquisitionHeld) && !errors.Is(re, sql.ErrNoRows) && !errors.Is(re, errOccupied) {
				return re
			}
		}
		return e
	}
	r.catalogue.fullReads.Store(id, fullRead{time.Now().UTC(), p.SourceGeneration, feed.partial})
	if feed.pages > 1 && !feed.partial {
		r.olderPagesRead.Store(id, time.Now())
	}
	if episode != "" {
		var accepted acceptedFeed
		if accepted, e = loadAcceptedFeed(ctx, r.catalogue, id, feed); e == nil {
			e = requalifyAccepted(ctx, r, schedulerJob{podcastID: id, episode: episode}, scope, accepted)
		}
		if e != nil && !errors.Is(e, errAcquisitionHeld) && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, errOccupied) {
			return e
		}
	}
	return requalifyHeld(ctx, r, id, scope, feed, held, heldLeft)
}

func createCatalogueSubscription(ctx context.Context, r *archiveRoots, client HTTPClient, locator string) (string, error) {
	return createCatalogueSubscriptionWithPrivacy(ctx, r, client, locator, false)
}

// subscriptionOptions are the operator's per-subscription choices at Add.
type subscriptionOptions struct {
	strict      bool   // Conservative metadata redaction
	plainHTTP   bool   // cleartext retry of declared http:// locators
	audioFormat string // preferred format among several enclosures; "" keeps the first
	login       *feedLogin
	folder      string // confirmed folder name; "" chooses one from the title
}

// subscriptionForm reads the optional Add choices. Each is either absent or
// exactly "yes".
func subscriptionForm(r *http.Request) (subscriptionOptions, int, bool) {
	var o subscriptionOptions
	fields := 0
	for name, dst := range map[string]*bool{"strict_metadata": &o.strict, "plain_http": &o.plainHTTP} {
		if v, supplied := r.PostForm[name]; supplied {
			if len(v) != 1 || v[0] != "yes" {
				return subscriptionOptions{}, 0, false
			}
			*dst = true
			fields++
		}
	}
	if v, supplied := r.PostForm["audio_format"]; supplied {
		if len(v) != 1 || v[0] != "" && !validAudioFormat(v[0]) {
			return subscriptionOptions{}, 0, false
		}
		o.audioFormat = v[0]
		fields++
	}
	login, n, ok := feedLoginForm(r)
	if !ok {
		return subscriptionOptions{}, 0, false
	}
	o.login = login
	return o, fields + n, true
}

func createCatalogueSubscriptionWithPrivacy(ctx context.Context, r *archiveRoots, client HTTPClient, locator string, strictMetadata bool) (string, error) {
	return createCatalogueSubscriptionWithOptions(ctx, r, client, locator, subscriptionOptions{strict: strictMetadata})
}

func createCatalogueSubscriptionWithOptions(ctx context.Context, r *archiveRoots, client HTTPClient, locator string, opts subscriptionOptions) (string, error) {
	if !validNewLocator(locator) {
		return "", errOutboundPolicy
	}
	strictMetadata := opts.strict
	if opts.plainHTTP {
		client = allowPlainHTTP(client)
	}
	client = withFeedLogin(client, locator, opts.login)
	feed, effective, validators, e := fetchCatalogueSnapshot(client, locator)
	defer feed.releaseCapacity()
	if e == nil {
		e = applyAudioFormat(feed, opts.audioFormat)
	}
	if e != nil {
		return "", e
	}
	if e = prepareFeedIdentities(ctx, nil, "", feed, true); e != nil {
		return "", e
	}
	if _, _, _, e = validatedFeedObservations(feed); e != nil {
		return "", e
	}
	release, e := reserveArchiveDisk(ctx, r, r.media, 64<<10)
	if e != nil {
		return "", e
	}
	defer release()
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
	feed.logNotes(id)
	meta := &PodcastMeta{Title: feed.Channel.Title, FeedURL: locator, ImageURL: feed.Channel.ImageURL(), descriptiveMetadata: !strictMetadata}
	privacy := collectFeedPrivacy(feed, locator, effective)
	if opts.login != nil {
		privacy.add(opts.login.evidence(), feedLocator|feedAddress)
	}
	if privacy.refusal != nil {
		return "", privacy.refusal
	}
	classifyFeedPrivacy(meta, privacy)
	if titleWithheld(meta) {
		noteWithheldTitle(id)
	}
	// Reserve all existing physical names (including unowned directories,
	// files and symlinks) through the bounded inventory before allocation.
	if e = inventoryRootClaims(ctx, r); e != nil {
		return "", e
	}
	name := opts.folder
	if name == "" {
		name, e = availableFolder(ctx, r, publicFolderName(meta))
	} else {
		// The feed may have changed since the preview, so the chosen name is
		// checked again against its private values.
		if folderName(name) != name || !validPodcastFolder(name) || !nameDisclosable(meta, name, name) {
			return "", errFolderChoice
		}
		var taken func(string) (bool, error)
		var occupied bool
		if taken, e = folderOccupancy(ctx, r); e == nil {
			occupied, e = taken(name)
		}
		if e == nil && occupied {
			e = errFolderChoice
		}
	}
	if e != nil {
		return "", e
	}
	// Exclusive directory creation precedes the catalogue claim. A crash
	// here leaves an unknown directory and the next inventory reserves it.
	if r.createMediaDirectory(name) != nil {
		return "", errAcquisitionHeld
	}
	e = commitCatalogueFeed(ctx, r.catalogue, id, feedScope{requested: locator, effective: effective, validators: validators}, feed, func(tx *sql.Tx) error {
		var occupied bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE source_url=?)`, locator).Scan(&occupied); e != nil {
			return e
		}
		if occupied {
			return errOccupied
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,title,author,description,image_url,added_at,strict_metadata,plain_http,audio_format) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, name, foldName(name), locator, feed.Channel.Title, feed.Channel.Author(), feed.Channel.Description, feed.Channel.ImageURL(), time.Now().UnixMilli(), strictMetadata, opts.plainHTTP, dbText(opts.audioFormat)); e != nil {
			return e
		}
		if opts.login != nil {
			if e := storeFeedLogin(ctx, tx, id, opts.login); e != nil {
				return e
			}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO folder_claims(claim_key,exact_name,podcast_id,reason) VALUES(?,?,?,'owned')`, foldName(name), name, id); e != nil {
			return e
		}
		return retainLocatorRole(ctx, tx, id, map[string]bool{locator: true, effective: true}, locatorRoleFeed)
	})
	if e != nil {
		return "", e
	}
	return id, nil
}

func editCatalogueMeta(ctx context.Context, r *archiveRoots, id string, change func(*PodcastMeta) bool) error {
	_, e := changeCatalogueMeta(ctx, r, id, func(m *PodcastMeta) (bool, error) {
		if !change(m) {
			return false, errSettings
		}
		return true, nil
	})
	return e
}

// A desired state that is already recorded is successful without invalidating
// the accepted snapshot, advancing its generation or interrupting acquisition.
func setCataloguePause(ctx context.Context, r *archiveRoots, id string, paused bool, expected *bulkTarget) (bool, error) {
	return setCataloguePauseExpected(ctx, r, id, paused, expected, false)
}

func setCataloguePauseExpected(ctx context.Context, r *archiveRoots, id string, paused bool, expected *bulkTarget, replay bool) (bool, error) {
	changed, e := changeCataloguePause(ctx, r, id, paused, expected, replay)
	if errors.Is(e, errWriterBusy) {
		return false, savePauseWhileBusy(ctx, r, id, paused, false, expected)
	}
	return changed, e
}

// savePauseWhileBusy records a pause, or takes it back, while an episode is
// being acquired. Selection reads the flag before every episode, so it takes
// effect after the current one. The generation stays the same: changing it
// would discard the episode that is about to finish.
func savePauseWhileBusy(ctx context.Context, r *archiveRoots, id string, paused, retired bool, expected *bulkTarget) error {
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		m, e := managementMeta(ctx, tx, id)
		if e != nil {
			return e
		}
		if expected != nil && !matchesSettings(&m, *expected) {
			return errStaleSettings
		}
		if m.Deleting || m.Retired && !retired || retired && !paused {
			return errSettings
		}
		if m.Paused == paused && m.Retired == retired {
			return nil
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET paused=?,retired=? WHERE podcast_id=? AND generation=?`, paused, retired, id, m.Generation))
	})
}

func changeCataloguePause(ctx context.Context, r *archiveRoots, id string, paused bool, expected *bulkTarget, replay bool) (bool, error) {
	return changeCatalogueMeta(ctx, r, id, func(m *PodcastMeta) (bool, error) {
		if m.Retired {
			return false, errSettings
		}
		if replay && m.Paused == paused {
			return false, nil
		}
		if expected != nil && (m.Generation != expected.Generation || m.SourceGeneration != expected.Source) {
			return false, errStaleSettings
		}
		if m.Paused == paused {
			return false, nil
		}
		m.Paused = paused
		return true, nil
	})
}

func changeCatalogueMeta(ctx context.Context, r *archiveRoots, id string, change func(*PodcastMeta) (bool, error)) (bool, error) {
	unlock, ok := claimPodcast(ctx, id)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if m.Deleting {
		return false, errSettings
	}
	old := m
	old.SkipPatterns = slices.Clone(m.SkipPatterns)
	old.RuleIDs = slices.Clone(m.RuleIDs)
	changed, e := change(&m)
	if e != nil || !changed {
		return false, e
	}
	if m.Generation >= math.MaxInt64 || !validCatalogueRules(m.RuleIDs, m.SkipPatterns) || m.Retired && !m.Paused {
		return false, errSettings
	}
	if m.FeedURL != old.FeedURL {
		e = rotateCatalogueSource(ctx, r.catalogue, id, m.FeedURL)
		return e == nil, e
	}
	var cutoff any
	if m.DownloadAfter != nil {
		cutoff = m.DownloadAfter.UTC().UnixMilli()
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var busy bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=? AND i.held_reason IS NULL)`, id).Scan(&busy); e != nil || busy {
			return errWriterBusy
		}
		// Invalidate the accepted snapshot, not the previous identity
		// evidence. Scheduling waits for the newly accepted generation.

		if _, e := tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, id); e != nil {
			return e
		}
		if !slices.Equal(old.RuleIDs, m.RuleIDs) || !slices.Equal(old.SkipPatterns, m.SkipPatterns) {
			if _, e := tx.ExecContext(ctx, `DELETE FROM acquisition_rules WHERE podcast_id=?`, id); e != nil {
				return e
			}
			for i, rule := range m.RuleIDs {
				if _, e := tx.ExecContext(ctx, `INSERT INTO acquisition_rules(rule_id,podcast_id,position,pattern) VALUES(?,?,?,?)`, rule, id, i, m.SkipPatterns[i]); e != nil {
					return e
				}
			}
		}
		// A pause saved while this change was being prepared keeps the
		// generation, so it is not covered by the check above. Leave it in
		// place unless this change is itself about pausing; then the newer
		// request wins and this one was based on an outdated view.
		control := m.Paused != old.Paused || m.Retired != old.Retired
		var paused, retired bool
		if e := tx.QueryRowContext(ctx, `SELECT paused,retired FROM podcasts WHERE podcast_id=? AND generation=?`, id, old.Generation).Scan(&paused, &retired); errors.Is(e, sql.ErrNoRows) {
			return errStaleSettings
		} else if e != nil {
			return e
		}
		if !control {
			m.Paused, m.Retired = paused, retired
		} else if paused != old.Paused || retired != old.Retired {
			return errStaleSettings
		}
		if m.loginChanged {
			if e := storeFeedLogin(ctx, tx, id, m.newLogin); e != nil {
				return e
			}
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET paused=?,retired=?,strict_metadata=?,plain_http=?,audio_format=?,download_after=?,generation=generation+1,accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL WHERE podcast_id=? AND generation=?`,
			m.Paused, m.Retired, !m.descriptiveMetadata, m.PlainHTTP, dbText(m.AudioFormat), cutoff,
			id, old.Generation))
	})
	return e == nil, e
}

func (s *archiveScheduler) refreshArchive(id string, budget *passBudget, expected *schedulerJob) bool {
	if s.retryBlocked(id, "feed", s.retryNow()) || !budget.attempt() {
		return false
	}
	ctx, done := s.begin(id)
	defer done()
	ctx, activity := s.app.activity.begin(ctx, "Reading the feed", id, "")
	e := refreshCatalogue(ctx, s.app.Roots, podcastClient(ctx, s.app.Roots.catalogue, s.app.Client, budget, id), id, expected)
	if e == nil && ctx.Err() != nil {
		activity.finish(activityOutcome(ctx.Err(), ""))
	} else {
		activity.finish(activityOutcome(e, "Feed read"))
	}
	if e != nil {
		s.app.Heartbeat.Fail(id, failureReason(e))
		if !errors.Is(e, errWriterBusy) {
			s.recordRetry(id, "feed", e)
		}
		slog.Warn("feed not read", "reason", failureReason(e), "podcast", publicID(id))
		if !errors.Is(e, errWriterBusy) {
			delete(s.mediaReady, id)
		}
		if errors.Is(e, errIdentityCapacity) {
			if proofErr := catalogueJobAvailable(ctx, s.app.Roots.catalogue, id); proofErr == nil {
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
	s.clearRetry(id, "server")
	return true
}

// Preserve the poll cursor and budget across scheduler turns. A tick is
// coalesced while a pass is active, never restarting it mid-scan.
type nativePollPass struct {
	walk      *schedulerWalk
	attempted int
	last      string
	budget    *passBudget
	started   time.Time
}

func (s *archiveScheduler) startPoll() *nativePollPass {
	r := s.app.Roots
	ctx, cancel := context.WithTimeout(s.turnContext(), min(max(s.pollInterval, time.Second), verificationTimeout))
	s.retryHeldDeletion(ctx)
	cancel()
	if s.mediaActive == "" {
		s.recoverPollInventory()
	} else {
		s.pollRecoveryDue = true
	}
	walk, e := newSchedulerWalk(s.turnContext(), r.catalogue, s.nativePollAfter)
	if e != nil {
		slog.Warn("the database can't be read")
		return nil
	}
	if walk.done {
		return nil
	}
	return &nativePollPass{walk: walk, budget: newAcquisitionPassBudget(s.app.budgets), started: time.Now()}
}

// Do not inventory root/staging namespaces while an acquisition is creating
// or committing its private staging material. A due scan runs at the next
// worker boundary, not at an arbitrary later poll tick.
func (s *archiveScheduler) recoverPollInventory() {
	s.pollRecoveryDue = false
	r := s.app.Roots
	var ctx context.Context
	var cancel context.CancelFunc
	if e := inventoryRootClaims(s.turnContext(), r); e != nil {
		slog.Warn("the media folder could not be listed completely", "reason", failureReason(e))
	}
	ctx, cancel = context.WithTimeout(s.turnContext(), verificationTimeout)
	s.retryArtworkIntent(ctx)
	cancel()
	ctx, cancel = context.WithTimeout(s.turnContext(), verificationTimeout)
	s.retryCompanionFileIntent(ctx)
	cancel()
	ctx, cancel = context.WithTimeout(s.turnContext(), verificationTimeout)
	s.retryCompanionFileRepair(ctx)
	cancel()
	if e := recoverStagingInventory(s.turnContext(), r); e != nil {
		slog.Warn("unfinished downloads could not be listed completely", "reason", failureReason(e))
	} else {
		ctx, cancel := context.WithTimeout(s.turnContext(), verificationTimeout)
		s.retryHeldJournal(ctx)
		cancel()
	}

}

// A turn visits at most one catalogue entry, including local reconciliation
// of paused and backed-off entries. The key cursor is the actual last visited
// subscription, independent of additions and removals elsewhere in the registry.
func (s *archiveScheduler) stepPoll(p *nativePollPass) bool {
	r := s.app.Roots
	if p.attempted >= p.budget.limits.effective().PollFeeds || s.ctx.Err() != nil || r.catalogue.recoveryRequired() {
		return true
	}
	id, e := p.walk.next(s.turnContext(), r.catalogue)
	if e != nil {
		return true
	}
	p.last, s.nativePollAfter = id, id
	m, e := loadCatalogueMeta(s.turnContext(), r.catalogue, id)
	if errors.Is(e, errWriterBusy) {
		return p.walk.exhausted()
	}
	if e != nil || m.Deleting {
		if id != s.mediaActive {
			delete(s.mediaReady, id)
		}
		return p.walk.exhausted()
	}
	backedOff := s.retryBlocked(id, "feed", s.retryNow())
	if !backedOff {
		if refused, e := refusedToday(s.turnContext(), r.catalogue, id, problemFeed, s.retryNow()); e != nil {
			slog.Warn("the state of a feed's address could not be read", "reason", failureReason(e), "podcast", publicID(id))
		} else {
			backedOff = refused
		}
	}
	if s.mediaUses(id) {
		// The first download of a podcast, like the sweep after an update,
		// occupies it for hours or days. The queued check runs between two of
		// its recordings instead of being skipped.
		if !m.Paused && !backedOff && s.pollDue(id, &m, p.started) {
			s.queueFeedCheck(id, m.Generation, m.SourceGeneration)
		}
		return p.walk.exhausted()
	}
	// Local ownership evidence is independent of permission to poll the publisher.
	if m.Paused || backedOff {
		if m.Paused {
			delete(s.mediaReady, id)
		}
		if unlock, ok := tryLockPodcast(id); ok {
			ctx, cancel := context.WithTimeout(s.turnContext(), verificationTimeout)
			e = inventoryPodcastClaims(ctx, r, id)
			cancel()
			unlock()
			if e != nil {
				slog.Warn("a podcast folder could not be listed completely", "reason", failureReason(e), "podcast", publicID(id))
			}
		}
		return p.walk.exhausted()
	}
	if !s.pollDue(id, &m, p.started) {
		return p.walk.exhausted()
	}
	p.attempted++
	if s.refreshArchive(id, p.budget, nil) {
		s.polled[id] = polledFeed{p.started, m.Generation, m.SourceGeneration}
		s.mediaReady[id] = true
		s.retryRemainingHeld(id)
	}
	return p.walk.exhausted() || p.attempted == p.budget.limits.effective().PollFeeds
}

func (s *archiveScheduler) queueFeedCheck(id string, generation, source uint64) {
	if _, e := s.enqueue([]schedulerJob{{kind: "refresh", podcastID: id, generation: generation, sourceGeneration: source}}); e != nil {
		slog.Warn("feed check not queued", "reason", failureReason(e), "podcast", publicID(id))
	}
}

// retryRemainingHeld continues the retries after a start when one check could
// not take all held episodes. Every check advances, so this ends.
func (s *archiveScheduler) retryRemainingHeld(id string) {
	if v, ok := s.app.Roots.heldRetried.Load(id); !ok || v.(uint32) == math.MaxUint32 {
		return
	}
	// The retries may have changed the generation.
	if m, e := loadCatalogueMeta(s.turnContext(), s.app.Roots.catalogue, id); e == nil && !m.Paused {
		s.queueFeedCheck(id, m.Generation, m.SourceGeneration)
	}
}

func advanceRetryAt(old retryState, e error, now time.Time) retryState {
	old.failures = min(old.failures+1, 7)
	old.next = now.Add(min(time.Hour, time.Minute*time.Duration(1<<(old.failures-1))))
	var failure *mediaHTTPFailure
	if errors.As(e, &failure) && failure.retryAt.After(old.next) {
		old.next = minTime(failure.retryAt, now.Add(time.Hour))
	}
	return old
}

func (s *archiveScheduler) setMediaState(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mediaState[id] = state
}
func (s *archiveScheduler) mediaStatus(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch code := s.mediaState[id]; {
	case code == "":
		return ""
	case code == "episode-archived":
		return "Episode archived"
	case code == "object-capacity-limit":
		return "Not finished: an episode is larger than the " + settingText("ACQUISITION_MAX_EPISODE_MIB", strconv.Itoa(s.app.budgets.effective().EpisodeMiB)) +
			" that “Largest episode” in the settings allows"
	case requalifiable(code):
		return "Held back: " + failureText(code)
	default:
		return "Not finished: " + failureText(code)
	}
}

// One coordinator owns each pass and admits one bounded acquisition turn.
// One episode per ready podcast per round, up to the shared pass budget.
// A failed episode advances the ordinal cursor and backs off its podcast;
// it cannot permanently block newer eligible episodes. The next pass wraps.
type nativeMediaPass struct {
	walk                                           *schedulerWalk
	first                                          bool
	progress, finished                             bool
	blocked, coverDone, inventoried, companionDone map[string]bool
	budget                                         *passBudget
	rested                                         bool // A podcast that rests was passed over in this round
	resting                                        bool // Those that rest have their turn in this round
}

// Podcasts share one lane for downloads. One whose turn took long, whatever
// the reason, lets the others go first for a while. It never waits for
// nothing: if no other podcast has work, it goes on at once.
const longMediaTurn = 5 * time.Minute

func restAfter(turn time.Duration) time.Duration {
	if turn < longMediaTurn {
		return 0
	}
	return 3 * turn
}

func (s *archiveScheduler) startMedia(budget *passBudget) *nativeMediaPass {
	r := s.app.Roots
	if r == nil || r.catalogue.recoveryRequired() || len(s.mediaReady) == 0 {
		return nil
	}
	walk, e := newSchedulerWalk(s.turnContext(), r.catalogue, s.nativeMediaAfter)
	if e != nil || walk.done {
		return nil
	}
	return &nativeMediaPass{walk: walk, first: true, budget: budget, blocked: map[string]bool{}, coverDone: map[string]bool{}, inventoried: map[string]bool{}, companionDone: map[string]bool{}}
}

// Only the coordinator owns pass cursors/readiness. The worker carries one
// turn's continuation state; durable retry records and their fallback map
// share a separate lock, never held over a fetch or media qualification.
type mediaWork struct {
	podcastID                             string
	budget                                *passBudget
	coverDone, inventoried, companionDone bool
	afterOrdinal                          uint32
	verification                          bool
	catchUp                               *catchUpCursor
	promotion                             *promotionTarget
	hint                                  *verificationHint
	hintStarted, hintDeadline             time.Time
}

// A turn either permits another round for this podcast, defers it for the
// current pass, or ends the whole pass. Progress and readiness are separate:
// companion work can make progress even when audio is deferred, and a
// completed or paused podcast can be removed from readiness independently.
type mediaTurnDisposition uint8

const (
	mediaContinue mediaTurnDisposition = iota
	mediaDeferPodcast
	mediaFinishPass
)

type mediaWorkResult struct {
	mediaWork
	disposition              mediaTurnDisposition
	clearReadiness, progress bool
	caughtUp                 catchUpCursor
	examined                 promotionOutcome
	unexamined               string // the new original, for now
	took                     time.Duration
	verificationErr          error
	hintErr                  error
	hintDuration             time.Duration
	verificationWindow       verificationWindowResult
}

// The pre-reservation eligibility check and the locked job lookup can both
// discover that no audio is eligible. Keep the same retry, cursor and
// companion policy in both cases; this is not a new scheduling decision.
func (s *archiveScheduler) noEligibleAudio(ctx context.Context, v *mediaWorkResult) {
	s.clearRetryContext(ctx, v.podcastID, "media")
	v.afterOrdinal = 0
	if v.companionDone {
		v.disposition = mediaDeferPodcast
		if v.coverDone {
			// A recording that is missing for now is asked for again before the
			// next look at the feed, which may be days away.
			c := s.app.Roots.catalogue
			waits, e := recordingMissing(ctx, c, v.podcastID)
			// Its time may also have come since the look that found nothing.
			v.clearReadiness = e == nil && !waits && errors.Is(catalogueJobAvailable(ctx, c, v.podcastID), sql.ErrNoRows)
		}
	}
}

func (s *archiveScheduler) executeMedia(ctx context.Context, w mediaWork) (v mediaWorkResult) {
	v.mediaWork = w
	if w.hint != nil {
		ctx, cancel := context.WithDeadline(ctx, w.hintDeadline)
		defer cancel()
		v.hintErr = s.verifyRSSHint(ctx, *w.hint)
		v.hintDuration = time.Since(w.hintStarted)
		return
	}
	if w.catchUp != nil {
		v.caughtUp, v.verificationErr = verifyCatchUp(ctx, s.app.Roots, *w.catchUp)
		return
	}
	if w.promotion != nil {
		ctx, cancel := context.WithTimeout(ctx, promotionLimit)
		defer cancel()
		v.examined = tryProtectedPromotion(ctx, s.app.Roots, *w.promotion)
		return
	}
	if w.verification {
		v.verificationWindow, v.verificationErr = s.executeScheduledVerification(ctx)
		return
	}
	began := time.Now()
	defer func() { v.took = time.Since(began) }()
	r, id := s.app.Roots, w.podcastID
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil {
		v.disposition = mediaDeferPodcast
		return
	}
	if m.Paused || m.Invalid || m.Deleting {
		v.clearReadiness = true
		return
	}
	// Cover work may be deferred independently of episode audio.
	if !v.coverDone {
		refused, e := refusedToday(ctx, r.catalogue, id, problemCover, s.retryNow())
		v.coverDone = e == nil && refused
	}
	if !v.coverDone && !s.retryBlockedContext(ctx, id, "cover", s.retryNow()) {
		done, err := s.acquireCover(ctx, id, w.budget)
		v.coverDone = done
		if ctx.Err() != nil {
			v.disposition = mediaDeferPodcast
			return
		}
		if err != nil {
			s.recordRetryContext(ctx, id, "cover", err)
			slog.Warn("cover not downloaded", "reason", failureReason(err), "podcast", publicID(id))
		} else if done {
			s.clearRetryContext(ctx, id, "cover")
		}
	}
	if ctx.Err() != nil {
		v.disposition = mediaDeferPodcast
		return
	}
	// Companion work has its own continuation and may advance on an audio retry.
	if !v.companionDone {
		ctx, activity := s.app.activity.begin(ctx, "Downloading extras", id, "")
		done, err := acquireCompanion(ctx, r, podcastClient(ctx, r.catalogue, s.app.Client, w.budget, id), id, w.budget)
		state := "One step done"
		if done {
			state = activityNothingLeft
		}
		activity.finish(activityOutcome(err, state))
		if err != nil {
			slog.Warn("extra not downloaded", "reason", failureReason(err), "podcast", publicID(id))
		}
		v.companionDone = done || err != nil
		if !done && err == nil {
			v.progress = true
		}
	}
	if ctx.Err() != nil {
		v.disposition = mediaDeferPodcast
		return
	}
	if s.retryBlockedContext(ctx, id, "media", s.retryNow()) {
		// Media-specific retry does not stop successful companion work.
		if v.companionDone {
			v.disposition = mediaDeferPodcast
		}
		return
	}
	// Avoid reserving worst-case disk space when there is no eligible episode.
	e = catalogueJobAvailable(ctx, r.catalogue, id)
	if errors.Is(e, sql.ErrNoRows) {
		s.noEligibleAudio(ctx, &v)
		return
	}
	if e != nil {
		v.disposition = mediaDeferPodcast
		return
	}
	if !w.budget.attempt() {
		v.disposition = mediaFinishPass
		return
	}
	// Reserve before taking the podcast lock; every path below releases
	// the reservation, and audio selection is rechecked under the lock.
	release, e := reserveCatalogueJobWithLimit(ctx, r, w.budget.limits.effective().episodeBytes())
	if e != nil {
		s.setMediaState(id, failureReason(e))
		logAcquisitionFailure(id, "", e)
		s.recordRetryContext(ctx, id, "media", e)
		if v.companionDone {
			v.disposition = mediaDeferPodcast
		}
		return
	}
	unlock, ok := tryLockPodcast(id)
	if !ok {
		release()
		v.disposition = mediaDeferPodcast
		return
	}
	// Inventory only once per pass unless a coordinator event invalidates it.
	if !v.inventoried {
		e = inventoryPodcastClaims(ctx, r, id)
		v.inventoried = e == nil
	}
	var j catalogueJob
	if e == nil {
		j, e = nextCatalogueJobAfter(ctx, r.catalogue, id, v.afterOrdinal)
		if errors.Is(e, sql.ErrNoRows) && v.afterOrdinal != 0 {
			v.afterOrdinal = 0
			j, e = nextCatalogueJob(ctx, r.catalogue, id)
		}
	}
	if e == nil {
		activityCtx, activity := s.app.activity.begin(ctx, "Downloading audio", id, j.id)
		e = ingestCatalogueEpisode(activityCtx, r, podcastClient(activityCtx, r.catalogue, s.app.Client, w.budget, id), j)
		activity.finish(activityOutcome(e, "Episode archived"))
	}
	unlock()
	release()
	if errors.Is(e, sql.ErrNoRows) {
		s.noEligibleAudio(ctx, &v)
		return
	}
	if j.ordinal != 0 {
		v.afterOrdinal = j.ordinal
	}
	if e == nil {
		s.clearRetryContext(ctx, id, "media")
		s.setMediaState(id, "episode-archived")
		slog.Info("episode archived", "podcast", publicID(id), "episode", j.id)
		if examineStoredOriginal(ctx, r, j.id) {
			v.unexamined = j.id
		}
		v.progress = true
		return
	}
	s.setMediaState(id, failureReason(e))
	logAcquisitionFailure(id, j.id, e)
	if errors.Is(e, errCatalogueUncertain) || errors.Is(e, errBudget) {
		var denied *diskReservationDenied
		if errors.As(e, &denied) {
			// The download itself was admitted, so it may have arrived in full.
			// Don't fetch it again every minute.
			s.recordRetryContext(ctx, id, "media", e)
		}
		v.disposition = mediaFinishPass
		return
	}
	if ctx.Err() != nil {
		v.disposition = mediaDeferPodcast
		return
	}
	// A terminal hold is already recorded; proceed to other ordinals.
	if j.ordinal != 0 && (errors.Is(e, errMediaHeld) || errors.Is(e, errOccupied)) {
		v.progress = true
		return
	}
	// One missing recording says nothing about the others.
	var gone recordingGone
	if errors.As(e, &gone) {
		v.progress = true
		return
	}
	s.recordRetryContext(ctx, id, "media", e)
	if v.companionDone {
		v.disposition = mediaDeferPodcast
	}
	return
}

func (s *archiveScheduler) dispatchMedia(p *nativeMediaPass, w mediaWork) {
	if w.hint == nil {
		s.hintOpportunities = min(s.hintOpportunities+1, 4)
	}
	slug := w.podcastID
	if w.verification || w.catchUp != nil {
		slug = "scheduled-verification"
	} else if w.promotion != nil {
		slug = "protected-promotion"
	} else if w.hint != nil {
		// RSS hints share the coordinator's one asynchronous media lane. Give
		// them an explicit owner so collectMedia and shutdown always join them.
		slug = "rss-hint"
	}
	ctx, done := s.begin(slug)
	if s.mediaResults == nil {
		v := s.executeMedia(ctx, w)
		done()
		s.applyMediaResult(p, v)
		return
	}
	s.mediaActive = slug
	if w.promotion != nil {
		s.mediaPromotes = w.promotion.podcast
	}
	results := s.mediaResults
	s.mediaWorking.Store(true)
	go func() {
		defer s.mediaWorking.Store(false)
		// What the coordinator learns if a fault ends the work.
		v := mediaWorkResult{mediaWork: w, disposition: mediaFinishPass, verificationErr: errCatalogueUncertain, hintErr: errCatalogueUncertain}
		defer func() {
			done()
			results <- v
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}()
		defer s.app.Roots.catalogue.stopOnFault("download or check")
		checking("download or check")
		v = s.executeMedia(context.WithValue(ctx, catalogueQueuedContext{}, true), w)
	}()
}

func (s *archiveScheduler) applyMediaResult(p *nativeMediaPass, v mediaWorkResult) {
	if v.hint != nil {
		s.hintDurationQuantum += v.hintDuration
		if !s.hintWindow.completed.IsZero() {
			s.hintWindow.postPassDuration += v.hintDuration
		}
		s.rssHints.finish(v.hint.key, v.hintErr, time.Now())
		return
	}
	if v.catchUp != nil {
		s.catchUp.apply(v.caughtUp, v.verificationErr, time.Now())
		return
	}
	if v.promotion != nil {
		s.promotions.apply(*v.promotion, v.examined, time.Now())
		return
	}
	if v.verification {
		if v.verificationErr != nil {
			s.verificationRetryAfter = time.Now().Add(5 * time.Second)
			slog.Warn("scheduled verification interrupted", "reason", failureReason(v.verificationErr))
		}
		s.applyVerificationWindow(v.verificationWindow)
		return
	}
	id := v.podcastID
	p.coverDone[id], p.inventoried[id], p.companionDone[id] = v.coverDone, v.inventoried, v.companionDone
	p.blocked[id] = v.disposition == mediaDeferPodcast
	p.progress = p.progress || v.progress
	p.finished = v.disposition == mediaFinishPass
	delete(s.mediaRest, id)
	if rest := restAfter(v.took); rest > 0 {
		s.mediaRest[id] = time.Now().Add(rest)
	}
	if v.unexamined != "" {
		s.promotions.soon(v.unexamined, time.Now())
	}
	if v.afterOrdinal != 0 {
		s.mediaAfter[id] = v.afterOrdinal
	} else {
		delete(s.mediaAfter, id)
	}
	if v.clearReadiness {
		delete(s.mediaReady, id)
	}
}

// One ready podcast per turn, keeping the budget and round state across
// intervening jobs. Live execution yields; offline callers remain synchronous.
func (s *archiveScheduler) stepMedia(p *nativeMediaPass) bool {
	r := s.app.Roots
	for visited := 0; visited < subscriptionPageSize; visited++ {
		if p.finished || s.ctx.Err() != nil || r.catalogue.recoveryRequired() || len(s.mediaReady) == 0 {
			return true
		}
		id, e := p.walk.next(s.turnContext(), r.catalogue)
		if errors.Is(e, sql.ErrNoRows) {
			// Those that rest have their turn once the others have none.
			p.resting = !p.progress && p.rested && !p.resting
			if !p.progress && !p.resting {
				return true
			}
			p.walk.reset()
			p.progress, p.rested = false, false
			continue
		}
		if e != nil {
			return true
		}
		if p.first {
			s.nativeMediaAfter = id
			p.first = false
		}
		if p.blocked[id] || !s.mediaReady[id] {
			continue
		}
		if !p.resting && time.Now().Before(s.mediaRest[id]) {
			p.rested = true
			continue
		}
		s.dispatchMedia(p, mediaWork{podcastID: id, budget: p.budget, coverDone: p.coverDone[id], inventoried: p.inventoried[id], companionDone: p.companionDone[id], afterOrdinal: s.mediaAfter[id]})
		return p.finished
	}
	return false
}

func catalogueFolder(ctx context.Context, c *catalogue, id string) (string, error) {
	var folder string
	e := c.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT folder_name FROM podcasts WHERE podcast_id=?`, id).Scan(&folder)
	})
	return folder, e
}
func catalogueCover(ctx context.Context, r *archiveRoots, id string) ([]byte, error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	var owned bool
	var hash string
	var size int64
	if e := r.catalogue.read(ctx, func(c *sql.Conn) error {
		meta, e := managementMeta(ctx, c, id)
		if e != nil {
			return e
		}
		if e = r.catalogue.classify(ctx, c, id, &meta); e != nil {
			return e
		}
		if meta.MetadataHistoryUnknown || meta.MetadataContextRestricted {
			return errCover
		}

		owned = true
		return c.QueryRowContext(ctx, `SELECT a.sha256,a.size FROM path_claims p JOIN artwork_evidence a ON a.podcast_id=p.podcast_id AND a.claim_key=p.claim_key WHERE p.podcast_id=?1 AND p.exact_name=?2 AND p.reason='sidecar' AND NOT EXISTS(SELECT 1 FROM artwork_intents i WHERE i.podcast_id=p.podcast_id)`, id, coverFilename).Scan(&hash, &size)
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
	dir, e := r.openMediaDirectory(folder)
	if e != nil {
		return nil, e
	}
	defer dir.Close()

	if e = checkFinalNames(ctx, dir, coverFilename, true); e != nil {
		return nil, errCover
	}
	f, e := inspectIntentFile(dir, coverFilename)
	if e != nil || f == nil {
		f.close()
		return nil, errCover
	}
	defer f.close()
	if f.links != 1 || f.mode != r.permissions.fileMode(false) || f.size != size || size <= 0 || size > maxCoverBytes {
		return nil, errCover
	}
	data, e := readBounded(io.NewSectionReader(f.data(), 0, f.size), maxCoverBytes)
	if e != nil || int64(len(data)) != size || catalogueDigest(data) != hash {
		return nil, errCover
	}
	if v := r.covers.get(hash); v != nil {
		return v, nil
	}
	if e = waitCoverDecode(ctx); e != nil {
		return nil, e
	}
	defer coverDecode.Unlock()
	v, e := coverCopy(ctx, data, maxCoverBytes)
	if e != nil {
		return nil, e
	}
	r.covers.put(hash, v)
	return v, nil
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
	found := false
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		entries, e := d.ReadDir(256)
		for _, entry := range entries {
			if inventoryComparisonKey(entry.Name()) != foldName(folder) {
				continue
			}
			if entry.Name() != folder || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				return false, errUnsafePath
			}
			found = true
		}
		if e == io.EOF {
			return found, nil
		}
		if e != nil {
			return false, errInspectionUncertain
		}
	}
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
		} else {
			r.rootInventoryIncomplete.Store(true)
		}
	}()
	d, e := openArchiveDir(anchorDir(r.media))
	if e != nil {
		return e
	}
	defer d.Close()
	snap, e := snapshotDirectory(ctx, d)
	if e != nil {
		return e
	}
	defer snap.close()
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if !snap.stable(d) {
			return errInspectionUncertain
		}

		batch := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer batch.close()
		if e := pruneDirectoryRecords(ctx, tx, snap, `SELECT f.claim_key FROM folder_claims f WHERE f.reason='unknown' AND f.podcast_id IS NULL AND NOT EXISTS(SELECT 1 FROM podcasts p WHERE p.folder_claim_key=f.claim_key) AND f.claim_key>? ORDER BY f.claim_key LIMIT 512`, nil, true, func(key string) error {
			if _, e := batch.ExecContext(ctx, `DELETE FROM folder_aliases WHERE claim_key=? AND EXISTS(SELECT 1 FROM folder_claims f WHERE f.claim_key=? AND f.reason='unknown' AND f.podcast_id IS NULL AND NOT EXISTS(SELECT 1 FROM podcasts p WHERE p.folder_claim_key=f.claim_key))`, key, key); e != nil {
				return e
			}
			_, e := batch.ExecContext(ctx, `DELETE FROM folder_claims WHERE claim_key=? AND reason='unknown' AND podcast_id IS NULL AND NOT EXISTS(SELECT 1 FROM podcasts p WHERE p.folder_claim_key=folder_claims.claim_key)`, key)
			return e
		}); e != nil {
			return e
		}

		if e := snap.each(ctx, func(entry directoryRecord) error {
			name := entry.Name()
			if name == archivePrivate {
				return nil
			}
			name = inventoryName(name)
			key := foldName(name)
			var exact, reason string
			var owner sql.NullString
			e := scanCatalogueRow(ctx, batch, `SELECT exact_name,reason,podcast_id FROM folder_claims WHERE claim_key=?`, []any{key}, &exact, &reason, &owner)
			if errors.Is(e, sql.ErrNoRows) {
				if _, e = batch.ExecContext(ctx, `INSERT INTO folder_claims(claim_key,exact_name,podcast_id,reason) VALUES(?,?,NULL,'unknown')`, key, name); e != nil {
					return e
				}
				return nil
			}
			if e != nil {
				return e
			}
			if exact != name {
				if _, e = batch.ExecContext(ctx, `INSERT INTO folder_aliases(claim_key,exact_name) VALUES(?,?) ON CONFLICT DO NOTHING`, key, name); e != nil {
					return e
				}
				if owner.Valid {
					if _, e = batch.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-alias') WHERE podcast_id=?`, owner.String); e != nil {
						return e
					}
				}
			}
			if owner.Valid && (!entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
				if _, e = batch.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-unavailable') WHERE podcast_id=?`, owner.String); e != nil {
					return e
				}
			}
			return nil
		}); e != nil {
			return e
		}
		if !snap.stable(d) {
			return errInspectionUncertain
		}
		return nil
	})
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
	if errors.Is(e, errSeparateVolume) {
		if folder, lost := catalogueFolder(ctx, r.catalogue, id); lost == nil {
			nameSeparateVolume(e, folder)
		}
	}
	// Only a finding about the folder holds the podcast. A listing that did not
	// finish, such as while files are being copied into it, says nothing: the
	// caller gets the error, and the next one lists it again.
	if !errors.Is(e, errDirectoryInventoryBudget) && (unseen(e) || !errors.Is(e, errUnsafePath)) || r.catalogue.recoveryRequired() {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=coalesce(held_reason,'folder-unavailable') WHERE podcast_id=?`, id))
	})
}

func inventoryPodcastClaimsChecked(ctx context.Context, r *archiveRoots, id string) error {
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return e
	}
	d, e := r.openMediaDirectory(folder)
	if e != nil {
		return e
	}
	defer d.Close()
	snap, e := snapshotDirectory(ctx, d)
	if e != nil {
		return e
	}
	defer snap.close()
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return e
	}
	current, e := r.openMediaDirectory(folder)
	if e != nil {
		return e
	}
	defer current.Close()
	if !snap.stable(current) {
		return errInspectionUncertain
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		// These records describe current physical aliases, not ownership.
		// A complete anchored inventory is required before pruning them.
		if _, e := tx.ExecContext(ctx, `DELETE FROM folder_aliases WHERE claim_key IN (SELECT claim_key FROM folder_claims WHERE podcast_id=? AND reason='owned' AND exact_name=?)`, id, folder); e != nil {
			return e
		}
		released, e := tx.ExecContext(ctx, `UPDATE podcasts SET held_reason=NULL WHERE podcast_id=? AND held_reason IN ('folder-alias','folder-unavailable') AND EXISTS(SELECT 1 FROM folder_claims WHERE podcast_id=? AND reason='owned' AND exact_name=?) `, id, id, folder)
		if e != nil {
			return e
		}
		if n, e := released.RowsAffected(); e != nil {
			return e
		} else if n != 0 {
			// What was found out about its files meanwhile was about the folder.
			for _, query := range []string{
				`UPDATE episodes SET checked_at=NULL WHERE podcast_id=? AND phase='archived' AND verification_status='ambiguous'`,
				`UPDATE artwork_evidence SET checked_at=NULL WHERE podcast_id=? AND verification_status='ambiguous'`,
			} {
				if _, e = tx.ExecContext(ctx, query, id); e != nil {
					return e
				}
			}
		}
		batch := &transactionStatements{Tx: tx, statements: make(map[string]*sql.Stmt)}
		defer batch.close()
		if e := pruneDirectoryRecords(ctx, tx, snap, `SELECT exact_name FROM (SELECT exact_name FROM path_aliases WHERE podcast_id=? UNION SELECT exact_name FROM path_claims WHERE podcast_id=? AND reason='unknown' AND episode_id IS NULL) WHERE exact_name>? ORDER BY exact_name LIMIT 512`, []any{id, id}, false, func(name string) error {
			if _, e := batch.ExecContext(ctx, `DELETE FROM path_aliases WHERE podcast_id=? AND exact_name=?`, id, name); e != nil {
				return e
			}
			_, e := batch.ExecContext(ctx, `DELETE FROM path_claims WHERE podcast_id=? AND claim_key=? AND exact_name=? AND reason='unknown' AND episode_id IS NULL`, id, foldName(name), name)
			return e
		}); e != nil {
			return e
		}

		if e := snap.each(ctx, func(v directoryRecord) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			name := v.Name()
			if !safeComponent(name) {
				// Opaque evidence is an alias record, never an owned or
				// openable path. Keep a comparable valid stem for collision
				// checks, including a foreign extension on an owned stem.
				key, stem := inventoryName(name), inventoryStemKey(name)
				if _, e = batch.ExecContext(ctx, `INSERT INTO path_aliases(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'nonportable-name') ON CONFLICT(podcast_id,exact_name) DO NOTHING`, id, inventoryName(name), key, stem); e != nil {
					return e
				}
				return nil
			}
			key, stem := foldName(name), claimStem(name)
			var exact, reason string
			var owner sql.NullString
			e := scanCatalogueRow(ctx, batch, `SELECT exact_name,reason,episode_id FROM path_claims WHERE podcast_id=? AND claim_key=?`, []any{id, key}, &exact, &reason, &owner)
			if errors.Is(e, sql.ErrNoRows) {
				e = scanCatalogueRow(ctx, batch, `SELECT exact_name,reason,episode_id FROM path_claims WHERE podcast_id=? AND stem_key=? AND reason='owned' ORDER BY claim_key LIMIT 1`, []any{id, stem}, &exact, &reason, &owner)
			}
			if errors.Is(e, sql.ErrNoRows) {
				if _, e = batch.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'unknown')`, id, name, key, stem); e != nil {
					return e
				}
				return nil
			}
			if e != nil {
				return e
			}
			protected := false
			if owner.Valid {
				if e = scanCatalogueRow(ctx, batch, `SELECT EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=? AND NOT EXISTS(SELECT 1 FROM protected_promotions WHERE episode_id=?))`, []any{owner.String, owner.String}, &protected); e != nil {
					return e
				}
			}
			if exact != name || protected {
				if _, e = batch.ExecContext(ctx, `INSERT INTO path_aliases(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'portable-alias') ON CONFLICT DO NOTHING`, id, name, key, stem); e != nil {
					return e
				}
				if owner.Valid {
					if _, e = batch.ExecContext(ctx, `UPDATE episodes SET phase=CASE WHEN phase IN ('archived','skipped') THEN phase ELSE 'held' END,error_code=coalesce(error_code,'physical-name-alias'),verification_status=CASE WHEN phase='archived' THEN 'ambiguous' ELSE verification_status END WHERE episode_id=? AND phase NOT IN ('prepared','acquiring')`, owner.String); e != nil {
						return e
					}
				}
			}
			return nil
		}); e != nil {
			return e
		}
		if !snap.stable(d) || !snap.stable(current) {
			return errInspectionUncertain
		}
		// For archived files, clearing the namespace diagnostic is not a
		// successful digest check. Verification must re-establish integrity.
		// Never change an owned path, phase or immutable digest here.
		_, e = batch.ExecContext(ctx, `UPDATE episodes SET error_code=NULL,verification_status=CASE WHEN phase='archived' THEN 'unknown' ELSE verification_status END,checked_at=CASE WHEN phase='archived' THEN NULL ELSE checked_at END WHERE podcast_id=? AND phase IN ('archived','skipped') AND error_code='physical-name-alias' AND (NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id) OR (phase='archived' AND EXISTS(SELECT 1 FROM intents WHERE episode_id=episodes.episode_id AND kind='repair'))) AND EXISTS(SELECT 1 FROM path_claims n WHERE n.episode_id=episodes.episode_id AND n.reason='owned' AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=n.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key)))`, id)
		return e
	})
}

func (s *archiveScheduler) enqueueRSSHint(ctx context.Context, h verificationHint) {
	revision := s.rssHintPolicy(ctx)
	if revision == "" {
		return
	}
	h.key.policy = revision
	s.rssHints.enqueue(h, time.Now())
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Read only the eligibility and revision of the current configured receiver,
// never its endpoint or credential. Request contexts use the catalogue's
// non-queued read path: busy or uncertain state cannot admit work.
func (s *archiveScheduler) rssHintPolicy(ctx context.Context) string {
	if !s.rssHintsEnabled || s.verifyInterval <= 0 || s.app.Roots.catalogue.recoveryRequired() {
		return ""
	}
	var revision string
	err := s.app.Roots.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT n.revision FROM notification_settings n CROSS JOIN archive a WHERE n.singleton=1 AND a.singleton=1 AND a.state='active' AND n.enabled=1 AND n.review_required=0`).Scan(&revision)
	})
	if err != nil || !rssID(revision) {
		return ""
	}
	return revision
}

func (s *archiveScheduler) verifyRSSHint(ctx context.Context, h verificationHint) error {
	r := s.app.Roots
	if h.key.archive != r.id || h.key.policy == "" || h.key.policy != s.rssHintPolicy(ctx) {
		return nil
	}
	switch h.key.class {
	case verificationClassAudio:
		v, e := loadVerificationTarget(ctx, r.catalogue, h.key.podcast, h.key.object)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if v.hash != h.key.digest || v.size != h.key.size {
			return nil
		}
		if h.key.size > verificationHintByteCap {
			return nil
		}
		_, _, e = verifyCatalogueEpisodeCursor(ctx, r, h.key.podcast, h.key.object, h.key.size, false)
		return e
	case verificationClassCover:
		var hash string
		var size int64
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT sha256,size FROM artwork_evidence WHERE podcast_id=? AND claim_key=?`, h.key.podcast, h.key.object).Scan(&hash, &size)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if hash != h.key.digest || size != h.key.size {
			return nil
		}
		if h.key.size > verificationHintByteCap {
			return nil
		}
		_, _, e = verifyOwnedCover(ctx, r, h.key.podcast, h.key.size)
		return e
	case verificationClassCompanion:
		var hash string
		var size int64
		e := r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT a.sha256,coalesce(f.size,length(a.body)) FROM companion_assets a LEFT JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.podcast_id=? AND a.asset_id=? AND a.state='retained'`, h.key.podcast, h.key.object).Scan(&hash, &size)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if hash != h.key.digest || size != h.key.size {
			return nil
		}
		if h.key.size > verificationHintByteCap {
			return nil
		}
		_, _, e = verifyCompanion(ctx, r, h.key.podcast, h.key.object, h.key.size)
		return e
	default:
		return errSettings
	}
}
