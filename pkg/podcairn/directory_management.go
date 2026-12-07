package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"time"
)

const directoryChoiceTTL = 5 * time.Minute
const directoryChoiceLimit = 256

type directoryChoice struct {
	session, locator string
	confirm          bool
	expires          time.Time
}
type directoryChoiceView struct {
	Provider, Title, Author, Token string
	Existing                       bool
}
type directoryPreviewView struct {
	Title, Author, Token string
	Episodes             int
}

func (d *directoryLookup) expireChoices(now time.Time) {
	for id, p := range d.choices {
		if !now.Before(p.expires) {
			delete(d.choices, id)
		}
	}
}
func (d *directoryLookup) clearSession(session string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.expireChoices(time.Now())
	for id, p := range d.choices {
		if p.session == session {
			delete(d.choices, id)
		}
	}
}
func (d *directoryLookup) putChoice(session, locator string, confirm bool) (string, error) {
	if session == "" || !validPublicLocator(locator) || directoryPrivateLocator(locator) || directoryContainsSecret(locator, d.providerSecrets()...) {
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
	d.choices[id] = directoryChoice{session: session, locator: locator, confirm: confirm, expires: time.Now().Add(directoryChoiceTTL)}
	return id, nil
}
func (d *directoryLookup) takeChoice(session, id string, confirm bool) (directoryChoice, bool) {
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
	return AddData{CSRF: csrfToken(r), DirectoryProviders: app.directory.names()}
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
		http.Error(w, "invalid directory search", 400)
		return
	}
	report, e := app.directory.search(r.Context(), field(r, "query"), field(r, "country"), field(r, "provider"))
	if e != nil {
		http.Error(w, "directory search invalid or busy", 400)
		return
	}
	data := app.directoryAddData(r)
	data.DirectorySearched = true
	data.DirectoryUnavailable = report.Unavailable
	app.directory.clearSession(data.CSRF)
	for _, v := range report.Results {
		view := directoryChoiceView{Provider: v.Provider, Title: v.Title, Author: v.Author}
		if v.locator != "" {
			existing, e := app.directoryDuplicate(r.Context(), v.locator)
			if e != nil {
				http.Error(w, "archive unavailable", 503)
				return
			}
			view.Existing = existing
			if !existing {
				view.Token, e = app.directory.putChoice(data.CSRF, v.locator, false)
				if e != nil {
					http.Error(w, "directory result unavailable", 503)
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
		app.managementRefusal(w, r, "invalid directory selection", 400, "/add")
		return
	}
	if !app.directory.enter() {
		app.managementRefusal(w, r, "directory busy", 429, "/add")
		return
	}
	defer app.directory.leave()
	choice, ok := app.directory.takeChoice(csrfToken(r), field(r, "choice"), false)
	if !ok {
		app.managementRefusal(w, r, "directory selection expired", 409, "/add")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), directoryTimeout)
	defer cancel()
	existing, e := app.directoryDuplicate(ctx, choice.locator)
	if e != nil || existing {
		app.managementRefusal(w, r, "feed already subscribed or archive unavailable", 409, "/add")
		return
	}
	// This is the ordinary checked feed parser and observation validator, not
	// directory-supplied metadata or a new acquisition implementation.
	feed, effective, _, e := fetchCatalogueSnapshot(scopedClient(ctx, app.Client, nil), choice.locator)
	defer feed.releaseCapacity()
	if e != nil || feed == nil || ctx.Err() != nil || directoryPrivateLocator(effective) {
		app.managementRefusal(w, r, "original public RSS feed unavailable", 422, "/add")
		return
	}
	if e = prepareBlankGUIDs(ctx, nil, "", feed, true); e != nil {
		app.managementRefusal(w, r, "original RSS feed invalid", 422, "/add")
		return
	}
	if _, _, _, e = validatedFeedObservations(feed); e != nil {
		app.managementRefusal(w, r, "original RSS feed invalid", 422, "/add")
		return
	}
	// The preview contains only independently qualified publisher metadata.
	meta := PodcastMeta{FeedURL: choice.locator, ImageURL: feed.Channel.ImageURL(), descriptiveMetadata: true}
	privacy := collectFeedPrivacy(feed, choice.locator, effective)
	if privacy.capacityExceeded {
		app.managementRefusal(w, r, "original RSS feed exceeds deployment capacity", 422, "/add")
		return
	}
	classifyFeedPrivacy(&meta, privacy)
	data := app.directoryAddData(r)
	token, e := app.directory.putChoice(data.CSRF, choice.locator, true)
	if e != nil {
		app.managementRefusal(w, r, "directory selection unavailable", 503, "/add")
		return
	}
	data.DirectoryPreview = &directoryPreviewView{Title: publicText(&meta, feed.Channel.Title, "Podcast"), Author: publicText(&meta, feed.Channel.Author(), ""), Episodes: len(feed.Channel.Items), Token: token}
	app.render(w, r, "add.html", data)
}
func (app *App) handleDirectoryConfirm(w http.ResponseWriter, r *http.Request) {
	if app.directory == nil {
		http.NotFound(w, r)
		return
	}
	if !app.requireBoundManagement(w) {
		return
	}
	if !directoryForm(r, "choice", "confirm") || !validRootBinding(field(r, "choice")) || field(r, "confirm") != "yes" {
		app.managementRefusal(w, r, "explicit confirmation required", 400, "/add")
		return
	}
	choice, ok := app.directory.takeChoice(csrfToken(r), field(r, "choice"), true)
	if !ok {
		app.managementRefusal(w, r, "directory preview expired", 409, "/add")
		return
	}
	existing, e := app.directoryDuplicate(r.Context(), choice.locator)
	if e != nil || existing {
		app.managementRefusal(w, r, "feed already subscribed or archive unavailable", 409, "/add")
		return
	}
	app.enqueue(w, r, []schedulerJob{{kind: "add", locator: choice.locator}})
}
