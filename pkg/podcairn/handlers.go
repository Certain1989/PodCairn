package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type App struct {
	budgets         resourceBudgets
	rss             *rssDelivery
	Roots           *archiveRoots
	DataDir         string
	Client          HTTPClient
	Tmpl            map[string]*template.Template
	Heartbeat       *PollHeartbeat
	scheduler       *archiveScheduler
	backup          *snapshotScheduler
	notifications   *notificationWorker
	directory       *directoryLookup
	choices         feedChoices
	coverSlots      chan struct{}
	pageBusy        atomic.Bool
	pageWaiters     atomic.Int32
	filterPreviews  filterPreviewStore
	reconciliations reconciliationStore
	activity        acquisitionActivity
	bulk            bulkSessions
	ownerCount      atomic.Int64 // the last number beside Problems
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
	Downloading     bool   `json:"-"`
}

// liveView is the time of a status page and how often its status sections may
// be refreshed in place.
type liveView struct {
	Observed    time.Time
	LiveSeconds int
}

func newLiveView(working bool) liveView {
	v := liveView{Observed: time.Now().UTC(), LiveSeconds: 20}
	if working {
		v.LiveSeconds = 5
	}
	return v
}

type PodcastDetailView struct {
	liveView
	RelocationMessage                                  string
	RelocationTarget                                   bool
	CompanionDeferred                                  int
	ChangedAudio                                       []changedAudioView
	ChangedAudioTotal                                  int
	ChangedAudioAll                                    string // names all of them in the form
	Quiet                                              *quietView
	Labels                                             []adminLabel
	CSRF                                               string
	Meta                                               PodcastMeta
	VerifyOff, Failed, Polled                          bool
	FeedProblem                                        string // why the feed itself could not be read
	LastPoll                                           time.Time
	TotalEpisodes, DownloadedEpisodes, SkippedEpisodes int
	Episodes                                           []EpisodeView
	Next, Previous                                     string
	Acquisition                                        string
	OlderPage                                          bool
	CanDelete                                          bool
	CatalogueVersion                                   int
	DeletionBlock                                      string
	Deletion                                           string
	Integrity                                          *archiveStatus
}
type HomeData struct {
	liveView
	CSRF            string
	Podcasts        []PodcastView
	Retired         []PodcastView
	Next, FirstPage string
	NextURL         string
	Labels          []labelOption
	LabelLinks      []labelLink
	Totals          string // for the whole archive, when it fits one page
	NeedsOwner      int
	waiting         []string // what needs the owner, in words
	Label           string
}
type JobData struct {
	liveView
	CSRF, State, Back, ID, Kind, Summary string
	Cancellable                          bool
}
type AcceptedData struct {
	CSRF, Back, Kind string
	Jobs             []string
	Cancellable      bool
}
type AddData struct {
	DirectoryProviders, DirectoryUnavailable []string
	DirectorySearched                        bool
	DirectoryResults                         []directoryChoiceView
	Preview                                  *feedPreviewView
	PreviewAvailable                         bool
	CSRF, Error, Success                     string
	Jobs                                     []string
}

// Management routes use the persisted opaque subscription identity, not a
// derivative that requires searching every subscription to resolve it.
func publicID(id string) string {
	return "p-" + id
}
func (app *App) resolve(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !app.requireBoundCatalogue(w) {
		return "", false
	}
	slug, err := resolveCatalogue(r.Context(), app.Roots.catalogue, r.PathValue("slug"))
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
	default:
		app.unavailablePage(w, r, "The podcast could not be read.")
	}
	return "", false
}

// expensivePageTime bounds a page that reads much of the catalogue. A small
// server with a very large archive needs more than the ordinary response time.
const expensivePageTime = 30 * time.Second

// Pages opened together, such as the tabs of a restored browser window, take
// turns. The wait and the number of those waiting are limited.
const expensivePageWait = 15 * time.Second

// expensivePageWaiters leaves a quarter of the requests for everything else.
func (app *App) expensivePageWaiters() int32 {
	return int32(max(1, app.budgets.effective().ManagementRequests*3/4-1))
}

// admitPage gives the caller the only slot for expensive pages, or false.
func (app *App) admitPage(ctx context.Context) bool {
	if app.pageBusy.CompareAndSwap(false, true) {
		return true
	}
	if app.pageWaiters.Add(1) > app.expensivePageWaiters() {
		app.pageWaiters.Add(-1)
		return false
	}
	defer app.pageWaiters.Add(-1)
	limit := time.NewTimer(expensivePageWait)
	defer limit.Stop()
	turn := time.NewTicker(20 * time.Millisecond)
	defer turn.Stop()
	for {
		select {
		case <-turn.C:
			if app.pageBusy.CompareAndSwap(false, true) {
				return true
			}
		case <-limit.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// At most one expensive page/index/export operation, independent of the
// authentication slots, lightweight controls and image admission.
func (app *App) expensivePage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The page is sent after it is complete, so the time to send it follows.
		if e := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(expensivePageWait + expensivePageTime + 10*time.Second)); e != nil && !errors.Is(e, http.ErrNotSupported) {
			app.unavailablePage(w, r, "The podcast could not be read.")
			return
		}
		if !app.admitPage(r.Context()) {
			http.Error(w, "PodCairn is busy with another page. Wait a few seconds, then try again.", 429)
			return
		}
		defer app.pageBusy.Store(false)
		// Within that time the page waits for whoever holds the catalogue.
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), catalogueQueuedContext{}, true), expensivePageTime)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

// A complete native export is not a paginated management document. Keep the
// existing single expensive-operation slot, but let actual progress and
// request/service cancellation bound assembly instead of the page deadline.
func (app *App) expensiveExport(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !app.requireBoundCatalogue(w) {
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if app.rss != nil {
			stop := context.AfterFunc(app.rss.ctx, cancel)
			defer stop()
		}
		rc := http.NewResponseController(w)
		if e := rc.SetWriteDeadline(time.Time{}); e != nil && !errors.Is(e, http.ErrNotSupported) {
			http.Error(w, "The list of podcasts could not be exported. Try again shortly.", 503)
			return
		}
		if !app.admitPage(ctx) {
			http.Error(w, "PodCairn is busy with another page. Wait a few seconds, then try again.", 429)
			return
		}
		defer app.pageBusy.Store(false)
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
	return PodcastMeta{Slug: publicID(m.Slug), Title: podcastLabel(&m), Author: author, Paused: m.Paused, Retired: m.Retired, Deleting: m.Deleting, Generation: m.Generation, SourceGeneration: m.SourceGeneration, DownloadAfter: m.DownloadAfter, SkipPatterns: make([]string, len(m.SkipPatterns)), RuleIDs: append([]string(nil), m.RuleIDs...),
		PlainHTTP: m.PlainHTTP, AudioFormat: m.AudioFormat, OfferedAudioFormats: m.OfferedAudioFormats, PollMinutes: m.PollMinutes, ExtraAudio: m.ExtraAudio, OtherVersions: m.OtherVersions, FeedLogin: m.FeedLogin, FeedPages: m.FeedPages}
}

func (app *App) handleAddPage(w http.ResponseWriter, r *http.Request) {
	app.render(w, r, "add.html", app.directoryAddData(r))
}
func (app *App) enqueue(w http.ResponseWriter, r *http.Request, jobs []schedulerJob) {
	if !app.requireBoundManagement(w) {
		return
	}
	ids, err := app.scheduler.enqueue(jobs)
	if err != nil {
		message := "PodCairn is busy, so this was not started. Try again shortly."
		if r.PathValue("slug") != "" && field(r, "mode") == "new" {
			message = "The new subscription could not be started, and the old podcast is now paused. Look at the podcast."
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
		back := "/podcasts/" + publicID(jobs[0].podcastID)
		if field(r, "from") == "home" {
			back = "/"
		}
		if jobs[0].full {
			back += "/leaving"
		}
		kind := "Looking for new episodes"
		if jobs[0].kind == "verify" {
			kind = verificationJob
		} else if jobs[0].kind == "requalify" {
			kind = "Trying the episode again"
			back += "#episodes"
		} else if jobs[0].kind == "delete" {
			kind = "Deleting the podcast"
			back = "/"
		}
		app.renderStatus(w, r, http.StatusAccepted, "accepted.html", AcceptedData{CSRF: csrfToken(r), Back: back, Kind: kind, Jobs: ids, Cancellable: jobs[0].kind == "verify"})
		return
	}
	data := app.directoryAddData(r)
	data.Success = "PodCairn is working on it. The result is not known yet."
	if len(jobs) == 1 && jobs[0].folder != "" {
		data.Success += " The podcast's folder is named " + jobs[0].folder + "."
	}
	data.Jobs = ids
	app.renderStatus(w, r, http.StatusAccepted, "add.html", data)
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
		http.Error(w, "This is not a complete https:// address.", 400)
		return
	}
	opts, fields, ok := subscriptionForm(r)
	if !ok || fields != 0 && app.Roots == nil {
		http.Error(w, "One of the options for the new podcast can’t be used. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	app.enqueue(w, r, []schedulerJob{{kind: "add", locator: u, strictMetadata: opts.strict, plainHTTP: opts.plainHTTP, audioFormat: opts.audioFormat, login: opts.login}})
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
		http.Error(w, "This episode can’t be used. Reload the page and try again.", 400)
		return
	}
	if episode != "" {
		if _, e := loadVerificationTarget(r.Context(), app.Roots.catalogue, id, episode); e != nil {
			http.Error(w, "This episode changed in the meantime. Reload the page.", 409)
			return
		}
	}
	app.enqueue(w, r, []schedulerJob{{kind: "verify", podcastID: id, episode: episode}})
}

// Catalogue routes require the bound archive authority. An accidentally
// unbound App cannot read or write a separate filesystem archive.
func (app *App) requireBoundCatalogue(w http.ResponseWriter) bool {
	if app.Roots == nil || app.Roots.catalogue == nil {
		http.Error(w, busyText, http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (app *App) requireBoundManagement(w http.ResponseWriter) bool {
	if !app.requireBoundCatalogue(w) {
		return false
	}
	if app.scheduler == nil {
		http.Error(w, busyText, http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (app *App) handleRefreshPodcast(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	m, err := loadCatalogueMeta(r.Context(), app.Roots.catalogue, slug)
	if err != nil || m.Paused {
		http.Error(w, "This podcast is paused or needs a look first. See Problems.", 409)
		return
	}
	app.enqueue(w, r, []schedulerJob{{kind: "refresh", podcastID: slug, generation: m.Generation, sourceGeneration: m.SourceGeneration}})
}
func (app *App) edit(w http.ResponseWriter, r *http.Request, change func(*PodcastMeta) bool) {
	app.applySettings(w, r, func(id string) (bool, error) {
		e := editCatalogueMeta(r.Context(), app.Roots, id, change)
		return e == nil, e
	})
}

func (app *App) applySettings(w http.ResponseWriter, r *http.Request, change func(string) (bool, error)) {
	if !app.requireBoundManagement(w) {
		return
	}
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	changed, err := change(slug)
	if err != nil {
		switch {
		case errors.Is(err, errWriterBusy):
			app.managementRefusal(w, r, "This podcast is downloading or being checked, so this setting was not changed. Pause it, wait for the current episode to finish, then try again.", 409, "/podcasts/"+publicID(slug)+"#settings")
		case errors.Is(err, errLegacyState), errors.Is(err, errAcquisitionHeld):
			app.managementRefusal(w, r, "This podcast needs a look first, so the setting was not changed. See Problems.", 409, "/podcasts/"+publicID(slug)+"#settings")
		case errors.Is(err, errStaleSettings):
			app.managementRefusal(w, r, "The settings changed in the meantime. Reload the page, then try again.", 409, "/podcasts/"+publicID(slug)+"#settings")
		case errors.Is(err, errSettings):
			app.managementRefusal(w, r, "One of the values can’t be used, so nothing was saved.", 400, "/podcasts/"+publicID(slug)+"#settings")
		default:
			app.managementRefusal(w, r, "It is not certain that the setting was saved. Reload the page and look before you try again.", 500, "/podcasts/"+publicID(slug)+"#settings")
		}
		return
	}
	if changed {
		app.scheduler.cancelPodcast(slug)
		if c, ok := app.Client.(*checkedClient); ok {
			c.http.CloseIdleConnections()
		}
		app.Heartbeat.Forget(slug)
	}
	back := "/podcasts/" + publicID(slug)
	if field(r, "from") == "home" {
		back = "/"
	}
	actionSaved(w, r, back)
}

var errStaleSettings = errors.New("archive settings changed")

// Consequential settings are bound to the generation displayed with the
// form. Both values are required, even for an idempotent desired state.
func expectedSettings(r *http.Request, id string) (bulkTarget, error) {
	g, e := strconv.ParseUint(field(r, "generation"), 10, 64)
	source, se := strconv.ParseUint(field(r, "source-generation"), 10, 64)
	if e != nil || se != nil || len(r.PostForm["generation"]) != 1 || len(r.PostForm["source-generation"]) != 1 {
		return bulkTarget{}, errSettings
	}
	return bulkTarget{id, g, source}, nil
}

func matchesSettings(m *PodcastMeta, expected bulkTarget) bool {
	return m.Generation == expected.Generation && m.SourceGeneration == expected.Source
}

// The change function edits only the candidate metadata. A stale change is
// refused under the same per-archive lock as the durable settings update.
// A duplicate already-satisfied desired state causes no generation change.
func (app *App) editExpected(w http.ResponseWriter, r *http.Request, change func(*PodcastMeta) (bool, error)) {
	app.applySettings(w, r, func(id string) (bool, error) {
		expected, e := expectedSettings(r, id)
		if e != nil {
			return false, e
		}
		return changeExpected(r.Context(), app.Roots, id, expected, change)
	})
}

func changeExpected(ctx context.Context, roots *archiveRoots, id string, expected bulkTarget, change func(*PodcastMeta) (bool, error)) (bool, error) {
	return changeCatalogueMeta(ctx, roots, id, func(m *PodcastMeta) (bool, error) {
		matches := matchesSettings(m, expected)
		changed, e := change(m)
		if e != nil || !changed {
			return false, e
		}
		if !matches {
			return false, errStaleSettings
		}
		return true, nil
	})
}

func (app *App) handleAcquisitionState(w http.ResponseWriter, r *http.Request, paused bool) {
	var resumed string
	app.applySettings(w, r, func(id string) (bool, error) {
		expected, e := expectedSettings(r, id)
		if e != nil {
			return false, e
		}
		changed, e := setCataloguePauseExpected(r.Context(), app.Roots, id, paused, &expected, true)
		if e == nil && !paused {
			resumed = id
		}
		return changed, e
	})
	if resumed != "" {
		app.checkResumed(r.Context(), resumed)
	}
}

// checkResumed checks a resumed podcast's feed now instead of at the next
// polling pass, so that new and held episodes do not wait for up to the whole
// interval. It runs after work under the earlier settings was cancelled.
func (app *App) checkResumed(ctx context.Context, id string) {
	m, e := loadCatalogueMeta(ctx, app.Roots.catalogue, id)
	if e == nil {
		if m.Paused || m.Deleting {
			return
		}
		_, e = app.scheduler.enqueue([]schedulerJob{{kind: "refresh", podcastID: id, generation: m.Generation, sourceGeneration: m.SourceGeneration}})
	}
	if e != nil {
		app.scheduler.pollChanged()
	}
}
func (app *App) handlePausePodcast(w http.ResponseWriter, r *http.Request) {
	app.handleAcquisitionState(w, r, true)
}
func (app *App) handleResumePodcast(w http.ResponseWriter, r *http.Request) {
	app.handleAcquisitionState(w, r, false)
}
func (app *App) handleSetDownloadAfter(w http.ResponseWriter, r *http.Request) {
	app.editExpected(w, r, func(m *PodcastMeta) (bool, error) {
		if _, supplied := r.PostForm["clear"]; supplied {
			if field(r, "clear") != "1" {
				return false, errSettings
			}
			if m.DownloadAfter == nil {
				return false, nil
			}
			m.DownloadAfter = nil
			return true, nil
		}
		t, err := time.Parse("2006-01-02", field(r, "date"))
		if err != nil {
			return false, errSettings
		}
		if m.DownloadAfter != nil && m.DownloadAfter.Equal(t) {
			return false, nil
		}
		m.DownloadAfter = &t
		return true, nil
	})
}

// handlePlainHTTP sets the podcast's cleartext retry choice. Enabling it
// needs an explicit acknowledgement.
func (app *App) handlePlainHTTP(w http.ResponseWriter, r *http.Request) {
	app.editExpected(w, r, func(m *PodcastMeta) (bool, error) {
		var want bool
		switch field(r, "plain_http") {
		case "yes":
			if field(r, "acknowledge") != "yes" {
				return false, errSettings
			}
			want = true
		case "no":
		default:
			return false, errSettings
		}
		if m.PlainHTTP == want {
			return false, nil
		}
		m.PlainHTTP = want
		return true, nil
	})
}

// handleAudioFormat sets which edition is archived when an item declares
// several standard enclosures. An empty value keeps the publisher's first.
func (app *App) handleAudioFormat(w http.ResponseWriter, r *http.Request) {
	app.editExpected(w, r, func(m *PodcastMeta) (bool, error) {
		v := r.PostForm["audio_format"]
		if len(v) != 1 || v[0] != "" && !validAudioFormat(v[0]) {
			return false, errSettings
		}
		if m.AudioFormat == v[0] {
			return false, nil
		}
		m.AudioFormat = v[0]
		return true, nil
	})
}
func (app *App) handleAddSkipPattern(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool {
		p := field(r, "pattern")
		if p == "" {
			return false
		}
		return m.addRule(p)
	})
}
func (app *App) handleDeleteSkipPattern(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool {
		return len(r.PostForm["rule"]) == 1 && m.removeRule(field(r, "rule"))
	})
}
func (app *App) handleSource(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	locator := field(r, "url")
	if field(r, "confirm") != "yes" || !validNewLocator(locator) {
		app.managementRefusal(w, r, "Tick the confirmation and enter a complete https:// address.", 400, "/problems")
		return
	}
	if field(r, "mode") == "rotate" {
		app.previewReconciliation(w, r, locator)
		return
	}
	if field(r, "mode") != "new" {
		app.managementRefusal(w, r, badRequestText, 400, "/problems")
		return
	}
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	expected, e := expectedSettings(r, slug)
	if e != nil {
		app.managementRefusal(w, r, "One of the values can’t be used, so nothing was saved.", 400, "/problems")
		return
	}
	release, ok := app.scheduler.reserve() // before the old podcast is paused for nothing
	if !ok {
		app.managementRefusal(w, r, "PodCairn is busy, so nothing was changed. Try again shortly.", 503, "/podcasts/"+publicID(slug))
		return
	}
	defer release()
	if _, e = changeCatalogueMeta(r.Context(), app.Roots, slug, func(m *PodcastMeta) (bool, error) {
		if !matchesSettings(m, expected) {
			return false, errStaleSettings
		}
		if m.FeedURL == locator {
			return false, errSettings
		}
		m.Paused = true
		return true, nil
	}); e != nil {
		if errors.Is(e, errStaleSettings) {
			app.managementRefusal(w, r, "The settings changed in the meantime. Reload the page, then try again.", 409, "/problems")
		} else {
			app.managementRefusal(w, r, "This podcast is busy or needs a look first, so nothing was changed. See Problems.", 409, "/problems")
		}
		return
	}
	app.scheduler.cancelPodcast(slug)
	app.enqueue(w, r, []schedulerJob{{kind: "add", locator: locator, placed: true}})
}
func (app *App) handleOPMLImport(w http.ResponseWriter, r *http.Request) {
	if r.MultipartForm == nil || len(r.MultipartForm.File["opml"]) != 1 {
		http.Error(w, "Choose exactly one OPML file.", 400)
		return
	}
	f, err := r.MultipartForm.File["opml"][0].Open()
	if err != nil {
		http.Error(w, "This file is not an OPML file that PodCairn can read.", 400)
		return
	}
	defer f.Close()
	urls, err := parseOPMLWithBudgets(f, app.budgets.effective())
	if err != nil || len(urls) == 0 {
		http.Error(w, "This file is not an OPML file that PodCairn can read.", 400)
		return
	}
	jobs := make([]schedulerJob, 0, len(urls))
	for _, u := range urls {
		if !validNewLocator(u) {
			http.Error(w, "The OPML file contains an address that is not a complete https:// address.", 400)
			return
		}
		jobs = append(jobs, schedulerJob{kind: "add", locator: u})
	}
	app.enqueue(w, r, jobs)
}
func (app *App) handleOPMLExport(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	spool, err := stageCatalogueOPML(r.Context(), app.Roots.catalogue, "")
	if err != nil {
		http.Error(w, "The list of podcasts could not be exported. Try again shortly.", 409)
		return
	}
	defer spool.close()
	serveOPML(w, spool, "podcairn-subscriptions.opml")
}

func serveOPML(w http.ResponseWriter, spool *rssSpool, filename string) {
	reader, e := spool.reader()
	if e != nil || spool.ctx.Err() != nil {
		http.Error(w, "The list of podcasts could not be exported. Try again shortly.", 503)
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
				http.Error(w, "This repair can’t be stopped any more.", 409)
				return
			}
			actionSaved(w, r, "/jobs/"+id)
			return
		}
	}
	if !validRootBinding(id) || app.scheduler == nil || !app.scheduler.cancelVerify(id) {
		http.Error(w, "This verification has already ended.", 409)
		return
	}
	actionSaved(w, r, "/jobs/"+id)
}

// jobLiveView lets the page of an action follow it until it has ended.
func jobLiveView(state string) liveView {
	v := newLiveView(true)
	if state != "queued" && state != "running" && state != deletionContinues && !strings.HasPrefix(state, "Being deleted") {
		v.LiveSeconds = 0
	}
	return v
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
	summary := info.verificationSummary
	status := http.StatusOK
	// A deletion job can finish its first bounded pass before the durable
	// journal finishes. Report progress until the archive actually vanishes.
	if info.deletionID != "" && (s == deletionContinues || s == deletionStopped) && app.Roots != nil {
		var err error
		s, err = deletionJobState(r.Context(), app.Roots.catalogue, info.deletionID)
		if err != nil {
			// A failed observation is not a terminal deletion result. The
			// inline monitor retries failed GETs within its existing bounds.
			status = http.StatusServiceUnavailable
		}
	}
	if inlineAction(r) {
		writeManagementJSON(w, status, managementReply{State: s, Text: jobWords(s), Summary: summary, Back: info.back, Kind: info.kind, Cancellable: info.kind == verificationJob && (s == "queued" || s == "running")})
		return
	}
	w.Header().Add("Vary", "Accept")
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		app.renderStatus(w, r, status, "job.html", JobData{liveView: jobLiveView(s), CSRF: csrfToken(r), State: s, Summary: summary, Back: info.back, Kind: info.kind, ID: id, Cancellable: info.kind == verificationJob && (s == "queued" || s == "running")})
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
	if !app.requireBoundCatalogue(w) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	var holds int
	if e := app.Roots.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM staging_holds) FROM archive WHERE state='active'`).Scan(&holds)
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
}
func (app *App) handleServeCover(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	slug, err := resolveCatalogue(r.Context(), app.Roots.catalogue, r.PathValue("slug"))
	if errors.Is(err, errArchiveNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		// Temporary uncertainty must not reveal or attempt to read artwork.
		// A generic image keeps the authenticated management page usable.
		app.fallbackCover(w)
		return
	}
	// A page asks for all its covers at once, so wait for a turn.
	ctx, cancel := context.WithTimeout(r.Context(), coverWait)
	defer cancel()
	select {
	case app.coverSlots <- struct{}{}:
		defer func() { <-app.coverSlots }()
	case <-ctx.Done():
		app.fallbackCover(w)
		return
	}
	if data, e := catalogueCover(ctx, app.Roots, slug); e == nil {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
		return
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
	needsOwner := 0
	if home, ok := data.(HomeData); ok {
		needsOwner = home.NeedsOwner
	} else if status < 300 {
		needsOwner = app.needsOwner(r.Context())
	}
	var buf bytes.Buffer
	if err := app.Tmpl[name].ExecuteTemplate(&buf, "layout.html", documentView{Theme: documentTheme(r), Data: data, NeedsOwner: needsOwner}); err != nil {
		http.Error(w, "The page could not be shown.", 500)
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
	Text        string   `json:"text,omitempty"` // State in plain words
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
