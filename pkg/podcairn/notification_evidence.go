package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"syscall"
	"time"
)

const notificationSustained = time.Hour

// Backoff alone is not evidence of an attempted acquisition. Cancellation,
// local admission, storage reservation and uncertain publication are distinct.
func notificationActualFailure(e error) bool {
	return e != nil && !errors.Is(e, context.Canceled) && !errors.Is(e, errWriterBusy) && !errors.Is(e, errCatalogueUncertain) && !errors.Is(e, errCatalogue) && !errors.Is(e, errBudget) && !errors.Is(e, errUnsafePath) && !errors.Is(e, syscall.ENOSPC) && !errors.Is(e, errUpstreamDeferred) && !errors.Is(e, errAcquisitionHeld) && !errors.Is(e, sql.ErrNoRows)
}
func recordSubscriptionFailure(ctx context.Context, c *catalogue, id, rule string, source int64, now time.Time) error {
	query := `UPDATE podcasts SET feed_failed_at=CASE WHEN feed_failed_at IS NULL OR feed_failed_at>? THEN ? ELSE feed_failed_at END,feed_failures=CASE WHEN feed_failed_at>? THEN 1 ELSE min(feed_failures+1,2) END WHERE podcast_id=? AND source_generation=? AND paused=0`
	if rule == "cover" {
		query = `UPDATE podcasts SET cover_failed_at=CASE WHEN cover_failed_at IS NULL OR cover_failed_at>? THEN ? ELSE cover_failed_at END,cover_failures=CASE WHEN cover_failed_at>? THEN 1 ELSE min(cover_failures+1,2) END WHERE podcast_id=? AND source_generation=? AND paused=0`
	} else if rule != "feed" {
		return errNotificationConfig
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, query, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), id, source)
		return e
	})
}
func recordEpisodeNotificationFailure(ctx context.Context, c *catalogue, j catalogueJob, now time.Time) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET acquisition_failed_at=CASE WHEN acquisition_failed_at IS NULL OR acquisition_failed_at>? THEN ? ELSE acquisition_failed_at END,acquisition_failures=CASE WHEN acquisition_failed_at>? THEN 1 ELSE min(acquisition_failures+1,2) END WHERE episode_id=? AND podcast_id=? AND phase='pending' AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.source_generation=? AND p.generation=? AND p.paused=0)`, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), j.id, j.podcast, j.source, j.generation)
		return e
	})
}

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
	observe := func(rule string, o notificationObservation) error {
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
		var accepted, hasCover bool
		if e = q.QueryRowContext(ctx, `SELECT feed_failed_at,feed_failures,cover_failed_at,cover_failures,coalesce(accepted_source_generation=source_generation AND accepted_generation=generation,0),image_url!='' FROM podcasts WHERE podcast_id=?`, id).Scan(&feedFirst, &feedCount, &coverFirst, &coverCount, &accepted, &hasCover); e != nil {
			return e
		}
		for _, v := range []struct {
			rule  string
			first sql.NullInt64
			count int
		}{{"feed", feedFirst, feedCount}, {"cover", coverFirst, coverCount}} {
			o := notificationUnknown
			if v.rule == "cover" && accepted && !hasCover {
				o = notificationSuppressed
			} else if v.count == 0 && accepted {
				o = notificationHealthy
			} else if v.count >= 2 && v.first.Valid && v.first.Int64 <= now.Add(-notificationSustained).UnixMilli() {
				o = notificationImpaired(1, 1)
			}
			if e = observe(v.rule, o); e != nil {
				return e
			}
		}

		var identity, heldMedia, failedMedia, sustainedMedia, failedCompanion, sustainedCompanion int64
		e = q.QueryRowContext(ctx, `SELECT
   (SELECT count(*) FROM publisher_deferrals WHERE podcast_id=?1)+(SELECT count(*) FROM episodes WHERE podcast_id=?1 AND phase='held' AND error_code='identity-conflict')+(SELECT count(*) FROM publisher_relocation_hints h JOIN podcasts p ON p.podcast_id=h.podcast_id WHERE h.podcast_id=?1 AND h.source_generation=p.source_generation AND h.status NOT IN ('temporary'))+EXISTS(SELECT 1 FROM identity_overflow WHERE podcast_id=?1)+EXISTS(SELECT 1 FROM feed_capacity_limits WHERE podcast_id=?1)+EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=?1)+(SELECT count(*) FROM companion_declarations WHERE podcast_id=?1 AND migration_deferred=1),
   (SELECT count(*) FROM episodes WHERE podcast_id=?1 AND phase='held' AND coalesce(error_code,'') NOT IN ('identity-conflict','stale-generation')),
   (SELECT count(*) FROM episodes WHERE podcast_id=?1 AND acquisition_failures>0 AND phase NOT IN ('archived','skipped')),
   (SELECT count(*) FROM episodes WHERE podcast_id=?1 AND acquisition_failures>0 AND phase NOT IN ('archived','skipped') AND acquisition_failures>=2 AND acquisition_failed_at<=?2),
   (SELECT count(*) FROM companion_assets WHERE podcast_id=?1 AND failures>0 AND state='pending')+(SELECT count(*) FROM companion_declarations WHERE podcast_id=?1 AND failures>0),
   (SELECT count(*) FROM companion_assets WHERE podcast_id=?1 AND failures>0 AND state='pending' AND failures>=2 AND failed_at<=?2)+(SELECT count(*) FROM companion_declarations WHERE podcast_id=?1 AND failures>0 AND failures>=2 AND failed_at<=?2)`, id, now.Add(-notificationSustained).UnixMilli()).Scan(&identity, &heldMedia, &failedMedia, &sustainedMedia, &failedCompanion, &sustainedCompanion)
		if e != nil {
			return e
		}
		o := notificationHealthy
		if identity > 0 {
			o = notificationImpaired(1, identity)
		}
		if e = observe("identity", o); e != nil {
			return e
		}
		o = notificationHealthy
		if heldMedia > 0 {
			o = notificationImpaired(2, heldMedia+sustainedMedia)
		} else if sustainedMedia > 0 {
			o = notificationImpaired(1, sustainedMedia)
		} else if failedMedia > 0 {
			o = notificationUnknown
		}
		if e = observe("media", o); e != nil {
			return e
		}
		o = notificationHealthy
		if sustainedCompanion > 0 {
			o = notificationImpaired(1, sustainedCompanion)
		} else if failedCompanion > 0 {
			o = notificationUnknown
		}
		if e = observe("companion", o); e != nil {
			return e
		}
	}
	// Local ownership and retained bytes remain relevant for paused archives.
	var damage, unknown, repair int64
	e = q.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM episodes WHERE podcast_id=?1 AND phase='archived' AND verification_status IN ('missing','mismatch','unreadable'))+(SELECT count(*) FROM companion_verifications v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE v.status!='verified' AND a.podcast_id=?1)+(SELECT count(*) FROM companion_file_observations v JOIN companion_assets a ON a.asset_id=v.asset_id WHERE v.status!='verified' AND a.podcast_id=?1),
  EXISTS(SELECT 1 FROM episodes WHERE podcast_id=?1 AND phase='archived' AND verification_status NOT IN ('verified','missing','mismatch','unreadable')),
  EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1 AND i.held_reason IS NOT NULL)+EXISTS(SELECT 1 FROM companion_file_repairs WHERE podcast_id=?1 AND held=1)+EXISTS(SELECT 1 FROM deletion_intents WHERE podcast_id=?1 AND held_reason IS NOT NULL)`, id).Scan(&damage, &unknown, &repair)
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
	if repair > 0 || held != "" && !deleting {
		o = notificationImpaired(2, repair+1)
	}
	return observe("repair", o)
}

func readGlobalNotificationEvidence(ctx context.Context, q catalogueQuery, storage, scheduler notificationObservation, verifyEnabled bool, apply notificationObserver) error {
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
		case "success":
			b = notificationHealthy
		case "never", "running":
			b = notificationUnknown
		default:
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
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET feed_failed_at=NULL,feed_failures=0 WHERE podcast_id=? AND source_generation=? AND generation=? AND snapshot_sha256=? AND feed_failures>0`, id, scope.source, scope.generation, hash)
		return e
	})
}
