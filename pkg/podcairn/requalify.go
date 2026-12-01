package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

// The historical combined media/name hold is never taken as proof of a media
// failure. Require an independently corroborated fresh snapshot and a fully
// accounted namespace before explicitly requeueing a never-published episode.
func requalifiable(code string) bool {
	switch code {
	case "media-or-name-unqualified", "unqualified-media", "unqualified-media-metadata", "unqualified-embedded-artwork", "unqualified-media-codec", "unqualified-media-disclosure", "media-inspection-limit", "unrecognized-audio-format", "unsupported-content-type", "unsupported-content-encoding", "unexpected-content-range", "name-occupied", "physical-name-alias", "stale-generation":
		return true
	}
	return false
}

type requalification struct {
	Status             string `json:"status"`
	Episode            string `json:"episode"`
	Reason             string `json:"reason,omitempty"`
	generation, source int64
}
type requalTarget struct {
	m                      matchedEpisode
	guid, folder, reserved string
	ordinal                uint32
	locatorUnknown         bool
	control                feedControl
	claims                 map[string]string
}

func loadRequalTarget(ctx context.Context, r *archiveRoots, podcast, id string) (requalTarget, error) {
	var t requalTarget
	e := r.catalogue.read(ctx, func(c *sql.Conn) error {
		var e error
		t.control, e = loadFeedControl(ctx, c, podcast)
		if e != nil {
			return e
		}
		p := t.control
		if p.paused || p.held != "" || (r.catalogue.version < 4 && (p.metadataUnknown || p.indexUnknown)) {
			return errAcquisitionHeld
		}
		f, e := decodeCatalogueFilters(p.filters)
		if e != nil || f.Retired {
			return errAcquisitionHeld
		}
		e = c.QueryRowContext(ctx, `SELECT e.episode_id,e.phase,e.identity_kind,e.first_title,coalesce(e.exact_locator,''),coalesce(e.current_locator,''),coalesce(e.first_published,''),coalesce(e.advisory_length,0),e.locator_source_generation,coalesce(e.error_code,''),coalesce(e.guid,''),p.folder_name,e.ordinal,coalesce(n.exact_name,''),e.locator_history_unknown FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=? AND e.episode_id=? AND e.phase='held' AND ((SELECT user_version FROM pragma_user_version)>=4 OR e.locator_history_unknown=0) AND e.final_sha256 IS NULL AND e.final_size IS NULL AND e.raw_sha256 IS NULL AND e.hash_origin IS NULL AND e.format IS NULL AND e.ordinal IS NOT NULL AND NOT EXISTS(SELECT 1 FROM repair_history h WHERE h.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND (o.episode_id=e.episode_id OR o.identity_guid=e.guid OR o.identity_locator=e.exact_locator OR o.identity_locator=e.current_locator) AND NOT (o.kind='unresolved' AND o.reason='retained-historic-locator' AND o.episode_id IS e.episode_id AND o.identity_guid IS e.guid AND e.identity_kind='guid')) AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id) AND EXISTS(SELECT 1 FROM folder_claims a WHERE a.podcast_id=e.podcast_id AND a.reason='owned' AND a.exact_name=p.folder_name AND NOT EXISTS(SELECT 1 FROM folder_aliases x WHERE x.claim_key=a.claim_key)) AND NOT EXISTS(SELECT 1 FROM path_aliases x WHERE x.podcast_id=e.podcast_id AND (x.claim_key=n.claim_key OR x.stem_key=n.stem_key)) AND ((SELECT user_version FROM pragma_user_version)>=4 OR NOT EXISTS(SELECT 1 FROM episodes x WHERE x.podcast_id=e.podcast_id AND x.locator_history_unknown!=0))`, podcast, id).Scan(&t.m.id, &t.m.phase, &t.m.kind, &t.m.firstTitle, &t.m.firstLocator, &t.m.currentLocator, &t.m.firstPublished, &t.m.length, &t.m.source, &t.m.errorCode, &t.guid, &t.folder, &t.ordinal, &t.reserved, &t.locatorUnknown)
		if e != nil {
			return e
		}
		if !requalifiable(t.m.errorCode) || !t.m.source.Valid || t.m.kind != "guid" && t.m.kind != "guidless" {
			return errAcquisitionHeld
		}
		if t.m.kind == "guidless" {
			var n int
			if e = c.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=? AND identity_kind='guidless' AND exact_locator=?`, podcast, t.m.firstLocator).Scan(&n); e != nil || n != 1 {
				return errAcquisitionHeld
			}
		}
		// Ordinary refresh conservatively records a new locator for a held
		// episode rather than adopting it. For explicit requalification only,
		// distinguish proven same-generation GUID rotations from unresolved
		// identity conflicts. Keep the private history; never delete a record.
		if r.catalogue.version < 4 && t.m.kind == "guid" {
			if e = corroborateRetainedRotations(ctx, c, podcast, t); e != nil {
				return e
			}
		}
		rows, e := c.QueryContext(ctx, `SELECT exact_name,reason FROM path_claims WHERE podcast_id=? UNION SELECT exact_name,'alias' FROM path_aliases WHERE podcast_id=? LIMIT ?`, podcast, podcast, maxDirectoryEntries+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		t.claims = map[string]string{}
		for rows.Next() {
			var name, reason string
			if e = rows.Scan(&name, &reason); e != nil {
				return e
			}
			if len(t.claims) >= maxDirectoryEntries {
				return errBudget
			}
			t.claims[name] = reason
		}
		return rows.Err()
	})
	if e != nil {
		return t, e
	}
	if e = checkFolderName(ctx, r.media, t.folder); e != nil {
		return t, e
	}
	dir, e := openChildDir(r.media, t.folder)
	if e != nil {
		return t, e
	}
	defer dir.Close()
	names, e := dir.Readdirnames(maxDirectoryEntries + 1)
	if e != nil && !errors.Is(e, io.EOF) || len(names) > maxDirectoryEntries {
		return t, errAcquisitionHeld
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return t, ctx.Err()
		}
		if t.claims[inventoryName(name)] == "" {
			return t, errAcquisitionHeld
		}
		// An unrelated accounted name is neither publication nor cleanup
		// authority. The exact reserved destination is checked below.
	}
	if t.reserved != "" {
		if e = checkFinalNames(ctx, dir, t.reserved, false); e != nil {
			return t, e
		}
	}
	return t, nil
}

// A historic locator record is not authority to fetch it. Check every such
// record against the immutable first identity; the caller must still accept a
// fresh, unambiguous source snapshot and recheck eligibility before requeueing.
func corroborateRetainedRotations(ctx context.Context, c *sql.Conn, podcast string, t requalTarget) error {
	rows, e := c.QueryContext(ctx, `SELECT source_generation,coalesce(identity_locator,''),private_data FROM observations WHERE podcast_id=? AND episode_id=? AND identity_guid=? AND kind='unresolved' AND reason='retained-historic-locator' LIMIT ?`, podcast, t.m.id, t.guid, maxFeedItems+1)
	if e != nil {
		return e
	}
	defer rows.Close()
	firstDate, _ := time.Parse(time.RFC3339Nano, t.m.firstPublished)
	var n, total int
	for rows.Next() {
		var source int64
		var locator string
		var raw []byte
		if e = rows.Scan(&source, &locator, &raw); e != nil {
			return e
		}
		n++
		total += len(raw)
		if n > maxFeedItems || len(raw) > maxPrivateObservation || total > 4*maxFeedSize {
			return errBudget
		}
		var item RSSItem
		if source != t.control.source || t.guid == "" || firstDate.IsZero() || t.m.firstTitle == "" || json.Unmarshal(raw, &item) != nil || item.GUID != t.guid || item.Enclosure.URL != locator || !validNewLocator(locator) {
			return errAcquisitionHeld
		}
		ep, e := observe(item)
		if e != nil || ep.Title != t.m.firstTitle || !ep.PubDate.Equal(firstDate) || ep.EnclosureLength > maxEpisodeBytes || !corroborateCatalogue(t.m, ep, source) {
			return errAcquisitionHeld
		}
	}
	return rows.Err()
}

func planRequalification(ctx context.Context, r *archiveRoots, podcast, episode string) (requalification, error) {
	report := requalification{Episode: episode, Status: "held"}
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return report, errWriterBusy
	}
	defer unlock()
	t, e := loadRequalTarget(ctx, r, podcast, episode)
	if e != nil {
		return report, e
	}
	report.Reason = t.m.errorCode
	report.generation, report.source = t.control.generation, t.control.source
	report.Status = "fresh-source-check-required"
	return report, nil
}
func requalifyEpisode(ctx context.Context, r *archiveRoots, client HTTPClient, job legacyJob) error {
	unlock, ok := tryLockPodcast(job.slug)
	if !ok {
		return errWriterBusy
	}
	t, e := loadRequalTarget(ctx, r, job.slug, job.episode)
	unlock()
	if e != nil {
		return e
	}
	p := t.control
	if uint64(p.generation) != job.generation || uint64(p.source) != job.sourceGeneration {
		return errAcquisitionHeld
	}
	if e = nativeRetryGate(ctx, r.catalogue, job.slug, "feed", time.Now()); e != nil {
		return e
	}
	feed, effective, validators, e := fetchScopedCatalogueSnapshot(client, p.locator, FeedValidators{})
	e = nativeUpstreamOutcome(ctx, r.catalogue, job.slug, "feed", e, time.Now())
	if e != nil {
		return e
	}
	if feed == nil {
		return errAcquisitionHeld
	}
	// Only an unconditional newly accepted representation can authorize retry.
	unlock, ok = tryLockPodcast(job.slug)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	scope := feedScope{requested: p.locator, effective: effective, source: p.source, generation: p.generation, validators: validators}
	if e = mergeCatalogueFeed(ctx, r.catalogue, job.slug, scope, feed); e != nil {
		if errors.Is(e, errIdentityCapacity) {
			return requalifyCapacityLimited(ctx, r, job, scope, feed)
		}
		return e
	}
	return requalifyAccepted(ctx, r, job, scope, feed)
}

// A rejected capacity-limited response may qualify only an already accepted,
// exact unchanged locator. Require the same physical preflight as ordinary
// requalification and independently corroborate the current response. Do not
// admit a rotated locator, new metadata or a new accepted generation.
// The caller holds the podcast lock after a fresh 200 and capacity rejection.
func requalifyCapacityLimited(ctx context.Context, r *archiveRoots, job legacyJob, scope feedScope, feed *RSSFeed) error {
	if r.catalogue.version < 4 {
		return errAcquisitionHeld
	}
	t, e := loadRequalTarget(ctx, r, job.slug, job.episode)
	if e != nil {
		return e
	}
	if !t.control.current(scope) || !t.control.accepted(scope) || !t.m.source.Valid || t.m.source.Int64 != scope.source {
		return errAcquisitionHeld
	}
	groups, _, _, e := validatedFeedObservations(feed)
	if e != nil {
		return e
	}
	var ep EpisodeEntry
	seen := false
	for _, variants := range groups {
		v := variants[0].ep
		if t.m.kind == "guid" && v.GUID != t.guid || t.m.kind == "guidless" && (v.GUID != "" || v.EnclosureURL != t.m.firstLocator) {
			continue
		}
		if seen || len(variants) != 1 || v.EnclosureURL != t.m.currentLocator || !independentlyCorroborated(t.m, v, scope.source) || v.EnclosureLength > maxEpisodeBytes {
			return errAcquisitionHeld
		}
		ep, seen = v, true
	}
	if !seen {
		return errAcquisitionHeld
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		cur, e := loadFeedControl(ctx, tx, job.slug)
		if e != nil {
			return e
		}
		if !cur.current(scope) || !cur.accepted(scope) || cur.hash != t.control.hash {
			return errAcquisitionHeld
		}
		limited, e := capacityLimited(ctx, tx, job.slug)
		if e != nil {
			return e
		}
		if !limited {
			return errAcquisitionHeld
		}
		found, e := lookupFeedIdentity(ctx, tx, job.slug, ep)
		if e != nil {
			return e
		}
		if len(found) != 1 || found[0].id != t.m.id || found[0].currentLocator != ep.EnclosureURL || !found[0].source.Valid || found[0].source.Int64 != cur.source || !independentlyCorroborated(found[0], ep, cur.source) {
			return errAcquisitionHeld
		}
		f, e := decodeCatalogueFilters(cur.filters)
		if e != nil || f.Retired {
			return errAcquisitionHeld
		}
		var title, description, published string
		if e = tx.QueryRowContext(ctx, `SELECT title,description,coalesce(published,'') FROM episodes WHERE episode_id=?`, t.m.id).Scan(&title, &description, &published); e != nil {
			return e
		}
		date, _ := time.Parse(time.RFC3339Nano, published)
		if MatchesSkipPattern(CompileSkipPatterns(f.SkipPatterns), title, description) || f.DownloadAfter != nil && !date.IsZero() && date.Before(*f.DownloadAfter) {
			return errAcquisitionHeld
		}
		meta := PodcastMeta{FeedURL: cur.locator, Title: cur.title, Author: cur.author, ImageURL: cur.image}
		if e = classifyCatalogue(ctx, tx, job.slug, &meta); e != nil || (!meta.metadataClassified && !meta.MetadataContextRestricted) || (meta.MetadataHistoryUnknown && !meta.MetadataContextRestricted) {
			return errAcquisitionHeld
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='pending',error_code=NULL,availability='present' WHERE podcast_id=? AND episode_id=? AND phase='held' AND error_code=? AND current_locator=? AND locator_source_generation=? AND final_sha256 IS NULL AND raw_sha256 IS NULL AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=?)`, job.slug, t.m.id, t.m.errorCode, ep.EnclosureURL, cur.source, t.m.id)); e != nil {
			return e
		}
		if e = recordLocatorRevalidation(ctx, tx, t.m, ep, cur.source, cur.generation); e != nil {
			return e
		}
		return recordCapacityProof(ctx, tx, job.slug, t.m.id, ep.EnclosureURL, cur)
	})
}

// The caller holds the podcast lock and has accepted a fresh 200 response.
func requalifyAccepted(ctx context.Context, r *archiveRoots, job legacyJob, scope feedScope, feed *RSSFeed) error {
	_, _, hash, e := validatedFeedObservations(feed)
	if e != nil {
		return e
	}
	t, e := loadRequalTarget(ctx, r, job.slug, job.episode)
	if e != nil || t.control.hash != hash || t.control.generation < scope.generation || t.control.generation > scope.generation+1 {
		return errAcquisitionHeld
	}
	scope.generation = t.control.generation
	if !t.control.current(scope) || !t.control.accepted(scope) {
		return errAcquisitionHeld
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		cur, e := loadFeedControl(ctx, tx, job.slug)
		if e != nil || !cur.current(scope) || !cur.accepted(scope) || cur.hash != t.control.hash {
			return errAcquisitionHeld
		}
		rows, e := tx.QueryContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? ORDER BY item_ordinal LIMIT ?`, job.slug, maxFeedItems+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		var chosen RSSItem
		var ep EpisodeEntry
		var n, total int
		seen := false
		for rows.Next() {
			var raw []byte
			if e = rows.Scan(&raw); e != nil {
				return e
			}
			n++
			total += len(raw)
			if n > maxFeedItems || len(raw) > maxAcceptedItem(r.catalogue.version) || total > 4*maxFeedSize {
				return errBudget
			}
			var item RSSItem
			if json.Unmarshal(raw, &item) != nil {
				return errCatalogue
			}
			m := t.m
			if m.kind == "guid" && item.GUID != t.guid || m.kind == "guidless" && (item.GUID != "" || item.Enclosure.URL != m.firstLocator) {
				continue
			}
			v, e := observe(item)
			if e != nil || !validNewLocator(v.EnclosureURL) || v.EnclosureLength > maxEpisodeBytes || !corroborateCatalogue(m, v, cur.source) || t.locatorUnknown && !independentlyCorroborated(m, v, cur.source) || seen && chosen != item {
				return errAcquisitionHeld
			}
			chosen, ep, seen = item, v, true
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if e = rows.Close(); e != nil {
			return e
		}
		if !seen {
			return errAcquisitionHeld
		}
		var count int
		if e = tx.QueryRowContext(ctx, `SELECT observed_item_count FROM podcasts WHERE podcast_id=?`, job.slug).Scan(&count); e != nil || count != n {
			return errAcquisitionHeld
		}
		f, e := decodeCatalogueFilters(cur.filters)
		if e != nil || f.Retired || MatchesSkipPattern(CompileSkipPatterns(f.SkipPatterns), ep.Title, ep.Description) || f.DownloadAfter != nil && !ep.PubDate.IsZero() && ep.PubDate.Before(*f.DownloadAfter) {
			return errAcquisitionHeld
		}
		meta := PodcastMeta{FeedURL: cur.locator, Title: cur.title, Author: cur.author, ImageURL: cur.image}
		if e = classifyCatalogue(ctx, tx, job.slug, &meta); e != nil || (!meta.metadataClassified && !meta.MetadataContextRestricted) || (meta.MetadataHistoryUnknown && !meta.MetadataContextRestricted) {
			return errAcquisitionHeld
		}
		if t.locatorUnknown {
			if e = recordLocatorRevalidation(ctx, tx, t.m, ep, cur.source, cur.generation); e != nil {
				return e
			}
		}
		// Fresh identity only; never replace an archived file or change its ordinal.
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='pending',error_code=NULL,current_locator=?,locator_source_generation=?,availability='present' WHERE podcast_id=? AND episode_id=? AND phase='held' AND error_code=? AND final_sha256 IS NULL AND raw_sha256 IS NULL AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=?)`, ep.EnclosureURL, cur.source, job.slug, job.episode, t.m.errorCode, job.episode))
	})
}

type requalView struct {
	CSRF, Action, Episode, Reason, Podcast, PodcastTitle, EpisodeTitle, Published, Confirmation string
	Ordinal                                                                                     uint32
	Generation, Source                                                                          uint64
}

func requalReason(code string) string {
	switch code {
	case "media-or-name-unqualified":
		return "The earlier download or destination name could not be safely confirmed."
	case "unrecognized-audio-format":
		return "The earlier audio representation was not recognized; its validity could not be established."
	case "unqualified-media-metadata":
		return "A publisher metadata field was not qualified."
	case "unqualified-embedded-artwork":
		return "Embedded artwork could not be qualified."
	case "unqualified-media-codec":
		return "The codec configuration could not be qualified."
	case "unqualified-media-disclosure":
		return "Metadata disclosure could not be qualified."
	case "media-inspection-limit":
		return "The earlier response exceeded bounded media inspection limits."
	case "unqualified-media":
		return "The earlier response failed bounded audio structure or metadata qualification."
	case "unsupported-content-type", "unsupported-content-encoding", "unexpected-content-range":
		return "The earlier download returned an unsupported or incomplete media response."
	case "name-occupied", "physical-name-alias":
		return "The destination name previously conflicted with another file."
	case "stale-generation":
		return "The subscription changed before the download could finish."
	default:
		return "The earlier acquisition could not be safely completed."
	}
}

func (app *App) handleRequalify(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil || app.Roots.catalogue.version < 4 {
		http.NotFound(w, r)
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	episode := r.PathValue("episode")
	if !rssID(episode) {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		if len(r.PostForm["confirm"]) != 1 || r.PostForm.Get("confirm") != "requalify" || len(r.PostForm["generation"]) != 1 || len(r.PostForm["source"]) != 1 || len(r.PostForm["confirmation"]) != 1 {
			http.Error(w, "confirmation required", 400)
			return
		}
		if !validConfirmation(r, r.PostForm.Get("confirmation"), "requalify", id, episode, r.PostForm.Get("generation"), r.PostForm.Get("source")) {
			http.Error(w, "selection changed or confirmation expired", 409)
			return
		}
	}
	report, e := planRequalification(r.Context(), app.Roots, id, episode)
	if e != nil {
		http.Error(w, "episode cannot be safely requalified", 409)
		return
	}
	v := requalView{CSRF: csrfToken(r), Podcast: "/podcasts/" + publicID(id), Episode: episode, Reason: requalReason(report.Reason), Generation: uint64(report.generation), Source: uint64(report.source)}
	v.Action = v.Podcast + "/requalify/" + episode
	generation, source := strconv.FormatUint(v.Generation, 10), strconv.FormatUint(v.Source, 10)
	if r.Method == http.MethodPost {
		if r.PostForm.Get("generation") != generation || r.PostForm.Get("source") != source {
			http.Error(w, "archive settings changed", 409)
			return
		}
		app.enqueue(w, r, []legacyJob{{kind: "requalify", slug: id, episode: episode, generation: v.Generation, sourceGeneration: v.Source}})
		return
	}
	e = app.Roots.catalogue.read(r.Context(), func(q *sql.Conn) error {
		ctx := r.Context()
		m, e := catalogueMeta(ctx, q, id)
		if e != nil {
			return e
		}
		if m.Generation != v.Generation || m.SourceGeneration != v.Source {
			return errAcquisitionHeld
		}
		if e = classifyCatalogue(ctx, q, id, &m); e != nil {
			return e
		}
		var ep EpisodeEntry
		var published string
		if e = q.QueryRowContext(ctx, `SELECT title,coalesce(published,''),ordinal FROM episodes WHERE podcast_id=? AND episode_id=? AND phase='held' AND error_code=?`, id, episode, report.Reason).Scan(&ep.Title, &published, &v.Ordinal); e != nil {
			return e
		}
		v.PodcastTitle = podcastLabel(&m)
		if v.PodcastTitle == "" {
			v.PodcastTitle = "Podcast"
		}
		v.EpisodeTitle = episodeLabel(&m, &ep)
		if v.EpisodeTitle == "" {
			v.EpisodeTitle = "Episode"
		}
		if date, e := time.Parse(time.RFC3339Nano, published); e == nil {
			v.Published = date.UTC().Format("2 Jan 2006")
		}
		return nil
	})
	if e != nil {
		http.Error(w, "episode selection changed; return to podcast", 409)
		return
	}
	v.Confirmation = issueConfirmation(r, "requalify", id, episode, generation, source)
	if v.Confirmation == "" {
		http.Error(w, "confirmation unavailable", 503)
		return
	}
	app.render(w, r, "requalify.html", v)
}

// Schedule one held-media recheck at a time, independently of feed validators.
// A durable ordinal cursor provides fairness across restarts without a row per error.
func scheduledRequalification(ctx context.Context, c *catalogue, id string, now time.Time) (string, error) {
	if c.version < 4 {
		return "", nil
	}
	var episode string
	var ordinal uint32
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.episode_id,e.ordinal FROM episodes e LEFT JOIN requalification_retry r ON r.podcast_id=e.podcast_id WHERE e.podcast_id=? AND e.phase='held' AND e.final_sha256 IS NULL AND e.raw_sha256 IS NULL AND e.ordinal IS NOT NULL AND e.error_code IN ('media-or-name-unqualified','unqualified-media','unqualified-media-metadata','unqualified-embedded-artwork','unqualified-media-codec','unqualified-media-disclosure','media-inspection-limit','unrecognized-audio-format','unsupported-content-type','unsupported-content-encoding','unexpected-content-range','name-occupied','physical-name-alias','stale-generation') AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND coalesce(r.retry_at,0)<=? ORDER BY e.ordinal<=coalesce(r.last_ordinal,0),e.ordinal LIMIT 1`, id, now.Unix()).Scan(&episode, &ordinal)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	e = c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO requalification_retry VALUES(?,?,?) ON CONFLICT(podcast_id) DO UPDATE SET retry_at=excluded.retry_at,last_ordinal=excluded.last_ordinal`, id, now.Add(15*time.Minute).Unix(), ordinal)
		return e
	})
	return episode, e
}
