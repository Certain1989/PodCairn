package podcairn

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// A publisher signs every address anew at each check. What was never used and
// is stored nowhere else is forgotten after two days, everything else stays.
func TestForgetUnusedLocators(t *testing.T) {
	ctx := t.Context()
	r, _ := companionPendingFixture(t, "")
	token := func(n, check int) string { return fmt.Sprintf("Xk9%dQz7%dVw3Lm8", n, check) }
	address := func(n, check int) string {
		return fmt.Sprintf("https://example.invalid/%d.mp3?reader=Rt5Yh2Bn8Kp4&token=%s", n, token(n, check))
	}
	notes := make(map[int]string)
	accept := func(check int, episodes ...int) {
		t.Helper()
		var b strings.Builder
		b.WriteString(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title>`)
		for _, n := range episodes {
			fmt.Fprintf(&b, `<item><title>Episode %[1]d</title><guid>episode-%[1]d</guid><pubDate>Mon, 0%[1]d Jan 2024 00:00:00 GMT</pubDate><description>%[3]s</description><enclosure url="%[2]s" length="1" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/%[1]d.txt" type="text/plain"/></item>`, n, strings.ReplaceAll(address(n, check), "&", "&amp;"), notes[n])
		}
		b.WriteString(`</channel></rss>`)
		f, e := ParseFeed([]byte(b.String()))
		catMust(t, e)
		m, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(int64(m.Generation)), f))
	}
	known := func(value string) (private, unused bool) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE value=?1),EXISTS(SELECT 1 FROM unused_locators WHERE value=?1)`, value).Scan(&private, &unused)
		}))
		return private, unused
	}
	set := func(query string, args ...any) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }))
	}
	forget := func(after time.Duration) {
		t.Helper()
		catMust(t, forgetUnusedLocators(ctx, r, testPodcastID, time.Now().Add(after)))
		catMust(t, r.catalogue.fullIntegrity(ctx))
	}
	accept(1, 1, 2, 3, 4, 5, 6)
	accept(2, 1, 2, 3, 4, 5, 6)
	// 1 is asked for at the address of the second check. That it is no audio
	// changes nothing.
	var asked string
	job, e := nextCatalogueJobAfter(ctx, r.catalogue, testPodcastID, 2) // after the one of the fixture
	catMust(t, e)
	if e = ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		asked = req.URL.String()
		return syntheticResponse(req, []byte("no audio"), "audio/mpeg"), nil
	}), job); e == nil || asked != address(1, 2) {
		t.Fatal("not asked for", asked, e)
	}
	// The notes of 2 name a replaced token, in the way a link in markup does,
	// and the transcript of 3 another one.
	notes[2] = "Listen at example.invalid/x%3Fkey%3D" + token(2, 2)
	accept(3, 1, 2, 3, 4, 5, 6)
	notes[2] = ""
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		text := "Transcript"
		if req.URL.Path == "/3.txt" {
			text = "Transcript with " + token(3, 2)
		}
		return syntheticResponse(req, []byte(text), "text/plain"), nil
	})
	for done := false; !done; {
		var e error
		done, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget())
		catMust(t, e)
	}
	accept(4, 1, 2, 3, 4, 5, 6)
	for n := 1; n <= 6; n++ {
		if private, unused := known(address(n, 2)); !private || unused != (n != 1) {
			t.Fatal("an address got lost", n, private, unused)
		}
	}
	forget(47 * time.Hour)
	if private, _ := known(address(4, 2)); !private {
		t.Fatal("forgotten too early")
	}
	// An episode that is withheld because of a private value blocks all.
	set(`UPDATE episodes SET error_code='unqualified-media-disclosure' WHERE guid='episode-6'`)
	forget(55 * time.Hour)
	if private, _ := known(address(4, 2)); !private {
		t.Fatal("forgotten although an episode is withheld")
	}
	set(`UPDATE episodes SET error_code=NULL`)
	accept(5, 1, 2, 3, 4, 5, 6)
	forget(55 * time.Hour)
	for n := 1; n <= 6; n++ {
		stays := n <= 3
		if private, unused := known(address(n, 2)); private != stays || unused {
			t.Errorf("episode %d: address %v, still open %v", n, private, unused)
		}
		// The first address of an episode is part of its identity.
		if private, _ := known(address(n, 1)); !private {
			t.Error("the first address was forgotten", n)
		}
		if private, unused := known(address(n, 5)); !private || !unused {
			t.Error("a current address was forgotten", n)
		}
	}
	// An address that the feed names again is current again.
	accept(6, 1, 2, 3, 4, 5, 6)
	accept(5, 1, 2, 3, 4, 5, 6)
	accept(6, 1, 2, 3, 4, 5)
	catalogueCount(t, r.catalogue, "unused_locators WHERE replaced IS NULL", 5)
	forget(55 * time.Hour)
	if private, _ := known(address(6, 6)); private {
		t.Error("the address of an episode that left the feed stayed")
	}
	if private, _ := known(address(1, 6)); !private {
		t.Error("an address that came back was forgotten")
	}
	// An extra that is missing may contain anything, so the addresses stay, and
	// the podcast is not looked through again at every check.
	accept(7, 1, 2, 3, 4, 5)
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT f.asset_id FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.kind='transcript' LIMIT 1`).Scan(&asset)
	}))
	path := testCompanionPath(t, r, asset)
	catMust(t, os.Rename(path, path+".away"))
	for _, step := range []struct {
		after     time.Duration
		away, was bool
	}{{55 * time.Hour, true, true}, {56 * time.Hour, false, true}, {62 * time.Hour, false, false}} {
		if !step.away {
			_ = os.Rename(path+".away", path)
		}
		forget(step.after)
		if private, _ := known(address(5, 6)); private != step.was {
			t.Error("after", step.after, private)
		}
	}
	r.locatorsSearched.Store(testPodcastID, time.Now())
	r.forgetPodcast(testPodcastID)
	if _, kept := r.locatorsSearched.Load(testPodcastID); kept {
		t.Error("the time of the search outlives the podcast")
	}
}

// The search for stored values must know every table: one that belongs to a
// podcast is looked through, any other has to be named as harmless.
func TestUnusedLocatorTables(t *testing.T) {
	r, _ := companionPendingFixture(t, "")
	v := unusedLocators{due: map[string]bool{"x": true}, owners: map[string][]string{"synthetic-episode": {"x"}}}
	catMust(t, v.searchCatalogue(t.Context(), r.catalogue, testPodcastID, &secretMatcher{secrets: []string{"synthetic-episode"}}))
	if len(v.kept) != 1 {
		t.Fatal("a stored value was not found")
	}
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		for _, name := range unscopedTables {
			columns, e := companionIDs(t.Context(), q, `SELECT name FROM pragma_table_info(?)`, name)
			if e != nil || len(columns) == 0 || podcastRowsSQL(columns) != "" {
				t.Error("not a table without podcasts", name, e)
			}
		}
		return nil
	}))
}

func TestStoredTextForms(t *testing.T) {
	for stored, want := range map[string]string{
		`{"u":"https://e.invalid/?a=1\u0026token=AbC"}`: "a=1&token=abc",
		`<a href="?a=1&amp;token=AbC">`:                 "a=1&token=abc",
		`100% sure: a%253D1`:                            "a=1",
		`plain`:                                         "plain",
	} {
		found := false
		for _, form := range storedTextForms(stored) {
			found = found || strings.Contains(form, want)
		}
		if !found {
			t.Errorf("%q is not found in %q", want, stored)
		}
	}
}

// Addresses that got the same token at the same time do not all have to stay
// because one new episode stores it.
func TestSharedTokenKeepsOneAddress(t *testing.T) {
	v := unusedLocators{
		due: map[string]bool{"a": true, "b": true, "c": true},
		owners: map[string][]string{
			"token": {"a", "b", "c"}, "address b": {"b"}, "part": {"b", "c"},
		},
	}
	for _, step := range []struct {
		value string
		kept  []string
	}{
		{"token", []string{"a"}},
		{"token", []string{"a"}},
		{"unknown", []string{"a"}},
		{"address b", []string{"a", "b"}},
		{"part", []string{"a", "b"}}, // b has it already
	} {
		if v.keep(step.value) || !slices.Equal(v.kept, step.kept) {
			t.Fatal(step.value, v.kept)
		}
	}
	if len(v.due) != 1 || !v.due["c"] {
		t.Fatal(v.due)
	}
}
