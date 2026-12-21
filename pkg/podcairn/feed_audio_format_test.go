package podcairn

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDeclaredAudioFormat(t *testing.T) {
	for _, tc := range []struct {
		url, mime, want string
	}{
		{"https://example.invalid/a.flac", "audio/flac", "flac"},
		// The file name wins over a MIME declaration copied from another edition.
		{"https://example.invalid/a.m4a", "audio/mpeg", "m4a"},
		{"https://example.invalid/a.opus", "application/vnd.apple.pages", "opus"},
		{"https://example.invalid/a.MP3?x=1", "", "mp3"},
		{"https://example.invalid/stream", "audio/x-flac", "flac"},
		{"https://example.invalid/stream", "audio/ogg; codecs=vorbis", "ogg"},
		{"https://example.invalid/stream", "application/octet-stream", ""},
		{"https://example.invalid/a.txt", "", ""},
	} {
		if got := declaredAudioFormat(RSSEnclosure{URL: tc.url, Type: tc.mime}); got != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.url, tc.mime, got, tc.want)
		}
	}
}

const audioFormatItems = `<item><guid>g1</guid><title>One</title>` +
	`<enclosure url="https://publisher.example/1.mp3" length="100" type="audio/mpeg"/>` +
	`<enclosure url="https://publisher.example/1.m4a" length="150" type="audio/mpeg"/>` +
	`<enclosure url="https://publisher.example/1.flac" length="900" type="audio/flac"/></item>` +
	`<item><guid>g2</guid><title>Two</title>` +
	`<enclosure url="https://publisher.example/2.mp3" length="100" type="audio/mpeg"/>` +
	`<enclosure url="https://publisher.example/2.m4a" length="150" type="audio/mp4"/></item>` +
	`<item><title>Guidless</title>` +
	`<enclosure url="https://publisher.example/3.mp3" length="100" type="audio/mpeg"/>` +
	`<enclosure url="https://publisher.example/3.flac" length="900" type="audio/flac"/></item>` +
	`<item><guid>g4</guid><title>Single</title><enclosure url="https://publisher.example/4.mp3" length="100" type="audio/mpeg"/></item>`

const audioFormatFeed = `<rss><channel><title>Synthetic Formats</title>` + audioFormatItems + `</channel></rss>`

func TestOfferedAudioFormats(t *testing.T) {
	f, e := ParseFeed([]byte(audioFormatFeed))
	catMust(t, e)
	got := offeredAudioFormats(f)
	want := []audioFormatOffer{
		{Value: "flac", Label: "FLAC (lossless)", Items: 1, Recommended: true},
		{Value: "m4a", Label: "M4A / AAC", Items: 2},
		{Value: "mp3", Label: "MP3", Items: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("offers: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("offer %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// Without a lossless edition, the lossy format that is most often the
	// largest file of the same item is recommended.
	lossy := strings.ReplaceAll(audioFormatFeed, `<enclosure url="https://publisher.example/1.flac" length="900" type="audio/flac"/>`, "")
	f, e = ParseFeed([]byte(lossy))
	catMust(t, e)
	for _, o := range offeredAudioFormats(f) {
		if o.Recommended != (o.Value == "m4a") {
			t.Fatalf("lossy recommendation: %+v", offeredAudioFormats(f))
		}
	}
	// A feed with one format per item offers no choice.
	f, e = ParseFeed([]byte(previewFixture))
	catMust(t, e)
	if offeredAudioFormats(f) != nil {
		t.Fatal("choice offered for single-format items")
	}
}

func TestApplyAudioFormat(t *testing.T) {
	for _, tc := range []struct {
		format string
		want   []string
	}{
		{"", []string{"1.mp3", "2.mp3", "3.mp3", "4.mp3"}},
		{"flac", []string{"1.flac", "2.mp3", "3.mp3", "4.mp3"}},
		{"m4a", []string{"1.m4a", "2.m4a", "3.mp3", "4.mp3"}},
		{"opus", []string{"1.mp3", "2.mp3", "3.mp3", "4.mp3"}},
	} {
		f, e := ParseFeed([]byte(audioFormatFeed))
		catMust(t, e)
		catMust(t, applyAudioFormat(f, tc.format))
		for i, item := range f.Channel.Items {
			if !strings.HasSuffix(item.Enclosure.URL, "/"+tc.want[i]) {
				t.Fatalf("%q item %d: %s", tc.format, i, item.Enclosure.URL)
			}
			// The accepted item reproduces the same selection, including
			// its advisory length, when it is validated again later.
			ep, e := observe(item)
			catMust(t, e)
			if ep.EnclosureURL != item.Enclosure.URL || ep.EnclosureLength <= 0 {
				t.Fatalf("%q item %d observation: %+v", tc.format, i, ep)
			}
		}
	}
	f, e := ParseFeed([]byte(audioFormatFeed))
	catMust(t, e)
	if e := applyAudioFormat(f, "wma"); !errors.Is(e, errSettings) {
		t.Fatalf("unknown format: %v", e)
	}
	// A recorded preference must agree with the selected declaration.
	catMust(t, applyAudioFormat(f, "flac"))
	item := f.Channel.Items[0]
	item.Enclosure = f.Channel.Items[1].Enclosure
	if _, e := observe(item); !errors.Is(e, errAmbiguousEnclosure) {
		t.Fatalf("mismatched preference accepted: %v", e)
	}
	item = f.Channel.Items[3]
	item.AudioFormat = "flac"
	if _, e := observe(item); !errors.Is(e, errAmbiguousEnclosure) {
		t.Fatalf("preference without declarations accepted: %v", e)
	}
}

func audioFormatOf(t *testing.T, c *catalogue, podcast string) string {
	t.Helper()
	var f sql.NullString
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT audio_format FROM podcasts WHERE podcast_id=?`, podcast).Scan(&f)
	}))
	return f.String
}

func episodeLocators(t *testing.T, c *catalogue, podcast string) map[string]string {
	t.Helper()
	out := map[string]string{}
	catMust(t, c.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT coalesce(guid,''),coalesce(current_locator,'') FROM episodes WHERE podcast_id=?`, podcast)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var guid, loc string
			if e := rows.Scan(&guid, &loc); e != nil {
				return e
			}
			out[guid] = loc
		}
		return rows.Err()
	}))
	return out
}

// The preview offers the formats with the best preselected; the choice is
// carried by the confirmation, stored, applied, and can be changed later.
func TestAudioFormatSubscriptionChoice(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	app.directory = nil
	const source = "https://publisher.example/formats"
	app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(audioFormatFeed), "application/rss+xml"), nil
	})
	w := request(h, postRequest("/add/rss-preview", s, url.Values{"url": {source}}))
	if w.Code != 200 {
		t.Fatalf("preview: %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{`value="flac" checked`, "FLAC (lossless) — recommended", `value="m4a"`, `value="mp3"`, `value=""`} {
		if !strings.Contains(body, want) {
			t.Fatalf("preview lacks %q", want)
		}
	}
	choice := managementHidden(t, body, "choice")
	if w := request(h, postRequest("/add/confirm", s, url.Values{"choice": {choice}, "confirm": {"yes"}, "audio_format": {"wma"}})); w.Code != 400 {
		t.Fatalf("unknown format confirmed: %d", w.Code)
	}
	w = request(h, postRequest("/add/rss-preview", s, url.Values{"url": {source}}))
	choice = managementHidden(t, w.Body.String(), "choice")
	if w := request(h, postRequest("/add/confirm", s, url.Values{"choice": {choice}, "confirm": {"yes"}, "audio_format": {"flac"}})); w.Code != 202 {
		t.Fatalf("confirm: %d", w.Code)
	}
	job := app.scheduler.queue[len(app.scheduler.queue)-1]
	if job.audioFormat != "flac" || job.key() == (schedulerJob{kind: "add", locator: job.locator}).key() {
		t.Fatalf("choice not carried by the add job: %+v", job)
	}
	app.scheduler.runJob(job)
	var added string
	catMust(t, app.Roots.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT podcast_id FROM podcasts WHERE source_url=?`, source).Scan(&added)
	}))
	if audioFormatOf(t, app.Roots.catalogue, added) != "flac" {
		t.Fatal("choice not stored")
	}
	catMust(t, refreshCatalogue(t.Context(), app.Roots, app.Client, added, nil))
	locs := episodeLocators(t, app.Roots.catalogue, added)
	if locs["g1"] != "https://publisher.example/1.flac" || locs["g2"] != "https://publisher.example/2.mp3" {
		t.Fatalf("flac selection: %v", locs)
	}

	// Changing the choice invalidates the accepted snapshot; episodes that
	// are not archived yet follow it from the next refresh.
	page := request(h, sessionGet("/podcasts/"+publicID(added), s))
	if !strings.Contains(page.Body.String(), `id="audio-format"`) {
		t.Fatal("settings lack the audio format choice")
	}
	for value, want := range map[string]bool{"flac": true, "m4a": true, "mp3": true, "opus": false, "wav": false} {
		if strings.Contains(page.Body.String(), `<option value="`+value+`"`) != want {
			t.Fatalf("format %s listed: want %t", value, want)
		}
	}
	form := url.Values{"generation": {managementHidden(t, page.Body.String(), "generation")}, "source-generation": {managementHidden(t, page.Body.String(), "source-generation")}}
	for _, bad := range [][]string{{"wma"}, {"m4a", "m4a"}} {
		form["audio_format"] = bad
		if w := request(h, postRequest("/podcasts/"+publicID(added)+"/audio-format", s, form)); w.Code < 400 {
			t.Fatalf("invalid choice %v accepted: %d", bad, w.Code)
		}
	}
	form["audio_format"] = []string{"m4a"}
	if w := request(h, postRequest("/podcasts/"+publicID(added)+"/audio-format", s, form)); w.Code != 303 {
		t.Fatalf("change: %d %s", w.Code, w.Body.String())
	}
	if audioFormatOf(t, app.Roots.catalogue, added) != "m4a" {
		t.Fatal("change not stored")
	}
	if page := request(h, sessionGet("/podcasts/"+publicID(added), s)); !strings.Contains(page.Body.String(), `<option value="m4a" selected>`) {
		t.Fatal("saved choice not shown")
	}
	catMust(t, refreshCatalogue(t.Context(), app.Roots, app.Client, added, nil))
	locs = episodeLocators(t, app.Roots.catalogue, added)
	if locs["g1"] != "https://publisher.example/1.m4a" || locs["g2"] != "https://publisher.example/2.m4a" || locs["g4"] != "https://publisher.example/4.mp3" {
		t.Fatalf("m4a selection: %v", locs)
	}
	form["audio_format"] = []string{""}
	page = request(h, sessionGet("/podcasts/"+publicID(added), s))
	form["generation"] = []string{managementHidden(t, page.Body.String(), "generation")}
	if w := request(h, postRequest("/podcasts/"+publicID(added)+"/audio-format", s, form)); w.Code != 303 || audioFormatOf(t, app.Roots.catalogue, added) != "" {
		t.Fatalf("reset: %d", w.Code)
	}
}

func sessionGet(path string, session testSession) *http.Request {
	r := protectedRequest("GET", path, nil)
	r.AddCookie(session.cookie)
	return r
}

// An archived episode keeps its file and stays in good standing when the
// operator later prefers another edition; only unarchived episodes follow.
func TestAudioFormatChangeKeepsArchivedEpisode(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	item := func(guid, date string) string {
		return `<item><guid>` + guid + `</guid><title>` + guid + `</title><pubDate>` + date + `</pubDate>` +
			`<enclosure url="https://media.example/` + guid + `.mp3" length="` + strconv.Itoa(len(raw)) + `" type="audio/mpeg"/>` +
			`<enclosure url="https://media.example/` + guid + `.flac" length="900000" type="audio/flac"/></item>`
	}
	feed := `<rss><channel><title>Series</title>` + item("first", "Mon, 05 Jan 2026 10:00:00 GMT") + item("second", "Tue, 06 Jan 2026 10:00:00 GMT") + `</channel></rss>`
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "media.example" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscriptionWithOptions(ctx, r, client, "https://publisher.example/series.xml", subscriptionOptions{audioFormat: "mp3"})
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if !strings.HasSuffix(j.ep.EnclosureURL, ".mp3") {
		t.Fatalf("mp3 edition not selected: %s", j.ep.EnclosureURL)
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	before, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)

	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE podcasts SET audio_format='flac',generation=generation+1,accepted_source_generation=NULL,accepted_generation=NULL,snapshot_sha256=NULL,validator_requested=NULL,validator_effective=NULL,validator_representation=NULL,validator_auth_generation=NULL,etag=NULL,last_modified=NULL WHERE podcast_id=?`, id)
		if e == nil {
			_, e = tx.ExecContext(ctx, `DELETE FROM accepted_items WHERE podcast_id=?`, id)
		}
		return e
	}))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT guid,phase,coalesce(error_code,''),current_locator,coalesce(advisory_length,0) FROM episodes WHERE podcast_id=? ORDER BY guid`, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var guid, phase, code, loc string
			var length int64
			if e := rows.Scan(&guid, &phase, &code, &loc, &length); e != nil {
				return e
			}
			switch {
			case guid == "first" && (phase != "archived" || code != "" || !strings.HasSuffix(loc, "first.mp3")):
				t.Fatalf("archived episode disturbed: %s %s %s", phase, code, loc)
			case guid == "second" && (phase != "pending" || code != "" || !strings.HasSuffix(loc, "second.flac") || length != 900000):
				t.Fatalf("pending episode did not follow the choice: %s %s %s %d", phase, code, loc, length)
			}
		}
		return rows.Err()
	}))
	after, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if after.hash != before.hash || after.name != before.name {
		t.Fatal("archived original changed")
	}
	assertUpgradeBytes(t, filepath.Join(media, after.folder, after.name), raw)
}

func TestAudioFormatChoicesFollowTheFeed(t *testing.T) {
	if got := (PodcastMeta{}).AudioFormatChoices(); len(got) != 0 {
		t.Fatalf("choice without alternatives: %+v", got)
	}
	got := (PodcastMeta{OfferedAudioFormats: "opus,mp3", AudioFormat: "flac"}).AudioFormatChoices()
	if len(got) != 3 || got[0].Value != "flac" || !got[0].Selected || !strings.Contains(got[0].Label, "not offered") || got[1].Value != "opus" || got[2].Value != "mp3" {
		t.Fatalf("saved choice not kept visible: %+v", got)
	}
}
