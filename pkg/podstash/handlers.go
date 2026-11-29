package podstash

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type App struct {
	DataDir         string
	Client          HTTPClient
	Tmpl            map[string]*template.Template
	DownloadWorkers int
	Heartbeat       *PollHeartbeat
	csrf            string
	scheduler       *legacyScheduler
	coverSlots      chan struct{}
}
type PodcastView struct {
	Meta                              PodcastMeta
	TotalEpisodes, DownloadedEpisodes int
	LastActivity                      time.Time
	Polled, Failed, Held              bool
}
type EpisodeView struct {
	Title, State string
	PubDate      time.Time
	FileSize     int64
}
type PodcastDetailView struct {
	CSRF                                               string
	Meta                                               PodcastMeta
	TotalEpisodes, DownloadedEpisodes, SkippedEpisodes int
	Episodes                                           []EpisodeView
}
type HomeData struct {
	CSRF     string
	Podcasts []PodcastView
}
type AddData struct {
	CSRF, Error, Success string
	Jobs                 []string
}

func publicID(slug string) string {
	sum := sha256.Sum256([]byte(slug))
	return "p-" + hex.EncodeToString(sum[:16])
}
func (app *App) resolve(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("slug")
	list, err := ListPodcasts(app.DataDir)
	if err != nil {
		http.Error(w, "archive unavailable", 503)
		return "", false
	}
	var slug string
	for _, p := range list {
		if publicID(p.Slug) == id {
			if slug != "" {
				http.Error(w, "ambiguous archive", 409)
				return "", false
			}
			slug = p.Slug
		}
	}
	if slug == "" {
		http.NotFound(w, r)
		return "", false
	}
	return slug, true
}
func publicMeta(m PodcastMeta) PodcastMeta {
	author := safeMetadata(m.Author, "", m.FeedURL, m.ImageURL)
	if m.SourceGeneration != 0 {
		author = ""
	}
	return PodcastMeta{Slug: publicID(m.Slug), Title: podcastLabel(&m), Author: author, Paused: m.Paused, DownloadAfter: m.DownloadAfter, SkipPatterns: make([]string, len(m.SkipPatterns))}
}
func (app *App) handleHome(w http.ResponseWriter, r *http.Request) {
	list, err := ListPodcasts(app.DataDir)
	if err != nil {
		http.Error(w, "archive unavailable", 503)
		return
	}
	app.Heartbeat.RetainPodcasts(list)
	var views []PodcastView
	for _, p := range list {
		v := PodcastView{Meta: publicMeta(p), Failed: app.Heartbeat.Failed(p.Slug), Held: p.Invalid}
		v.LastActivity, v.Polled = app.Heartbeat.LastPolled(p.Slug)
		if !v.Polled {
			v.LastActivity = p.LastChangedAt
		}
		idx, e := LoadIndex(PodcastDir(app.DataDir, p.Slug))
		if e != nil {
			v.Held = true
		} else {
			v.TotalEpisodes = len(idx.Episodes)
			for _, ep := range idx.Episodes {
				if ep.Filename != "" {
					v.DownloadedEpisodes++
				}
			}
		}
		views = append(views, v)
	}
	app.render(w, "home.html", HomeData{CSRF: app.csrf, Podcasts: views})
}
func (app *App) handlePodcast(w http.ResponseWriter, r *http.Request) {
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	dir := PodcastDir(app.DataDir, slug)
	m, err := LoadMeta(dir)
	if err != nil {
		http.Error(w, "archive held", 409)
		return
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		http.Error(w, "archive index missing or invalid; held", 409)
		return
	}
	v := PodcastDetailView{CSRF: app.csrf, Meta: publicMeta(*m), TotalEpisodes: len(idx.Episodes)}
	slices.SortFunc(idx.Episodes, func(a, b EpisodeEntry) int { return b.PubDate.Compare(a.PubDate) })
	for _, ep := range idx.Episodes {
		state := "Pending"
		switch {
		case ep.Filename != "":
			state = "Recorded (unverified)"
			v.DownloadedEpisodes++
		case ep.HeldReason != "" || ep.ConfirmedGeneration == nil || *ep.ConfirmedGeneration != m.SourceGeneration:
			state = "Held"
		case ep.Skipped:
			state = "Skipped"
			v.SkippedEpisodes++
		}
		if len(v.Episodes) < 500 {
			v.Episodes = append(v.Episodes, EpisodeView{episodeLabel(m, &ep), state, ep.PubDate, ep.FileSize})
		}
	}
	app.render(w, "podcast.html", v)
}
func (app *App) handleAddPage(w http.ResponseWriter, r *http.Request) {
	app.render(w, "add.html", AddData{CSRF: app.csrf})
}
func (app *App) enqueue(w http.ResponseWriter, jobs []legacyJob) {
	ids, err := app.scheduler.enqueue(jobs)
	if err != nil {
		http.Error(w, "queue busy", 503)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	app.render(w, "add.html", AddData{CSRF: app.csrf, Success: "Jobs accepted; results are not yet known.", Jobs: ids})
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
	app.enqueue(w, []legacyJob{{kind: "add", locator: u}})
}
func (app *App) handleRefreshPodcast(w http.ResponseWriter, r *http.Request) {
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	m, err := LoadMeta(PodcastDir(app.DataDir, slug))
	if err != nil || m.Paused {
		http.Error(w, "archive held or paused", 409)
		return
	}
	app.enqueue(w, []legacyJob{{kind: "refresh", slug: slug, generation: m.Generation, sourceGeneration: m.SourceGeneration}})
}
func (app *App) edit(w http.ResponseWriter, r *http.Request, change func(*PodcastMeta) bool) {
	slug, ok := app.resolve(w, r)
	if !ok {
		return
	}
	unlock, ok := tryLockPodcast(slug)
	if !ok {
		http.Error(w, "archive busy; retry", 409)
		return
	}
	defer unlock()
	dir := PodcastDir(app.DataDir, slug)
	m, err := LoadMeta(dir)
	if err != nil || m.Generation == math.MaxUint64 {
		http.Error(w, "archive held", 409)
		return
	}
	if !change(m) {
		http.Error(w, "invalid settings", 400)
		return
	}
	m.Generation++
	if SaveMeta(dir, m) != nil {
		http.Error(w, "settings not confirmed", 500)
		return
	}
	app.scheduler.cancelSlug(slug)
	if c, ok := app.Client.(*checkedClient); ok {
		c.http.CloseIdleConnections()
	}
	app.Heartbeat.Forget(slug)
	http.Redirect(w, r, "/podcasts/"+publicID(slug), 303)
}
func (app *App) handlePausePodcast(w http.ResponseWriter, r *http.Request) {
	app.edit(w, r, func(m *PodcastMeta) bool { m.Paused = !m.Paused; return true })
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
		app.edit(w, r, func(m *PodcastMeta) bool {
			if m.SourceGeneration == math.MaxUint64 || locator == m.FeedURL {
				return false
			}
			m.SourceGeneration++
			m.FeedURL = locator
			m.ImageURL = ""
			m.ETag = ""
			m.LastModified = ""
			return true
		})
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
	app.enqueue(w, []legacyJob{{kind: "add", locator: locator}})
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
	app.enqueue(w, jobs)
}
func (app *App) handleOPMLExport(w http.ResponseWriter, r *http.Request) {
	list, err := ListPodcasts(app.DataDir)
	if err != nil {
		http.Error(w, "archive unavailable", 503)
		return
	}
	for i := range list {
		if list[i].Invalid {
			http.Error(w, "archive metadata held; complete OPML unavailable", 409)
			return
		}
		list[i].Title = podcastLabel(&list[i])
	}
	data, err := ExportOPML(list)
	if err != nil || len(data) > maxOPMLSize {
		http.Error(w, "OPML exceeds export bounds", 500)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="podstash-subscriptions.opml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
func (app *App) handleJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		http.NotFound(w, r)
		return
	}
	s := app.scheduler.jobStatus(id)
	if s == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(s + "\n"))
}
func (app *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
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
func (app *App) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := app.Tmpl[name].ExecuteTemplate(&buf, "layout.html", data); err != nil {
		http.Error(w, "page unavailable", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}
