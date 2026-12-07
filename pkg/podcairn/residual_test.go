package podcairn

import (
	"bytes"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The catalogue replaced split JSON writes with a single transaction. Exercise
// the actual late-failure boundary and offline output on the native archive,
// including durable historical artwork privacy after a successful later poll.
func TestCatalogueRefreshRedactionSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	const token = "synthetic-artwork-private-value"
	const oldArt = "https://artwork.invalid/old.jpg"
	const newArt = "https://artwork.invalid/" + token + "/cover.jpg?key=" + token
	makeFeed := func(art, title string, includeItem bool) string {
		item := ""
		if includeItem {
			item = `<item><guid>synthetic-new-episode</guid><title>` + token + `</title><enclosure url="https://audio.invalid/recording.mp3" type="audio/mpeg"/></item>`
		}
		return `<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>` + title + `</title><itunes:image href="` + art + `"/>` + item + `</channel></rss>`
	}
	body := makeFeed(oldArt, "Ordinary archive", false)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, err := createCatalogueSubscriptionWithPrivacy(ctx, r, client, "https://example.invalid/feed", false)
	catMust(t, err)
	before, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	// The final podcast update follows the episode and locator writes. Abort
	// here, not before parsing or before the transaction has changed anything.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`CREATE TRIGGER synthetic_refresh_abort BEFORE UPDATE OF title ON podcasts BEGIN SELECT RAISE(ABORT,'synthetic refresh failure'); END`)
		return e
	}))
	body = makeFeed(newArt, token, true)
	if err = refreshCatalogue(ctx, r, client, id, nil); err == nil || !strings.Contains(err.Error(), "synthetic refresh failure") {
		t.Fatal("late transaction abort was not reached", err)
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DROP TRIGGER synthetic_refresh_abort`)
		return e
	}))
	catalogueCount(t, r.catalogue, "episodes", 0)
	catalogueCount(t, r.catalogue, "accepted_items", 0)
	m, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	if m.Generation != before.Generation || m.ImageURL != oldArt || m.Title != before.Title {
		t.Fatal("failed refresh changed accepted metadata")
	}
	catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
		var n int
		if e := conn.QueryRowContext(ctx, `SELECT count(*) FROM private_locators WHERE podcast_id=? AND value=?`, id, newArt).Scan(&n); e != nil {
			return e
		}
		if n != 0 {
			t.Fatal("failed refresh committed private locator")
		}
		return nil
	}))
	catMust(t, r.Close())
	checkOffline := func(wantEpisodes int) {
		t.Helper()
		for _, action := range []string{"list", "show", "export"} {
			out, e := localFixtureCommand(t, cfg, localRequest{Action: action, Archive: publicID(id), Confirm: true})
			catMust(t, e)
			if len(out) == 0 || bytes.Contains(out, []byte(token)) || bytes.Contains(out, []byte(newArt)) {
				t.Fatal("offline output missing or leaks", action)
			}
		}
		reopened, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		defer reopened.Close()
		catalogueCount(t, reopened.catalogue, "episodes", wantEpisodes)
		app := &App{Roots: reopened, Client: client, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
		app.scheduler = newScheduler(ctx, app)
		g := testGate(t, app)
		h := g.middleware(app.routes())
		for _, path := range []string{"/", "/podcasts/" + publicID(id)} {
			w := request(h, protectedRequest("GET", path, nil))
			if w.Code != 200 || strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), newArt) {
				t.Fatal("native view leaks after restart", path, w.Code)
			}
		}
		w := request(h, postRequest("/opml/export", sessionFor(t, g), nil))
		if w.Code != 200 || strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), newArt) {
			t.Fatal("native export leaks after restart", w.Code)
		}
	}
	checkOffline(0)
	r, err = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catMust(t, r.Close())
	checkOffline(1)
	r, err = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	// Once seen, the old artwork token is private historical evidence even
	// when the next valid publisher snapshot no longer declares that artwork.
	body = makeFeed(oldArt, token, true)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catMust(t, r.Close())
	checkOffline(1)
}

func TestStrictJSONStructuralPreflight(t *testing.T) {
	// Use supported settings/command shapes, not a retired index schema.
	var cfg struct {
		Version      int    `json:"version"`
		ArchiveID    string `json:"archive_id"`
		PollInterval string `json:"poll_interval"`
	}
	catMust(t, strictJSONDocument([]byte(`{"version":2,"archive_id":"synthetic","poll_interval":"1h"}`), &cfg))
	if cfg.Version != 2 || cfg.ArchiveID != "synthetic" || cfg.PollInterval != "1h" {
		t.Fatal("settings not decoded")
	}
	for _, input := range []string{
		`{"version":3,"Version":4}`,
		`{"version":3,"liſten_addr":"synthetic"}`,
		`{"version":3} []`,
		`{"version":3} ` + strings.Repeat("[", 100000) + `0` + strings.Repeat("]", 100000),
		`{"version":3,"extra":` + strings.Repeat("[", 17) + `0` + strings.Repeat("]", 17) + `}`,
		`{"version":3,"extra":[{}]`,
		`{"version":3,"extra":[` + strings.Repeat(`{},`, maxJSONCollectionEntries) + `{}]}`,
	} {
		before := cfg
		if err := strictJSONDocument([]byte(input), &cfg); err == nil || cfg != before {
			t.Fatal("structural validation occurred after typed mutation")
		}
	}
	var req localRequest
	catMust(t, strictJSONDocument([]byte(`{"action":"list"}`), &req))
	if req.Action != "list" {
		t.Fatal("command not decoded")
	}
	if strictJSONDocument([]byte(`{"action":"list","unknown":true}`), &req) == nil {
		t.Fatal("unknown command field accepted")
	}
}
