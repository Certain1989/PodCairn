package podcairn

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A restart must not make the first subscriber wait for whole recordings to
// be read again, and must not trust a file that changed meanwhile.
func TestDurableFileStamp(t *testing.T) {
	ctx := t.Context()
	r, _, media, id, _ := deletionFixture(t)
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)

	var episode, folder, name string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.episode_id,p.folder_name,n.exact_name FROM episodes e JOIN podcasts p USING(podcast_id) JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.final_stamp IS NOT NULL ORDER BY e.ordinal LIMIT 1`).Scan(&episode, &folder, &name)
	}))
	path := filepath.Join(media, folder, name)
	check := func(want bool) {
		t.Helper()
		d := newRSSDelivery(ctx, r, g.server.URL)
		defer d.stopAndWait()
		item, e := d.episode(ctx, id, episode)
		catMust(t, e)
		f, e := d.open(ctx, id, item)
		catMust(t, e)
		defer f.close()
		if d.trustStamp(f, item) != want {
			t.Fatal("stamp trusted:", !want)
		}
		if _, ok := d.verified.get(rssDigestKey{f.id, item.hash}); ok != want {
			t.Fatal("digest evidence present:", ok)
		}
	}
	check(true)
	g.feed(t, id, cred, 2)

	// Same size and restored modification time; only the change time tells.
	info, e := os.Stat(path)
	catMust(t, e)
	raw, e := os.ReadFile(path)
	catMust(t, e)
	raw[len(raw)/2] ^= 1
	f, e := os.OpenFile(path, os.O_WRONLY, 0)
	catMust(t, e)
	_, e = f.WriteAt(raw, 0)
	catMust(t, e)
	catMust(t, f.Close())
	catMust(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	check(false)
	g.feed(t, id, cred, 1)

	// A complete check stores the state of a good file and clears a bad one.
	stamp := func() (v string) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT coalesce(final_stamp,'') FROM episodes WHERE episode_id=?`, episode).Scan(&v)
		}))
		return v
	}
	verify := func(want string) {
		t.Helper()
		if status, _, e := verifyCatalogueEpisode(ctx, r, id, episode, 1<<30); e != nil || status != want {
			t.Fatal(status, e)
		}
	}
	verify("mismatch")
	if stamp() != "" {
		t.Fatal("damaged file kept its stamp")
	}
	raw[len(raw)/2] ^= 1
	f, e = os.OpenFile(path, os.O_WRONLY, 0)
	catMust(t, e)
	_, e = f.WriteAt(raw, 0)
	catMust(t, e)
	catMust(t, f.Close())
	verify("verified")
	var st unix.Stat_t
	catMust(t, unix.Stat(path, &st))
	if stamp() != fileStamp(st) {
		t.Fatal("verified file not stamped")
	}
	check(true)
	g.feed(t, id, cred, 2)
}

// Some archives and copy tools give files a date before 1970. Such a file is
// verified like any other and only has no stamp.
func TestFileDateBefore1970(t *testing.T) {
	ctx := t.Context()
	r, _, media, id, _ := deletionFixture(t)
	var episode, folder, name, status string
	var stamp sql.NullString
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT e.episode_id,p.folder_name,n.exact_name FROM episodes e JOIN podcasts p USING(podcast_id) JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' ORDER BY e.ordinal LIMIT 1`).Scan(&episode, &folder, &name)
	}))
	old := time.Date(1969, 1, 2, 3, 4, 5, 6, time.UTC)
	catMust(t, os.Chtimes(filepath.Join(media, folder, name), old, old))
	got, _, e := verifyCatalogueEpisode(ctx, r, id, episode, 1<<30)
	catMust(t, e)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_status,final_stamp FROM episodes WHERE episode_id=?`, episode).Scan(&status, &stamp)
	}))
	if got != "verified" || status != "verified" || stamp.Valid {
		t.Fatal(got, status, stamp)
	}
}
