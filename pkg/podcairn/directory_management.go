package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const directoryChoiceTTL = 5 * time.Minute
const directoryChoiceLimit = 256

type directoryChoice struct {
	session, locator string
	confirm          bool
	opts             subscriptionOptions
	expires          time.Time
}
type directoryChoiceView struct {
	Provider, Title, Author, Token string
	Existing                       bool
}

// feedChoices holds short-lived, session-bound public feed selections between
// search, preview and confirmation. Its zero value is ready for use, so a
// direct preview does not depend on an enabled external directory.
type feedChoices struct {
	mu      sync.Mutex
	busy    bool
	choices map[string]directoryChoice
}

// enter admits one preview fetch at a time for the whole management server.
func (d *feedChoices) enter() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy {
		return false
	}
	d.busy = true
	return true
}
func (d *feedChoices) leave() {
	d.mu.Lock()
	d.busy = false
	d.mu.Unlock()
}

func (d *feedChoices) expireChoices(now time.Time) {
	for id, p := range d.choices {
		if !now.Before(p.expires) {
			delete(d.choices, id)
		}
	}
}
func (d *feedChoices) clearSession(session string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireChoices(time.Now())
	for id, p := range d.choices {
		if p.session == session {
			delete(d.choices, id)
		}
	}
}
func (d *feedChoices) putChoice(session, locator string, confirm bool, opts subscriptionOptions, secrets ...string) (string, error) {
	if session == "" || !validPublicLocator(locator) || directoryPrivateLocator(locator) || directoryContainsSecret(locator, secrets...) {
		return "", errDirectory
	}
	id, e := randomName("")
	if e != nil {
		return "", errDirectory
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireChoices(time.Now())
	if d.choices == nil {
		d.choices = make(map[string]directoryChoice)
	}
	if len(d.choices) >= directoryChoiceLimit {
		var oldest string
		var expiry time.Time
		for k, v := range d.choices {
			if oldest == "" || v.expires.Before(expiry) {
				oldest = k
				expiry = v.expires
			}
		}
		delete(d.choices, oldest)
	}
	d.choices[id] = directoryChoice{session: session, locator: locator, confirm: confirm, opts: opts, expires: time.Now().Add(directoryChoiceTTL)}
	return id, nil
}
func (d *feedChoices) takeChoice(session, id string, confirm bool) (directoryChoice, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireChoices(time.Now())
	p, ok := d.choices[id]
	if !ok || session == "" || p.session != session || p.confirm != confirm {
		return directoryChoice{}, false
	}
	delete(d.choices, id)
	return p, true
}

func (app *App) directoryDuplicate(ctx context.Context, loc string) (bool, error) {
	var existing bool
	e := app.Roots.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE source_url=?)`, loc).Scan(&existing)
	})
	return existing, e
}
func (app *App) directoryAddData(r *http.Request) AddData {
	return AddData{CSRF: csrfToken(r), DirectoryProviders: app.directory.names(), PreviewAvailable: true}
}

// Search and preview are authenticated POSTs, with no persistent query history
// or external requests until the operator explicitly submits the form.
func (app *App) handleDirectorySearch(w http.ResponseWriter, r *http.Request) {
	if app.directory == nil {
		http.NotFound(w, r)
		return
	}
	if !app.requireBoundCatalogue(w) {
		return
	}
	if !directoryForm(r, "query", "country", "provider") {
		http.Error(w, "Enter a podcast name of a usual length.", 400)
		return
	}
	report, e := app.directory.search(r.Context(), field(r, "query"), field(r, "country"), field(r, "provider"))
	if e != nil {
		http.Error(w, "The search could not be started. Check the name, or try again shortly.", 400)
		return
	}
	data := app.directoryAddData(r)
	data.DirectorySearched = true
	data.DirectoryUnavailable = report.Unavailable
	app.choices.clearSession(data.CSRF)
	for _, v := range report.Results {
		view := directoryChoiceView{Provider: v.Provider, Title: v.Title, Author: v.Author}
		if v.locator != "" {
			existing, e := app.directoryDuplicate(r.Context(), v.locator)
			if e != nil {
				app.unavailablePage(w, r, "Your podcasts could not be read.")
				return
			}
			view.Existing = existing
			if !existing {
				view.Token, e = app.choices.putChoice(data.CSRF, v.locator, false, subscriptionOptions{}, app.directory.providerSecrets()...)
				if e != nil {
					http.Error(w, "The search result could not be shown. Search again.", 503)
					return
				}
			}
		}
		data.DirectoryResults = append(data.DirectoryResults, view)
	}
	app.render(w, r, "add.html", data)
}
func directoryForm(r *http.Request, keys ...string) bool {
	if len(r.PostForm) != len(keys)+1 || len(r.PostForm["csrf"]) != 1 {
		return false
	}
	for _, k := range keys {
		if len(r.PostForm[k]) != 1 {
			return false
		}
	}
	return true
}

func (app *App) handleDirectoryPreview(w http.ResponseWriter, r *http.Request) {
	if app.directory == nil {
		http.NotFound(w, r)
		return
	}
	if !app.requireBoundCatalogue(w) {
		return
	}
	if !directoryForm(r, "choice") || !validRootBinding(field(r, "choice")) {
		app.managementRefusal(w, r, "This search result can’t be used. Search again.", 400, "/add")
		return
	}
	if !app.choices.enter() {
		app.managementRefusal(w, r, "PodCairn is busy with other searches. Try again shortly.", 429, "/add")
		return
	}
	defer app.choices.leave()
	choice, ok := app.choices.takeChoice(csrfToken(r), field(r, "choice"), false)
	if !ok {
		app.managementRefusal(w, r, "This search result has expired. Search again.", 409, "/add")
		return
	}
	app.previewFeed(w, r, choice.locator, subscriptionOptions{}, "directory")
}

// handleDirectoryConfirm confirms a previewed directory or direct public feed.
func (app *App) handleDirectoryConfirm(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundManagement(w) {
		return
	}
	keys := []string{"choice", "confirm"}
	if _, chosen := r.PostForm["audio_format"]; chosen {
		keys = append(keys, "audio_format")
	}
	format := field(r, "audio_format")
	folder := ""
	if typed, supplied := r.PostForm["folder"]; supplied {
		keys = append(keys, "folder")
		folder = folderName(strings.TrimSpace(typed[0]))
	}
	if !directoryForm(r, keys...) || !validRootBinding(field(r, "choice")) || field(r, "confirm") != "yes" || format != "" && !validAudioFormat(format) {
		app.managementRefusal(w, r, "Tick the confirmation, then try again.", 400, "/add")
		return
	}
	// The preview stays usable when only the folder name has to change.
	if slices.Contains(keys, "folder") {
		if !validPodcastFolder(folder) || len(readableName(field(r, "folder"), 1<<20)) > maxFolderNameLen {
			app.managementRefusal(w, r, "This folder name can’t be used. Go back and enter a shorter name with at least one letter or digit.", 422, "/add")
			return
		}
		taken, e := folderOccupancy(r.Context(), app.Roots)
		occupied := false
		if e == nil {
			occupied, e = taken(folder)
		}
		if e != nil {
			app.unavailablePage(w, r, "Your podcasts could not be read.")
			return
		}
		if occupied {
			app.managementRefusal(w, r, "This folder name is already taken. Go back and choose another one.", 409, "/add")
			return
		}
	}
	choice, ok := app.choices.takeChoice(csrfToken(r), field(r, "choice"), true)
	if !ok {
		app.managementRefusal(w, r, "This preview has expired. Search again.", 409, "/add")
		return
	}
	existing, e := app.directoryDuplicate(r.Context(), choice.locator)
	if e != nil || existing {
		app.managementRefusal(w, r, "You may already be subscribed to this feed, or PodCairn is busy. Look at your podcasts, then try again.", 409, "/add")
		return
	}
	if slices.Contains(keys, "audio_format") {
		choice.opts.audioFormat = format
	}
	app.enqueue(w, r, []schedulerJob{{kind: "add", locator: choice.locator, strictMetadata: choice.opts.strict, plainHTTP: choice.opts.plainHTTP, audioFormat: choice.opts.audioFormat, folder: folder}})
}
