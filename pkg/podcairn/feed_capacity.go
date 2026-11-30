package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// A rejected snapshot is not a new accepted generation. At the hard
// identity limit, separately revalidate only existing exact acquisition
// authority. No new episode, locator, ordinal or validator is admitted.
var errIdentityCapacity = fmt.Errorf("identity evidence capacity exhausted: %w", errBudget)

func capacityLimited(ctx context.Context, q catalogueQuery, podcast string) (bool, error) {
	var version int
	if e := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
		return false, e
	}
	if version < 4 {
		return false, nil
	}
	var limited bool
	e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feed_capacity_limits WHERE podcast_id=?)`, podcast).Scan(&limited)
	return limited, e
}

func capacityEligibilitySQL(episode, podcast string) string {
	return `(NOT EXISTS(SELECT 1 FROM feed_capacity_limits f WHERE f.podcast_id=` + podcast + `.podcast_id) OR EXISTS(SELECT 1 FROM capacity_revalidations v WHERE v.episode_id=` + episode + `.episode_id AND v.podcast_id=` + podcast + `.podcast_id AND v.source_generation=` + podcast + `.source_generation AND v.generation=` + podcast + `.generation AND v.locator=` + episode + `.current_locator))`
}

// Store the bounded proof of currently corroborated, previously accepted
// locators. A mismatched scope, contradictory singleton, omitted episode or
// changed locator receives no proof. Do not copy metadata from the rejected
// response. Retain the observed private locator context with existing bounds.
func revalidateCapacityLimitedFeed(ctx context.Context, c *catalogue, podcast string, scope feedScope, feed *RSSFeed) error {
	groups, order, _, e := validatedFeedObservations(feed)
	if e != nil {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		p, e := loadFeedControl(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if !p.current(scope) {
			return errAcquisitionHeld
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO feed_capacity_limits VALUES(?) ON CONFLICT DO NOTHING`, podcast); e != nil {
			return e
		}
		// Replace only obsolete current proofs; repeated rejected snapshots
		// do not accumulate a history of operational failures.
		proofs := make(map[string]string)
		locators := map[string]bool{p.locator: true, scope.effective: true, p.image: true, feed.Channel.Image.URL: true, feed.Channel.ITunesImage: true}
		for _, item := range feed.Channel.Items {
			locators[item.GUID] = true
			locators[item.Enclosure.URL] = true
			locators[item.ITunesImage.Href] = true
		}
		if e = retainPrivateLocators(ctx, tx, podcast, locators); e != nil {
			return e
		}
		budget := &observationBudget{}
		f, e := decodeCatalogueFilters(p.filters)
		if e != nil {
			return e
		}
		filters := CompileSkipPatterns(f.SkipPatterns)
		for _, key := range order {
			if !p.accepted(scope) {
				break
			}
			variants := groups[key]
			ep := variants[0].ep
			found, e := lookupFeedIdentity(ctx, tx, podcast, ep)
			if e != nil {
				return e
			}
			if len(found) == 0 {
				continue
			}
			if len(found) != 1 || len(variants) != 1 || !corroborateCatalogue(found[0], ep, p.source) {
				// A rejected feed cannot allocate new identities, but evidence
				// against an already allocated identity must still prevent use.
				for _, m := range found {
					if e = holdMatchedObservation(ctx, tx, podcast, p.source, []matchedEpisode{m}, variants, "identity-conflict", budget); e != nil {
						return e
					}
				}
				continue
			}
			m := found[0]
			if m.currentLocator != ep.EnclosureURL || !m.source.Valid || m.source.Int64 != p.source || !independentlyCorroborated(m, ep, p.source) {
				continue
			}
			// Resolve only this identity's operational conflict, using the
			// original accepted metadata for selection. A rejected snapshot
			// cannot update descriptive fields or override a user skip.
			var title, description, published string
			if e = tx.QueryRowContext(ctx, `SELECT title,description,coalesce(published,'') FROM episodes WHERE episode_id=?`, m.id).Scan(&title, &description, &published); e != nil {
				return e
			}
			date, _ := time.Parse(time.RFC3339Nano, published)
			skip := m.phase == "skipped" || MatchesSkipPattern(filters, title, description) || (f.DownloadAfter != nil && !date.IsZero() && date.Before(*f.DownloadAfter))
			if e = clearMatchedObservationState(ctx, tx, podcast, m, ep, p.source, skip, false); e != nil {
				return e
			}
			// A concurrent journal or unrelated error may have prevented
			// clearance. Read the actual resulting state before granting proof.
			var conflict bool
			if e = tx.QueryRowContext(ctx, `SELECT phase,coalesce(error_code,''),EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict') FROM episodes e WHERE episode_id=?`, m.id).Scan(&m.phase, &m.errorCode, &conflict); e != nil {
				return e
			}
			if conflict || m.errorCode != "" || m.phase != "pending" && m.phase != "archived" {
				continue
			}
			// The same independently corroborated exact current locator can
			// satisfy the legacy locator-history restriction. Do not clear
			// that flag or the conservative metadata policy, or grant a proof
			// for an episode with an in-flight intent. The accepted generation
			// is unchanged, and capacity eligibility still requires this
			// snapshot's separately retained current proof.
			if e = recordLocatorRevalidation(ctx, tx, m, ep, p.source, p.generation); e != nil {
				return e
			}
			proofs[m.id] = ep.EnclosureURL
		}
		rows, e := tx.QueryContext(ctx, `SELECT episode_id FROM capacity_revalidations WHERE podcast_id=?`, podcast)
		if e != nil {
			return e
		}
		var obsolete []string
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			if _, ok := proofs[id]; !ok {
				obsolete = append(obsolete, id)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		for _, id := range obsolete {
			if _, e = tx.ExecContext(ctx, `DELETE FROM capacity_revalidations WHERE episode_id=?`, id); e != nil {
				return e
			}
		}
		for id, locator := range proofs {
			if e = recordCapacityProof(ctx, tx, podcast, id, locator, p); e != nil {
				return e
			}
		}
		return nil
	})
}

func recordCapacityProof(ctx context.Context, tx *sql.Tx, podcast, id, locator string, p feedControl) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO capacity_revalidations VALUES(?,?,?,?,?) ON CONFLICT(episode_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,locator=excluded.locator WHERE source_generation!=excluded.source_generation OR generation!=excluded.generation OR locator!=excluded.locator`, id, podcast, p.source, p.generation, locator)
	return e
}
