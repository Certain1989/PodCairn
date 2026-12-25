package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// While downloads run, something is written every few moments. Every page must
// still open, and the writers must only wait briefly.
func TestManagementPagesDuringConstantWrites(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	// The application gives a page a fixed time. Under the race detector the full
	// size nearly uses it up, so only ordinary builds prove that size.
	episodes := 2700
	if raceBuild {
		episodes = 1200
	}
	label := "cccccccccccccccccccccccccccccccc"
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=? WHERE podcast_id=?`, episodes+10, testPodcastID); e != nil {
			return e
		}
		for i := 3; i < episodes; i++ {
			phase, code := "pending", any(nil)
			if i%10 == 0 {
				phase, code = "held", "unqualified-media"
			}
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,availability,error_code) VALUES(?,?,1767225600000,'guid',?,?,?,?,?,?,'present',?)`, fmt.Sprintf("%032x", i), testPodcastID, fmt.Sprintf("guid-%d", i), "Synthetic", "Synthetic", 1767312000000+int64(i), phase, i, code); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`INSERT INTO admin_labels(label_id,name,name_key) VALUES(?,'Synthetic','synthetic')`, label); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO admin_label_assignments(podcast_id,label_id) VALUES(?,?)`, testPodcastID, label)
		return e
	}))
	h := testGate(t, app).middleware(app.routes())
	slug := publicID(testPodcastID)
	f, e := parseExplorer(map[string][]string{"phase": {"held"}, "sort": {"status"}})
	catMust(t, e)
	first, e := readArchiveExplorer(ctx, c, f)
	catMust(t, e)
	if first.Next == "" || first.Total != (episodes-1)/10 {
		t.Fatal("held list", first.Total)
	}
	work, stop := context.WithCancel(ctx)
	type delay struct {
		longest time.Duration
		n       int
		err     error
	}
	done := make(chan delay, 1)
	go func() {
		var d delay
		for i := 0; work.Err() == nil; i++ {
			started := time.Now()
			// As a finished download does; the page's anchor is among them.
			e := c.write(context.WithValue(ctx, catalogueQueuedContext{}, true), func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE episodes SET title=? WHERE episode_id=?`, fmt.Sprintf("Changed %d", i), fmt.Sprintf("%032x", 3+i%1000))
				return e
			})
			if e != nil {
				d.err = e
				break
			}
			d.longest, d.n = max(d.longest, time.Since(started)), i+1
			time.Sleep(2 * time.Millisecond)
		}
		done <- d
	}()
	for _, path := range []string{f.link(), first.Next, "/explorer", "/explorer?label=" + label, "/", "/?label=" + label, "/storage", "/activity", "/problems", "/problems?archive=" + slug + "&issue=companion-unchecked", "/labels", "/podcasts/" + slug + "/labels", "/podcasts/" + slug, "/podcasts/" + slug + "/episode/" + fmt.Sprintf("%032x", 10)} {
		for range 3 {
			started := time.Now()
			r := protectedRequest("GET", path, nil)
			r.Header.Set("Accept", "text/html")
			w := request(h, r)
			if w.Code != http.StatusOK {
				t.Errorf("%s: %d %s", path, w.Code, strings.TrimSpace(w.Body.String()))
				break
			}
			t.Logf("%s %v", path, time.Since(started).Round(time.Millisecond))
			time.Sleep(130 * time.Millisecond) // request rate limit
		}
	}
	stop()
	d := <-done
	catMust(t, d.err)
	t.Logf("%d writes, longest %v", d.n, d.longest)
	if d.longest > patience(managementHold) {
		t.Error("writer waited too long", d.longest)
	}
}

// The last row of a page may leave the filtered list before the next page is
// opened. The list then continues at its position.
func TestExplorerContinuesBehindChangedRow(t *testing.T) {
	ctx := t.Context()
	app := browserDocumentApp(t)
	c := app.Roots.catalogue
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=100 WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		for i := 3; i < 63; i++ {
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,availability,error_code) VALUES(?,?,1767225600000,'guid',?,'Held','Held',1767312000000,'held',?,'present','unqualified-media')`, fmt.Sprintf("%032x", i), testPodcastID, fmt.Sprintf("guid-%d", i), i); e != nil {
				return e
			}
		}
		return nil
	}))
	f, e := parseExplorer(map[string][]string{"phase": {"held"}})
	catMust(t, e)
	first, e := readArchiveExplorer(ctx, c, f)
	catMust(t, e)
	last := first.Rows[len(first.Rows)-1].ID
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='pending',error_code=NULL WHERE episode_id=?`, last)
		return e
	}))
	f.After = last
	second, e := readArchiveExplorer(ctx, c, f)
	catMust(t, e)
	if len(second.Rows) != 10 || second.Before != 49 || second.Total != 59 {
		t.Fatal(len(second.Rows), second.Before, second.Total)
	}
}
