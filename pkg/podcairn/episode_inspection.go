package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const inspectionPageSize = 20

const currentMaterialSQL = `EXISTS(SELECT 1 FROM companion_declarations d WHERE d.current_id=a.asset_id) OR NOT EXISTS(SELECT 1 FROM companion_version_links v WHERE v.asset_id=a.asset_id)`

type inspectedMaterial struct {
	ID, Kind, Role, State, Integrity, Version, Digest, Parent, Note, NoteState, Distribution, Selection string
	Size                                                                                                int64
	body                                                                                                []byte
	deliverable, structured                                                                             bool
	Checked                                                                                             time.Time
}
type materialSummary struct {
	Kind                                                 string
	Declarations, Pending, Retained, Historical, Damaged int
}
type episodeInspection struct {
	liveView
	CSRF, ID, Title, Author, Publisher, Description, Phase, Availability, Integrity, Format, Protection, Digest, HashOrigin, RSSState, Intent, Next, Back, Return string
	Meta                                                                                                                                                          PodcastMeta
	Length                                                                                                                                                        string
	Size                                                                                                                                                          int64
	ServerType                                                                                                                                                    string
	Withdrawn, ServerDate, Received, Published, Archived, FirstSeen, Checked                                                                                      time.Time
	CanVerify, CanRequalify, AssetFiltered, HasGrant                                                                                                              bool
	HeldReason, HeldCode                                                                                                                                          string
	Findings                                                                                                                                                      []string
	Copy                                                                                                                                                          *deliveryCopyView
	Overflow                                                                                                                                                      int
	Materials                                                                                                                                                     []inspectedMaterial
	Recordings                                                                                                                                                    []episodeRecording
	OtherVersions                                                                                                                                                 int
	Change                                                                                                                                                        *audioChangeView
	Summary                                                                                                                                                       []materialSummary
}

// deliveryCopyView describes the repaired copy that apps get of a damaged
// original.
type deliveryCopyView struct {
	Size, LeftOut int64
	Length, Lost  string
}

// readDeliveryCopy returns the copy, or why there is none.
func readDeliveryCopy(ctx context.Context, q catalogueQuery, episode, digest, protection string) (*deliveryCopyView, string, error) {
	var outcome copyOutcome
	var v deliveryCopyView
	var length, lost int64
	e := q.QueryRowContext(ctx, `SELECT outcome,coalesce(size,0),coalesce(left_out,0),coalesce(duration,0),coalesce(lost,0) FROM delivery_copies WHERE episode_id=? AND original=?`, episode, digest).Scan(&outcome, &v.Size, &v.LeftOut, &length, &lost)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return nil, "", e
	}
	switch {
	case outcome == copyReady:
		v.Length = playingTime(length)
		if lost > 0 {
			v.Lost = lostSeconds(lost)
		}
		return &v, "", nil
	case outcome == copyUnrepairable:
		return nil, "Not offered: the original did not pass every check, and it could not be repaired", nil
	case outcome == copyUndecoded:
		return nil, "Not offered: the audio could not be played through to its end", nil
	case protection == unprovenTransferReason:
		return nil, "Not offered: the original may be incomplete", nil
	}
	return nil, "Not offered yet: the original did not pass every check; PodCairn tries to repair a copy for apps", nil
}

// The read-only management view reports catalogue evidence, not successful
// consumer admission. Actual RSS still performs its normal live file proofs.
func readEpisodeInspection(ctx context.Context, c *catalogue, podcast, episode, after string, assets ...string) (episodeInspection, error) {
	var v episodeInspection
	if !validRootBinding(episode) || after != "" && (len(after) != 64 || strings.Trim(after, "0123456789abcdef") != "") {
		return v, errSettings
	}
	asset := ""
	if len(assets) > 0 {
		asset = assets[0]
	}
	if asset != "" && (!validCompanionID(asset) || after != "") {
		return v, errSettings
	}
	return captureStable(ctx, c, func(ctx context.Context, capture *managementCapture) (episodeInspection, error) {
		return captureEpisodeInspection(ctx, capture, podcast, episode, after, asset)
	})
}

func captureEpisodeInspection(ctx context.Context, capture *managementCapture, podcast, episode, after, asset string) (episodeInspection, error) {
	var v episodeInspection
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	v.ID, v.liveView = episode, newLiveView(false)
	v.AssetFiltered = asset != ""
	m, e := capture.metadata(ctx, podcast)
	if e != nil {
		return v, e
	}
	v.Meta = publicMeta(m)
	var title, author, publisher, description, code, name string
	var firstSeen int64
	var checked, archived sql.NullInt64
	var duration int64
	var published publicationDate
	var eligibleForSelection bool
	e = capture.read(ctx, func(q *sql.Conn) error {
		var enabled, archiveScope, downloading, eligible bool
		e = q.QueryRowContext(ctx, `SELECT `+publisherDisplayTitleSQL+`,e.author,e.publisher,`+publisherDisplayDescriptionSQL+`,e.published,e.published_subms,e.first_seen,e.archived_at,coalesce(e.final_duration,0),e.checked_at,e.phase,e.availability,`+integrityBucket()+`,coalesce(e.format,''),coalesce(n.exact_name,''),coalesce(e.final_size,0),coalesce(e.final_sha256,''),coalesce(e.hash_origin,''),coalesce(pr.reason,''),coalesce(e.error_code,''),coalesce(i.phase,''),EXISTS(SELECT 1 FROM rss_global) AND EXISTS(SELECT 1 FROM rss_podcasts rp WHERE rp.podcast_id=p.podcast_id),(`+rssOpenScopeSQL+`),`+mediaProtectionIncompleteSQL+`, (n.episode_id IS NOT NULL AND `+rssEpisodeSQL+`),EXISTS(SELECT 1 FROM rss_grants g WHERE g.podcast_id=p.podcast_id AND g.restore_pending=0) FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN intents i ON i.episode_id=e.episode_id LEFT JOIN protected_originals pr ON pr.episode_id=e.episode_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=? AND e.episode_id=?`, catalogueDeadline(v.Observed.Add(-capture.c.freshness())), v.Observed.UnixMilli(), podcast, episode).Scan(&title, &author, &publisher, &description, &published.ms, &published.subms, &firstSeen, &archived, &duration, &checked, &v.Phase, &v.Availability, &v.Integrity, &v.Format, &name, &v.Size, &v.Digest, &v.HashOrigin, &v.Protection, &code, &v.Intent, &enabled, &archiveScope, &downloading, &eligible, &v.HasGrant)
		if e != nil {
			return e
		}
		v.Published = published.Time()
		v.FirstSeen = time.UnixMilli(firstSeen).UTC()
		v.Checked = catalogueTime(checked)
		v.Archived = catalogueTime(archived)
		v.Length = playingTime(duration)
		v.CanVerify = v.Phase == "archived" && !m.Deleting
		v.CanRequalify = v.Phase == "held" && requalifiable(code) && !m.Deleting
		if v.Phase == "held" {
			v.HeldCode = code
			if requalifiable(code) {
				v.HeldReason = requalReason(code)
			}
		}
		var gone, received sql.NullInt64
		if e = q.QueryRowContext(ctx, `SELECT (SELECT noticed_at FROM feed_absences WHERE episode_id=?)`, episode).Scan(&gone); e != nil {
			return e
		}
		var kind, modified string
		if e = q.QueryRowContext(ctx, `SELECT received_at,coalesce(content_type,''),coalesce(last_modified,'') FROM media_receipts WHERE episode_id=? AND sha256=?`, episode, v.Digest).Scan(&received, &kind, &modified); e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		v.ServerType, v.ServerDate = shownReceipt(kind, modified)
		v.Received = catalogueTime(received)
		if v.Availability == "absent" {
			v.Withdrawn = catalogueTime(gone)
		}
		if v.Phase == "archived" || v.Phase == "held" {
			if v.Findings, e = readMediaFindings(ctx, q, episode); e != nil {
				return e
			}
		}
		withheld := ""
		if v.Protection != "" && v.Phase == "archived" {
			if v.Copy, withheld, e = readDeliveryCopy(ctx, q, episode, v.Digest, v.Protection); e != nil {
				return e
			}
		}
		switch {
		case !enabled:
			v.RSSState = "Turned off"
		case !archiveScope:
			v.RSSState = "Not offered: the podcast needs a look first"
		case withheld != "":
			v.RSSState = withheld
		case v.Phase != "archived":
			v.RSSState = "Not offered yet: the audio is not archived"
		case !eligible || !validQualifiedMedia(v.Format, name):
			v.RSSState = "Not offered: the file needs a look first"
		default:
			v.RSSState = "Can be offered; checked once more when an app asks for it"
			if v.Copy != nil {
				v.RSSState = "Can be offered as a repaired copy; checked once more when an app asks for it"
			}
			if downloading {
				v.RSSState += ". PodCairn is downloading something for this podcast right now, and apps have to wait for that"
			}
			eligibleForSelection = true
		}
		if v.Recordings, v.OtherVersions, e = readEpisodeRecordings(ctx, q, &m, podcast, episode); e != nil {
			return e
		}
		if v.Change, e = readAudioChange(ctx, q, podcast, episode); e != nil {
			return e
		}
		// Fixed kinds are the supported inventory vocabulary, not a row cap.
		// Historical versions are counted separately from declarations and current assets.
		for _, kind := range []string{"artwork", "chapters", "chapter-art", "transcript", "audio", "notes", "wavpack-correction"} {
			s := materialSummary{Kind: kind}
			if e = q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(d.current_id IS NULL OR d.retry_at>0),0) FROM companion_declarations d WHERE d.podcast_id=? AND d.episode_id=? AND d.kind=? AND d.source_generation=? AND d.generation=?`, podcast, episode, kind, m.SourceGeneration, m.Generation).Scan(&s.Declarations, &s.Pending); e != nil {
				return e
			}
			if e = q.QueryRowContext(ctx, `SELECT coalesce(sum(a.state='retained'),0),coalesce(sum(a.state='retained' AND NOT (`+currentMaterialSQL+`)),0),coalesce(sum(a.state='retained' AND NOT (`+companionIntegritySQL("a")+`)),0) FROM companion_assets a WHERE a.podcast_id=? AND a.episode_id=? AND a.kind=?`, podcast, episode, kind).Scan(&s.Retained, &s.Historical, &s.Damaged); e != nil {
				return e
			}
			v.Summary = append(v.Summary, s)
		}
		if e = q.QueryRowContext(ctx, `SELECT count(*) FROM companion_overflow WHERE podcast_id=? AND episode_id=?`, podcast, episode).Scan(&v.Overflow); e != nil {
			return e
		}
		rows, e := q.QueryContext(ctx, `SELECT a.asset_id,a.kind,`+companionRoleSQL("a")+`,a.state,coalesce(f.size,length(a.body),0),coalesce(a.sha256,''),coalesce(a.parent_id,''),coalesce(cv.status, bv.status,''),coalesce(cv.checked_at,bv.checked_at),(`+currentMaterialSQL+`),`+deliverableCompanionSQL("a")+`,a.mime=?,CASE WHEN a.kind='notes' AND a.state='retained' AND length(a.body)<=? THEN a.body END FROM companion_assets a LEFT JOIN companion_files f ON f.asset_id=a.asset_id LEFT JOIN companion_verifications bv ON bv.asset_id=a.asset_id LEFT JOIN companion_file_observations cv ON cv.asset_id=a.asset_id WHERE a.podcast_id=? AND a.episode_id=? AND a.asset_id>? AND (?='' OR a.asset_id=?) ORDER BY a.asset_id LIMIT ?`, publisherMetadataMIME, maxMediaNoteBytes, podcast, episode, after, asset, asset, inspectionPageSize+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if len(v.Materials) == inspectionPageSize {
				v.Next = v.Materials[len(v.Materials)-1].ID
				break
			}
			var a inspectedMaterial
			var checked sql.NullInt64
			var preferred, deliverable bool
			var note []byte
			if e = rows.Scan(&a.ID, &a.Kind, &a.Role, &a.State, &a.Size, &a.Digest, &a.Parent, &a.Integrity, &checked, &preferred, &deliverable, &a.structured, &note); e != nil {
				return e
			}
			a.Checked = catalogueTime(checked)
			if a.Integrity == "" {
				a.Integrity = "Not checked"
			}
			if !deliverable && (a.Integrity == "verified" || a.Integrity == "Not checked") {
				a.Integrity = "Recovery pending"
			}
			if a.State == "retained" && preferred {
				a.Version = "Newest kept"
			} else if a.State == "retained" {
				a.Version = "Older version"
			}
			if a.Kind == "wavpack-correction" {
				a.NoteState = "Correction file, kept privately"
			}
			a.deliverable, a.body = deliverable, note
			v.Materials = append(v.Materials, a)
		}
		return rows.Err()
	})
	if e != nil {
		return v, e
	}
	if asset != "" && len(v.Materials) == 0 {
		return v, sql.ErrNoRows
	}
	selected := make(map[string]bool, len(v.Materials))
	if eligibleForSelection && len(v.Materials) > 0 {
		ids := make([]string, len(v.Materials))
		for i, a := range v.Materials {
			ids[i] = a.ID
		}
		if e = visitCompanionRSSRefs(ctx, capture, podcast, []string{episode}, func(page []companionRSSRow) error {
			for _, row := range page {
				selected[row.ref.id] = true
			}
			return nil
		}, ids); e != nil {
			return episodeInspection{}, e
		}
	}
	v.Title = episodeLabel(&m, &EpisodeEntry{Title: title})
	v.Author = publicTextContext(ctx, &m, author, "")
	v.Publisher = publicTextContext(ctx, &m, publisher, "")
	v.Description = inspectionNote(ctx, &m, []byte(description))
	for i := range v.Materials {
		a := &v.Materials[i]
		switch {
		case a.Kind == "wavpack-correction":
			a.Distribution = "Never offered on its own"
		case a.State != "retained":
			a.Distribution = "The original is not kept"
		case !a.deliverable:
			a.Distribution = "Not offered: the file needs a look first"
		case !eligibleForSelection:
			a.Distribution = v.RSSState
		default:
			a.Distribution = "Can be offered; checked once more when an app asks for it"
			if a.Integrity == "unreadable" {
				a.Distribution = "Offered whenever the file can be read; the last verification could not read it"
			}
			if !v.HasGrant {
				a.Distribution += ". No login exists yet"
			}
		}
		if eligibleForSelection && a.State == "retained" && a.deliverable {
			switch {
			case a.Kind == "wavpack-correction":
				a.Selection = "Not offered on its own"
			case a.Kind == audioKind:
				a.Selection = "Offered as another version of this episode"
			case a.Kind == noteImageKind:
				a.Selection = "Shown inside the show notes"
			case a.Kind == "chapter-art":
				a.Selection = "Offered together with its chapters"
			case selected[a.ID]:
				a.Selection = "First choice for this episode"
				if a.structured {
					a.Selection += "; its details are in the feed, not offered as a file"
				}
			case a.Kind == "artwork":
				a.Selection = "Kept; the feed no longer uses this picture"
			default:
				a.Selection = "Not the first choice; may be used if another one fails"
			}
		}
		if a.Kind == "notes" && a.State == "retained" {
			a.NoteState = "Kept; the text can’t be shown safely"
			if a.deliverable && len(a.body) > 0 {
				if catalogueDigest(a.body) != a.Digest {
					a.Integrity = "mismatch"
					a.Distribution = "Not offered: the stored text no longer matches its checksum"
					a.Selection = ""
				} else {
					if a.structured || a.Role == "metadata" {
						a.Note = inspectionPublisherMetadata(ctx, &m, a.body)
					} else {
						a.Note = inspectionNote(ctx, &m, a.body)
					}
					if a.Note != "" {
						a.NoteState = "Text only; links and formatting are left out"
						if a.structured || a.Role == "metadata" {
							a.NoteState = "Details only; addresses are left out"
						}
					}
				}
			}
		}
		a.body = nil
	}
	if e = capture.check(ctx); e != nil {
		return episodeInspection{}, e
	}
	return v, nil
}

// Apply the existing formatted note qualification before reducing it to
// inert text. Never turn arbitrary publisher markup into template.HTML.
func inspectionNote(ctx context.Context, m *PodcastMeta, b []byte) string {
	p := passthroughMetadata{ctx: ctx, meta: m}
	if !strings.ContainsAny(string(b), "<>") {
		if p.notes(string(b)) {
			return string(b)
		}
		return ""
	}
	qualified, e := publisherNoteHTML(&p, b)
	if e != nil {
		return ""
	}
	text, e := publisherPlainText(ctx, []byte(qualified), 6*maxMediaNoteBytes, 1<<20)
	if e != nil || !p.notes(text) {
		return ""
	}
	return text
}

// Only literal fields from the same qualified metadata projection used by
// RSS are displayed. No raw publisher JSON, URL attributes or active markup.
func inspectionPublisherMetadata(ctx context.Context, m *PodcastMeta, raw []byte) string {
	if m.MetadataContextRestricted {
		return ""
	}
	p := passthroughMetadata{ctx: ctx, meta: m}
	b, e := qualifyPublisherMetadata(&p, raw, false)
	if e != nil {
		return ""
	}
	var elements []publisherElement
	if json.Unmarshal(b, &elements) != nil {
		return ""
	}
	var out []string
	var visit func(publisherElement)
	visit = func(el publisherElement) {
		tag, _, _, link := publisherMetadataRule(el.Name, false)
		if tag == "" || link {
			return
		}
		for _, a := range el.Attr {
			if tag == "itunes:category" && a.Name.Local == "text" && !noteLink.MatchString(a.Value) {
				out = append(out, tag+": "+a.Value)
			}
		}
		for _, part := range el.Parts {
			if part.Element != nil {
				visit(*part.Element)
			} else if strings.TrimSpace(part.Text) != "" && !noteLink.MatchString(part.Text) {
				out = append(out, tag+": "+part.Text)
			}
		}
	}
	for _, el := range elements {
		visit(el)
	}
	return strings.Join(out, "\n")
}

func (app *App) handleEpisodeInspection(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	c := app.Roots.catalogue
	id, e := resolveCatalogue(r.Context(), c, r.PathValue("slug"))
	if e != nil {
		if errors.Is(e, errArchiveNotFound) {
			http.NotFound(w, r)
		} else {
			app.unavailablePage(w, r, "The podcast could not be read.")
		}
		return
	}
	query, parseErr := url.ParseQuery(r.URL.RawQuery)
	if parseErr != nil || len(query) > 3 || len(query["after"]) > 1 || len(query["return"]) > 1 || len(query["asset"]) > 1 {
		http.Error(w, "This page of the episode doesn’t exist.", 400)
		return
	}
	for key := range query {
		if key != "after" && key != "return" && key != "asset" {
			http.Error(w, "This page of the episode doesn’t exist.", 400)
			return
		}
	}
	var back, returnQuery string
	if raw := query.Get("return"); raw != "" {
		values, e := url.ParseQuery(raw)
		if e != nil {
			http.Error(w, badRequestText, 400)
			return
		}
		f, e := parseExplorer(values)
		if e != nil {
			http.Error(w, badRequestText, 400)
			return
		}
		returnQuery = f.values().Encode()
		back = f.link()
	}
	v, e := readEpisodeInspection(r.Context(), c, id, r.PathValue("episode"), query.Get("after"), query.Get("asset"))
	if e != nil {
		switch {
		case errors.Is(e, sql.ErrNoRows):
			http.NotFound(w, r)
		case errors.Is(e, errSettings):
			http.Error(w, "This page of the episode doesn’t exist.", 400)
		default:
			app.unavailablePage(w, r, "The episode could not be read.")
		}
		return
	}
	v.Back, v.Return = back, returnQuery
	v.CSRF = csrfToken(r)
	app.render(w, r, "episode.html", v)
}
