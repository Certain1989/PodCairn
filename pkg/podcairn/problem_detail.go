package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// One row per recorded observation, not necessarily a distinct episode or asset.
// Private locators, paths and observation payloads never enter the view model.
type problemDetailRow struct{ Episode, Asset, Kind, Reason, Link string }
type problemDetail struct {
	liveView
	Meta                       PodcastMeta
	Category                   problemCategory
	Total, Offset              int64
	Rows                       []problemDetailRow
	Next, Previous, Back, CSRF string
}

func problemDetailQuery(issue string) string {
	asset := `SELECT a.asset_id AS key,coalesce(a.episode_id,'') AS episode,a.asset_id AS asset,a.kind AS kind,`
	companion := func(reason, predicate string) string {
		return asset + reason + ` AS reason FROM companion_assets a LEFT JOIN companion_all_verifications v ON v.asset_id=a.asset_id WHERE a.podcast_id=?1 AND a.state='retained' AND ` + predicate
	}
	switch issue {
	case "protected":
		return `SELECT e.episode_id AS key,e.episode_id AS episode,'' AS asset,'episode' AS kind,'Kept, but not in your private RSS' AS reason FROM protected_originals pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=?1 AND e.phase='archived' AND ` + undeliveredOriginalSQL
	case "companion-damaged":
		return companion(`'file-'||v.status`, `v.status!='verified'`)
	case "companion-unchecked":
		return companion(`'Not verified yet'`, `v.asset_id IS NULL`)
	case "companion-stale":
		return companion(`'Verification is due'`, `v.status='verified' AND (v.checked_at<?2 OR v.checked_at>?3)`)
	case "conflict":
		return `SELECT observation_id AS key,coalesce(episode_id,'') AS episode,'' AS asset,'identity' AS kind,CASE reason WHEN '` + damagedEntryReason + `' THEN 'A damaged entry of the feed, left out' ELSE 'This feed entry fits more than one episode, or none for certain' END AS reason FROM observations WHERE podcast_id=?1 AND kind IN ('conflict','unresolved') UNION ALL SELECT identity_sha256,'','','identity','More unclear feed entries than PodCairn records one by one' FROM identity_overflow WHERE podcast_id=?1`
	case "unknown":
		return `SELECT claim_key AS key,'' AS episode,'' AS asset,'path' AS kind,'A file or folder that PodCairn doesn’t know' AS reason FROM path_claims WHERE podcast_id=?1 AND reason IN ('unknown','ambiguous') UNION ALL SELECT exact_name,'','','path','A file or folder name that does not work on every system' FROM path_aliases WHERE podcast_id=?1 AND reason='nonportable-name'`
	case "recovery":
		// UNION ALL preserves overlapping held and repair-phase observations.
		return `SELECT i.txn_id AS key,i.episode_id AS episode,'' AS asset,'episode' AS kind,i.phase AS reason FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1 AND i.phase IN ('repair_preview','repair_approved','repair_exchanged','published_cleanup','repair_cancel_cleanup','repair_abandon_cleanup') UNION ALL
 SELECT i.txn_id,i.episode_id,'','episode','An unfinished step needs a look' FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1 AND i.held_reason IS NOT NULL AND i.held_reason NOT IN ` + mediaProtectionStatesSQL + ` UNION ALL
 SELECT pr.episode_id,pr.episode_id,'','episode',CASE WHEN pr.restored=0 THEN 'An episode is being moved into the podcast’s folder' ELSE 'This step was unfinished when the backup was made' END FROM protected_promotions pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=?1 UNION ALL
 SELECT i.declaration_id,coalesce(d.episode_id,''),coalesce(d.current_id,''),d.kind,'An interrupted download is being cleaned up' FROM companion_file_intents i JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE i.podcast_id=?1 AND i.restored=1 UNION ALL
 SELECT r.txn_id,coalesce(a.episode_id,''),r.asset_id,a.kind,'A repair is being finished' FROM companion_file_repairs r JOIN companion_assets a ON a.asset_id=r.asset_id WHERE r.podcast_id=?1`
	case "incomplete":
		return asset + `CASE WHEN a.state='pending' AND ` + goneAnswerSQL("?1", problemExtra, "a.asset_id", "a.failure_state") + ` THEN 'extra-unavailable' ELSE 'extra-'||a.state END AS reason FROM companion_assets a WHERE a.podcast_id=?1 AND a.state!='retained' AND NOT (a.state='pending' AND a.failures=0) AND NOT ` + missingNoteImageSQL("a") + ` AND a.asset_id NOT IN ` + settledExtrasSQL("?1") + ` UNION ALL
 SELECT podcast_id,'','','declaration','The feed names more extras than PodCairn records' FROM companion_limits WHERE podcast_id=?1 UNION ALL
 SELECT d.declaration_id,coalesce(d.episode_id,''),d.current_id,d.kind,'Will be fetched again' FROM companion_declarations d JOIN podcasts p ON p.podcast_id=d.podcast_id WHERE d.podcast_id=?1 AND d.current_id IS NOT NULL AND d.retry_at>0 AND d.kind!='note-image' AND d.source_generation=p.source_generation AND d.generation=p.generation UNION ALL
 SELECT fingerprint,episode_id,'','declaration','Not recorded one by one, because the episode has too many' FROM companion_overflow WHERE podcast_id=?1 UNION ALL
 SELECT d.declaration_id,coalesce(d.episode_id,''),d.current_id,d.kind,'A correction file that belongs to no archived recording'` + unmatchedWavPackFrom + ` UNION ALL
 SELECT i.declaration_id,coalesce(d.episode_id,''),coalesce(d.current_id,''),d.kind,'An interrupted download is being cleaned up' FROM companion_file_intents i JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE i.podcast_id=?1 AND i.restored=1 UNION ALL
 SELECT r.txn_id,coalesce(a.episode_id,''),r.asset_id,a.kind,'A repair is being finished' FROM companion_file_repairs r JOIN companion_assets a ON a.asset_id=r.asset_id WHERE r.podcast_id=?1 UNION ALL ` + companion(`'file-'||v.status`, `v.status!='verified'`)
	}
	return ""
}

func problemDetailLink(slug, issue string, offset int64) string {
	q := url.Values{"archive": {slug}, "issue": {issue}}
	if offset > 0 {
		q.Set("offset", strconv.FormatInt(offset, 10))
	}
	return "/problems?" + q.Encode()
}

func parseProblemOffset(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	n, e := strconv.ParseInt(s, 10, 64)
	if e != nil || n < 0 || n%problemPageSize != 0 || n > int64(^uint64(0)>>1)-problemPageSize {
		return 0, errSettings
	}
	return n, nil
}

func readProblemDetail(ctx context.Context, app *App, slug, issue string, offset int64) (problemDetail, error) {
	v := problemDetail{liveView: newLiveView(false), Offset: offset, Back: problemLink(issue, "")}
	query := problemDetailQuery(issue)
	if query == "" || !strings.HasPrefix(slug, "p-") || !validRootBinding(strings.TrimPrefix(slug, "p-")) || offset < 0 {
		return v, errSettings
	}
	for _, k := range problemCategories {
		if k.Key == issue {
			v.Category = k
			break
		}
	}
	c := app.Roots.catalogue
	id, e := resolveCatalogue(ctx, c, slug)
	if e != nil {
		return v, e
	}
	return captureStable(ctx, c, func(ctx context.Context, capture *managementCapture) (problemDetail, error) {
		return captureProblemDetail(ctx, capture, app, v, query, id, slug, issue, offset)
	})
}

func captureProblemDetail(ctx context.Context, capture *managementCapture, app *App, v problemDetail, query, id, slug, issue string, offset int64) (problemDetail, error) {
	p, e := readProblemArchive(ctx, app, capture, id, v.Observed, true)
	if e != nil {
		return v, e
	}
	v.Meta = p.Meta
	args := []any{id, catalogueDeadline(v.Observed.Add(-p.Integrity.Fresh)), v.Observed.UnixMilli()}
	// The CTE binds consistent parameter positions for every branch.
	base := `WITH bounds AS (SELECT ?1,?2,?3), detail AS (` + query + `) `
	e = capture.read(ctx, func(q *sql.Conn) error {
		if e := q.QueryRowContext(ctx, base+`SELECT count(*) FROM detail`, args...).Scan(&v.Total); e != nil {
			return e
		}
		if n := p.count(issue); v.Total != int64(n) {
			slog.Warn("a list of problems does not match its number", "issue", issue, "listed", v.Total, "counted", n)
		}
		rows, e := q.QueryContext(ctx, base+`SELECT episode,asset,kind,reason FROM detail ORDER BY kind,key,reason LIMIT ?4 OFFSET ?5`, append(args, problemPageSize, offset)...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var r problemDetailRow
			if e = rows.Scan(&r.Episode, &r.Asset, &r.Kind, &r.Reason); e != nil {
				return e
			}
			if r.Episode != "" && !validRootBinding(r.Episode) || r.Asset != "" && !validCompanionID(r.Asset) {
				return errCatalogue
			}
			r.Link = "/podcasts/" + slug
			if r.Episode != "" {
				r.Link += "/episode/" + r.Episode
				if r.Asset != "" {
					r.Link += "?asset=" + r.Asset
				}
			}
			v.Rows = append(v.Rows, r)
		}
		return rows.Err()
	})
	if e != nil {
		return v, e
	}
	if e = capture.check(ctx); e != nil {
		return v, e
	}
	if offset > 0 {
		v.Previous = problemDetailLink(slug, issue, offset-problemPageSize)
	}
	if offset+int64(len(v.Rows)) < v.Total {
		v.Next = problemDetailLink(slug, issue, offset+problemPageSize)
	}
	return v, nil
}

func (app *App) handleProblemDetail(w http.ResponseWriter, r *http.Request, q url.Values) {
	for k, v := range q {
		if (k != "archive" && k != "issue" && k != "offset") || len(v) != 1 {
			http.Error(w, "This page of the details doesn’t exist.", 400)
			return
		}
	}
	offset, e := parseProblemOffset(q.Get("offset"))
	if e != nil {
		http.Error(w, "This page of the details doesn’t exist.", 400)
		return
	}
	v, e := readProblemDetail(r.Context(), app, q.Get("archive"), q.Get("issue"), offset)
	if e != nil {
		switch {
		case errors.Is(e, errSettings):
			http.Error(w, "This page of the details doesn’t exist.", 400)
		case errors.Is(e, errArchiveNotFound):
			http.NotFound(w, r)
		default:
			slog.Warn("details of a problem not shown", "issue", q.Get("issue"), "reason", failureReason(e))
			app.unavailablePage(w, r, "The details could not be read.")
		}
		return
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "problem_detail.html", v)
}
