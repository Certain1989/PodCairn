package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"
)

type catalogueSummary struct {
	meta, presented                         PodcastMeta
	total, archived, skipped, pending, held int
	rows                                    []EpisodeView
	next, previous                          string
	integrity                               archiveStatus
	deletionBlock                           string
	labels                                  []adminLabel
}

func summarizeCatalogue(ctx context.Context, c *catalogue, id string, detail bool) (catalogueSummary, error) {
	return summarizeCataloguePage(ctx, c, id, detail, "")
}

const episodePageSize = 100

func summarizeCataloguePage(ctx context.Context, c *catalogue, id string, detail bool, after string) (catalogueSummary, error) {
	var s catalogueSummary
	if after != "" && (!detail || !validRootBinding(after)) {
		return s, errSettings
	}
	e := c.read(ctx, func(conn *sql.Conn) error {
		var e error
		s.meta, e = managementMeta(ctx, conn, id)
		if e != nil {
			return e
		}
		if detail {
			if e = c.classify(ctx, conn, id, &s.meta); e != nil {
				return e
			}
			s.presented = publicMeta(s.meta)
		} else {
			s.presented, e = cataloguePublicMeta(ctx, conn, id, &s.meta)
			if e != nil {
				return e
			}
		}
		now := time.Now().UTC()
		s.integrity, e = readArchiveStatus(ctx, conn, id, now, s.meta.Invalid || (s.meta.MetadataHistoryUnknown && !s.meta.MetadataContextRestricted), c.freshness())
		if e != nil {
			return e
		}
		a := s.integrity
		s.total = a.Total
		s.archived = a.Owned
		s.skipped = a.SelectionSkipped
		s.pending = a.Pending
		s.held = a.Held + a.Ambiguous + a.Unreadable
		if !detail {

			s.labels, e = labelsQuery(ctx, conn, id)
			return e
		}
		s.deletionBlock, e = deletionEligibility(ctx, conn, id, s.meta.Invalid)
		if e != nil {
			return e
		}
		protectedReason := `coalesce((SELECT reason FROM protected_originals pr WHERE pr.episode_id=e.episode_id AND ` + undeliveredOriginalSQL + `),'')`

		query := `SELECT e.episode_id,` + publisherDisplayTitleSQL + `,e.published,e.published_subms,e.phase,coalesce(e.final_size,0),e.checked_at,coalesce(i.phase,''),coalesce(i.held_reason,''),coalesce(e.error_code,''),` + protectedReason + `,` + integrityBucket() + integrityFrom
		args := []any{catalogueDeadline(now.Add(-s.integrity.Fresh)), now.UnixMilli(), id}
		const order = ` ORDER BY coalesce(e.published,-62167219200001) DESC,e.episode_id`
		var last string
		readPage := func(predicate, ordering string, bounds ...any) error {
			params := append(append([]any(nil), args...), bounds...)
			params = append(params, episodePageSize+1-len(s.rows))
			rows, e := conn.QueryContext(ctx, query+predicate+ordering+` LIMIT ?`, params...)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				if len(s.rows) == episodePageSize {
					s.next = last
					break
				}
				var episode, title, phase, intent, hold, code, protection, bucket string
				var checked sql.NullInt64
				var date publicationDate
				var size int64
				if e = rows.Scan(&episode, &title, &date.ms, &date.subms, &phase, &size, &checked, &intent, &hold, &code, &protection, &bucket); e != nil {
					return e
				}
				last = episode
				t := date.Time()
				c := catalogueTime(checked)
				v := EpisodeView{InspectionID: episode, Title: episodeLabel(&s.meta, &EpisodeEntry{Title: title}), State: bucket, PubDate: t, FileSize: size, CheckedAt: c}
				if phase == "held" && requalifiable(code) {
					v.RequalifyID = episode
					v.HoldReason = code
				}
				if phase == "archived" {
					v.ID = episode
					v.ProtectedReason = protection
				}
				switch intent {
				case "repair_preview":
					v.RepairState = "A repair waits for your approval"
				case "repair_approved", "repair_exchanged":
					v.RepairState = "Being repaired"
				case "published_cleanup", "repair_cancel_cleanup", "repair_abandon_cleanup":
					v.RepairState = "Finishing a repair"
				case "acquiring", "prepared":
					v.Downloading = hold == ""
				}
				if hold != "" {
					v.RepairState = "An unfinished step needs a look"
				}
				s.rows = append(s.rows, v)
			}
			return rows.Err()
		}
		if after == "" {
			return readPage("", order)
		}
		var date int64
		if e = conn.QueryRowContext(ctx, `SELECT coalesce(published,-62167219200001) FROM episodes WHERE podcast_id=? AND episode_id=?`, id, after).Scan(&date); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return errSettings
			}
			return e
		}
		s.previous, e = previousEpisodeCursor(ctx, conn, id, date, after)
		if e != nil {
			return e
		}
		// Seek the remaining equal-date IDs first, then the strictly older
		// dates. Each range can seek directly in episode_detail, including
		// long runs of equal or missing publication dates.
		if e = readPage(` AND coalesce(e.published,-62167219200001)=? AND e.episode_id>?`, ` ORDER BY e.episode_id`, date, after); e != nil || s.next != "" {
			return e
		}
		return readPage(` AND coalesce(e.published,-62167219200001)<?`, order, date)
	})
	return s, e
}

// The cursor is the final row of the previous page. Walk backwards from
// it (inclusive) for at most a page plus one to find the preceding cursor.
// A short prefix means that the previous page is the latest page.
func previousEpisodeCursor(ctx context.Context, conn *sql.Conn, id string, date int64, after string) (string, error) {
	const base = `SELECT episode_id FROM episodes WHERE podcast_id=? AND `
	const order = ` ORDER BY coalesce(published,-62167219200001) ASC,episode_id DESC`
	remaining := episodePageSize + 1
	var cursor string
	read := func(predicate, ordering string, args ...any) error {
		params := append([]any{id}, args...)
		rows, e := conn.QueryContext(ctx, base+predicate+ordering+` LIMIT ?`, append(params, remaining)...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if e = rows.Scan(&cursor); e != nil {
				return e
			}
			remaining--
		}
		return rows.Err()
	}
	if e := read(`coalesce(published,-62167219200001)=? AND episode_id<=?`, ` ORDER BY episode_id DESC`, date, after); e != nil {
		return "", e
	}
	if remaining > 0 {
		if e := read(`coalesce(published,-62167219200001)>?`, order, date); e != nil {
			return "", e
		}
	}
	if remaining > 0 {
		return "", nil
	}
	return cursor, nil
}

func (app *App) catalogueHomePage(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	app.catalogueHome(w, r)
}
func (app *App) catalogueHome(w http.ResponseWriter, r *http.Request) {
	ctx, c := r.Context(), app.Roots.catalogue
	label, err := parseLabelQuery(r)
	if err != nil {
		http.Error(w, "This label can’t be used as a filter.", 400)
		return
	}
	options, err := labelOptions(ctx, &managementCapture{c: c}, label)
	if err != nil {
		http.Error(w, "The labels could not be read. Try again shortly.", 409)
		return
	}
	after := ""
	if cursor := r.PathValue("after"); cursor != "" {
		var e error
		after, e = resolveCatalogue(ctx, c, cursor)
		if e != nil {
			http.Error(w, "This page of the list no longer exists. Go back to the first page.", 409)
			return
		}
	}
	var ids []string
	e := c.read(ctx, func(conn *sql.Conn) error {
		var e error
		ids, e = labelIDPage(ctx, conn, after, label, subscriptionPageSize+1)
		return e
	})
	if e != nil {
		app.unavailablePage(w, r, "The podcasts could not be read.")
		return
	}
	var next, first string
	if len(ids) > subscriptionPageSize {
		ids = ids[:subscriptionPageSize]
		next = publicID(ids[len(ids)-1])
	}
	if after != "" {
		first = labelURL("/", label)
	}

	var views, retired []PodcastView
	last := ""
	for _, id := range ids {
		// Preserve time for rendering the completed page. Once at least one
		// archive has been read, a slow next archive is a continuation, not a
		// reason to discard all completed work or expose partial evidence.
		rowCtx := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok && last != "" {
			end := deadline.Add(-time.Second)
			if !time.Now().Before(end) {
				next = publicID(last)
				break
			}
			rowCtx, cancel = context.WithDeadline(ctx, end)
		}
		viewCtx, closeMetadata := withMetadataScope(rowCtx)
		s, e := summarizeCatalogue(viewCtx, app.Roots.catalogue, id, false)
		timedOut := rowCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		closeMetadata()
		cancel()
		if e != nil {
			if timedOut && last != "" {
				next = publicID(last)
				break
			}
			http.Error(w, "The list could not be read completely. Try again shortly.", 503)
			return
		}
		v := PodcastView{Meta: s.presented, TotalEpisodes: s.total, DownloadedEpisodes: s.archived, Held: s.integrity.Health == "Degraded", Failed: app.Heartbeat.Failed(id), Integrity: &s.integrity}
		v.Labels = s.labels
		if app.scheduler != nil {
			v.Acquisition = app.scheduler.mediaStatus(id)
		}
		v.LastActivity, v.Polled = app.Heartbeat.LastPolled(id)
		if !v.Polled {
			v.LastActivity = s.meta.LastChangedAt
		}
		if s.meta.Retired {
			if s.meta.Deleting {
				v.Deletion = deletionStatus(r.Context(), app.Roots.catalogue, id)
			}
			retired = append(retired, v)
		} else {
			views = append(views, v)
		}
		last = id
	}
	working := slices.ContainsFunc(views, func(v PodcastView) bool {
		return v.Integrity.Downloading > 0 || v.Integrity.working() && !v.Meta.Paused
	}) || slices.ContainsFunc(retired, func(v PodcastView) bool { return v.Meta.Deleting })
	v := HomeData{liveView: newLiveView(working), CSRF: csrfToken(r), Podcasts: views, Retired: retired, Next: next, FirstPage: first, NextURL: labelURL("/subscriptions/after/"+next, label), Labels: options, Label: label}
	v.LabelLinks = labelLinks(options, func(id string) string { return labelURL("/", id) })
	v.NeedsOwner = app.needsOwner(r.Context())
	if next == "" && first == "" && label == "" {
		v.summarize()
	}
	app.render(w, r, "home.html", v)
}
func (app *App) catalogueDetailPage(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	app.catalogueDetail(w, r)
}
func (app *App) catalogueDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	ctx, closeMetadata := withMetadataScope(r.Context())
	defer closeMetadata()
	s, e := summarizeCataloguePage(ctx, app.Roots.catalogue, id, true, r.PathValue("after"))
	if errors.Is(e, errSettings) {
		http.Error(w, "This page of the list doesn’t exist.", 400)
		return
	}
	if e != nil {
		app.unavailablePage(w, r, "The podcast could not be read.")
		return
	}
	v := PodcastDetailView{liveView: newLiveView(s.integrity.working() && !s.meta.Paused || s.integrity.Downloading > 0 || s.meta.Deleting), CSRF: csrfToken(r), Meta: s.presented, TotalEpisodes: s.total, DownloadedEpisodes: s.archived, SkippedEpisodes: s.skipped, Episodes: s.rows, Next: s.next, Previous: s.previous, OlderPage: r.PathValue("after") != "", Integrity: &s.integrity, CanDelete: s.deletionBlock == "", CatalogueVersion: app.Roots.catalogue.version, DeletionBlock: s.deletionBlock, VerifyOff: app.scheduler != nil && app.scheduler.verifyInterval == 0}
	v.LastPoll, v.Polled, v.Failed = app.Heartbeat.observation(id)
	v.FeedProblem = app.Heartbeat.FeedProblem(id, app.budgets.effective())
	v.Labels = s.labels
	var hint relocationHint
	e = app.Roots.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		hint, e = currentRelocationHint(ctx, q, id, feedControl{source: int64(s.meta.SourceGeneration), generation: int64(s.meta.Generation)})
		if e != nil {
			return e
		}
		if v.ChangedAudio, v.ChangedAudioTotal, v.ChangedAudioUntil, e = readChangedAudio(ctx, q, &s.meta, id); e != nil {
			return e
		}
		if v.Quiet, e = readQuietView(ctx, q, id); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, `SELECT count(*) FROM companion_declarations WHERE podcast_id=? AND source_generation=? AND generation=? AND migration_deferred=1`, id, s.meta.SourceGeneration, s.meta.Generation).Scan(&v.CompanionDeferred)
	})
	if e != nil {
		app.unavailablePage(w, r, "The podcast could not be read.")
		return
	}
	v.RelocationMessage, v.RelocationTarget = relocationMessage(hint.status), hint.target != "" && hint.target != s.meta.FeedURL
	if app.scheduler != nil {
		v.Acquisition = app.scheduler.mediaStatus(id)
	}
	if s.meta.Deleting {
		v.Deletion = deletionStatus(r.Context(), app.Roots.catalogue, id)
	}
	app.render(w, r, "podcast.html", v)
}

func runCatalogueLocal(ctx context.Context, r *archiveRoots, client HTTPClient, req localRequest, locators []string, out io.Writer) error {
	if len(locators) == 0 {
		if err := validateLocalCatalogueRequest(req); err != nil {
			return err
		}
	}
	encode := func(v any) error { return json.NewEncoder(out).Encode(v) }
	budget := newAcquisitionPassBudget(clientResourceBudgets(client))
	add := func(locator string) error {
		if !budget.attempt() {
			return errBudget
		}
		_, e := createCatalogueSubscription(ctx, r, scopedClient(ctx, client, budget), locator)
		return e
	}
	if len(locators) > 0 {
		for i, v := range locators {
			if e := add(v); e != nil {
				_ = encode(map[string]any{"completed": i, "requested": len(locators), "status": "partial"})
				return e
			}
		}
		return encode(map[string]any{"completed": len(locators), "status": "complete"})
	}
	summary := func(id string, detail bool) (localSummary, error) {
		ctx, closeMetadata := withMetadataScope(ctx)
		defer closeMetadata()
		after := ""
		if detail {
			after = req.After
		}
		s, e := summarizeCataloguePage(ctx, r.catalogue, id, detail, after)
		if e != nil {
			return localSummary{}, e
		}
		var feedRetry, otherRetry bool
		if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT coalesce(max(operation IN ('feed','server')),0),coalesce(max(operation IN ('media','cover','server')),0) FROM upstream_retry WHERE podcast_id=?`, id).Scan(&feedRetry, &otherRetry)
		}); e != nil {
			return localSummary{}, e
		}
		actionKind, nextAction := problemActionProjection(s.integrity, s.meta.Deleting, s.meta.Paused, s.meta.Retired, false, feedRetry, otherRetry)
		return localSummary{ID: publicID(id), Title: s.presented.Title, Paused: s.meta.Paused, Retired: s.meta.Retired, Held: s.integrity.Health == "Degraded", Recorded: s.archived, Pending: s.pending, Skipped: s.skipped, HeldRows: s.held, FilterCount: len(s.meta.SkipPatterns), RuleIDs: s.meta.RuleIDs, DownloadAfter: s.meta.DownloadAfter, Episodes: s.rows, Next: s.next, NextAction: nextAction, NextActionKind: actionKind, Integrity: &s.integrity}, nil
	}
	switch req.Action {
	case "list":
		spool := &rssSpool{ctx: ctx, dir: r.config}
		defer spool.close()
		if _, e := io.WriteString(spool, "["); e != nil {
			return e
		}
		first := true
		enc := json.NewEncoder(spool)
		e := visitCatalogueIDs(ctx, r.catalogue, func(id string) error {
			v, e := summary(id, false)
			if e != nil {
				return e
			}
			if !first {
				if _, e = io.WriteString(spool, ","); e != nil {
					return e
				}
			}
			first = false
			return enc.Encode(v)
		})
		if e != nil {
			return e
		}
		if _, e = io.WriteString(spool, "]\n"); e != nil {
			return e
		}
		reader, e := spool.reader()
		if e != nil {
			return e
		}
		_, e = io.Copy(out, reader)
		return e
	case "export":
		if !req.Confirm {
			return errSettings
		}
		spool, e := stageCatalogueOPML(ctx, r.catalogue, "")
		if e != nil {
			return e
		}
		defer spool.close()
		reader, e := spool.reader()
		if e != nil {
			return e
		}
		_, e = io.Copy(out, reader)
		return e
	case "add":
		if e := add(req.Locator); e != nil {
			return e
		}
		return encode(map[string]string{"status": "complete"})
	}
	id, e := resolveCatalogue(ctx, r.catalogue, req.Archive)
	if e != nil {
		return e
	}
	switch req.Action {
	case "reconcile-companions":
		if !req.Confirm {
			return errSettings
		}
		m, e := loadCatalogueMeta(ctx, r.catalogue, id)
		if e != nil {
			return e
		}
		n, e := releaseMigratedCompanions(ctx, r.catalogue, id, m.Generation, m.SourceGeneration)
		if e != nil {
			return e
		}
		return encode(map[string]any{"status": "queued", "count": n})
	case "reconcile-preview", "reconcile-confirm", "rotate":
		return runLocalReconciliation(ctx, r.catalogue, podcastClient(ctx, r.catalogue, client, budget, id), id, req, out)
	case "requalify-plan":
		report, e := planRequalification(ctx, r, id, req.Episode)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
	case "requalify":
		if !req.Confirm {
			return errSettings
		}
		m, e := loadCatalogueMeta(ctx, r.catalogue, id)
		if e != nil {
			return e
		}
		if e = requalifyEpisode(ctx, r, podcastClient(ctx, r.catalogue, client, budget, id), schedulerJob{podcastID: id, episode: req.Episode, generation: m.Generation, sourceGeneration: m.SourceGeneration}); e != nil {
			return e
		}
		return encode(map[string]string{"status": "pending"})
	case "companion-list":
		report, e := listRepairCompanions(ctx, r.catalogue, id, req.After)
		if e != nil {
			return e
		}
		return encode(report)
	case "companion-clone-plan", "companion-clone-confirm":
		report, e := runCompanionClone(ctx, r, id, req, qualifiedRepairExchange, nil)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
	case "companion-repair-plan", "companion-repair-preview", "companion-repair-confirm", "companion-repair-cancel":
		report, e := runLocalCompanionRepair(ctx, r, id, req)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
	case "repair-plan", "repair-preview", "repair-confirm", "repair-cancel":
		report, e := runLocalRepair(ctx, r, client, id, req)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
	case "verify":
		report, e := verifyPodcast(ctx, r, id, req.Episode)
		if e != nil {
			_ = encode(report)
			return e
		}
		return encode(report)
	case "show":
		v, e := summary(id, true)
		if e != nil {
			return e
		}
		return encode(v)
	case "refresh":
		if e = nativeRetryGate(ctx, r.catalogue, id, "feed", time.Now()); e != nil {
			return e
		}
		e = refreshCatalogue(ctx, r, podcastClient(ctx, r.catalogue, client, budget, id), id, nil)
		if e = nativeUpstreamOutcome(ctx, r.catalogue, id, "feed", e, time.Now()); e != nil {
			return e
		}
	case "pause", "resume":
		if _, e = setCataloguePause(ctx, r, id, req.Action == "pause", nil); e != nil {
			return e
		}
	case "unsubscribe", "resubscribe", "date", "filter-add", "filter-remove", "new":
		e = editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool {
			switch req.Action {
			case "unsubscribe", "resubscribe":
				return setRetirement(m, req.Action == "unsubscribe")
			case "date":
				if req.Date == "" {
					m.DownloadAfter = nil
					return true
				}
				date, e := time.Parse("2006-01-02", req.Date)
				if e != nil {
					return false
				}
				m.DownloadAfter = &date
				return true
			case "filter-add":
				if req.Pattern == "" {
					return false
				}
				return m.addRule(req.Pattern)
			case "filter-remove":
				return m.removeRule(req.Rule)
			case "new":
				if !req.Confirm || !validNewLocator(req.Locator) || req.Locator == m.FeedURL {
					return false
				}
				m.Paused = true
				return true
			}
			return false
		})
		if e != nil {
			return e
		}
		if req.Action == "new" {
			if e = add(req.Locator); e != nil {
				return e
			}
		}
	default:
		return errSettings
	}
	return encode(map[string]string{"status": "complete"})
}

// Catalogue-only eligibility hints. The worker still checks the complete
// namespace, identity, current generation/count and actual bytes before unlink.
func deletionEligibility(ctx context.Context, q catalogueQuery, id string, held bool) (string, error) {

	if held {
		return "This podcast needs a look first. Problems shows why.", nil
	}
	var folder, aliases, intents, artwork, claims bool
	e := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM folder_claims f JOIN podcasts p ON p.podcast_id=f.podcast_id WHERE p.podcast_id=?1 AND f.reason='owned' AND f.exact_name=p.folder_name), EXISTS(SELECT 1 FROM folder_aliases a JOIN folder_claims f ON f.claim_key=a.claim_key WHERE f.podcast_id=?1) OR EXISTS(SELECT 1 FROM path_aliases WHERE podcast_id=?1), EXISTS(SELECT 1 FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1), EXISTS(SELECT 1 FROM path_claims pc WHERE pc.podcast_id=?1 AND pc.reason='sidecar' AND NOT EXISTS(SELECT 1 FROM artwork_evidence a WHERE a.podcast_id=pc.podcast_id AND a.claim_key=pc.claim_key)), EXISTS(SELECT 1 FROM path_claims pc LEFT JOIN episodes e ON e.episode_id=pc.episode_id WHERE pc.podcast_id=?1 AND (pc.reason NOT IN ('owned','sidecar') OR (pc.reason='owned' AND (e.phase IS NOT 'archived' OR e.final_sha256 IS NULL))))`, id).Scan(&folder, &aliases, &intents, &artwork, &claims)
	if e != nil {
		return "", e
	}

	var pending bool
	if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artwork_intents WHERE podcast_id=?1) OR EXISTS(SELECT 1 FROM protected_promotions i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1)`, id).Scan(&pending); e != nil {
		return "", e
	}
	if pending {
		return "The download of a cover or episode is unfinished. Let it finish, or look at Problems.", nil
	}

	var repairPending bool
	if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_file_repairs WHERE podcast_id=?)`, id).Scan(&repairPending); e != nil {
		return "", e
	}
	if repairPending {
		return "The repair of an extra is unfinished. Let it finish, or look at Problems.", nil
	}

	switch {
	case folder:
		return "PodCairn can’t be sure that the podcast’s folder is its own, so it does not delete this podcast.", nil
	case aliases:
		return "A folder or file name of this podcast is not unique on every system, so PodCairn does not delete it. Look at Problems.", nil
	case intents:
		return "A download or repair is unfinished. Let it finish, or look at Problems.", nil
	case artwork:
		return "PodCairn has no checksum for the cover and can’t be sure that the file is its own, so it does not delete this podcast.", nil
	case claims:
		return "The podcast’s folder contains files that PodCairn doesn’t know, so it does not delete this podcast. Look at Problems.", nil
	}
	return "", nil
}
