package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// checkedArchive opens the sample archive again and again, as after a restart.
type checkedArchive struct {
	t          *testing.T
	cfg        Config
	media, id  string
	credential rssTestCredential
	r          *archiveRoots
	g          *rssTestGateway
}

func newCheckedArchive(t *testing.T) *checkedArchive {
	t.Helper()
	config, media, _ := unpackReleasedArchive(t, "v2.0.0-beta.7")
	v := &checkedArchive{t: t, cfg: remapConfig(config, media, "shared"), media: media}
	v.open()
	t.Cleanup(v.close)
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT podcast_id FROM podcasts WHERE source_url=?`, sampleFeed).Scan(&v.id)
	}))
	v.credential = v.g.action(t, v.page(), "create", "", http.StatusOK)
	return v
}

func (v *checkedArchive) page() string { return "/podcasts/" + publicID(v.id) + "/distribution" }

func (v *checkedArchive) open() {
	v.t.Helper()
	var e error
	v.r, _, e = openStartupArchive(v.t.Context(), v.cfg, false, false)
	catMust(v.t, e)
	v.g = newRSSNativeTLS(v.t, v.r)
}

func (v *checkedArchive) close() {
	if v.r != nil {
		v.g.delivery.stopAndWait()
		_ = v.r.Close()
		v.r = nil
	}
}

func (v *checkedArchive) restart(look time.Duration) {
	v.t.Helper()
	v.close()
	v.open()
	v.g.delivery.feedLook = look
}

func (v *checkedArchive) write(query string, args ...any) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.write(v.t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }))
}

// list is a complete feed without the login's address, or the refusal.
func (v *checkedArchive) list() string {
	v.t.Helper()
	code, h, b := v.g.exchange(v.t, "GET", "/archive/"+v.id+"/feed.xml", v.credential, nil, nil)
	if (code == http.StatusServiceUnavailable || code == http.StatusTooManyRequests) && h.Get("Retry-After") != "" {
		return "later"
	}
	if code != http.StatusOK {
		v.t.Fatal(code)
	}
	return strings.ReplaceAll(string(b), v.g.server.URL, "")
}

// opened counts the files that this process has looked at.
func (v *checkedArchive) opened() int {
	d := v.g.delivery
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.changes.names.entries)
}

func (v *checkedArchive) rows() (n int) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT count(*) FROM delivery_checks`).Scan(&n)
	}))
	return n
}

// prepared runs one pass of the background preparation.
func (v *checkedArchive) prepared() {
	v.t.Helper()
	d := v.g.delivery
	d.startPreparing(nil)
	d.prepare(v.id)
	for range 400 {
		if s, e := d.feedReadiness(v.t.Context(), v.id); e == nil && s.looked && s.Ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	v.t.Fatal("feed not prepared")
}

// A feed that was built once is built after a restart from what was stored,
// without opening a file, and is the same. A fresh check gives the same too.
func TestDeliveryChecksSurviveRestartNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	if n := strings.Count(first, "<item>"); n != 5 || v.rows() < 7 {
		t.Fatal("not everything stored", n, v.rows())
	}
	for _, look := range []time.Duration{rssFeedLook, 0} {
		v.restart(look)
		if v.list() != first {
			t.Fatal("another feed after a restart")
		}
		if len(v.g.delivery.proofs.entries) != 0 {
			t.Fatal("recordings read again")
		}
	}
	// The transcript and chapters are checked like before.
	if n := v.opened(); n > 2 {
		t.Fatal("files opened", n)
	}
	v.write(`DELETE FROM delivery_checks`)
	v.restart(rssFeedLook)
	if v.list() != first {
		t.Fatal("a fresh check gives another feed")
	}
}

// Whatever changes while PodCairn is stopped or running, a feed never lists
// what a fresh check of everything would hold back.
func TestDeliveryChecksNeverOutdatedNative(t *testing.T) {
	const secret = "Synthetic title" // in the tag of the first episode
	file := func(v *checkedArchive) string {
		var folder, name string
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT p.folder_name,n.exact_name FROM episodes e JOIN podcasts p USING(podcast_id) JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=? AND e.guid='synthetic-guid-1'`, v.id).Scan(&folder, &name)
		}))
		return filepath.Join(v.media, folder, name)
	}
	private := func(v *checkedArchive) {
		v.write(`INSERT INTO private_locators(podcast_id,value,role) VALUES(?,?,'link')`, v.id, "https://media.invalid/x?token="+url.QueryEscape(secret))
	}
	for _, change := range []struct {
		name  string
		items int  // that remain
		look  bool // needs a look at the file
		apply func(v *checkedArchive)
	}{
		{"new private value", 4, false, private},
		{"new private value and other file circumstances", 4, false, func(v *checkedArchive) {
			private(v)
			v.write(`UPDATE episodes SET published=published+1000 WHERE phase='archived'`)
		}},
		// Then only what PodCairn understands completely may be listed.
		{"strict metadata", 2, false, func(v *checkedArchive) { v.write(`UPDATE podcasts SET strict_metadata=1`) }},
		{"earlier revision of the checks", 5, false, func(v *checkedArchive) { v.write(`UPDATE delivery_checks SET rules=rules+1`) }},
		{"earlier revision and new private value", 4, false, func(v *checkedArchive) {
			v.write(`UPDATE delivery_checks SET rules=rules+1`)
			private(v)
		}},
		{"unreadable stored texts", 4, false, func(v *checkedArchive) {
			v.write(`UPDATE delivery_checks SET compared=x'00ff' WHERE compared IS NOT NULL`)
			private(v)
		}},
		{"cut off stored texts", 4, false, func(v *checkedArchive) {
			v.write(`UPDATE delivery_checks SET compared=substr(compared,1,length(compared)/2) WHERE compared IS NOT NULL`)
			private(v)
		}},
		{"missing file", 4, false, func(v *checkedArchive) { catMust(t, os.Remove(file(v))) }},
		{"replaced file", 4, true, func(v *checkedArchive) {
			b, e := os.ReadFile(file(v))
			catMust(t, e)
			b[len(b)-1] ^= 1
			catMust(t, os.WriteFile(file(v), b, 0640))
		}},
		{"shorter file", 4, true, func(v *checkedArchive) { catMust(t, os.Truncate(file(v), 2000)) }},
		{"damage found by the integrity check", 4, false, func(v *checkedArchive) {
			b, e := os.ReadFile(file(v))
			catMust(t, e)
			b[len(b)-1] ^= 1
			catMust(t, os.WriteFile(file(v), b, 0640))
			_, e = verifyPodcast(t.Context(), v.r, v.id, "")
			catMust(t, e)
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			v := newCheckedArchive(t)
			v.t = t
			v.list()
			change.apply(v)
			check := func(when string) {
				t.Helper()
				if n := strings.Count(v.list(), "<item>"); n != change.items {
					t.Fatalf("%s: %d episodes, want %d", when, n, change.items)
				}
			}
			check("running")
			for _, look := range []time.Duration{rssFeedLook, 0} {
				v.restart(look)
				if look == 0 && change.look {
					// Listed as it was until somebody looks. It is not sent.
					if strings.Count(v.list(), "<item>") == 5 {
						var id string
						catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
							return q.QueryRowContext(t.Context(), `SELECT episode_id FROM episodes WHERE podcast_id=? AND guid='synthetic-guid-1'`, v.id).Scan(&id)
						}))
						if code, _, b := v.g.exchange(t, "GET", "/archive/"+v.id+"/media/"+id, v.credential, nil, nil); code == http.StatusOK || len(b) > 1000 {
							t.Fatal("changed file sent", code)
						}
					}
					v.prepared()
					v.g.delivery.feedLook = rssFeedLook
				}
				check(fmt.Sprint("after a restart, look ", look))
			}
			v.write(`DELETE FROM delivery_checks`)
			v.restart(rssFeedLook)
			check("without stored results")
		})
	}
}

// Results exist only while private RSS is on, and late ones are dropped.
func TestDeliveryChecksGoWithDistributionNative(t *testing.T) {
	v := newCheckedArchive(t)
	first := v.list()
	for _, page := range []string{v.page(), "/settings/distribution"} {
		checks, e := v.g.delivery.deliveryChecks(t.Context(), v.id)
		catMust(t, e)
		if v.rows() == 0 {
			t.Fatal("nothing stored")
		}
		v.g.action(t, page, "disable", "", http.StatusSeeOther)
		if n := v.rows(); n != 0 {
			t.Fatal("results kept", n)
		}
		late := &feedChecks{deliveryChecks: checks, d: v.g.delivery}
		late.keep(strings.Repeat("a", 32), deliveryRow{hash: strings.Repeat("b", 64), facts: pictureFacts}, false, &intentFile{})
		late.store(t.Context(), true)
		v.g.action(t, page, "enable", "", http.StatusSeeOther)
		late.keep(strings.Repeat("a", 32), deliveryRow{hash: strings.Repeat("b", 64), facts: pictureFacts}, false, &intentFile{})
		late.store(t.Context(), true)
		if n := v.rows(); n != 0 {
			t.Fatal("late results stored", n)
		}
		if v.list() != first {
			t.Fatal("another feed after turning it on again")
		}
	}
	if e := v.r.catalogue.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM rss_global`); return e }); e == nil {
		t.Fatal("results without private RSS accepted")
	}
}

// An app that asks during the first preparation gets everything or is told to
// come back, never a part. When it gives up, the work goes on without it.
func TestFeedCompleteWhilePreparedNative(t *testing.T) {
	v := newCheckedArchive(t)
	v.write(`DELETE FROM delivery_checks`)
	v.write(`DELETE FROM picture_checks`)
	v.restart(0)
	d := v.g.delivery
	short, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	d.startPreparing(func() bool { return true })
	req, e := http.NewRequestWithContext(short, "GET", v.g.server.URL+"/archive/"+v.id+"/feed.xml", nil)
	catMust(t, e)
	req.SetBasicAuth(v.credential.user, v.credential.secret)
	if res, e := v.g.server.Client().Do(req); e == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	complete := false
	for !complete {
		list := v.list()
		if list != "later" && strings.Count(list, "<item>") != 5 {
			t.Fatal("part of a feed delivered")
		}
		s, e := d.feedReadiness(t.Context(), v.id)
		catMust(t, e)
		complete = s.looked && s.Ready()
		time.Sleep(50 * time.Millisecond)
	}
	if s, _ := d.feedReadiness(t.Context(), v.id); s.Episodes != 5 || s.Checked != 5 {
		t.Fatal("not every episode has a result", s)
	}
	_, _, b := v.g.exchange(t, "GET", v.page(), rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
	if !bytes.Contains(b, []byte(`<dt>Feed for apps</dt><dd><span class="badge success">Ready</span>`)) {
		t.Fatalf("the page does not show that the feed is ready: %s", b)
	}
	// An episode that arrived during a pass was perhaps not reached by it.
	d.preparation.mu.Lock()
	clear(d.preparation.finished)
	d.preparation.mu.Unlock()
	d.finishPreparation(v.id, 4)
	if s, _ := d.feedReadiness(t.Context(), v.id); s.looked {
		t.Fatal("a pass that began with fewer episodes counts as complete")
	}
	v.write(`DELETE FROM delivery_checks WHERE object_id=(SELECT object_id FROM delivery_checks JOIN episodes ON episode_id=object_id LIMIT 1)`)
	d.preparation.mu.Lock()
	clear(d.preparation.finished)
	d.preparation.mu.Unlock()
	_, _, b = v.g.exchange(t, "GET", v.page(), rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
	if !bytes.Contains(b, []byte(`Being prepared</span> 4 of 5 episodes checked`)) {
		t.Fatal("the page does not show the progress")
	}
}

// Whoever needs the podcast for itself ends the background reader, also where
// it would not wait for anybody else. Another reader is not affected.
func TestBackgroundReaderYields(t *testing.T) {
	const id = "synthetic-yield"
	for name, access := range map[string]func() (func(), bool){
		"try":   func() (func(), bool) { return tryLockPodcast(id) },
		"claim": func() (func(), bool) { return claimPodcast(t.Context(), id) },
		"lock":  func() (func(), bool) { return lockPodcast(id), true },
	} {
		ctx, cancel := context.WithCancel(t.Context())
		unlock, ok := sharePodcastInBackground(ctx, id, cancel)
		if !ok {
			t.Fatal(name)
		}
		go func() { <-ctx.Done(); time.Sleep(20 * time.Millisecond); unlock() }()
		release, ok := access()
		if !ok || ctx.Err() == nil {
			t.Fatal(name, "did not end the background reader")
		}
		release()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unlock, _ := sharePodcastInBackground(ctx, id, cancel)
	reader, _ := sharePodcast(t.Context(), id)
	if _, ok := tryLockPodcast(id); ok || ctx.Err() == nil {
		t.Fatal("an ordinary reader was ignored")
	}
	unlock()
	reader()
	if release, ok := tryLockPodcast(id); !ok {
		t.Fatal("lock kept")
	} else {
		release()
	}
}

func comparedSamples(t *testing.T) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	paths, e := filepath.Glob("testdata/media/*")
	catMust(t, e)
	for _, p := range paths {
		b, e := os.ReadFile(p)
		catMust(t, e)
		if strings.HasSuffix(p, ".b64") {
			if b, e = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(b)), "")); e != nil {
				t.Fatal(p, e)
			}
		}
		files[strings.TrimSuffix(filepath.Base(p), ".b64")] = b
	}
	plain := files["plain.mp3"]
	notes := id3Frame("TIT2", []byte("\x03Folge 12 mit Gästen"))
	notes = append(notes, id3Frame("COMM", []byte("\x03deu\x00Notes "+strings.Repeat("word %41bc https://show.example/page/episode-12?id=5 and more ", 60)))...)
	notes = append(notes, id3Frame("WXXX", []byte("\x03\x00https://show.example/listen/abcdef123456"))...)
	notes = append(notes, id3Frame("PRIV", []byte("owner@show.example\x00\x01\x02OpaqueValue123456789"))...)
	files["notes.mp3"] = chapterTestTag(4, 0, notes, plain)
	return files
}

func inspectCompared(ctx context.Context, name string, b []byte, secrets []string, urls map[string]bool, record *comparedText) error {
	m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets, metadataMatcher: newSecretMatcher(secrets), privateNoteURLs: urls, compared: record}
	_, e := inspectCatalogueMedia(ctx, bytes.NewReader(b), int64(len(b)), mediaGeneric, catalogueJob{meta: m, reserved: name, ep: EpisodeEntry{GUID: "episode-12", IdentityKind: "guid"}})
	return e
}

// With whatever values are private later, comparing the stored texts never
// accepts a file that reading it again would refuse.
func TestStoredComparisonNeverAcceptsMore(t *testing.T) {
	ctx := t.Context()
	r := rand.New(rand.NewSource(7))
	refused, texts := 0, 0
	for name, b := range comparedSamples(t) {
		found := &comparedText{}
		if inspectCompared(ctx, name, b, []string{"nowhere-0001"}, nil, found) != nil {
			continue
		}
		packed := found.pack("episode-12")
		if packed == nil {
			t.Fatal(name, "not recorded")
		}
		texts += len(found.texts)
		for k := range 60 {
			var secrets []string
			urls := map[string]bool{}
			for range 1 + r.Intn(30) {
				secrets = append(secrets, fmt.Sprintf("absent-%d-%d", k, r.Int63()))
			}
			if len(found.texts) > 0 && k%3 != 0 {
				s := found.texts[r.Intn(len(found.texts))]
				from := r.Intn(len(s))
				if v := s[from:min(len(s), from+4+r.Intn(24))]; strings.Trim(v, "\x00 ") != "" {
					secrets = append(secrets, v)
				}
			}
			if len(found.urls) > 0 && k%5 == 0 {
				urls[found.urls[r.Intn(len(found.urls))]] = true
			}
			if k%3 == 1 { // also straight from the file
				from := r.Intn(max(1, min(len(b), 4000)-16))
				if v := strings.ToLower(string(b[from : from+12])); strings.Trim(v, "\x00") != "" {
					secrets = append(secrets, v)
				}
			}
			m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets, metadataMatcher: newSecretMatcher(secrets), privateNoteURLs: urls}
			fresh := inspectCompared(ctx, name, b, secrets, urls, nil) == nil
			if stored := stillPublic(ctx, &m, packed); stored && !fresh {
				t.Fatalf("%s accepted without reading it: %q %v", name, secrets, urls)
			}
			if !fresh {
				refused++
			}
		}
	}
	if refused < 100 || texts < 20 {
		t.Fatal("nothing compared", refused, texts)
	}
}

// What the inspectors compare is part of every stored result. If this digest
// changes, raise deliveryRules together with it, so that stored results of
// the earlier inspectors are not used any more.
func TestDeliveryRulesRevision(t *testing.T) {
	const want = "1:7d0f0a3dc05f1f2d82afd3f1b91eea912b2256eb5df59bb5c60f37fb7cb148fc"
	samples := comparedSamples(t)
	names := make([]string, 0, len(samples))
	for name := range samples {
		names = append(names, name)
	}
	slices.Sort(names)
	var all bytes.Buffer
	for _, name := range names {
		found := &comparedText{}
		e := inspectCompared(t.Context(), name, samples[name], []string{"nowhere-0001"}, nil, found)
		fmt.Fprintf(&all, "%s %t %q %q\n", name, e == nil, found.texts, found.urls)
	}
	if got := fmt.Sprintf("%d:%s", deliveryRules, catalogueDigest(all.Bytes())); got != want {
		t.Fatalf("the inspectors compare something else: %s", got)
	}
}

func TestComparedTextStorage(t *testing.T) {
	c := &comparedText{}
	c.text("ordinary")
	c.text("ordinary")
	c.text("\xff\x00 not UTF-8")
	c.url("show.example/page")
	packed := c.pack("guid")
	guid, texts, urls, ok := unpackCompared(packed)
	if !ok || guid != "guid" || !slices.Equal(texts, []string{"ordinary", "\xff\x00 not UTF-8"}) || !slices.Equal(urls, []string{"show.example/page"}) {
		t.Fatal(guid, texts, urls, ok)
	}
	for n := range packed {
		if stillPublic(t.Context(), &PodcastMeta{}, packed[:n]) {
			t.Fatal("part of a record accepted", n)
		}
	}
	c.text(strings.Repeat("x", maxComparedText))
	c.text("later")
	if c.pack("guid") != nil || (*comparedText)(nil).pack("guid") != nil {
		t.Fatal("incomplete record stored")
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if stillPublic(stopped, &PodcastMeta{}, packed) {
		t.Fatal("accepted without comparing")
	}
}
