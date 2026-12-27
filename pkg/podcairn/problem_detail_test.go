package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every list behind a number on the Problems page has as many entries as the
// number says, in whatever state the extras and unfinished steps are. Extras
// that simply wait for their download, or are being received, are no problem.
func TestProblemDetailsMatchTheirNumber(t *testing.T) {
	v := newCheckedArchive(t)
	var declaration, episode, asset string
	_, e := verifyPodcast(t.Context(), v.r, v.id, "")
	catMust(t, e)
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		if e := q.QueryRowContext(t.Context(), `SELECT declaration_id,episode_id,current_id FROM companion_declarations WHERE podcast_id=? AND episode_id IS NOT NULL AND current_id IN (SELECT asset_id FROM companion_file_observations) LIMIT 1`, v.id).Scan(&declaration, &episode, &asset); e != nil {
			return e
		}
		return nil
	}))
	app := &App{Roots: v.r, Heartbeat: NewPollHeartbeat()}
	check := func(state string) (incomplete int) {
		t.Helper()
		for _, k := range problemCategories {
			if problemDetailQuery(k.Key) == "" {
				continue
			}
			d, e := readProblemDetail(t.Context(), app, publicID(v.id), k.Key, 0)
			catMust(t, e)
			p, e := captureStable(t.Context(), v.r.catalogue, func(ctx context.Context, s *managementCapture) (problemArchive, error) {
				return readProblemArchive(ctx, app, s, v.id, time.Now(), true)
			})
			catMust(t, e)
			n := p.count(k.Key)
			if d.Total != int64(n) || len(d.Rows) != min(n, problemPageSize) {
				t.Errorf("%s, %s: %d entries on the list, %d on the page, %d counted", state, k.Key, d.Total, len(d.Rows), n)
			}
			if k.Key == "incomplete" {
				incomplete = n
			}
		}
		return incomplete
	}
	// links are the links of the sentences to the list of extras.
	links := func() (out []string) {
		t.Helper()
		p, e := captureStable(t.Context(), v.r.catalogue, func(ctx context.Context, s *managementCapture) (problemArchive, error) {
			return readProblemArchive(ctx, app, s, v.id, time.Now(), true)
		})
		catMust(t, e)
		p.describe()
		for _, s := range p.Sentences {
			if s.Link == problemDetailLink(publicID(v.id), "incomplete", 0) {
				out = append(out, s.Text+" "+s.Next)
			}
		}
		return out
	}
	before := check("as it was")
	add := func(n int, kind, state string, failures int) {
		t.Helper()
		failed, reason := any(nil), "none"
		if failures > 0 {
			failed, reason = int64(1767225600000), "retry"
		}
		v.write(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,failures,failed_at,failure_state) VALUES(?,?,?,?,?,'text/plain','',0,0,?,?,?,?)`,
			fmt.Sprintf("%064x", n), v.id, episode, kind, fmt.Sprintf("https://media.invalid/%d", n), state, failures, failed, reason)
	}
	add(1, "transcript", "pending", 0)
	if n := check("waiting extra"); n != before {
		t.Fatal("an extra that waits for its download counts as a problem", n)
	}
	add(2, "transcript", "pending", 1)
	add(3, "transcript", "unavailable", 0)
	add(4, noteImageKind, "pending", 0)
	add(5, noteImageKind, "pending", 2)
	if n := check("failing extras"); n != before+2 {
		t.Fatal("wrong number of extras", n)
	}
	if got := links(); !slices.Equal(got, []string{"2 extras could not be archived yet. Show extras"}) {
		t.Errorf("%q", got)
	}
	v.write(`UPDATE companion_file_observations SET status='mismatch',observed_sha256=? WHERE asset_id=?`, strings.Repeat("f", 64), asset)
	if n := check("failing and damaged extras"); n != before+3 {
		t.Fatal("the damaged extra is not counted", n)
	}
	if got := links(); !slices.Equal(got, []string{"2 extras could not be archived yet. Show all 3"}) {
		t.Errorf("a longer list than its sentence says: %q", got)
	}
	v.write(`UPDATE companion_file_observations SET status='verified',observed_sha256=(SELECT sha256 FROM companion_assets a WHERE a.asset_id=companion_file_observations.asset_id) WHERE asset_id=?`, asset)
	v.write(`INSERT INTO companion_file_intents(podcast_id,declaration_id,stage,dir_mount,dir_device,dir_inode,source_generation,generation,effective,phase) VALUES(?,?,'synthetic','1','1','1',0,0,'https://media.invalid/x','receiving')`, v.id, declaration)
	if n := check("extra being received"); n != before+2 {
		t.Fatal("a running download counts as a problem", n)
	}
	v.write(`UPDATE companion_file_intents SET restored=1`)
	v.write(`INSERT INTO companion_limits VALUES(?)`, v.id)
	v.write(`UPDATE companion_declarations SET retry_at=1767225600000 WHERE declaration_id=?`, declaration)
	v.write(`UPDATE companion_file_observations SET status='mismatch',observed_sha256=? WHERE asset_id=?`, strings.Repeat("f", 64), asset)
	check("everything at once")
	next := strings.Repeat("d", 32)
	v.write(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase) VALUES(?,?,1767225600000,'guid','synthetic','Synthetic episode','held')`, next, v.id)
	v.write(`INSERT INTO intents(txn_id,episode_id,kind,phase,source_generation,generation,staged_basename) VALUES(?,?,'acquire','acquiring',0,0,'synthetic-stage')`, strings.Repeat("e", 32), next)
	for _, held := range []any{nil, mediaProtectionHold, "synthetic-reason"} {
		v.write(`UPDATE intents SET held_reason=?`, held)
		check(fmt.Sprint("episode being received, held: ", held))
	}
	code, _, b := v.g.exchange(t, "GET", "/problems?"+url.Values{"archive": {publicID(v.id)}, "issue": {"incomplete"}}.Encode(), rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(b), "Not downloaded yet") {
		t.Fatal("the page does not show the extras", code)
	}
}

func TestAnswerTextIsASentence(t *testing.T) {
	for _, v := range []struct {
		cause, it, want string
		status          int
	}{
		{causeGone, "it", "The publisher’s server says that it doesn’t exist (HTTP 404).", 404},
		{causeGone, "them", "The publisher’s server says that they don’t exist (HTTP 404).", 404},
		{causeGone, "the feed", "The publisher’s server says that the feed doesn’t exist (HTTP 410).", 410},
		{causeRefused, "them", "The publisher’s server refuses access to them (HTTP 403).", 403},
		{causeBlocked, "it", "PodCairn may not use its address: it is not encrypted, or it is not a public one.", 0},
		{causeBlocked, "them", "PodCairn may not use their addresses: they are not encrypted, or they are not public ones.", 0},
		{causeBlocked, "the feed", "PodCairn may not use the address of the feed: it is not encrypted, or it is not a public one.", 0},
	} {
		if s := answerText(v.cause, v.status, v.it); s != v.want {
			t.Errorf("%q, want %q", s, v.want)
		}
	}
}

// While PodCairn downloads something, it holds the podcast for a moment. The
// episodes stay as they are, and no page says that they need a look.
func TestDownloadInProgressIsNoProblem(t *testing.T) {
	v := newCheckedArchive(t)
	show := func() (out []string) {
		t.Helper()
		x, e := readArchiveExplorer(t.Context(), v.r.catalogue, explorerFilters{Archive: publicID(v.id), Sort: "date"})
		catMust(t, e)
		for _, row := range x.Rows {
			i, e := readEpisodeInspection(t.Context(), v.r.catalogue, v.id, row.ID, "")
			catMust(t, e)
			out = append(out, strings.Join([]string{row.Integrity, row.Hold, row.RSS, i.RSSState}, ", "))
		}
		return out
	}
	idle := show()
	if len(idle) != 7 || !strings.Contains(idle[1], "not-held, eligible, Can be offered") {
		t.Fatal("unexpected start", idle)
	}
	v.write(`UPDATE podcasts SET held_reason='ancillary-fetch'`)
	const wait = ". PodCairn is downloading something for this podcast right now, and apps have to wait for that"
	got := show()
	if !strings.HasSuffix(got[1], wait) {
		t.Errorf("no word about the wait: %q", got[1])
	}
	for i := range got {
		got[i] = strings.TrimSuffix(got[i], wait)
	}
	if !slices.Equal(got, idle) {
		t.Errorf("while an extra is downloaded: %q, before: %q", got, idle)
	}
	v.write(`UPDATE podcasts SET held_reason='synthetic-reason'`)
	if got := show(); slices.Equal(got, idle) || !strings.Contains(got[1], "Held, held, ineligible, Not offered: the podcast needs a look") {
		t.Errorf("a podcast that needs a look: %q", got)
	}
}

// The links beside the numbers of a podcast open lists of as many episodes.
func TestActivityLinksMatchTheirNumbers(t *testing.T) {
	v := newCheckedArchive(t)
	for n, phase := range []string{"pending", "held", "held"} {
		v.write(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase,locator_source_generation,current_locator) SELECT ?,podcast_id,1767225600000,'guid',?,'Synthetic episode',?,source_generation,? FROM podcasts WHERE podcast_id=?`,
			fmt.Sprintf("%032x", n+1), fmt.Sprint("synthetic-", n), phase, fmt.Sprintf("https://media.invalid/%d.mp3", n), v.id)
	}
	app := &App{Roots: v.r, Heartbeat: NewPollHeartbeat(), Tmpl: loadTemplates()}
	a, e := readActivityOverview(t.Context(), app, "", "")
	catMust(t, e)
	var out strings.Builder
	catMust(t, app.Tmpl["activity.html"].ExecuteTemplate(&out, "content", a))
	waiting := 0
	for _, row := range a.Rows {
		for integrity, n := range map[string]int{"Pending": row.Pending, "Held": row.Held} {
			x, e := readArchiveExplorer(t.Context(), v.r.catalogue, explorerFilters{Archive: row.Meta.Slug, Integrity: integrity, Sort: "date"})
			catMust(t, e)
			link := "/explorer?archive=" + row.Meta.Slug + "&amp;integrity=" + integrity
			if x.Total != n || strings.Contains(out.String(), link) != (n > 0) {
				t.Errorf("%s: %d counted, %d on the list, %s", integrity, n, x.Total, link)
			}
		}
		waiting += row.Pending + row.Held
	}
	if waiting < 3 {
		t.Error("synthetic episodes not counted", waiting)
	}
	if one, many := (problemCategory{Unit: "extras"}).Counted(1), (problemCategory{Unit: "extras"}).Counted(2); one != "1 extra" || many != "2 extras" {
		t.Error(one, many)
	}
}
