package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompanionVersionRefresh(t *testing.T) {
	ctx := t.Context()
	decl := `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain" language="en"/>`
	r, media := companionPendingFixture(t, decl)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	content := []byte("First synthetic transcript")
	etag := `"first"`
	status := http.StatusOK
	requests := 0
	wantConditional := ""
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		requests++
		if req.Header.Get("If-None-Match") != wantConditional {
			t.Fatalf("unexpected conditional %q", req.Header.Get("If-None-Match"))
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("ambient auth")
		}
		resp := syntheticResponse(req, content, "text/plain")
		resp.StatusCode = status
		resp.Header.Set("ETag", etag)
		if status == http.StatusNotModified {
			resp = syntheticResponse(req, nil, "text/plain")
			resp.StatusCode = status
		}
		return resp, nil
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	acquire := func() {
		t.Helper()
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("expected companion work")
		}
	}
	current := func(locator string) (string, []byte) {
		t.Helper()
		var id string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT a.asset_id FROM companion_declarations d JOIN companion_assets a ON a.asset_id=d.current_id WHERE d.locator=? AND a.storage_kind='file'`, locator).Scan(&id)
		}))
		return id, testCompanionOriginal(t, r, id)
	}
	refresh := func(title, declaration string) {
		t.Helper()
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>` + title + `</title><guid>synthetic-episode</guid><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/>` + declaration + `</item></channel></rss>`))
		catMust(t, e)
		scope := testCatalogueFeedScope(int64(m.Generation))
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, scope, f))
	}
	forceDue := func() {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
			return e
		}))
	}
	locator := "https://example.invalid/transcript.txt"
	declaration := func() (string, string) {
		t.Helper()
		var id, key string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT declaration_id,recognition_key FROM companion_declarations WHERE locator=?`, locator).Scan(&id, &key)
		}))
		return id, key
	}
	declarationID, key := declaration()
	if declarationID == key || key != companionRecognitionKey(testPodcastID, j.id, "transcript", locator, "text/plain", "en", "") {
		t.Fatal("recognition and declaration identities not separated")
	}
	// Recognition-key collision with an inconsistent publisher tuple must not
	// mutate or silently adopt the existing declaration.
	if e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return recordExternalDeclaration(ctx, tx, key, companionAsset{podcast: testPodcastID, episode: j.id, kind: "transcript", locator: "https://example.invalid/other.txt", mime: "text/plain", language: "en"}, "collision")
	}); e == nil {
		t.Fatal("inconsistent recognition tuple accepted")
	}
	acquire()
	first, firstBody := current(locator)
	if first == declarationID || first == key {
		t.Fatal("retained version reused declaration identity")
	}
	if !bytes.Equal(firstBody, content) {
		t.Fatal("first body")
	}
	// Neither a membership without an observation nor an observation from
	// a future generation is valid in a checked catalogue transaction.
	for _, statement := range []string{
		`DELETE FROM companion_versions WHERE declaration_id=?`,
		`UPDATE companion_versions SET last_generation=last_generation+100 WHERE declaration_id=?`,
		`UPDATE companion_versions SET source_generation=source_generation+100 WHERE declaration_id=?`,
	} {
		if e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(statement, declarationID)
			return e
		}); e == nil {
			t.Fatalf("checked catalogue accepted %s", statement)
		}
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	// An unchanged episode in a fresh feed is not immediately re-fetched.
	refresh("Episode", decl)
	if id, observedKey := declaration(); id != declarationID || observedKey != key {
		t.Fatal("unchanged publisher tuple changed identity")
	}
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if !done || requests != 1 {
		t.Fatal("unnecessary fetch")
	}
	// A corrected publisher observation triggers revalidation; existing original
	// remains available at its original asset identity.
	content = []byte("Corrected synthetic transcript")
	wantConditional = etag
	etag = `"second"`
	refresh("Episode updated", decl)
	acquire()
	second, b := current(locator)
	if first == second || second == declarationID || second == key || !bytes.Equal(b, content) {
		t.Fatal("correction not retained")
	}
	catalogueCount(t, r.catalogue, "companion_assets", 2)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var h string
		if e := q.QueryRowContext(ctx, `SELECT sha256 FROM companion_assets WHERE asset_id=? AND storage_kind='file'`, first).Scan(&h); e != nil {
			return e
		}
		if !bytes.Equal(testCompanionOriginal(t, r, first), firstBody) || h != catalogueDigest(firstBody) {
			t.Fatal("old baseline changed")
		}
		return nil
	}))
	refs, e := loadCompanionRSSRefs(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if len(refs[j.id]) != 1 || refs[j.id][0].id != second {
		t.Fatal("obsolete version advertised", refs[j.id])
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	assertRSS := func(want string) {
		t.Helper()
		code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
		if code != 200 || bytes.Count(body, []byte("<podcast:transcript ")) != 1 || !bytes.Contains(body, []byte("/asset/"+want+"\"")) {
			t.Fatalf("current transcript selection failed: %d %s", code, body)
		}
	}
	assertRSS(second)
	// Management identifies the current and historical immutable versions,
	// independently of which version RSS exposes.
	inspection, e := readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
	catMust(t, e)
	versions := map[string]string{}
	selection := map[string]string{}
	for _, asset := range inspection.Materials {
		versions[asset.ID] = asset.Version
		selection[asset.ID] = asset.Selection
	}
	if versions[first] != "Older version" || versions[second] != "Newest kept" || !strings.Contains(inspection.RSSState, "Can be offered") {
		t.Fatal("inspection lost version or eligibility evidence", versions, inspection.RSSState)
	}
	if !inspection.HasGrant || !strings.Contains(selection[second], "First choice for this episode") || !strings.Contains(selection[first], "Not the first choice") {
		t.Fatal("inspection lost selection evidence", selection)
	}
	for _, v := range []struct {
		id   string
		body []byte
	}{{first, firstBody}, {second, content}} {
		code, _, got := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+v.id, cred, nil, nil)
		if code != 200 || !bytes.Equal(got, v.body) {
			t.Fatal("version not independently addressable", code)
		}
	}
	// A 304 acknowledges the stored scoped baseline, not a new body.
	forceDue()
	wantConditional = etag
	status = http.StatusNotModified
	acquire()
	catalogueCount(t, r.catalogue, "companion_assets", 2)
	// A failed refresh must not replace the current body or fetch continuously.
	forceDue()
	status = http.StatusNotFound
	done, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	if e == nil || done {
		t.Fatal("failure not reported")
	}
	id, b := current(locator)
	if id != second || !bytes.Equal(b, content) {
		t.Fatal("failed refresh replaced original")
	}
	due, e := dueCompanionPodcasts(ctx, r.catalogue, time.Now())
	catMust(t, e)
	if len(due) != 0 {
		t.Fatal("failed refresh ignored backoff")
	}
	// Signed locator rotation with identical content reuses the already verified
	// asset, but the new declaration and its effective scope survive separately.
	status = http.StatusOK
	wantConditional = ""
	rotated := `<podcast:transcript url="https://example.invalid/transcript.txt?revision=2" type="text/plain" language="en"/>`
	refresh("Episode updated", rotated)
	acquire()
	id, b = current(locator + "?revision=2")
	if id != second || !bytes.Equal(b, content) {
		t.Fatal("duplicate retained body")
	}
	catalogueCount(t, r.catalogue, "companion_assets", 2)
	catalogueCount(t, r.catalogue, "companion_declarations", 2)
	catalogueCount(t, r.catalogue, "companion_versions", 3)
	forceDue()
	refresh("Episode updated", "")
	done, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if !done {
		t.Fatal("withdrawn originals re-fetched")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	// The old baseline remains usable even if a newer version is damaged.
	catMust(t, os.WriteFile(testCompanionPath(t, r, second), []byte("damaged"), privateFileMode))
	st, _, e := verifyCompanion(ctx, r, testPodcastID, second, maxCompanionBytes)
	catMust(t, e)
	if st != "mismatch" {
		t.Fatal(st)
	}
	assertRSS(first)
	inspection, e = readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "", second)
	catMust(t, e)
	if len(inspection.Materials) != 1 || !strings.Contains(inspection.Materials[0].Distribution, "Not offered") || inspection.Materials[0].Selection != "" {
		t.Fatal("damaged asset represented as selected", inspection.Materials)
	}
	code, _, got := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+first, cred, nil, nil)
	if code != 200 || !bytes.Equal(got, firstBody) {
		t.Fatal("original fallback lost")
	}
	code, _, _ = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+second, cred, nil, nil)
	if code != 404 {
		t.Fatal("damaged version served")
	}
}

func TestCompanionRefreshUnsolicited304(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, nil, "text/plain")
		resp.StatusCode = http.StatusNotModified
		return resp, nil
	})
	_, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	if !errors.Is(e, errOutboundFetch) {
		t.Fatal("unsolicited 304 accepted", e)
	}
	catalogueCount(t, r.catalogue, "companion_versions", 0)
}

func TestCompanionVersionRestartRestore(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>restart-episode</guid><pubDate>Tue, 06 Jan 2026 00:00:00 GMT</pubDate><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/></item></channel></rss>`
	f, e := ParseFeed([]byte(xml))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), f))
	original := []byte("Original synthetic transcript")
	body := original
	wantValidator := ""
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("If-None-Match") != wantValidator {
			t.Fatal("wrong source validator")
		}
		resp := syntheticResponse(req, body, "text/plain")
		resp.Header.Set("ETag", `"current"`)
		return resp, nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var oldID, declarationID, recognitionKey string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT current_id,declaration_id,recognition_key FROM companion_declarations`).Scan(&oldID, &declarationID, &recognitionKey)
	}))
	catMust(t, r.Close())

	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()

	catalogueCount(t, r.catalogue, "companion_versions", 1)
	body = []byte("New synthetic transcript")
	wantValidator = `"current"`
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
		return e
	}))
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	catalogueCount(t, r.catalogue, "companion_assets", 2)
	// Reopen before source rotation; the old validator must not be used by a
	// new source even if the identical transcript locator is declared again.
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, rotateCatalogueSource(ctx, r.catalogue, testPodcastID, "https://example.invalid/new-feed"))
	wantValidator = ""
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if !done {
		t.Fatal("unaccepted rotated source authorized acquisition")
	}
	m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, feedScope{requested: "https://example.invalid/new-feed", effective: "https://example.invalid/new-feed", source: int64(m.SourceGeneration), generation: int64(m.Generation)}, f))
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	check := func(r *archiveRoots) {
		c := r.catalogue
		t.Helper()
		catalogueCount(t, c, "companion_assets", 2)
		catalogueCount(t, c, "companion_versions", 3)
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			var h string
			if e := q.QueryRowContext(ctx, `SELECT sha256 FROM companion_assets WHERE asset_id=? AND storage_kind='file'`, oldID).Scan(&h); e != nil {
				return e
			}
			if !bytes.Equal(testCompanionOriginal(t, r, oldID), original) || h != catalogueDigest(original) {
				t.Fatal("retained baseline changed")
			}
			var currentID, restoredID, restoredKey string
			if e := q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256,d.declaration_id,d.recognition_key FROM companion_declarations d JOIN companion_assets a ON a.asset_id=d.current_id WHERE d.source_generation=1 AND a.storage_kind='file'`).Scan(&currentID, &h, &restoredID, &restoredKey); e != nil {
				return e
			}
			if !bytes.Equal(testCompanionOriginal(t, r, currentID), body) || h != catalogueDigest(body) || restoredID != declarationID || restoredKey != recognitionKey {
				t.Fatal("current version changed")
			}
			return nil
		}))
		catMust(t, c.fullIntegrity(ctx))
	}
	check(r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		check(rest)
		catMust(t, rest.Close())
	}
}

// An unchanged file is asked for again after as long as it has been kept.
func TestCompanionRefreshGrowsWithAge(t *testing.T) {
	const day = 24 * time.Hour
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	var body []byte
	status := http.StatusOK
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			raw, e := os.ReadFile("testdata/media/plain.mp3")
			return syntheticResponse(req, raw, "audio/mpeg"), e
		}
		resp := syntheticResponse(req, body, "text/plain")
		resp.StatusCode = status
		resp.Header.Set("ETag", `"synthetic"`)
		return resp, nil
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	for _, step := range []struct {
		name   string
		age    time.Duration // of the kept file at the request
		body   string
		status int
		want   time.Duration
	}{
		{"new", 0, "first", http.StatusOK, day},
		{"unchanged young", time.Hour, "first", http.StatusOK, day},
		{"unchanged", 5 * day, "first", http.StatusOK, 5 * day},
		{"not modified", 9 * day, "", http.StatusNotModified, 9 * day},
		{"unchanged long", 400 * day, "", http.StatusNotModified, 30 * day},
		{"clock set back", -9 * day, "", http.StatusNotModified, day},
		{"changed", 400 * day, "second", http.StatusOK, day},
		{"changed back", 400 * day, "first", http.StatusOK, day},
	} {
		t.Run(step.name, func(t *testing.T) {
			body, status = []byte(step.body), step.status
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0`)
				return e
			}))
			var kept []string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var list string
				e := q.QueryRowContext(ctx, `SELECT coalesce(group_concat(asset_id),'') FROM companion_files`).Scan(&list)
				kept = strings.FieldsFunc(list, func(c rune) bool { return c == ',' })
				return e
			}))
			for _, id := range kept {
				at := time.Now().Add(-step.age)
				catMust(t, os.Chtimes(testCompanionPath(t, r, id), at, at))
			}
			before := time.Now()
			done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
			catMust(t, e)
			if done {
				t.Fatal("nothing was due")
			}
			var next int64
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT next_at FROM companion_declarations`).Scan(&next)
			}))
			if got := time.UnixMilli(next).Sub(before); got < step.want || got > step.want+time.Minute {
				t.Fatalf("asked again after %v, want %v", got, step.want)
			}
		})
	}
	if companionRefreshDelay(noteImageKind, day) < 365*day {
		t.Fatal("note pictures are asked for again")
	}
}

// A publisher that signs the audio address anew for every request of the feed
// must not be asked for all pictures of the podcast after every check.
func TestDeclarationHintIgnoresAddressParameters(t *testing.T) {
	entry := func(change func(*RSSItem)) string {
		item := RSSItem{Title: "Synthetic", Description: `<a href="https://links.invalid/a?b=1&c=2">link</a>?`, Enclosure: RSSEnclosure{URL: "https://media.invalid/1.mp3?token=a&expires=1", Length: "5", Type: "audio/mpeg"}}
		alternate, e := json.Marshal([]RSSEnclosure{{URL: "https://media.invalid/1.opus?token=a&expires=1"}})
		catMust(t, e)
		item.AlternateJSON = string(alternate)
		change(&item)
		raw, e := json.Marshal(item)
		catMust(t, e)
		return declarationHint(raw)
	}
	before := entry(func(*RSSItem) {})
	for _, tc := range []struct {
		name   string
		same   bool
		change func(*RSSItem)
	}{
		{"signed anew", true, func(v *RSSItem) { v.Enclosure.URL = "https://media.invalid/1.mp3?token=b&expires=22" }},
		{"alternate signed anew", true, func(v *RSSItem) {
			v.AlternateJSON = strings.ReplaceAll(v.AlternateJSON, "token=a", "token=bcd")
		}},
		{"other file", false, func(v *RSSItem) { v.Enclosure.URL = "https://media.invalid/2.mp3?token=a&expires=1" }},
		{"other length", false, func(v *RSSItem) { v.Enclosure.Length = "6" }},
		{"other title", false, func(v *RSSItem) { v.Title += "!" }},
		{"text behind an address", false, func(v *RSSItem) { v.Description += "more" }},
		{"other alternate", false, func(v *RSSItem) { v.AlternateJSON = strings.Replace(v.AlternateJSON, "1.opus", "2.opus", 1) }},
	} {
		if same := entry(tc.change) == before; same != tc.same {
			t.Errorf("%s: same %t", tc.name, same)
		}
	}
	if raw := []byte(`{"Title":"no parameters?","URL":"https://media.invalid/1.mp3"}`); declarationHint(raw) != catalogueDigest(raw) {
		t.Error("an entry without parameters counts as changed after an update")
	}
}
