package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"syscall"
	"time"
)

const notificationSustained = time.Hour

// Backoff alone is not evidence of an attempted acquisition. Cancellation,
// local admission, storage reservation and uncertain publication are distinct.
func notificationActualFailure(e error) bool {
	return e != nil && !errors.Is(e, context.Canceled) && !errors.Is(e, errWriterBusy) && !errors.Is(e, errCatalogueUncertain) && !errors.Is(e, errCatalogue) && !errors.Is(e, errBudget) && !errors.Is(e, errUnsafePath) && !errors.Is(e, syscall.ENOSPC) && !errors.Is(e, errUpstreamDeferred) && !errors.Is(e, errAcquisitionHeld) && !errors.Is(e, sql.ErrNoRows)
}

// A definite authorization or outbound-policy rejection needs intervention;
// do not invent an elapsed threshold or classify ordinary server failures as permanent.
func notificationFailureState(e error) string {
	var status *mediaHTTPFailure
	if errors.Is(e, errOutboundPolicy) || errors.As(e, &status) && (status.status == http.StatusUnauthorized || status.status == http.StatusForbidden) {
		return "blocked"
	}
	return "retry"
}

func recordSubscriptionFailure(ctx context.Context, c *catalogue, id, rule string, source, generation int64, cause error, now time.Time) error {
	query := `UPDATE podcasts SET feed_failed_at=CASE WHEN feed_failed_at IS NULL OR feed_failed_at>? THEN ? ELSE feed_failed_at END,feed_failures=CASE WHEN feed_failed_at>? THEN 1 ELSE min(feed_failures+1,2) END,feed_failure_state=? WHERE podcast_id=? AND source_generation=? AND generation=? AND paused=0`
	if rule == "cover" {
		query = `UPDATE podcasts SET cover_failed_at=CASE WHEN cover_failed_at IS NULL OR cover_failed_at>? THEN ? ELSE cover_failed_at END,cover_failures=CASE WHEN cover_failed_at>? THEN 1 ELSE min(cover_failures+1,2) END,cover_failure_state=? WHERE podcast_id=? AND source_generation=? AND generation=? AND paused=0`
	} else if rule != "feed" {
		return errNotificationConfig
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		var fresh bool
		if e := tx.QueryRowContext(ctx, `SELECT CASE ? WHEN 'feed' THEN feed_failures ELSE cover_failures END=0 FROM podcasts WHERE podcast_id=? AND source_generation=? AND generation=? AND paused=0`, rule, id, source, generation).Scan(&fresh); errors.Is(e, sql.ErrNoRows) {
			return nil
		} else if e != nil {
			return e
		}
		if e := recordServerAnswer(ctx, tx, id, rule, "", cause, fresh, now); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, query, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), notificationFailureState(cause), id, source, generation)
		return e
	})
}

// recordingGone is a failed download about which it is recorded that the
// publisher's server doesn't have the recording. It says nothing about others.
type recordingGone struct{ error }

func (e recordingGone) Unwrap() error { return e.error }

// recordEpisodeNotificationFailure returns the cause, as recordingGone if that
// is recorded.
func recordEpisodeNotificationFailure(ctx context.Context, c *catalogue, j catalogueJob, cause error, now time.Time) (error, error) {
	recorded := false
	e := c.write(ctx, func(tx *sql.Tx) error {
		var fresh bool
		if e := tx.QueryRowContext(ctx, `SELECT e.acquisition_failures=0 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='pending' AND p.source_generation=? AND p.generation=? AND p.paused=0`, j.id, j.podcast, j.source, j.generation).Scan(&fresh); errors.Is(e, sql.ErrNoRows) {
			return nil
		} else if e != nil {
			return e
		}
		if e := recordServerAnswer(ctx, tx, j.podcast, problemEpisode, j.id, cause, fresh, now); e != nil {
			return e
		}
		result, e := tx.ExecContext(ctx, `UPDATE episodes SET acquisition_failed_at=CASE WHEN acquisition_failure_state='stale' OR acquisition_failed_at IS NULL OR acquisition_failed_at>? THEN ? ELSE acquisition_failed_at END,acquisition_failures=CASE WHEN acquisition_failure_state='stale' OR acquisition_failed_at>? THEN 1 ELSE min(acquisition_failures+1,2) END,acquisition_failure_state=? WHERE episode_id=? AND podcast_id=? AND phase='pending' AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.source_generation=? AND p.generation=? AND p.paused=0)`, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), notificationFailureState(cause), j.id, j.podcast, j.source, j.generation)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		recorded = n == 1
		return e
	})
	var failure *mediaHTTPFailure
	if e == nil && recorded && errors.As(cause, &failure) && answerCause(failure.status) == causeGone {
		cause = recordingGone{cause}
	}
	return cause, e
}

// Some publishers sign the address of an episode anew at every feed check. The
// catalogue marks the failures so far as stale when an address changes, which
// is right for another feed: they say nothing about it. In the same feed the
// download has been failing all along, so addressRenewed is asked before the
// change, and the function it returns continues the count after it. A refusal
// is not continued, because the new signature may be accepted.
func addressRenewed(ctx context.Context, tx feedMutationQuery, m matchedEpisode, locator string, source int64) (func() error, error) {
	none := func() error { return nil }
	if m.currentLocator == locator || !m.source.Valid || m.source.Int64 != source {
		return none, nil
	}
	var failing bool
	if e := tx.QueryRowContext(ctx, `SELECT acquisition_failure_state='retry' FROM episodes WHERE episode_id=?`, m.id).Scan(&failing); e != nil || !failing {
		return none, e
	}
	return func() error {
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET acquisition_failure_state='retry' WHERE episode_id=? AND acquisition_failure_state='stale'`, m.id)
		return e
	}, nil
}

// failingEpisodeSQL holds for a waiting episode whose download fails for good
// or for long; ?2 is the time of the latest first failure that counts as long.
var failingEpisodeSQL = `p.accepted_source_generation=p.source_generation AND p.accepted_generation=p.generation AND e.locator_source_generation=p.source_generation AND ` + locatorEligibilitySQL("e", "p") + ` AND (e.acquisition_failure_state='blocked' OR (e.acquisition_failure_state='retry' AND e.acquisition_failures>=2 AND e.acquisition_failed_at<=?2))`

// One bounded scope per reconciliation transaction. Counts are sparse
// indexed source evidence. Durable retry counts remain evidence after their
// deadlines elapse. No RSS, feed or media operation is performed here.
type notificationObserver func(scope, rule string, o notificationObservation) error

func observePodcastNotifications(ctx context.Context, tx *sql.Tx, s notificationSettings, id string, now time.Time) error {
	return readPodcastNotificationEvidence(ctx, tx, id, now, func(scope, rule string, o notificationObservation) error {
		return observeNotification(ctx, tx, s, scope, rule, o, now)
	})
}
func readPodcastNotificationEvidence(ctx context.Context, q catalogueQuery, id string, now time.Time, apply notificationObserver) error {
	var paused, retired, deleting bool
	var held string
	e := q.QueryRowContext(ctx, `SELECT paused,retired,EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=p.podcast_id),coalesce(held_reason,'') FROM podcasts p WHERE podcast_id=?`, id).Scan(&paused, &retired, &deleting, &held)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	known, e := readKnownProblems(ctx, q, id, now)
	if e != nil {
		return e
	}
	observe := func(rule string, o notificationObservation) error {
		if rule != "repair" || !deleting && (held == "" || held == "ancillary-fetch") {
			o = known.remaining(rule, o)
		}
		return apply(id, rule, o)
	}
	if paused || retired || deleting {
		for _, rule := range []string{"feed", "identity", "media", "cover", "companion"} {
			if e = observe(rule, notificationSuppressed); e != nil {
				return e
			}
		}
	} else {
		var feedFirst, coverFirst sql.NullInt64
		var feedCount, coverCount int
		var accepted, hasCover, retainedCover, coverGone bool
		var feedState, coverState string
		if e = q.QueryRowContext(ctx, `SELECT feed_failed_at,feed_failures,feed_failure_state,cover_failed_at,cover_failures,cover_failure_state,coalesce(accepted_source_generation=source_generation AND accepted_generation=generation,0),image_url!='',EXISTS(SELECT 1 FROM artwork_evidence WHERE podcast_id=p.podcast_id AND verification_status='verified'),`+goneAnswerSQL("?1", problemCover, "''", "cover_failure_state")+` FROM podcasts p WHERE podcast_id=?1`, id).Scan(&feedFirst, &feedCount, &feedState, &coverFirst, &coverCount, &coverState, &accepted, &hasCover, &retainedCover, &coverGone); e != nil {
			return e
		}
		for _, v := range []struct {
			rule  string
			first sql.NullInt64
			count int
			state string
		}{{"feed", feedFirst, feedCount, feedState}, {"cover", coverFirst, coverCount, coverState}} {
			o := notificationUnknown
			if v.rule == "cover" && accepted && (!hasCover || v.count > 0 && coverGone) {
				o = notificationSuppressed
			} else if v.rule == "cover" && !accepted {
				o = notificationUnknown
			} else if v.state == "blocked" {
				o = notificationImpaired(1, 1)
			} else if v.count == 0 && accepted && (v.rule == "feed" || retainedCover) {
				o = notificationHealthy
			} else if v.state == "retry" && v.count >= 2 && v.first.Valid && v.first.Int64 <= now.Add(-notificationSustained).UnixMilli() {
				o = notificationImpaired(1, 1)
			}
			if e = observe(v.rule, o); e != nil {
				return e
			}
		}
		var identity, heldMedia int64
		e = q.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM publisher_deferrals WHERE podcast_id=?1)+(SELECT count(*) FROM observations INDEXED BY notification_identity_conflict WHERE podcast_id=?1 AND kind='conflict')+(SELECT count(*) FROM episodes INDEXED BY notification_held_episode WHERE podcast_id=?1 AND phase='held' AND error_code IN ('identity-conflict','identity-uncertain'))+(SELECT count(*) FROM publisher_relocation_hints h JOIN podcasts p ON p.podcast_id=h.podcast_id WHERE h.podcast_id=?1 AND h.source_generation=p.source_generation AND h.generation=p.generation AND h.status!='temporary')+EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?1)+EXISTS(SELECT 1 FROM feed_capacity_limits WHERE podcast_id=?1)+EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=?1)+EXISTS(SELECT 1 FROM companion_limits WHERE podcast_id=?1)+EXISTS(SELECT 1 FROM companion_overflow WHERE podcast_id=?1)+(SELECT count(*) FROM companion_declarations INDEXED BY notification_companion_deferred WHERE podcast_id=?1 AND migration_deferred=1),
  (SELECT count(*) FROM episodes INDEXED BY notification_held_episode WHERE podcast_id=?1 AND phase='held' AND coalesce(error_code,'') NOT IN ('identity-conflict','identity-uncertain','stale-generation'))`, id).Scan(&identity, &heldMedia)
		if e != nil {
			return e
		}
		o := notificationUnknown
		if identity > 0 {
			o = notificationImpaired(1, identity)
		} else if accepted {
			o = notificationHealthy
		}
		if e = observe("identity", o); e != nil {
			return e
		}
		// Count sparse failure records. Pending old-source or unaccepted work is
		// uncertain, not recovery. An explicit selection skip suppresses that work.
		var failedMedia, skippedMedia, activeMedia int64
		e = q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(e.phase='skipped'),0),coalesce(sum(e.phase='pending' AND `+failingEpisodeSQL+`),0) FROM episodes e INDEXED BY notification_media_failure JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.podcast_id=?1 AND e.acquisition_failures>0`, id, now.Add(-notificationSustained).UnixMilli()).Scan(&failedMedia, &skippedMedia, &activeMedia)
		if e != nil {
			return e
		}
		o = notificationHealthy
		if heldMedia > 0 {
			o = notificationImpaired(2, heldMedia+activeMedia)
		} else if activeMedia > 0 {
			o = notificationImpaired(1, activeMedia)
		} else if failedMedia > 0 && failedMedia == skippedMedia {
			o = notificationSuppressed
		} else if failedMedia > 0 || !accepted {
			o = notificationUnknown
		}
		if e = observe("media", o); e != nil {
			return e
		}
		// An initial same-source acquisition can survive withdrawal. A refresh of
		// retained material must still be a current declaration; never turn a stale
		// optional declaration or a filter change into a recovery notification.
		failedCompanion, activeCompanion, skippedCompanion, e := companionNotificationCounts(ctx, q, id, now)
		if e != nil {
			return e
		}
		o = notificationHealthy
		if activeCompanion > 0 {
			o = notificationImpaired(1, activeCompanion)
		} else if failedCompanion > 0 && failedCompanion == skippedCompanion {
			o = notificationSuppressed
		} else if failedCompanion > 0 || !accepted {
			o = notificationUnknown
		}
		if e = observe("companion", o); e != nil {
			return e
		}

	}
	if e = readPodcastNotices(ctx, q, id, deleting, now, apply); e != nil {
		return e
	}
	// Local ownership and retained bytes remain relevant for paused archives.
	var damage, unknown, repair, inFlight int64
	e = q.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM episodes INDEXED BY notification_audio_damage WHERE podcast_id=?1 AND phase='archived' AND verification_status IN ('missing','mismatch','unreadable'))+(SELECT count(*) FROM artwork_evidence WHERE podcast_id=?1 AND verification_status IN ('missing','mismatch','unreadable'))+(SELECT count(*) FROM companion_verifications v INDEXED BY companion_operational_fault CROSS JOIN companion_assets a ON a.asset_id=v.asset_id WHERE v.status!='verified' AND a.podcast_id=?1)+(SELECT count(*) FROM companion_file_observations v INDEXED BY companion_file_operational_fault CROSS JOIN companion_assets a ON a.asset_id=v.asset_id WHERE v.status!='verified' AND a.podcast_id=?1),
  (EXISTS(SELECT 1 FROM episodes INDEXED BY notification_audio_unknown WHERE podcast_id=?1 AND phase='archived' AND verification_status NOT IN ('verified','missing','mismatch','unreadable')) OR EXISTS(SELECT 1 FROM artwork_evidence WHERE podcast_id=?1 AND verification_status NOT IN ('verified','missing','mismatch','unreadable'))),
  EXISTS(SELECT 1 FROM intents i CROSS JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1 AND i.held_reason IS NOT NULL AND i.held_reason NOT IN `+mediaProtectionStatesSQL+`)+EXISTS(SELECT 1 FROM companion_file_repairs WHERE podcast_id=?1 AND held=1)+EXISTS(SELECT 1 FROM deletion_intents WHERE podcast_id=?1 AND held_reason IS NOT NULL), EXISTS(SELECT 1 FROM intents i CROSS JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1 AND i.held_reason IN `+mediaProtectionStatesSQL+`)`, id).Scan(&damage, &unknown, &repair, &inFlight)
	if e != nil {
		return e
	}
	o := notificationHealthy
	if damage > 0 {
		o = notificationImpaired(2, damage)
	} else if unknown > 0 {
		o = notificationUnknown
	}
	if e = observe("integrity", o); e != nil {
		return e
	}
	o = notificationHealthy
	if repair > 0 || held != "" && held != "ancillary-fetch" && !deleting {
		o = notificationImpaired(2, max(repair, 1))
	} else if inFlight > 0 || held == "ancillary-fetch" {
		o = notificationUnknown
	}
	return observe("repair", o)
}

// Use the same current-parent and selection predicates as the acquisition
// worker. Only sparse failed declarations are walked, never healthy history.
func companionNotificationCounts(ctx context.Context, q catalogueQuery, id string, now time.Time) (failed, active, skipped int64, err error) {
	rows, err := failingCompanions(ctx, q, id, now)
	for _, v := range rows {
		failed++
		if v.skipped || v.settled || v.gone {
			skipped++
		} else if v.active {
			active++
		}
	}
	return
}

// failingCompanion is an extra whose last download failed; active says that it
// fails for good or for long. It is settled once the feed no longer offers it,
// and it or its replacement is archived: many feeds change the addresses.
type failingCompanion struct {
	id, kind, episode, state string
	active, skipped, settled bool
	gone                     bool // the publisher's server doesn't have it
}

// replacedExtraSQL holds for an extra (a) that the feed offers at another address
// by now. The old address is still tried, but it is no longer a problem.
const replacedExtraSQL = `(p.accepted_source_generation=p.source_generation AND p.accepted_generation=p.generation AND a.generation!=p.generation AND EXISTS(SELECT 1 FROM companion_declarations s INDEXED BY companion_declaration_episode WHERE s.podcast_id=a.podcast_id AND s.episode_id IS a.episode_id AND s.kind=a.kind AND s.mime=a.mime AND s.language=a.language AND s.parent_id IS a.parent_id AND s.source_generation=p.source_generation AND s.generation=p.generation%s))`

// settledExtrasSQL lists the failing addresses of a podcast whose replacement is
// archived. Nothing is missing there.
func settledExtrasSQL(podcast string) string {
	return `(SELECT a.declaration_id FROM companion_assets ca INDEXED BY notification_companion_failure JOIN companion_declarations a ON a.declaration_id=ca.asset_id JOIN podcasts p ON p.podcast_id=a.podcast_id WHERE ca.podcast_id=` + podcast + ` AND ca.failures>0 AND ca.state='pending' AND ca.kind!='note-image' AND ` + fmt.Sprintf(replacedExtraSQL, ` AND s.current_id IS NOT NULL`) + `)`
}

func failingCompanions(ctx context.Context, q catalogueQuery, id string, now time.Time) ([]failingCompanion, error) {
	const columns = `a.declaration_id,a.kind,%s.failure_state,coalesce(a.episode_id,''),coalesce(e.phase,''),coalesce(e.title,''),coalesce(e.description,''),e.published,coalesce(e.published_subms,0),coalesce(p.accepted_source_generation=p.source_generation AND p.accepted_generation=p.generation AND a.source_generation=p.source_generation AND a.migration_deferred=0 AND `
	replaced, archived := fmt.Sprintf(replacedExtraSQL, ""), fmt.Sprintf(replacedExtraSQL, ` AND s.current_id IS NOT NULL`)
	const joins = ` JOIN podcasts p ON p.podcast_id=a.podcast_id LEFT JOIN episodes e ON e.episode_id=a.episode_id `
	query := `SELECT ` + fmt.Sprintf(columns, "ca") + companionEpisodeEligibilitySQL() + ` AND a.current_id IS NULL AND NOT ` + replaced + ` AND (ca.failure_state='blocked' OR (ca.failure_state='retry' AND ca.failures>=2 AND ca.failed_at<=?2)),0),` + archived + `,` + goneAnswerSQL("?1", problemExtra, "ca.asset_id", "ca.failure_state") + ` FROM companion_assets ca INDEXED BY notification_companion_failure JOIN companion_declarations a ON a.declaration_id=ca.asset_id ` + joins + ` WHERE ca.podcast_id=?1 AND ca.failures>0 AND ca.state='pending' AND ca.kind!='note-image' UNION ALL SELECT ` + fmt.Sprintf(columns, "a") + companionEpisodeEligibilitySQL() + ` AND a.current_id IS NOT NULL AND ` + companionRefreshAuthoritySQL() + ` AND (a.failure_state='blocked' OR (a.failure_state='retry' AND a.failures>=2 AND a.failed_at<=?2)),0),coalesce(p.accepted_source_generation=p.source_generation AND p.accepted_generation=p.generation AND a.generation!=p.generation,0),` + goneAnswerSQL("?1", problemExtra, "a.declaration_id", "a.failure_state") + ` FROM companion_declarations a INDEXED BY notification_companion_refresh ` + joins + ` WHERE a.podcast_id=?1 AND a.failures>0 AND a.kind!='note-image'`
	filters, err := loadCatalogueFilters(ctx, q, id)
	if err != nil {
		return nil, err
	}
	patterns := CompileSkipPatterns(filters.SkipPatterns)
	rows, err := q.QueryContext(ctx, query, id, now.Add(-notificationSustained).UnixMilli())
	if err != nil {
		return nil, err
	}
	var found []failingCompanion
	defer rows.Close()
	for rows.Next() {
		var v failingCompanion
		var phase, title, description string
		var pub publicationDate
		if err = rows.Scan(&v.id, &v.kind, &v.state, &v.episode, &phase, &title, &description, &pub.ms, &pub.subms, &v.active, &v.settled, &v.gone); err != nil {
			return nil, err
		}
		v.skipped = v.episode != "" && (phase == "skipped" || excludedByAcquisitionFilters(patterns, filters.DownloadAfter, title, description, pub.Time()))
		found = append(found, v)
	}
	return found, rows.Err()
}

// Retain the last denied allocation requirement for each logical root, not
// transient device numbers. After restart, merely having nonzero headroom is
// insufficient proof; measure enough capacity for that allocation. Two roots
// on one device contribute only one affected device to the alert.
func storageNotificationEvidence(snapshot storageNotificationSnapshot, configNeed, mediaNeed int64) notificationObservation {
	needs := map[string]int64{"config": configNeed, "media": mediaNeed}
	var damaged int64
	unknown := false
	for _, d := range snapshot.devices {
		var need int64
		for _, root := range d.Roots {
			need = max(need, needs[root])
		}
		if d.LastDeferral != nil && d.LastDeferral.Reason == "insufficient-headroom" {
			need = max(need, d.LastDeferral.Bytes)
		}
		if d.State == "unknown" || d.AvailableBytes == nil || d.ReservedBytes == nil || d.ReserveBytes == nil || d.LastDeferral != nil && d.LastDeferral.Reason == "capacity-unknown" {
			unknown = true
		} else if d.State == "reserve-reached" || need > max(int64(0), *d.AvailableBytes-*d.ReserveBytes-*d.ReservedBytes) {
			damaged++
		} else {
			need = 0
		}
		for _, root := range d.Roots {
			needs[root] = need
		}
	}
	if !snapshot.rootReady {
		damaged++
	}
	o := notificationHealthy
	if damaged > 0 {
		o = notificationImpaired(2, damaged)
	} else if unknown || len(snapshot.devices) == 0 {
		o = notificationUnknown
	}
	o.storageConfig, o.storageMedia = needs["config"], needs["media"]
	return o
}

func readGlobalNotificationEvidence(ctx context.Context, q catalogueQuery, physical storageNotificationSnapshot, scheduler notificationObservation, verifyEnabled bool, apply notificationObserver) error {
	var configNeed, mediaNeed int64
	if e := q.QueryRowContext(ctx, `SELECT storage_config_need,storage_media_need FROM notification_incidents WHERE scope='' AND rule='storage'`).Scan(&configNeed, &mediaNeed); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	storage := storageNotificationEvidence(physical, configNeed, mediaNeed)
	var verificationFailed bool
	var enabled bool
	var result string
	if e := q.QueryRowContext(ctx, `SELECT verification_failed,coalesce((SELECT enabled FROM catalogue_backup_policy WHERE singleton=1),0),coalesce((SELECT scheduled_result FROM catalogue_backup_policy WHERE singleton=1),'never') FROM archive WHERE singleton=1`).Scan(&verificationFailed, &enabled, &result); e != nil {
		return e
	}
	v := notificationSuppressed
	if verifyEnabled {
		v = notificationHealthy
		if verificationFailed {
			v = notificationImpaired(1, 1)
		}
	}
	b := notificationSuppressed
	if enabled {
		switch result {
		case "success", "retention-incomplete":
			// Both wrote and verified a new copy. The backup page and the log
			// tell that older copies remain.
			b = notificationHealthy
		case "never", "running":
			b = notificationUnknown
		default:
			b = notificationImpaired(1, 1)
		}
		if physical.noBackup {
			b = notificationImpaired(1, 1)
		}
	}
	for _, rule := range []struct {
		name string
		o    notificationObservation
	}{{"storage", storage}, {"scheduler", scheduler}, {"verification", v}, {"snapshot", b}} {
		if e := apply("", rule.name, rule.o); e != nil {
			return e
		}
	}
	return nil
}

func clearAcceptedFeedFailure(ctx context.Context, c *catalogue, id string, scope feedScope, hash string) error {
	var pending bool
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=? AND feed_failures>0)`, id, scope.source, scope.generation, hash).Scan(&pending)
	})
	if e != nil || !pending {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=NULL,feed_failures=0,feed_failure_state='none' WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=? AND feed_failures>0`, id, scope.source, scope.generation, hash)
		return e
	})
}
