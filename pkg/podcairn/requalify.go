package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

const requalifiableSQL = `'media-or-name-unqualified','unqualified-media','unqualified-media-metadata','unqualified-embedded-artwork','unqualified-media-codec','unqualified-media-disclosure','media-inspection-limit','unrecognized-audio-format','unsupported-content-type','unsupported-content-encoding','unexpected-content-range','name-occupied','physical-name-alias','stale-generation'`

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
		switch {
		case p.filters.Retired:
			return errRequalifyRetired
		case p.paused:
			return errRequalifyPaused
		case p.held != "":
			return errRequalifyPodcast
		}
		e = c.QueryRowContext(ctx, `SELECT e.episode_id,e.phase,e.identity_kind,e.first_title,coalesce(e.exact_locator,''),coalesce(e.current_locator,''),e.first_published,e.first_published_subms,coalesce(e.advisory_length,0),e.locator_source_generation,coalesce(e.error_code,''),coalesce(e.guid,''),p.folder_name,e.ordinal,coalesce(n.exact_name,''),e.locator_history_unknown FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=? AND e.episode_id=? AND e.phase='held' AND `+publisherWorkEligibilitySQL("e")+` AND e.final_sha256 IS NULL AND e.final_size IS NULL AND e.hash_origin IS NULL AND e.format IS NULL AND e.ordinal IS NOT NULL AND NOT EXISTS(SELECT 1 FROM repair_history h WHERE h.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND (o.episode_id=e.episode_id OR o.identity_guid=e.guid OR o.identity_locator=e.exact_locator OR o.identity_locator=e.current_locator) AND NOT (o.kind='unresolved' AND o.reason='retained-historic-locator' AND o.episode_id IS e.episode_id AND o.identity_guid IS e.guid AND e.identity_kind='guid')) AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id) AND EXISTS(SELECT 1 FROM folder_claims a WHERE a.podcast_id=e.podcast_id AND a.reason='owned' AND a.exact_name=p.folder_name AND NOT EXISTS(SELECT 1 FROM folder_aliases x WHERE x.claim_key=a.claim_key)) AND NOT EXISTS(SELECT 1 FROM path_aliases x WHERE x.podcast_id=e.podcast_id AND (x.claim_key=n.claim_key OR x.stem_key=n.stem_key))`, podcast, id).Scan(&t.m.id, &t.m.phase, &t.m.kind, &t.m.firstTitle, &t.m.firstLocator, &t.m.currentLocator, &t.m.firstPublished.ms, &t.m.firstPublished.subms, &t.m.length, &t.m.source, &t.m.errorCode, &t.guid, &t.folder, &t.ordinal, &t.reserved, &t.locatorUnknown)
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

		return nil
	})
	if e != nil {
		return t, e
	}
	if e = checkFolderName(ctx, r.media, t.folder); e != nil {
		return t, e
	}
	dir, e := r.openMediaDirectory(t.folder)
	if e != nil {
		return t, e
	}
	defer dir.Close()
	snap, e := snapshotDirectory(ctx, dir)
	if e != nil {
		return t, e
	}
	defer snap.close()
	e = r.catalogue.read(ctx, func(c *sql.Conn) error {
		return snap.each(ctx, func(v directoryRecord) error {
			var found bool
			name := inventoryName(v.Name())
			e := c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM path_claims WHERE podcast_id=? AND claim_key=? AND exact_name=?) OR EXISTS(SELECT 1 FROM path_aliases WHERE podcast_id=? AND exact_name=?)`, podcast, foldName(name), name, podcast, name).Scan(&found)
			if e != nil {
				return e
			}
			if !found {
				return errRequalifyUnknownFile
			}
			return nil
		})
	})
	if e != nil {
		return t, e
	}
	if !snap.stable(dir) {
		return t, errInspectionUncertain
	}

	if t.reserved != "" {
		if e = checkFinalNames(ctx, dir, t.reserved, false); e != nil {
			return t, e
		}
	}
	return t, nil
}

func planRequalification(ctx context.Context, r *archiveRoots, podcast, episode string) (requalification, error) {
	report := requalification{Episode: episode, Status: "held"}
	unlock, ok := claimPodcast(ctx, podcast)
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
func requalifyEpisode(ctx context.Context, r *archiveRoots, client HTTPClient, job schedulerJob) error {
	unlock, ok := claimPodcast(ctx, job.podcastID)
	if !ok {
		return errWriterBusy
	}
	t, e := loadRequalTarget(ctx, r, job.podcastID, job.episode)
	unlock()
	if e != nil {
		return e
	}
	p := t.control
	if uint64(p.generation) != job.generation || uint64(p.source) != job.sourceGeneration {
		return errAcquisitionHeld
	}
	if e = nativeRetryGate(ctx, r.catalogue, job.podcastID, "feed", time.Now()); e != nil {
		return e
	}
	feed, effective, validators, e := fetchCatalogueSnapshotForPodcast(ctx, r.catalogue, job.podcastID, client, p.locator, FeedValidators{})
	defer feed.releaseCapacity()
	if notificationActualFailure(e) && ctx.Err() == nil {
		e = errors.Join(e, recordSubscriptionFailure(ctx, r.catalogue, job.podcastID, "feed", p.source, p.generation, e, time.Now()))
	}
	e = nativeUpstreamOutcome(ctx, r.catalogue, job.podcastID, "feed", e, time.Now())
	if e != nil {
		return e
	}
	if feed == nil {
		return errAcquisitionHeld
	}
	// Only an unconditional newly accepted representation can authorize retry.
	unlock, ok = claimPodcast(ctx, job.podcastID)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	scope := feedScope{requested: p.locator, effective: effective, source: p.source, generation: p.generation, validators: validators}
	if e = mergeCatalogueFeed(ctx, r.catalogue, job.podcastID, scope, feed); e != nil {
		if errors.Is(e, errIdentityCapacity) {
			return requalifyCapacityLimited(ctx, r, job, scope, feed)
		}
		return e
	}
	accepted, e := loadAcceptedFeed(ctx, r.catalogue, job.podcastID, feed)
	if e != nil {
		return e
	}
	return requalifyAccepted(ctx, r, job, scope, accepted)
}

// A rejected capacity-limited response may qualify only an already accepted,
// exact unchanged locator. Require the same physical preflight as ordinary
// requalification and independently corroborate the current response. Do not
// admit a rotated locator, new metadata or a new accepted generation.
// The caller holds the podcast lock after a fresh 200 and capacity rejection.
func requalifyCapacityLimited(ctx context.Context, r *archiveRoots, job schedulerJob, scope feedScope, feed *RSSFeed) error {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()

	t, e := loadRequalTarget(ctx, r, job.podcastID, job.episode)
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
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		links, e := hasPublisherLinks(ctx, q, job.podcastID, t.m.id)
		if e != nil {
			return e
		}
		for _, variants := range groups {
			v := variants[0].ep
			matched, ok, e := publisherTarget(ctx, q, job.podcastID, t.m, t.guid, variants[0].item, links)
			if e != nil {
				return e
			}
			if !ok {
				continue
			}
			if seen || len(variants) != 1 || v.EnclosureURL != t.m.currentLocator || !independentlyCorroborated(matched, v, scope.source) {
				return errAcquisitionHeld
			}
			ep, seen = v, true
		}
		return nil
	})
	if e != nil {
		return e
	}
	if !seen {
		return errAcquisitionHeld
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		cur, e := loadFeedControl(ctx, tx, job.podcastID)
		if e != nil {
			return e
		}
		if !cur.current(scope) || !cur.accepted(scope) || cur.hash != t.control.hash {
			return errAcquisitionHeld
		}
		limited, e := capacityLimited(ctx, tx, job.podcastID)
		if e != nil {
			return e
		}
		if !limited {
			return errAcquisitionHeld
		}
		found, e := lookupFeedIdentity(ctx, tx, job.podcastID, ep)
		if e != nil {
			return e
		}
		if len(found) != 1 || found[0].id != t.m.id || found[0].currentLocator != ep.EnclosureURL || !found[0].source.Valid || found[0].source.Int64 != cur.source || !independentlyCorroborated(found[0], ep, cur.source) {
			return errAcquisitionHeld
		}
		f := cur.filters
		if f.Retired {
			return errAcquisitionHeld
		}
		var title, description string
		var published publicationDate
		if e = tx.QueryRowContext(ctx, `SELECT title,description,published,published_subms FROM episodes WHERE episode_id=?`, t.m.id).Scan(&title, &description, &published.ms, &published.subms); e != nil {
			return e
		}
		date := published.Time()
		if excludedByAcquisitionFilters(CompileSkipPatterns(f.SkipPatterns), f.DownloadAfter, title, description, date) {
			return errAcquisitionHeld
		}
		meta := PodcastMeta{FeedURL: cur.locator, Title: cur.title, Author: cur.author, ImageURL: cur.image}
		if e = classifyCatalogue(ctx, tx, job.podcastID, &meta); e != nil || (!meta.metadataClassified && !meta.MetadataContextRestricted) || (meta.MetadataHistoryUnknown && !meta.MetadataContextRestricted) {
			return errAcquisitionHeld
		}
		if e = exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='pending',error_code=NULL,availability='present' WHERE podcast_id=? AND episode_id=? AND phase='held' AND error_code=? AND current_locator=? AND locator_source_generation=? AND final_sha256 IS NULL AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=?)`, job.podcastID, t.m.id, t.m.errorCode, ep.EnclosureURL, cur.source, t.m.id)); e != nil {
			return e
		}
		if e = recordLocatorRevalidation(ctx, tx, t.m, ep, cur.source, cur.generation); e != nil {
			return e
		}
		return recordCapacityProof(ctx, tx, job.podcastID, t.m.id, ep.EnclosureURL, cur)
	})
}

// The caller holds the podcast lock and has accepted a fresh 200 response.
// acceptedFeed is an accepted snapshot in memory. Its digest and the generation
// tell inside of a transaction whether it still is the accepted one.
type acceptedFeed struct {
	hash  string
	items []RSSItem
}

func loadAcceptedFeed(ctx context.Context, c *catalogue, podcast string, feed *RSSFeed) (v acceptedFeed, e error) {
	if _, _, v.hash, e = validatedFeedObservations(feed); e != nil {
		return v, e
	}
	total := 0
	for more := true; more; {
		if e = c.read(ctx, func(q *sql.Conn) error {
			rows, e := q.QueryContext(ctx, `SELECT a.raw_item FROM accepted_items a JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE a.podcast_id=? AND p.snapshot_sha256=? AND a.item_ordinal>=? ORDER BY a.item_ordinal LIMIT 500`, podcast, v.hash, len(v.items))
			if e != nil {
				return e
			}
			defer rows.Close()
			more = false
			for rows.Next() {
				var raw sql.RawBytes
				if e = rows.Scan(&raw); e != nil {
					return e
				}
				total += len(raw)
				if len(v.items) >= maxSupportedFeedItems || len(raw) > maxAcceptedItem || total > maxAcceptedFeedBytes {
					return errBudget
				}
				var item RSSItem
				if json.Unmarshal(raw, &item) != nil {
					return errCatalogue
				}
				v.items = append(v.items, item)
				more = true
			}
			return rows.Err()
		}); e != nil {
			return v, e
		}
	}
	return v, nil
}

func requalifyAccepted(ctx context.Context, r *archiveRoots, job schedulerJob, scope feedScope, accepted acceptedFeed) error {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	t, e := loadRequalTarget(ctx, r, job.podcastID, job.episode)
	if e != nil || t.control.hash != accepted.hash || t.control.generation < scope.generation || t.control.generation > scope.generation+1 {
		return unlessBusy(e, errAcquisitionHeld)
	}
	scope.generation = t.control.generation
	if !t.control.current(scope) || !t.control.accepted(scope) {
		return errAcquisitionHeld
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		cur, e := loadFeedControl(ctx, tx, job.podcastID)
		if e != nil || !cur.current(scope) || !cur.accepted(scope) || cur.hash != t.control.hash {
			return errAcquisitionHeld
		}
		links, e := hasPublisherLinks(ctx, tx, job.podcastID, t.m.id)
		if e != nil {
			return e
		}
		var selected matchedEpisode
		var selectedKey string
		var variants []catalogueObservation
		for n, item := range accepted.items {
			matched, ok, e := publisherTarget(ctx, tx, job.podcastID, t.m, t.guid, item, links)
			if e != nil {
				return e
			}
			if !ok {
				continue
			}
			key := item.GUID
			if key == "" {
				key = "\x00" + item.Enclosure.URL
			}
			if len(variants) > 0 && key != selectedKey {
				return errAcquisitionHeld
			}
			selected, selectedKey = matched, key
			v, e := observe(item)
			if e != nil {
				return errAcquisitionHeld
			}
			variants, e = appendCatalogueObservation(variants, item, v, n)
			if e != nil {
				return errAcquisitionHeld
			}
		}
		variants, e = reconcileAdvisoryItems(variants)
		if e != nil || len(variants) != 1 {
			return errAcquisitionHeld
		}
		ep := variants[0].ep
		if !validNewLocator(ep.EnclosureURL) || !corroborateCatalogue(selected, ep, cur.source) || t.locatorUnknown && !independentlyCorroborated(selected, ep, cur.source) {
			return errAcquisitionHeld
		}
		var count int
		if e = tx.QueryRowContext(ctx, `SELECT observed_item_count FROM podcasts WHERE podcast_id=?`, job.podcastID).Scan(&count); e != nil || count != len(accepted.items) {
			return errAcquisitionHeld
		}
		f := cur.filters
		if f.Retired || excludedByAcquisitionFilters(CompileSkipPatterns(f.SkipPatterns), f.DownloadAfter, ep.Title, ep.Description, ep.PubDate) {
			return errAcquisitionHeld
		}
		meta := PodcastMeta{FeedURL: cur.locator, Title: cur.title, Author: cur.author, ImageURL: cur.image}
		if e = classifyCatalogue(ctx, tx, job.podcastID, &meta); e != nil || (!meta.metadataClassified && !meta.MetadataContextRestricted) || (meta.MetadataHistoryUnknown && !meta.MetadataContextRestricted) {
			return errAcquisitionHeld
		}
		if t.locatorUnknown {
			if e = recordLocatorRevalidation(ctx, tx, t.m, ep, cur.source, cur.generation); e != nil {
				return e
			}
		}
		// Fresh identity only; never replace an archived file or change its ordinal.
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET phase='pending',error_code=NULL,current_locator=?,locator_source_generation=?,availability='present' WHERE podcast_id=? AND episode_id=? AND phase='held' AND error_code=? AND final_sha256 IS NULL AND NOT EXISTS(SELECT 1 FROM intents WHERE episode_id=?)`, ep.EnclosureURL, cur.source, job.podcastID, job.episode, t.m.errorCode, job.episode))
	})
}

// Causes of a refused retry that the owner can act on.
var (
	errRequalifyRetired     = fmt.Errorf("subscription ended: %w", errAcquisitionHeld)
	errRequalifyPaused      = fmt.Errorf("podcast paused: %w", errAcquisitionHeld)
	errRequalifyPodcast     = fmt.Errorf("podcast held: %w", errAcquisitionHeld)
	errRequalifyUnknownFile = fmt.Errorf("unknown file in the podcast folder: %w", errAcquisitionHeld)
)

// requalifyRefusal explains why a retry cannot start, and why the episode is
// held back, which stays readable while the podcast is in use.
func (app *App) requalifyRefusal(ctx context.Context, podcast, episode string, cause error) string {
	var code string
	_ = app.Roots.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT coalesce(error_code,'') FROM episodes WHERE podcast_id=? AND episode_id=? AND phase='held'`, podcast, episode).Scan(&code)
	})
	var text string
	switch {
	case errors.Is(cause, errWriterBusy), errors.Is(cause, errInspectionUncertain):
		text = "PodCairn is working on this podcast right now, for example downloading another episode. Try again when that has finished. Held episodes are also tried again automatically."
	case errors.Is(cause, errRequalifyRetired):
		text = "This podcast is no longer subscribed, so its episodes can’t be downloaded again."
	case errors.Is(cause, errRequalifyPaused):
		text = "This podcast is paused. Resume it first, then try again."
	case errors.Is(cause, errRequalifyPodcast):
		text = "The whole podcast is held back and needs your attention first. The Problems page shows why."
	case errors.Is(cause, errRequalifyUnknownFile):
		text = "The podcast’s folder contains a file that PodCairn doesn’t know. Move that file elsewhere, then try again."
	case code == "":
		text = "This episode is no longer held back."
	case !requalifiable(code):
		text = "This episode can’t be downloaded again as it is, because PodCairn is not sure which episode in the feed it belongs to. The Problems page shows the details."
	default:
		text = "PodCairn can’t try this episode again at the moment, because its records or files don’t fit together. The Problems page shows the details."
	}
	if requalifiable(code) {
		text += " Why the episode is held back: " + requalReason(code)
	}
	return text
}

type requalView struct {
	CSRF, Action, Episode, Reason, Podcast, PodcastTitle, EpisodeTitle, Published, Confirmation string
	Ordinal                                                                                     uint32
	Generation, Source                                                                          uint64
}

func requalReason(code string) string {
	switch code {
	case "media-or-name-unqualified":
		return "PodCairn could not confirm that the earlier download or its file name is safe."
	case "unrecognized-audio-format":
		return "PodCairn did not recognise the audio format of the earlier download, so it could not check it."
	case "unqualified-media-metadata":
		return "A detail stored in the publisher’s file could not be accepted."
	case "unqualified-embedded-artwork":
		return "The picture inside the file could not be accepted."
	case "unqualified-media-codec":
		return "PodCairn could not confirm how the audio in the file is encoded."
	case "unqualified-media-disclosure":
		return "PodCairn could not confirm that the file’s details contain nothing private."
	case "media-inspection-limit":
		return "The earlier download was too large or too complex to check within the limits."
	case "unqualified-media":
		return "PodCairn could not confirm that this is a complete, playable audio file. The structure, the details or the test decoding may be the reason."
	case "unsupported-content-type", "unsupported-content-encoding", "unexpected-content-range":
		return "The publisher’s server sent something that is not complete audio."
	case "name-occupied", "physical-name-alias":
		return "Another file already had the name this episode needs."
	case "stale-generation":
		return "The subscription changed before the download finished."
	default:
		return "The earlier download could not be completed safely."
	}
}

func (app *App) handleRequalify(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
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
			http.Error(w, "Tick the confirmation, then try again.", 400)
			return
		}
		if !validConfirmation(r, r.PostForm.Get("confirmation"), "requalify", id, episode, r.PostForm.Get("generation"), r.PostForm.Get("source")) {
			http.Error(w, "The episode changed in the meantime, or the page was open too long. Start again.", 409)
			return
		}
	}
	report, e := planRequalification(r.Context(), app.Roots, id, episode)
	if e != nil {
		app.managementRefusal(w, r, app.requalifyRefusal(r.Context(), id, episode, e), 409, "/podcasts/"+publicID(id)+"/episode/"+episode)
		return
	}
	v := requalView{CSRF: csrfToken(r), Podcast: "/podcasts/" + publicID(id), Episode: episode, Reason: requalReason(report.Reason), Generation: uint64(report.generation), Source: uint64(report.source)}
	v.Action = v.Podcast + "/requalify/" + episode
	generation, source := strconv.FormatUint(v.Generation, 10), strconv.FormatUint(v.Source, 10)
	if r.Method == http.MethodPost {
		if r.PostForm.Get("generation") != generation || r.PostForm.Get("source") != source {
			http.Error(w, "The settings changed in the meantime. Reload the page, then try again.", 409)
			return
		}
		app.enqueue(w, r, []schedulerJob{{kind: "requalify", podcastID: id, episode: episode, generation: v.Generation, sourceGeneration: v.Source}})
		return
	}
	e = app.Roots.catalogue.read(r.Context(), func(q *sql.Conn) error {
		ctx, closeMetadata := withMetadataScope(r.Context())
		defer closeMetadata()
		m, e := catalogueMeta(ctx, q, id)
		if e != nil {
			return e
		}
		if m.Generation != v.Generation || m.SourceGeneration != v.Source {
			return errAcquisitionHeld
		}
		if e = app.Roots.catalogue.classify(ctx, q, id, &m); e != nil {
			return e
		}
		var ep EpisodeEntry
		var published publicationDate
		if e = q.QueryRowContext(ctx, `SELECT title,published,published_subms,ordinal FROM episodes WHERE podcast_id=? AND episode_id=? AND phase='held' AND error_code=?`, id, episode, report.Reason).Scan(&ep.Title, &published.ms, &published.subms, &v.Ordinal); e != nil {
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
		if date := published.Time(); !date.IsZero() {
			v.Published = date.UTC().Format("2 Jan 2006")
		}
		return nil
	})
	if e != nil {
		http.Error(w, "This episode changed in the meantime. Go back to the podcast.", 409)
		return
	}
	v.Confirmation = issueConfirmation(r, "requalify", id, episode, generation, source)
	if v.Confirmation == "" {
		http.Error(w, "PodCairn could not prepare the confirmation. Try again shortly.", 503)
		return
	}
	app.render(w, r, "requalify.html", v)
}

const requalificationInterval = 15 * time.Minute

// What the current checks have refused is not downloaded again before they
// change. Only an answer in which they found no audio, or got to no result, says
// nothing about the episode: servers also send an error page or an empty file
// that claims to be audio. That is tried again after a day, and then each time
// after as long as it has been so already.
const (
	assessedRetryInterval = 24 * time.Hour
	assessedRetryLimit    = 30 * 24 * time.Hour
	heldWithoutAudioSQL   = `'unqualified-media','unrecognized-audio-format','media-inspection-limit'`
)

// Schedule one held-media recheck at a time, independently of feed validators.
// A durable ordinal cursor provides fairness across restarts without a row per error.
func scheduledRequalification(ctx context.Context, c *catalogue, id string, now time.Time) (string, error) {
	var retry int64
	var episode string
	var ordinal uint32
	limit := catalogueDeadline(now.Add(requalificationInterval))
	e := c.read(ctx, func(q *sql.Conn) error {
		if err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT retry_at FROM requalification_retry WHERE podcast_id=?),0)`, id).Scan(&retry); err != nil {
			return err
		}
		if retry > now.UnixMilli() {
			return nil
		}
		return q.QueryRowContext(ctx, `SELECT e.episode_id,e.ordinal FROM episodes e LEFT JOIN requalification_retry r ON r.podcast_id=e.podcast_id WHERE e.podcast_id=? AND e.phase='held' AND e.final_sha256 IS NULL AND e.ordinal IS NOT NULL AND e.error_code IN (`+requalifiableSQL+`) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM media_assessments a WHERE a.episode_id=e.episode_id AND a.rules>=? AND (e.error_code NOT IN (`+heldWithoutAudioSQL+`) OR a.assessed_at BETWEEN ?-min(?,max(?,a.assessed_at-a.first_at)) AND ?)) AND coalesce(r.retry_at,0)<=? ORDER BY e.ordinal<=coalesce(r.last_ordinal,0),e.ordinal LIMIT 1`, id, mediaRules, now.UnixMilli(), assessedRetryLimit.Milliseconds(), assessedRetryInterval.Milliseconds(), now.UnixMilli(), now.UnixMilli()).Scan(&episode, &ordinal)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	if retry > limit {
		return "", c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `UPDATE requalification_retry SET retry_at=? WHERE podcast_id=? AND retry_at>?`, limit, id, limit)
			return e
		})
	}
	if retry > now.UnixMilli() {
		return "", nil
	}

	e = c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO requalification_retry(podcast_id,retry_at,last_ordinal) VALUES(?,?,?) ON CONFLICT(podcast_id) DO UPDATE SET retry_at=excluded.retry_at,last_ordinal=excluded.last_ordinal`, id, catalogueDeadline(now.Add(requalificationInterval)), ordinal)
		return e
	})
	return episode, e
}

// Each retry reads the accepted feed again, so one check handles a bounded
// number of held episodes. The next check continues behind them.
var startupRequalificationBatch = 100

// startupRequalifications returns the next held episodes without a result under
// the current checks, and the ordinal to continue behind. An episode whose
// audio never reached the checks is retried once per start.
func startupRequalifications(ctx context.Context, r *archiveRoots, podcast string) ([]string, uint32, error) {
	var last uint32
	if v, ok := r.heldRetried.Load(podcast); ok {
		last = v.(uint32)
	}
	var episodes []string
	e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT e.episode_id,e.ordinal FROM episodes e WHERE e.podcast_id=? AND e.phase='held' AND e.final_sha256 IS NULL AND e.ordinal>? AND e.error_code IN (`+requalifiableSQL+`) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM media_assessments a WHERE a.episode_id=e.episode_id AND a.rules>=?) ORDER BY e.ordinal LIMIT ?`, podcast, last, mediaRules, startupRequalificationBatch)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id, &last); e != nil {
				return e
			}
			episodes = append(episodes, id)
		}
		return rows.Err()
	})
	if e != nil {
		return nil, 0, e
	}
	if len(episodes) < startupRequalificationBatch {
		// Episodes held from now on follow the ordinary schedule.
		last = math.MaxUint32
	}
	return episodes, last, nil
}

// requalifyHeld retries held episodes with a feed that was just accepted. The
// caller holds the podcast lock. An episode that cannot be retried stays held.
func requalifyHeld(ctx context.Context, r *archiveRoots, podcast string, scope feedScope, feed *RSSFeed, episodes []string, last uint32) error {
	var accepted acceptedFeed
	if len(episodes) > 0 {
		var e error
		if accepted, e = loadAcceptedFeed(ctx, r.catalogue, podcast, feed); e != nil {
			return e
		}
	}
	for _, episode := range episodes {
		e := requalifyAccepted(ctx, r, schedulerJob{podcastID: podcast, episode: episode}, scope, accepted)
		if e != nil && !errors.Is(e, errAcquisitionHeld) && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, errOccupied) {
			return e
		}
	}
	r.heldRetried.Store(podcast, last)
	return nil
}
