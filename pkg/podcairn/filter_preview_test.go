package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPreviewFilterDecisionMatchesAcquisition(t *testing.T) {
	cutoff := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		pattern, title, description string
		date                        time.Time
		want                        bool
	}{
		{"", "A", "B", cutoff, false},
		{"", "A", "B", cutoff.Add(-time.Nanosecond), true},
		{"", "A", "B", time.Time{}, false},
		{"(?i)bonus", "A", "BONUS", time.Time{}, true},
		{"bonus", "A", "BONUS", cutoff, false},
		{"^  spaced $", "  spaced ", "", cutoff, true},
		{"^$", "A", "", cutoff, true},
	} {
		var expressions []string
		if tc.pattern != "" {
			expressions = []string{tc.pattern}
		}
		patterns := CompileSkipPatterns(expressions)
		got := excludedByAcquisitionFilters(patterns, &cutoff, tc.title, tc.description, tc.date)
		decision := previewFilterDecision(patterns, &cutoff, tc.date, tc.title, tc.description, true, true)
		if got != tc.want || (decision == filterExcluded) != got || decision == filterUnknown {
			t.Fatal(tc, got, decision)
		}
	}
	patterns := CompileSkipPatterns([]string{"secret"})
	for _, raw := range []string{"secret", "unrelated"} {
		if got := previewFilterDecision(patterns, nil, time.Time{}, "A", raw, true, false); got != filterUnknown {
			t.Fatal("private field affected result", got)
		}
	}
	if got := previewFilterDecision(patterns, &cutoff, cutoff.Add(-time.Hour), "A", "secret", true, false); got != filterExcluded {
		t.Fatal(got)
	}
}

func TestAcquisitionFilterPreviewDocuments(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET source_url='https://example.invalid/feed?token=synthetic-secret',title='Example' WHERE podcast_id=?`, testPodcastID)
		if e == nil {
			_, e = tx.Exec(`INSERT INTO acquisition_rules VALUES('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',?,0,'old-rule')`, testPodcastID)
		}
		if e != nil {
			return e
		}
		_, e = tx.Exec(`UPDATE episodes SET title='Bonus episode',description='safe note',published=1767312000000 WHERE episode_id=?`, testEpisodeID)
		if e != nil {
			return e
		}
		_, e = tx.Exec(`UPDATE podcasts SET next_ordinal=60 WHERE podcast_id=?`, testPodcastID)
		if e != nil {
			return e
		}
		for i := 3; i <= 55; i++ {
			title, description := "Bonus", "ordinary"
			var date any = int64(1767312000000)
			if i == 3 {
				title = "Sensitive synthetic-secret"
				description = "unqualified synthetic-secret"
			}
			if i == 4 {
				title = "Ordinary"
				description = "old-rule"
				date = int64(1767225600000)
			}
			if _, e = tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,description,published,phase,ordinal,availability) VALUES(?,?,1767225600000,'guid',?,?,?,?,?,'pending',?,'present')`, fmt.Sprintf("%032x", i), testPodcastID, fmt.Sprintf("synthetic-guid-%d", i), title, title, description, date, i); e != nil {
				return e
			}
		}
		return nil
	}))
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	path := "/podcasts/" + publicID(testPodcastID) + "/filters"
	get := protectedRequest("GET", path, nil)
	get.AddCookie(s.cookie)
	form := request(h, get)
	if form.Code != 200 || !strings.Contains(form.Body.String(), "Nothing is downloaded or changed") || strings.Contains(form.Body.String(), "old-rule") {
		t.Fatal("form", form.Code)
	}
	var baseline bytes.Buffer
	catMust(t, exportLogical(ctx, c, &baseline))
	values := func(pattern string) url.Values {
		return url.Values{"generation": {"0"}, "date_mode": {"set"}, "date": {"2026-01-02"}, "pattern_mode": {"replace"}, "index": {"0"}, "pattern": {pattern}}
	}
	if w := request(h, postRequest(path, s, values("["))); w.Code != 400 || !strings.Contains(w.Body.String(), "Nothing is downloaded or changed") || !strings.Contains(w.Body.String(), "role=\"alert\"") {
		t.Fatal("invalid pattern", w.Code)
	}
	w := request(h, postRequest(path, s, values("(?i)bonus")))
	if w.Code != 200 {
		t.Fatal("preview", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "synthetic-secret") || strings.Contains(w.Body.String(), "old-rule") || strings.Contains(w.Body.String(), "(?i)bonus") {
		t.Fatal("preview disclosed private fields")
	}
	for _, text := range []string{"Skipped with the new filters</dt><dd>53 (1 unknown)", "More episodes", "Use these filters", "Replace private pattern 0", "Set inclusive cutoff"} {
		if !strings.Contains(w.Body.String(), text) {
			t.Fatal("missing result", text)
		}
	}
	id := managementHidden(t, w.Body.String(), "proposal")
	after := managementHidden(t, w.Body.String(), "after")
	next := request(h, postRequest(path, s, url.Values{"proposal": {id}, "after": {after}}))
	if next.Code != 200 || strings.Contains(next.Body.String(), "More episodes") {
		t.Fatal("pagination", next.Code)
	}
	var current bytes.Buffer
	catMust(t, exportLogical(ctx, c, &current))
	if !bytes.Equal(baseline.Bytes(), current.Bytes()) || len(app.scheduler.queue) != 0 {
		t.Fatal("preview mutated archive or queued work")
	}
	foreign := sessionFor(t, g)
	if w = request(h, postRequest(path+"/apply", foreign, url.Values{"proposal": {id}})); w.Code != 409 {
		t.Fatal("cross-session apply", w.Code)
	}
	if w = request(h, postRequest(path+"/apply", s, url.Values{"proposal": {id}})); w.Code != 303 {
		t.Fatal("apply", w.Code, w.Body.String())
	}
	meta, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	if meta.Generation != 1 || len(meta.RuleIDs) != 1 || meta.RuleIDs[0] == "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || len(meta.SkipPatterns) != 1 || meta.SkipPatterns[0] != "(?i)bonus" || meta.DownloadAfter == nil || meta.DownloadAfter.Format("2006-01-02") != "2026-01-02" {
		t.Fatal("incorrect applied settings")
	}
	if w = request(h, postRequest(path+"/apply", s, url.Values{"proposal": {id}})); w.Code != 409 {
		t.Fatal("replay", w.Code)
	}
}

func TestFilterPreviewRejectsConcurrentSettingsChange(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	path := "/podcasts/" + publicID(testPodcastID) + "/filters"
	w := request(h, postRequest(path, s, url.Values{"generation": {"0"}, "date_mode": {"keep"}, "date": {""}, "pattern_mode": {"add"}, "index": {""}, "pattern": {"synthetic"}}))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	id := managementHidden(t, w.Body.String(), "proposal")
	catMust(t, editCatalogueMeta(ctx, app.Roots, testPodcastID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	w = request(h, postRequest(path+"/apply", s, url.Values{"proposal": {id}}))
	if w.Code < 400 {
		t.Fatal("stale preview saved")
	}
	m, e := loadCatalogueMeta(ctx, app.Roots.catalogue, testPodcastID)
	catMust(t, e)
	if !m.Paused || len(m.SkipPatterns) != 0 || m.Generation != 1 {
		t.Fatal("concurrent edit lost")
	}
}

func TestFilterPreviewLargeCatalogue(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET next_ordinal=32771 WHERE podcast_id=?`, testPodcastID)
		if e != nil {
			return e
		}
		_, e = tx.Exec(`WITH RECURSIVE seq(i) AS (SELECT 3 UNION ALL SELECT i+1 FROM seq WHERE i<32770) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,description,published,phase,ordinal,availability) SELECT printf('%032x',i),?,1767225600000,'guid',printf('synthetic-%d',i),'Bonus','Bonus','ordinary',1767312000000,'pending',i,'present' FROM seq`, testPodcastID)
		return e
	}))
	start := time.Now()
	v, e := readFilterPreview(ctx, c, filterProposal{podcast: testPodcastID, patterns: []string{"Bonus"}}, "")
	catMust(t, e)
	t.Logf("preview of %d episodes in %s", v.Counts.Total, time.Since(start))
	if v.Counts.Total != 32769 || v.Counts.After != 32768 || len(v.Rows) != filterExamplePage || v.Next == "" {
		t.Fatal(v.Counts, len(v.Rows), v.Next)
	}
}

// Episodes that arrive meanwhile don't refuse a preview, and every number in it
// belongs to the same moment. A changed setting does refuse it.
func TestFilterPreviewWhileEpisodesArrive(t *testing.T) {
	ctx := t.Context()
	c := browserDocumentApp(t).Roots.catalogue
	add := func(from, to int) {
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`WITH RECURSIVE seq(i) AS (SELECT ?2 UNION ALL SELECT i+1 FROM seq WHERE i<?3) INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,description,published,phase,ordinal,availability) SELECT printf('%032x',i),?1,1767225600000,'guid',printf('synthetic-%d',i),'Bonus','Bonus','ordinary',1767312000000,'pending',i,'present' FROM seq`, testPodcastID, from, to)
			return e
		}))
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET next_ordinal=100000 WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	add(3, 3000)
	proposal := filterProposal{podcast: testPodcastID, patterns: []string{"Bonus"}}
	m, e := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, e)
	proposal.generation = m.Generation

	stop, stopped := make(chan struct{}), make(chan int, 1)
	go func() {
		n := 3001
		for {
			select {
			case <-stop:
				stopped <- n - 3001
				return
			default:
				_ = c.write(ctx, func(tx *sql.Tx) error {
					_, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,description,published,phase,ordinal,availability) VALUES(printf('%032x',?1),?2,1767225600000,'guid',printf('synthetic-%d',?1),'Bonus','Bonus','ordinary',1767312000000,'pending',?1,'present')`, n, testPodcastID)
					if e == nil {
						n++
					}
					return e
				})
			}
		}
	}()
	var failed error
	for range 5 {
		v, e := readFilterPreview(ctx, c, proposal, "")
		if e != nil {
			failed = e
			break
		}
		if n := v.Counts; n.Total < 2998 || n.After != n.NewlyExcluded || n.After != n.NotRetainedExcluded {
			failed = fmt.Errorf("mixed counts: %+v", n)
			break
		}
	}
	close(stop)
	if arrived := <-stopped; arrived == 0 {
		t.Fatal("no episode arrived during the previews")
	}
	catMust(t, failed)

	proposal.generation++
	if _, e := readFilterPreview(ctx, c, proposal, ""); !errors.Is(e, errPreviewChanged) {
		t.Fatalf("changed settings: %v", e)
	}
}
