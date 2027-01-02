package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Archived metadata and names remain immutable. The current accepted snapshot
// can supply a fresh enclosure only when the same identity corroboration used
// for feed ingestion identifies this episode unambiguously. Do not take a URL
// from a form, the old archived locator alone, or an unaccepted feed response.
func loadUpstreamRepairJob(ctx context.Context, c *catalogue, podcast, episode string) (catalogueJob, string, error) {
	var j catalogueJob
	var reference string
	err := c.read(ctx, func(conn *sql.Conn) error {
		p, e := loadFeedControl(ctx, conn, podcast)
		if e != nil {
			return e
		}
		if p.held != "" || !p.acceptedSource.Valid || p.acceptedSource.Int64 != p.source || !p.acceptedGeneration.Valid || p.acceptedGeneration.Int64 != p.generation || p.requested != p.locator || p.representation != feedRepresentation || p.hash == "" || p.effective == "" {
			return errRepairHeld
		}
		var m matchedEpisode
		var guid, availability string
		var count int
		var locatorUnknown bool
		e = conn.QueryRowContext(ctx, `SELECT e.episode_id,e.phase,e.identity_kind,e.first_title,coalesce(e.exact_locator,''),coalesce(e.current_locator,''),e.first_published,e.first_published_subms,coalesce(e.advisory_length,0),e.locator_source_generation,coalesce(e.error_code,''),coalesce(e.guid,''),e.availability,e.ordinal,p.folder_name,p.publisher,n.exact_name,p.observed_item_count,e.locator_history_unknown FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.podcast_id=e.podcast_id AND n.reason='owned' WHERE e.podcast_id=? AND e.episode_id=? AND e.phase='archived' AND e.format IS NOT NULL`, podcast, episode).Scan(&m.id, &m.phase, &m.kind, &m.firstTitle, &m.firstLocator, &m.currentLocator, &m.firstPublished.ms, &m.firstPublished.subms, &m.length, &m.source, &m.errorCode, &guid, &availability, &j.ordinal, &j.folder, &j.publisher, &j.reserved, &count, &locatorUnknown)
		if e != nil {
			return e
		}
		if m.errorCode != "" || availability != "present" || count <= 0 || count > maxSupportedFeedItems || (m.kind != "guid" && m.kind != "guidless") {
			return errRepairHeld
		}
		links, e := hasPublisherLinks(ctx, conn, podcast, episode)
		if e != nil {
			return e
		}
		var selected matchedEpisode
		var selectedKey string
		rows, e := conn.QueryContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? ORDER BY item_ordinal LIMIT ?`, podcast, maxSupportedFeedItems+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		var variants []catalogueObservation
		var n, total int
		for rows.Next() {
			var raw []byte
			if e = rows.Scan(&raw); e != nil {
				return e
			}
			n++
			total += len(raw)
			if n > maxSupportedFeedItems || len(raw) > maxAcceptedItem || total > maxAcceptedFeedBytes || ctx.Err() != nil {
				return errBudget
			}
			var item RSSItem
			if json.Unmarshal(raw, &item) != nil {
				return errCatalogue
			}
			candidate, ok, e := publisherTarget(ctx, conn, podcast, m, guid, item, links)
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
				return errRepairHeld
			}
			selected, selectedKey = candidate, key
			ep, e := observe(item)
			if e != nil {
				return errRepairHeld
			}
			variants, e = appendCatalogueObservation(variants, item, ep, n-1)
			if e != nil {
				return errRepairHeld
			}
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if e = rows.Close(); e != nil {
			return e
		}
		variants, e = reconcileAdvisoryItems(variants)
		if e != nil || len(variants) != 1 || n != count {
			return errRepairHeld
		}
		chosen, ep := variants[0].item, variants[0].ep
		m = selected
		if !validNewLocator(ep.EnclosureURL) || ep.EnclosureLength > maxEpisodeBytes || !corroborateCatalogue(m, ep, p.source) || locatorUnknown && !independentlyCorroborated(m, ep, p.source) {
			return errRepairHeld
		}
		// An invalid advisory declaration cannot discard a retained
		// positive size witness for the same accepted locator and scope.
		// Do not transplant that witness onto a rotated resource.
		_, validLength, e := itemAdvisoryLength(chosen)
		if e != nil {
			return errRepairHeld
		}
		if !validLength && m.length > 0 && m.currentLocator == ep.EnclosureURL && m.source.Valid && m.source.Int64 == p.source {
			if m.length > maxEpisodeBytes {
				return errRepairHeld
			}
			ep.EnclosureLength = m.length
		}
		j.ep = ep
		// A GUID-less locator must not identify multiple catalogue episodes.
		var identities int
		if m.kind == "guidless" {
			if e = conn.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE podcast_id=? AND identity_kind='guidless' AND exact_locator=?`, podcast, m.firstLocator).Scan(&identities); e != nil {
				return e
			}
			if identities != 1 {
				return errRepairHeld
			}
		}

		var allowed bool
		if e = conn.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM feed_capacity_limits WHERE podcast_id=?) OR EXISTS(SELECT 1 FROM capacity_revalidations WHERE podcast_id=? AND episode_id=? AND source_generation=? AND generation=? AND locator=?)`, podcast, podcast, episode, p.source, p.generation, j.ep.EnclosureURL).Scan(&allowed); e != nil {
			return e
		}
		if !allowed {
			return errRepairHeld
		}

		var retained string
		e = conn.QueryRowContext(ctx, `SELECT locator FROM archived_alternate_sources WHERE episode_id=?`, episode).Scan(&retained)
		if e != nil && e != sql.ErrNoRows {
			return e
		}
		if e == nil {
			loc, length, check := uniqueAudioAlternate(chosen, p.effective)
			if check != nil {
				return check
			}
			if loc == retained {
				j.ep.EnclosureURL, j.ep.EnclosureLength = loc, length
				j.selectedAlternate = loc
			}
		}

		j.id, j.podcast, j.source, j.generation = episode, podcast, p.source, p.generation
		j.meta = PodcastMeta{FeedURL: p.locator, Title: p.title, Author: p.author, ImageURL: p.image, SourceGeneration: uint64(p.source)}
		if e = classifyCatalogue(ctx, conn, podcast, &j.meta); e != nil {
			return e
		}
		if !j.meta.metadataClassified && !j.meta.MetadataContextRestricted {
			return errRepairHeld
		}
		evidence, e := json.Marshal(struct {
			Snapshot string
			Item     RSSItem
			Locator  string `json:",omitempty"`
		}{p.hash, chosen, j.selectedAlternate})
		if e != nil {
			return e
		}
		reference = catalogueDigest(evidence)
		return nil
	})
	return j, reference, err
}

// upstreamRepairNote says why the publisher's audio of an episode can't be used:
// only a feed that was read since the last change of the podcast proves it.
func upstreamRepairNote(ctx context.Context, c *catalogue, podcast string) string {
	var paused, current bool
	e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT paused,coalesce(accepted_source_generation=source_generation AND accepted_generation=generation,0) FROM podcasts WHERE podcast_id=?`, podcast).Scan(&paused, &current)
	})
	switch {
	case e != nil || current:
		return "The podcast’s current feed offers no audio that clearly belongs to this episode."
	case paused:
		return "This podcast is paused, so PodCairn does not know what the publisher offers now. Resume the podcast, wait until its feed was read, then try again."
	}
	return "The feed was not read since this podcast was last changed. Press “Look for new episodes” on its page, wait until that is done, then try again."
}

func planRepair(ctx context.Context, r *archiveRoots, podcast, episode, root, mode, source string, qualify exchangeQualification) (repairReport, error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	if !validRepairMode(mode) {
		return repairReport{}, errSettings
	}
	if source == "backup" {
		if repairReplacement(mode) {
			return repairReport{}, errSettings
		}
		report, _, e := planExactRepair(ctx, r, podcast, episode, root, mode, qualify)
		return report, e
	}
	if source != "upstream" {
		return repairReport{}, errSettings
	}
	v, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	report := repairReport{Episode: episode, Path: v.folder + "/" + v.name, Expected: v.hash, Size: v.size, Status: "held", Source: source, Mode: mode}
	if e != nil {
		return report, e
	}
	d, old, status, e := observeRepairTarget(ctx, r, v, mode, qualify)
	if d != nil {
		d.Close()
	}
	report.Status = status
	if e != nil {
		return report, e
	}
	if old.id.inode != "" {
		report.Observed, report.ObservedSize = old.hash, &old.size
	}
	report.Unreadable = old.aside.inode != ""
	if _, _, e = loadUpstreamRepairJob(ctx, r.catalogue, podcast, episode); e != nil {
		report.Status, report.Note = "upstream-unavailable", upstreamRepairNote(ctx, r.catalogue, podcast)
		return report, e
	}
	// A current accepted locator is not a promise the upstream bytes still exist.
	report.Status = "upstream-candidate-eligible"
	return report, nil
}
