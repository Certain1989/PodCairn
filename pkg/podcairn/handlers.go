package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type App struct {
	rss             *rssDelivery
	Roots           *archiveRoots
	DataDir         string
	Client          HTTPClient
	Tmpl            map[string]*template.Template
	DownloadWorkers int
	Heartbeat       *PollHeartbeat
	scheduler       *legacyScheduler
	coverSlots      chan struct{}
	pageBusy        atomic.Bool
	filterPreviews  filterPreviewStore
	activity        acquisitionActivity
	bulk            bulkSessions
}
type PodcastView struct {
	Meta                              PodcastMeta
	TotalEpisodes, DownloadedEpisodes int
	LastActivity                      time.Time
	Polled, Failed, Held              bool
	Integrity                         *archiveStatus
	Deletion                          string
	Acquisition                       string
	Labels                            []adminLabel
}
type EpisodeView struct {
	Title, State    string
	InspectionID    string `json:",omitempty"`
	PubDate         time.Time
	FileSize        int64
	ID              string `json:",omitempty"`
	CheckedAt       time.Time
	RequalifyID     string `json:",omitempty"`
	ProtectedReason string `json:",omitempty"`
	HoldReason      string `json:",omitempty"`
	RepairState     string `json:",omitempty"`
}
type PodcastDetailView struct {
	CSRF                                               string
	Meta                                               PodcastMeta
	TotalEpisodes, DownloadedEpisodes, SkippedEpisodes int
	Episodes                                           []EpisodeView
	Next, Previous                                     string
	FirstRow, LastRow                                  int
	Acquisition                                        string
	OlderPage                                          bool
	CanDelete                                          bool
	CatalogueVersion                                   int
	DeletionBlock                                      string
	Deletion                                           string
	Integrity                                          *archiveStatus
}
type HomeData struct {
	CSRF            string
	Podcasts        []PodcastView
	Retired         []PodcastView
	Next, FirstPage string
	NextURL         string
	Labels          []labelOption
	Label           string
}
type JobData struct {
	CSRF, State, Back, ID, Kind, Summary string
	Cancellable                          bool
}
type AcceptedData struct {
	CSRF, Back, Kind string
	Jobs             []string
	Cancellable      bool
}
type AddData struct {
	CSRF, Error, Success string
	Jobs                 []string
	Cancellable          bool
}

func publicID(slug string) string {
	sum := sha256.Sum256([]byte(slug))
	return "p-" + hex.EncodeToString(sum[:16])
}
func resolveArchive(dataDir, id string) (string, error) {
	names, err := archiveNames(dataDir)
	if err != nil {
		return "", err
	}
	var slug string
	for _, n := range names {
		if publicID(n.slug) == id {
			if n.ambiguous || slug != "" {
				return "", errOccupied
			}
			slug = n.slug
		}
	}
	if slug == "" {
		return "", errArchiveNotFound
	}
	return slug, nil
}
func (app *App) resolve(w http.ResponseWriter, r *http.Request) (string, bool) {
	var slug string
	var err error
	if app.Roots != nil {
		slug, err = resolveCatalogue(r.Context(), app.Roots.catalogue, r.PathValue("slug"))
	} else {
		slug, err = resolveArchive(app.DataDir, r.PathValue("slug"))
	}
	switch err {
	case nil:
		// An authenticated, CSRF-checked management mutation has priority
		// over a long RSS assembly for the same podcast. No stream already
		// admitted for transmission is cancelled by this operation.
		if r.Method == http.MethodPost && app.rss != nil {
			app.rss.interruptAssembly(r.Context(), slug)
		}
		return slug, true
	case errArchiveNotFound:
		http.NotFound(w, r)
	case errOccupied:
		http.Error(w, "ambiguous archive held", 409)
	default:
		http.Error(w, "archive unavailable", 503)
	}
	return "", false
}

// At most one expensive page/index/export operation, independent of the
// authentication slots, lightweight controls and image admission.
func (app *App) expensivePage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !app.pageBusy.CompareAndSwap(false, true) {
			http.Error(w, "archive view busy; retry", 429)
			return
		}
		defer app.pageBusy.Store(false)
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

// A complete native export is not a paginated management document. Keep the
// existing single expensive-operation slot, but let actual progress and
// request/service cancellation bound assembly instead of the page deadline.
func (app *App) expensiveExport(next http.HandlerFunc) http.HandlerFunc {
	if app.Roots == nil {
		return app.expensivePage(next)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !app.pageBusy.CompareAndSwap(false, true) {
			http.Error(w, "archive view busy; retry", 429)
			return
		}
		defer app.pageBusy.Store(false)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if app.rss != nil {
			stop := context.AfterFunc(app.rss.ctx, cancel)
			defer stop()
		}
		rc := http.NewResponseController(w)
		if e := rc.SetWriteDeadline(time.Time{}); e != nil && !errors.Is(e, http.ErrNotSupported) {
			http.Error(w, "complete OPML unavailable", 503)
			return
		}
		// The same idle-bounded writer used for complete native RSS responses
		// bounds transmission (including errors); assembly has sent no bytes.
		next(&opmlStreamWriter{rssStreamWriter{ResponseWriter: w, controller: rc, ctx: ctx}}, r.WithContext(ctx))
	}
}

type opmlStreamWriter struct{ rssStreamWriter }

func (w *opmlStreamWriter) WriteHeader(code int) {
	// A cancelled assembly must not turn into net/http's implicit empty
	// success response. Bound even the error-header write after cancellation.
	if code < 400 && w.ctx.Err() != nil {
		w.Header().Del("Content-Length")
		w.Header().Del("Content-Disposition")
		code = http.StatusServiceUnavailable
	}
	if e := w.controller.SetWriteDeadline(time.Now().Add(10 * time.Second)); e == nil || errors.Is(e, http.ErrNotSupported) {
		w.ResponseWriter.WriteHeader(code)
	}
}

func publicMeta(m PodcastMeta) PodcastMeta {
	author := publicText(&m, m.Author, "")
	return PodcastMeta{Slug: publicID(m.Slug), Title: podcastLabel(&m), Author: author, Paused: m.Paused, Retired: m.Retired, Deleting: m.Deleting, Generation: m.Generation, DownloadAfter: m.DownloadAfter, SkipPatterns: make([]string, len(m.SkipPatterns))}
}

// Read an internally consistent pair for redaction. A concurrent generation
// change cannot remove a locator from only half of the display snapshot.
func readViewSnapshot(dataDir, slug string) (*PodcastMeta, *EpisodeIndex, error) {
	unlock, ok := tryLockPodcast(slug)
	if !ok {
		return nil, nil, errWriterBusy
	}
	defer unlock()
	dir := PodcastDir(dataDir, slug)
	m, err := LoadMeta(dir)
	if err != nil {
		return nil, nil, err
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		return nil, nil, err
	}
	return m, idx, nil
}
func heldState(ep EpisodeEntry) string {
	if ep.ReservedFilename != "" || ep.HeldReason == "publication-uncertain" {
		return "Held — unresolved publication"
	}
	if ep.HeldReason == "identity-conflict" || ep.HeldReason == "legacy-guid-provenance-uncertain" {
		return "Held — ambiguous identity"
	}
	return "Held"
}
func (app *App) handleHome(w http.ResponseWriter, r *http.Request) {
	if app.Roots != nil {
		app.catalogueHome(w, r)
		return
	}
	if r.URL.RawQuery != "" {
		http.Error(w, "unexpected query", 400)
		return
	}
	list, err := ListPodcasts(app.DataDir)
	if err != nil {
		http.Error(w, "archive unavailable", 503)
		return
	}
	app.Heartbeat.RetainPodcasts(list)
	var views []PodcastView
	for _, p := range list {
		if r.Context().Err() != nil {
			http.Error(w, "archive view incomplete", 503)
			return
		}
		v := PodcastView{Failed: app.Heartbeat.Failed(p.Slug), Held: p.Invalid}
		v.LastActivity, v.Polled = app.Heartbeat.LastPolled(p.Slug)
		if !v.Polled {
			v.LastActivity = p.LastChangedAt
		}
		var idx *EpisodeIndex
		var e error
		if p.Invalid {
			e = errLegacyState
		} else {
			var snapshot *PodcastMeta
			snapshot, idx, e = readViewSnapshot(app.DataDir, p.Slug)
			if e == nil {
				p = *snapshot
			}
		}
		if e != nil {
			v.Held = true
		} else {
			classifyMetadata(&p, idx)
			v.TotalEpisodes = len(idx.Episodes)
			for _, ep := range idx.Episodes {
				if ep.HeldReason != "" || ep.ReservedFilename != "" {
					v.Held = true
				}
				if ep.Filename != "" {
					v.DownloadedEpisodes++
				}
			}
		}
		v.Meta = publicMeta(p)
		views = append(views, v)
	}
	app.render(w, r, "home.html", HomeData{CSRF: csrfToken(r), Podcasts: views})
}
func (app *App) handlePodcast(w http.ResponseWriter, r *http.Request) {
	if app.Roots != nil {
		app.catalogueDetail(w, r)
		return
	}
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	m, idx, err := readViewSnapshot(app.DataDir, slug)
	if err != nil {
		http.Error(w, "archive index missing or invalid; held", 409)
		return
	}
	classifyMetadata(m, idx)
	v := PodcastDetailView{CSRF: csrfToken(r), Meta: publicMeta(*m), TotalEpisodes: len(idx.Episodes)}
	slices.SortFunc(idx.Episodes, func(a, b EpisodeEntry) int { return b.PubDate.Compare(a.PubDate) })
	for _, ep := range idx.Episodes {
		state := "Pending"
		switch {
		case ep.Filename != "":
			state = "Recorded (unverified)"
			v.DownloadedEpisodes++
		case ep.HeldReason != "" || ep.ConfirmedGeneration == nil || *ep.ConfirmedGeneration != m.SourceGeneration:
			state = heldState(ep)
		case ep.Skipped:
			state = "Skipped"
			v.SkippedEpisodes++
		}
		if len(v.Episodes) < 500 {
			v.Episodes = append(v.Episodes, EpisodeView{Title: episodeLabel(m, &ep), State: state, PubDate: ep.PubDate, FileSize: ep.FileSize})
		}
	}
	app.render(w, r, "podcast.html", v)
}
func (app *App) handleAddPage(w http.ResponseWriter, r *http.Request) {
	app.render(w, r, "add.html", AddData{CSRF: csrfToken(r)})
}
func (app *App) enqueue(w http.ResponseWriter, r *http.Request, jobs []legacyJob) {
	ids, err := app.scheduler.enqueue(jobs)
	if err != nil {
		message := "queue busy"
		if r.PathValue("slug") != "" && field(r, "mode") == "new" {
			message = "New subscription not queued; original archive was paused. Review archive state."
		}
		http.Error(w, message, 503)
		return
	}
	if inlineAction(r) {
		kind := jobs[0].kind
		writeManagementJSON(w, http.StatusAccepted, managementReply{Jobs: ids, Kind: kind})
		return
	}
	if len(jobs) > 0 && (jobs[0].kind == "refresh" || jobs[0].kind == "verify" || jobs[0].kind == "delete" || jobs[0].kind == "requalify") {
		back := "/podcasts/" + publicID(jobs[0].slug)
		if field(r, "from") == "home" {
			back = "/"
		}
		kind := "Feed refresh"
		if jobs[0].kind == "verify" {
			kind = "Verification"
		} else if jobs[0].kind == "requalify" {
			kind = "Episode recheck"
			back += "#episodes"
		} else if jobs[0].kind == "delete" {
			kind = "Confirmed deletion"
			back = "/"
		}
		app.renderStatus(w, r, http.StatusAccepted, "accepted.html", AcceptedData{CSRF: csrfToken(r), Back: back, Kind: kind, Jobs: ids, Cancellable: jobs[0].kind == "verify"})
		return
	}
	app.renderStatus(w, r, http.StatusAccepted, "add.html", AddData{CSRF: csrfToken(r), Success: "Jobs accepted; results are not yet known.", Jobs: ids})
}
func field(r *http.Request, key string) string {
	v := r.PostForm[key]
	if len(v) != 1 {
		return ""
	}
	return v[0]
}
func (app *App) handleAddPodcast(w http.ResponseWriter, r *http.Request) {
	u := field(r, "url")
	if !validNewLocator(u) {
		http.Error(w, "invalid HTTPS feed locator", 400)
		return
	}
	strictMetadata := field(r, "strict_metadata") == "yes"
	if _, supplied := r.PostForm["strict_metadata"]; supplied && (!strictMetadata || app.Roots == nil) {
		http.Error(w, "invalid metadata privacy selection", http.StatusBadRequest)
		return
	}
	app.enqueue(w, r, []legacyJob{{kind: "add", locator: u, strictMetadata: strictMetadata}})
}
func (app *App) handleVerifyPodcast(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil || app.scheduler == nil {
		http.NotFound(w, r)
		return
	}
	id, ok := app.resolve(w, r)
	if !ok {
		return
	}
	episode := field(r, "episode")
	if _, supplied := r.PostForm["episode"]; supplied && !validRootBinding(episode) {
		http.Error(w, "invalid episode", 400)
		return
	}
	if episode != "" {
		if _, e := loadVerificationTarget(r.Context(), app.Roots.catalogue, id, episode); e != nil {
			http.Error(w, "episode unavailable", 409)
			return
		}
	}
	app.enqueue(w, r, []legacyJob{{kind: "verify", slug: id, episode: episode}})
}
func (app *App) handleRefreshPodcast(w http.ResponseWriter, r *http.Request) {
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	var m *PodcastMeta
	var err error
	if app.Roots != nil {
		v, e := loadCatalogueMeta(r.Context(), app.Roots.catalogue, slug)
		m, err = &v, e
	} else {
		m, err = LoadMeta(PodcastDir(app.DataDir, slug))
	}
	if err != nil || m.Paused {
		http.Error(w, "archive held or paused", 409)
		return
	}
	app.enqueue(w, r, []legacyJob{{kind: "refresh", slug: slug, generation: m.Generation, sourceGeneration: m.SourceGeneration}})
}
func (app *App) edit(w http.ResponseWriter, r *http.Request, change func(*PodcastMeta) bool) {
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	var err error
	if app.Roots != nil {
		err = editCatalogueMeta(r.Context(), app.Roots, slug, change)
	} else {
		err = editLegacyMeta(app.DataDir, slug, change)
	}
	if err != nil {
		if errors.Is(err, errMetadataUncertain) {
			app.scheduler.cancelSlug(slug)
			app.Heartbeat.Forget(slug)
		}
		switch {
		case errors.Is(err, errWriterBusy), errors.Is(err, errLegacyState), errors.Is(err, errAcquisitionHeld):
			http.Error(w, "archive busy or held", 409)
		case errors.Is(err, errSettings):
			http.Error(w, "invalid settings", 400)
		default:
			http.Error(w, "settings not confirmed", 500)
		}
		return
	}
	app.scheduler.cancelSlug(slug)
	if c, ok := app.Client.(*checkedClient); ok {
		c.http.CloseIdleConnections()
	}
	app.Heartbeat.Forget(slug)
	back := "/podcasts/" + publicID(slug)
	if field(r, "from") == "home" {
		back = "/"
	}
	actionSaved(w, r, back)
}
func (app *App) handlePausePodcast(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool {
		if m.Retired {
			return false
		}
		m.Paused = !m.Paused
		return true
	})
}
func (app *App) handleSetDownloadAfter(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool {
		if field(r, "clear") == "1" {
			m.DownloadAfter = nil
			return true
		}
		t, err := time.Parse("2006-01-02", field(r, "date"))
		if err != nil {
			return false
		}
		m.DownloadAfter = &t
		return true
	})
}
func (app *App) handleAddSkipPattern(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool {
		p := field(r, "pattern")
		if p == "" {
			return false
		}
		m.SkipPatterns = append(m.SkipPatterns, p)
		return validFilters(m.SkipPatterns)
	})
}
func (app *App) handleDeleteSkipPattern(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool {
		i, err := strconv.Atoi(field(r, "index"))
		if err != nil || i < 0 || i >= len(m.SkipPatterns) {
			return false
		}
		m.SkipPatterns = slices.Delete(m.SkipPatterns, i, i+1)
		return true
	})
}
func (app *App) handleSource(w http.ResponseWriter, r *http.Request) {
	locator := field(r, "url")
	if field(r, "confirm") != "yes" || !validNewLocator(locator) {
		http.Error(w, "explicit confirmation and valid HTTPS locator required", 400)
		return
	}
	if field(r, "mode") == "rotate" {
		app.edit(w, r, func(m *PodcastMeta) bool { return rotateSource(m, locator) })
		return
	}
	if field(r, "mode") != "new" {
		http.Error(w, "invalid source action", 400)
		return
	}
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	if app.Roots != nil {
		if e := editCatalogueMeta(r.Context(), app.Roots, slug, func(m *PodcastMeta) bool {
			if m.FeedURL == locator {
				return false
			}
			m.Paused = true
			return true
		}); e != nil {
			http.Error(w, "archive held or busy", 409)
			return
		}
		app.scheduler.cancelSlug(slug)
		app.enqueue(w, r, []legacyJob{{kind: "add", locator: locator}})
		return
	}
	unlock, ok := tryLockPodcast(slug)
	if !ok {
		http.Error(w, "archive busy", 409)
		return
	}
	defer unlock()
	dir := PodcastDir(app.DataDir, slug)
	m, err := LoadMeta(dir)
	if err != nil || m.Generation == math.MaxUint64 || m.FeedURL == locator {
		http.Error(w, "archive held or source unchanged", 409)
		return
	}
	m.Paused = true
	m.Generation++
	if SaveMeta(dir, m) != nil {
		http.Error(w, "pause not confirmed", 500)
		return
	}
	app.scheduler.cancelSlug(slug)
	app.enqueue(w, r, []legacyJob{{kind: "add", locator: locator}})
}
func (app *App) handleOPMLImport(w http.ResponseWriter, r *http.Request) {
	if r.MultipartForm == nil || len(r.MultipartForm.File["opml"]) != 1 {
		http.Error(w, "one OPML file required", 400)
		return
	}
	f, err := r.MultipartForm.File["opml"][0].Open()
	if err != nil {
		http.Error(w, "invalid OPML", 400)
		return
	}
	defer f.Close()
	urls, err := ParseOPML(f)
	if err != nil || len(urls) == 0 {
		http.Error(w, "invalid OPML", 400)
		return
	}
	jobs := make([]legacyJob, 0, len(urls))
	for _, u := range urls {
		if !validNewLocator(u) {
			http.Error(w, "invalid HTTPS locator in OPML", 400)
			return
		}
		jobs = append(jobs, legacyJob{kind: "add", locator: u})
	}
	app.enqueue(w, r, jobs)
}
func buildOPMLExport(ctx context.Context, dataDir string) ([]byte, error) {
	list, err := ListPodcasts(dataDir)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if list[i].Invalid {
			return nil, errLegacyState
		}
		snapshot, idx, err := readViewSnapshot(dataDir, list[i].Slug)
		if err != nil {
			return nil, errLegacyState
		}
		list[i] = *snapshot
		classifyMetadata(&list[i], idx)
		list[i].Title = podcastLabel(&list[i])
		list[i].privateMetadata = nil
		list[i].Description = ""
		list[i].SkipPatterns = nil
	}
	return ExportOPML(list)
}
func (app *App) handleOPMLExport(w http.ResponseWriter, r *http.Request) {
	if app.Roots != nil {
		spool, err := stageCatalogueOPML(r.Context(), app.Roots.catalogue, "")
		if err != nil {
			http.Error(w, "complete OPML unavailable", 409)
			return
		}
		defer spool.close()
		serveOPML(w, spool, "podcairn-subscriptions.opml")
		return
	}
	data, err := buildOPMLExport(r.Context(), app.DataDir)
	if err != nil {
		http.Error(w, "complete OPML unavailable", 409)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="podcairn-subscriptions.opml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func serveOPML(w http.ResponseWriter, spool *rssSpool, filename string) {
	reader, e := spool.reader()
	if e != nil || spool.ctx.Err() != nil {
		http.Error(w, "complete OPML unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprint(spool.size))
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyBuffer(w, reader, make([]byte, 64<<10))
}

func (app *App) handleCancelVerify(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if validRootBinding(id) && app.scheduler != nil {
		if view, _, found := app.scheduler.repairView(id); found {
			if view.spec.authority != browserRepairAuthority(csrfToken(r)) {
				http.NotFound(w, r)
				return
			}
			if !app.scheduler.cancelRepairJob(id, browserRepairAuthority(csrfToken(r))) {
				http.Error(w, "repair job cannot be stopped", 409)
				return
			}
			actionSaved(w, r, "/jobs/"+id)
			return
		}
	}
	if !validRootBinding(id) || app.scheduler == nil || !app.scheduler.cancelVerify(id) {
		http.Error(w, "verification job unavailable", 409)
		return
	}
	actionSaved(w, r, "/jobs/"+id)
}
func (app *App) handleJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		http.NotFound(w, r)
		return
	}
	if view, state, found := app.scheduler.repairView(id); found {
		app.handleRepairJobView(w, r, id, view, state)
		return
	}
	s := app.scheduler.jobStatus(id)
	if s == "" {
		http.NotFound(w, r)
		return
	}
	info := app.scheduler.jobInfo(id)
	summary := ""
	if s != "queued" && s != "running" {
		summary = info.verificationSummary
	}
	status := http.StatusOK
	// A deletion job can finish its first bounded pass before the durable
	// journal finishes. Report progress until the archive actually vanishes.
	if info.deletionID != "" && (s == "confirmed; deletion continues in bounded passes" || s == "deletion incomplete; inspect unsubscribed archive") && app.Roots != nil {
		var err error
		s, err = deletionJobState(r.Context(), app.Roots.catalogue, info.deletionID)
		if err != nil {
			// A failed observation is not a terminal deletion result. The
			// inline monitor retries failed GETs within its existing bounds.
			status = http.StatusServiceUnavailable
		}
	}
	if inlineAction(r) {
		writeManagementJSON(w, status, managementReply{State: s, Summary: summary, Back: info.back, Kind: info.kind, Cancellable: info.kind == "Verification" && (s == "queued" || s == "running")})
		return
	}
	w.Header().Add("Vary", "Accept")
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		app.renderStatus(w, r, status, "job.html", JobData{CSRF: csrfToken(r), State: s, Summary: summary, Back: info.back, Kind: info.kind, ID: id, Cancellable: info.kind == "Verification" && (s == "queued" || s == "running")})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if summary != "" {
		s += "; " + summary
	}
	_, _ = w.Write([]byte(s + "\n"))
}
func (app *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if app.Roots != nil {
		var holds int
		if e := app.Roots.catalogue.read(r.Context(), func(conn *sql.Conn) error {
			return conn.QueryRowContext(r.Context(), `SELECT (SELECT count(*) FROM staging_holds) FROM archive WHERE state='active'`).Scan(&holds)
		}); e != nil {
			if errors.Is(e, errCatalogueUncertain) {
				http.Error(w, "recovery required", 503)
			} else {
				http.Error(w, "unavailable", 503)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		rootIncomplete, stagingIncomplete := app.Roots.rootInventoryIncomplete.Load(), app.Roots.stagingInventoryIncomplete.Load()
		if rootIncomplete || stagingIncomplete {
			fmt.Fprintf(w, "{\"status\":\"degraded\",\"unknown_staging\":%d,\"root_inventory_incomplete\":%t,\"staging_inventory_incomplete\":%t}\n", holds, rootIncomplete, stagingIncomplete)
		} else if holds > 0 {
			fmt.Fprintf(w, "{\"status\":\"degraded\",\"unknown_staging\":%d}\n", holds)
		} else {
			_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
		}
		return
	}

	d, err := openArchiveDir(filepath.Join(app.DataDir, podcastsDir))
	if err != nil {
		http.Error(w, "unavailable", 503)
		return
	}
	d.Close()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
}
func (app *App) handleServeCover(w http.ResponseWriter, r *http.Request) {
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	select {
	case app.coverSlots <- struct{}{}:
		defer func() { <-app.coverSlots }()
	default:
		app.fallbackCover(w)
		return
	}
	if app.Roots != nil {
		if data, e := catalogueCover(r.Context(), app.Roots, slug); e == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(data)
			return
		}
		app.fallbackCover(w)
		return
	}
	raw, err := readArchiveFile(filepath.Join(PodcastDir(app.DataDir, slug), coverFilename), maxCoverBytes)
	if err == nil {
		if data, e := safeCover(raw); e == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(data)
			return
		}
	}
	app.fallbackCover(w)
}
func (app *App) fallbackCover(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "image/svg+xml")
	_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="120" height="120" viewBox="0 0 120 120"><rect width="120" height="120" fill="#666"/><circle cx="60" cy="60" r="30" fill="#aaa"/></svg>`))
}
func (app *App) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	app.renderStatus(w, r, http.StatusOK, name, data)
}
func (app *App) renderStatus(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	if err := app.Tmpl[name].ExecuteTemplate(&buf, "layout.html", data); err != nil {
		http.Error(w, "page unavailable", 500)
		return
	}
	// Issue a provisional session only after a successful document render.
	// Existing sessions, HEAD, POST and all non-document responses do not
	// receive a new cookie.
	if r.Method == http.MethodGet && status >= 200 && status < 300 {
		if cookie, ok := r.Context().Value(documentSessionKey{}).(*http.Cookie); ok {
			http.SetCookie(w, cookie)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// no-referrer can turn a legitimate HTML form's Origin into null.
	// Only successful HTML documents need the same-origin exception.
	// Error documents retain the middleware's no-referrer policy.
	if status >= 200 && status < 300 {
		w.Header().Set("Referrer-Policy", "same-origin")
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// Explicit content negotiation; the same protected routes and form limits
// apply to script-enhanced and ordinary browser submissions.
type managementReply struct {
	Jobs        []string `json:"jobs,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	Back        string   `json:"back,omitempty"`
	State       string   `json:"state,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Cancellable bool     `json:"cancellable,omitempty"`
}

func inlineAction(r *http.Request) bool { return r.Header.Get("Accept") == "application/json" }
func writeManagementJSON(w http.ResponseWriter, status int, reply managementReply) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Add("Vary", "Accept")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}
func actionSaved(w http.ResponseWriter, r *http.Request, back string) {
	if inlineAction(r) {
		writeManagementJSON(w, 200, managementReply{State: "saved", Back: back})
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
