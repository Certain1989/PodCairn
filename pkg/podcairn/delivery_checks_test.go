package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	v.stored()
	return strings.ReplaceAll(string(b), v.g.server.URL, "")
}

// stored waits until nothing is stored in the background any more.
func (v *checkedArchive) stored() {
	v.t.Helper()
	d := v.g.delivery
	for range 2000 {
		d.mu.Lock()
		n := len(d.storing)
		d.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	v.t.Fatal("storing does not end")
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
	if n := v.opened(); n != 0 {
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
			// A change that was noticed gets its look in any case.
			for _, look := range []time.Duration{0, 0, rssFeedLook} {
				v.g.delivery.feedLook = look
				check(fmt.Sprint("running, look ", look))
			}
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

// The same for what belongs to an episode: its transcript, its chapters and
// their picture. An older version may take the place of one that is held back.
func TestExtraChecksNeverOutdatedNative(t *testing.T) {
	asset := func(v *checkedArchive, kind string) (id string) {
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT a.asset_id FROM companion_assets a JOIN companion_declarations d ON d.current_id=a.asset_id WHERE a.podcast_id=? AND a.kind=? AND a.state='retained'`, v.id, kind).Scan(&id)
		}))
		return id
	}
	path := func(v *checkedArchive, kind string) string {
		dir, e := protectedDirectory(t.Context(), v.r, v.id, false)
		catMust(t, e)
		defer dir.Close()
		return filepath.Join(fmt.Sprint("/proc/self/fd/", v.r.private.Fd()), dir.Name(), companionFilename(asset(v, kind)))
	}
	damage := func(kind string) func(v *checkedArchive) {
		return func(v *checkedArchive) {
			b, e := os.ReadFile(path(v, kind))
			catMust(t, e)
			b[len(b)-1] ^= 1
			catMust(t, os.WriteFile(path(v, kind), b, 0600))
		}
	}
	private := func(value string) func(v *checkedArchive) {
		return func(v *checkedArchive) {
			v.write(`INSERT INTO private_locators(podcast_id,value,role) VALUES(?,?,'link')`, v.id, "https://media.invalid/x?token="+url.QueryEscape(value))
		}
	}
	for _, change := range []struct {
		name                  string
		transcripts, chapters int
		look                  bool
		apply                 func(v *checkedArchive)
	}{
		{"nothing", 1, 1, false, func(*checkedArchive) {}},
		{"unrelated private value", 1, 1, false, private("nowhere-0001")},
		{"longer private value", 1, 1, false, private(strings.Repeat("nowhere-", 2000))},
		{"private value in the transcript", 0, 1, false, func(v *checkedArchive) {
			b, e := os.ReadFile(path(v, transcriptKind))
			catMust(t, e)
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			private(strings.TrimSpace(lines[len(lines)-1]))(v)
		}},
		// It is left out of the document, which remains.
		{"private value in the chapters", 1, 1, false, private("Opening")},
		{"strict metadata", 0, 0, false, func(v *checkedArchive) { v.write(`UPDATE podcasts SET strict_metadata=1`) }},
		{"unreadable stored texts", 1, 1, false, func(v *checkedArchive) {
			v.write(`UPDATE delivery_checks SET compared=x'00ff' WHERE compared IS NOT NULL`)
			private("nowhere-0001")(v)
		}},
		{"replaced transcript", 0, 1, true, damage(transcriptKind)},
		{"replaced chapters", 1, 0, true, damage(chaptersKind)},
		{"missing transcript", 0, 1, true, func(v *checkedArchive) { catMust(t, os.Remove(path(v, transcriptKind))) }},
		{"another reading of the transcript", 0, 1, false, func(v *checkedArchive) {
			v.write(`INSERT INTO companion_representation_mimes(asset_id,mime) VALUES(?,'application/json')`, asset(v, transcriptKind))
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			v := newCheckedArchive(t)
			v.t = t
			v.list()
			change.apply(v)
			check := func(when string) {
				t.Helper()
				list := v.list()
				if n, c := strings.Count(list, asset(v, transcriptKind)), strings.Count(list, asset(v, chaptersKind)); n != change.transcripts || c != change.chapters {
					t.Fatalf("%s: %d transcripts and %d chapters, want %d and %d", when, n, c, change.transcripts, change.chapters)
				}
			}
			// A change that was noticed gets its look in any case.
			for _, look := range []time.Duration{0, 0, rssFeedLook} {
				v.g.delivery.feedLook = look
				check(fmt.Sprint("running, look ", look))
			}
			for _, look := range []time.Duration{rssFeedLook, 0} {
				v.restart(look)
				if look == 0 && change.look {
					for _, kind := range []string{transcriptKind, chaptersKind} {
						code, _, _ := v.g.exchange(t, "GET", "/archive/"+v.id+"/asset/"+asset(v, kind), v.credential, nil, nil)
						if intact := kind == transcriptKind && change.transcripts == 1 || kind == chaptersKind && change.chapters == 1; intact != (code == http.StatusOK) {
							t.Fatal(kind, "answered with", code)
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
		checks, began, e := v.g.delivery.deliveryChecks(t.Context(), v.id)
		catMust(t, e)
		if v.rows() == 0 {
			t.Fatal("nothing stored")
		}
		v.g.action(t, page, "disable", "", http.StatusSeeOther)
		if n := v.rows(); n != 0 {
			t.Fatal("results kept", n)
		}
		late := &feedChecks{deliveryChecks: checks, d: v.g.delivery, began: began}
		late.keep(strings.Repeat("a", 32), deliveryRow{hash: strings.Repeat("b", 64), facts: pictureFacts}, false, &intentFile{})
		late.store(t.Context())
		v.g.action(t, page, "enable", "", http.StatusSeeOther)
		late.keep(strings.Repeat("a", 32), deliveryRow{hash: strings.Repeat("b", 64), facts: pictureFacts}, false, &intentFile{})
		late.store(t.Context())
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
	if bytes.Contains(b, []byte(`Being rechecked`)) {
		t.Fatal("the page still announces a finished check")
	}
	// An episode that arrived during a pass was perhaps not reached by it.
	d.preparation.mu.Lock()
	clear(d.preparation.finished)
	d.preparation.mu.Unlock()
	d.finishPreparation(v.id, 4, 3)
	if s, _ := d.feedReadiness(t.Context(), v.id); s.looked {
		t.Fatal("a pass that began with fewer episodes counts as complete")
	}
	v.write(`DELETE FROM delivery_checks WHERE object_id=(SELECT object_id FROM delivery_checks JOIN episodes ON episode_id=object_id LIMIT 1)`)
	d.preparation.mu.Lock()
	clear(d.preparation.finished)
	d.preparation.mu.Unlock()
	_, _, b = v.g.exchange(t, "GET", v.page(), rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
	if !bytes.Contains(b, []byte(`Not ready yet</span> 4 of 5 episodes and 5 of 5 extras checked`)) || !bytes.Contains(b, []byte(`data-live="20"`)) {
		t.Fatal("the page does not show that files are left", string(b))
	}
	d.preparation.mu.Lock()
	d.preparation.queue = append(d.preparation.queue, v.id)
	d.preparation.mu.Unlock()
	if s, _ := d.feedReadiness(t.Context(), v.id); !s.Working() {
		t.Fatal("a queued podcast is not shown as being prepared")
	}
}

// Results from before a start can belong to other circumstances. Until the files
// were looked at again, the page says so and does not promise a quick feed.
func TestFeedReadyFromEarlierResultsNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	// The result of the first episode no longer passes.
	v.write(`INSERT INTO private_locators(podcast_id,value,role) VALUES(?,'https://media.invalid/x?token=Synthetic+title','link')`, v.id)
	v.restart(0)
	page := func() string {
		_, _, b := v.g.exchange(t, "GET", v.page(), rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
		return string(b)
	}
	d := v.g.delivery
	waits := func(b string) bool {
		return strings.Contains(b, `Ready</span> Not rechecked yet</dd>`) && strings.Contains(b, `data-view-region="rss-status" data-live="20"`)
	}
	if !waits(page()) {
		t.Fatal("results from before the start shown as current")
	}
	// While the files can't be reached, the page follows closely only during an
	// attempt, and afterwards says that the check is still missing.
	var folder string
	catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT folder_name FROM podcasts WHERE podcast_id=?`, v.id).Scan(&folder)
	}))
	folder = filepath.Join(v.media, folder)
	catMust(t, os.Rename(folder, folder+"-away"))
	d.startPreparing(nil)
	d.prepare(v.id)
	if b := page(); !strings.Contains(b, `Ready</span> Being rechecked</dd>`) || !strings.Contains(b, `data-view-region="rss-status" data-live="5"`) {
		t.Fatal("a running check is not shown")
	}
	for tries := 0; ; tries++ {
		if s, e := d.feedReadiness(t.Context(), v.id); e == nil && !s.Working() {
			break
		}
		if tries == 600 {
			t.Fatal("the failing check does not end")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !waits(page()) {
		t.Fatal("a failed check shown as running")
	}
	catMust(t, os.Rename(folder+"-away", folder))
	v.prepared()
	if b := page(); !strings.Contains(b, `Ready</span></dd>`) || strings.Contains(b, "looking at the files again") {
		t.Fatal("the finished check is not shown")
	}
	opened := v.opened()
	if n := strings.Count(v.list(), "<item>"); n != 4 || v.opened() != opened {
		t.Fatal("a feed had to look at files after the check", n)
	}
}

// Several feeds and the preparation use the same results. One of them can drop
// a result that another one has just found.
func TestFeedChecksDroppedMeanwhile(t *testing.T) {
	shared := &deliveryChecks{known: map[string]*deliveryCheck{}, pending: map[string]*deliveryRow{}}
	reader := &feedChecks{deliveryChecks: shared, d: &rssDelivery{}, context: "context"}
	other := &feedChecks{deliveryChecks: shared, d: reader.d, context: "context"}
	item := rssFile{id: "recording", hash: "hash", stamp: "stamp", proofMeta: &PodcastMeta{}, proofContext: "context"}
	facts := reader.textFacts(companionRSSRef{kind: "transcript"}, "text/plain", 1)
	if facts != "" {
		t.Fatal("facts without an overlap")
	}
	reader.overlap = 1
	facts = reader.textFacts(companionRSSRef{kind: "transcript"}, "text/plain", 1)
	keep := func() {
		other.keepRecording(item, []byte("compared"), &intentFile{})
		other.keepText("extra", "hash", facts, "stamp", &comparedText{}, &intentFile{})
	}
	keep()
	if !reader.unopened(item) || !reader.unopenedExtra(t.Context(), "extra", "hash", facts) {
		t.Fatal("results not used")
	}
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				other.forget(item.id)
				other.forget("extra")
				keep()
			}
		}
	})
	var readers sync.WaitGroup
	for range 4 {
		own := *reader
		readers.Go(func() {
			for range 20_000 {
				own.unopened(item)
				own.unopenedExtra(t.Context(), "extra", "hash", facts)
			}
		})
	}
	readers.Wait()
	close(stop)
	writer.Wait()
	other.forget(item.id)
	other.forget("extra")
	if reader.unopened(item) || reader.unopenedExtra(t.Context(), "extra", "hash", facts) {
		t.Fatal("a dropped result is still used")
	}
}

// A reader that is about to use a result must not do so once it was dropped.
// The lock that it needs for its decision is held here until then.
func TestDroppedFeedCheckEndsRunningDecision(t *testing.T) {
	shared := &deliveryChecks{known: map[string]*deliveryCheck{}, pending: map[string]*deliveryRow{}}
	reader := &feedChecks{deliveryChecks: shared, d: &rssDelivery{}, context: "context", overlap: 1}
	item := rssFile{id: "recording", hash: "hash", stamp: "stamp", proofMeta: &PodcastMeta{}, proofContext: "context"}
	facts := reader.textFacts(companionRSSRef{kind: "transcript"}, "text/plain", 1)
	for name, decide := range map[string]func() bool{
		"recording": func() bool { return reader.unopened(item) },
		"extra":     func() bool { return reader.unopenedExtra(t.Context(), "extra", "hash", facts) },
	} {
		reader.keepRecording(item, []byte("compared"), &intentFile{})
		reader.keepText("extra", "hash", facts, "stamp", &comparedText{}, &intentFile{})
		if !decide() {
			t.Fatal(name, "result not used")
		}
		reader.d.mu.Lock()
		listed := make(chan bool)
		go func() { listed <- decide() }()
		time.Sleep(100 * time.Millisecond)
		reader.forget("recording")
		reader.forget("extra")
		reader.d.mu.Unlock()
		if <-listed {
			t.Fatal(name, "listed with a dropped result")
		}
	}
}

// use takes the results of the podcast as a feed does.
func (v *checkedArchive) use(ctx context.Context) *feedChecks {
	v.t.Helper()
	checks, began, e := v.g.delivery.deliveryChecks(ctx, v.id)
	catMust(v.t, e)
	return &feedChecks{deliveryChecks: checks, d: v.g.delivery, began: began}
}

// episode is one of the podcast with a stored result.
func (v *checkedArchive) episode() (id string) {
	v.t.Helper()
	catMust(v.t, v.r.catalogue.read(v.t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(v.t.Context(), `SELECT object_id FROM delivery_checks JOIN episodes ON episode_id=object_id LIMIT 1`).Scan(&id)
	}))
	return id
}

// crowd returns a function that needs the room of all other podcasts.
func (v *checkedArchive) crowd() func() {
	a := &v.g.delivery.checks
	large, known := a.of(v.r.catalogue, "large"), map[string]*deliveryCheck{}
	for i := range maxDeliveryChecks {
		known[fmt.Sprint(i)] = nil
	}
	return func() {
		large.mu.Lock()
		large.known, large.used = known, time.Now()
		large.mu.Unlock()
		a.makeRoom()
	}
}

func (v *feedChecks) state(id string) (known, loaded bool, count int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.known[id] != nil, v.loaded, len(v.known)
}

// A result that was dropped because its file is missing or changed must not
// come back from the catalogue, whatever happens while it is deleted there.
func TestDroppedFeedCheckStaysDroppedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, rows, makeRoom := v.episode(), v.rows(), v.crowd()
	gone := func(why string) {
		t.Helper()
		if known, loaded, n := v.use(t.Context()).state(id); known || !loaded || n == 0 {
			t.Fatal(why, known, loaded, n)
		}
	}
	reader := v.use(t.Context())
	if known, _, _ := reader.state(id); !known {
		t.Fatal("no stored result")
	}
	reader.forget(id)
	makeRoom()
	if _, loaded, n := reader.state(id); loaded || n != 0 || len(reader.pending) == 0 {
		t.Fatal("results stay in memory, or the deletion does not", n)
	}
	gone("a dropped result forgotten before it was deleted")
	reader.store(t.Context())
	if v.rows() != rows-1 {
		t.Fatal("a dropped result stays stored")
	}
	makeRoom()
	if _, loaded, n := reader.state(id); loaded || n != 0 {
		t.Fatal("results stay in memory although others need the room", n)
	}
	gone("a deleted result came back")
	if n := strings.Count(v.list(), "<item>"); n != 5 || v.rows() != rows {
		t.Fatal("the file was not looked at again", n)
	}
	reader.forget("unknown")
	reader.forget(id)

	// The catalogue is busy for longer than storing waits. Others need the room
	// before, meanwhile and afterwards.
	makeRoom()
	busy, release, written := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		written <- v.r.catalogue.write(t.Context(), func(*sql.Tx) error { close(busy); <-release; return nil })
	}()
	<-busy
	stored := make(chan struct{})
	limit, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	go func() { reader.store(limit); close(stored) }()
	for waiting := true; waiting; {
		select {
		case <-stored:
			waiting = false
		case <-time.After(20 * time.Millisecond):
			makeRoom()
		}
	}
	makeRoom()
	close(release)
	catMust(t, <-written)
	if v.rows() != rows {
		t.Fatal("the deletion was meant to fail")
	}
	gone("a result came back because it could not be deleted")

	// Nobody asks for the feed any more until the next start.
	v.restart(0)
	if v.rows() != rows-1 {
		t.Fatal("the deletion was not repeated at the end")
	}
	gone("a result came back after a restart")
}

// Work can go on after its request or its own time has ended, and find only
// then that a file has changed. Until it does, others may need the room and the
// results may have been read again: it still drops the result for everybody.
func TestLateDropReachesEveryFeedNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, rows, makeRoom := v.episode(), v.rows(), v.crowd()
	for name, late := range map[string]func() *feedChecks{
		"request": func() *feedChecks {
			ctx, end := context.WithCancel(t.Context())
			checks := v.use(ctx)
			end()
			return checks
		},
		"work": func() *feedChecks {
			request, end := context.WithCancel(t.Context())
			ctx := context.WithValue(request, feedChecksKey{}, v.use(request))
			end()
			work, done := context.WithTimeout(sameFileResults(t.Context(), ctx), time.Nanosecond)
			defer done()
			<-work.Done()
			return feedChecksOf(work)
		},
	} {
		for _, order := range []string{"unloaded", "read again"} {
			dropper := late()
			makeRoom()
			if _, loaded, _ := dropper.state(id); loaded {
				t.Fatal(name, order, "results stay in memory")
			}
			var feed *feedChecks
			if order == "read again" {
				if feed = v.use(t.Context()); feed.deliveryChecks != dropper.deliveryChecks {
					t.Fatal(name, "two sets of results for one podcast")
				}
				if known, _, _ := feed.state(id); !known {
					t.Fatal(name, "no stored result")
				}
			}
			dropper.forget(id)
			if feed == nil {
				feed = v.use(t.Context())
			}
			if known, _, _ := feed.state(id); known {
				t.Fatal(name, order, "a feed keeps a dropped result")
			}
			dropper.store(t.Context())
			if v.rows() != rows-1 {
				t.Fatal(name, order, "a dropped result stays stored")
			}
			makeRoom()
			if known, _, _ := v.use(t.Context()).state(id); known {
				t.Fatal(name, order, "a dropped result came back")
			}
			if n := strings.Count(v.list(), "<item>"); n != 5 || v.rows() != rows {
				t.Fatal(name, order, "the file was not looked at again", n)
			}
		}
	}
}

// Turning private RSS off and on begins again with the same record. Whoever
// still works for the earlier activation neither uses nor changes anything.
func TestEarlierActivationKeepsOffNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id := v.episode()
	earlier := v.use(t.Context())
	c := *earlier.known[id]
	earlier.context = c.context
	if _, ok := earlier.find(id, c.hash, c.facts); !ok {
		t.Fatal("no stored result")
	}
	earlier.forget(id)
	v.write(`UPDATE rss_podcasts SET activation_id=? WHERE podcast_id=?`, strings.Repeat("a", 32), v.id)
	rows := v.rows()
	earlier.store(t.Context())
	if v.rows() != rows {
		t.Fatal("a new result deleted")
	}
	current := v.use(t.Context())
	if known, _, _ := current.state(id); !known || current.deliveryChecks != earlier.deliveryChecks {
		t.Fatal("the current activation uses the earlier one's results")
	}
	current.known[id].context = c.context
	if _, ok := earlier.find(id, c.hash, c.facts); ok || earlier.skip(id, c.hash, c.facts, false) {
		t.Fatal("a result of the current activation used for the earlier one")
	}
	earlier.forget(id)
	earlier.keep(id, deliveryRow{hash: strings.Repeat("b", 64), facts: c.facts}, false, &intentFile{})
	if kept, ok := current.known[id], len(current.pending) == 0; !ok || kept == nil || kept.hash != c.hash {
		t.Fatal("the earlier activation changed a current result")
	}
	// What the earlier one could not store ends with it.
	current.forget(id)
	v.write(`UPDATE rss_podcasts SET activation_id=? WHERE podcast_id=?`, strings.Repeat("c", 32), v.id)
	if next := v.use(t.Context()); len(next.pending) != 0 || next.known[id] == nil {
		t.Fatal("something of the earlier activation is left")
	}
	if n := len(v.g.delivery.checks.podcasts); n != 1 {
		t.Fatal("more than one record", n)
	}
}

// The catalogue can be busy for long. A feed that has everything it needs does
// not wait to store something, neither its own results nor those of others.
// Turning on private RSS does not wait for the podcasts, and stopping has one
// limit for everything that is left.
func TestNobodyWaitsForStoringNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d := v.g.delivery
	checks, rows := v.use(t.Context()), v.rows()
	id := v.episode()
	ctx := context.WithValue(context.WithValue(t.Context(), rssDeliveryKey{}, d), feedChecksKey{}, checks)
	soon := func(what string, limit time.Duration, do func()) {
		t.Helper()
		start := time.Now()
		if do(); time.Since(start) > limit {
			t.Fatal(what, "took", time.Since(start))
		}
	}
	busy := func() (release func()) {
		held, end, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			done <- v.r.catalogue.write(t.Context(), func(*sql.Tx) error { close(held); <-end; return nil })
		}()
		<-held
		return func() { close(end); catMust(t, <-done) }
	}

	// Something is found out right after the others were stored.
	var next []string
	for known := range checks.known {
		next = append(next, known)
	}
	checks.forget(next[0])
	storeFileResults(ctx, true)
	d.mu.Lock()
	for v.rows() != rows-1 {
		time.Sleep(time.Millisecond)
	}
	checks.forget(next[1])
	d.storing[checks.deliveryChecks] = true // as storeSoon does
	d.mu.Unlock()
	v.stored()
	if v.rows() != rows-2 {
		t.Fatal("what was found out while storing is left")
	}
	_ = v.list()
	rows = v.rows()

	release := busy()
	checks.forget(id)
	soon("the end of a feed", time.Second, func() { storeFileResults(ctx, true); storeFileResults(ctx, true) })
	soon("the results of a podcast", time.Second, func() { checks.state(id); d.checks.makeRoom() })
	d.startPreparing(nil)
	soon("the preparation of all podcasts", time.Second, d.prepareSoon)
	release()
	v.stored()
	if v.rows() != rows-1 {
		t.Fatal("not stored in the background")
	}

	// Several podcasts have something left, and their work still runs.
	for n := range 4 {
		other := d.checks.of(v.r.catalogue, fmt.Sprint("synthetic-", n))
		other.mu.Lock()
		other.wait("synthetic", deliveryRow{})
		other.mu.Unlock()
		if n < 2 {
			d.storeSoon(context.WithValue(t.Context(), feedChecksKey{}, &feedChecks{deliveryChecks: other, d: d}), true)
		}
	}
	release = busy()
	soon("the end", deliveryStoreLimit+2*time.Second, d.stopAndWait)
	release()
	checks.wait(id, deliveryRow{})
	storeFileResults(ctx, true)
	if len(d.storing) != 0 {
		t.Fatal("storing begins after the end")
	}
}

// Storing takes what is newest when it gets the catalogue, and leaves nothing
// out if it fails.
func TestStoringTakesTheNewestNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	id, checks := v.episode(), v.use(t.Context())
	hashes := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	keep := func(hash string) {
		checks.keep(id, deliveryRow{hash: hash, facts: pictureFacts}, false, &intentFile{})
	}
	stored := func() (hash string) {
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT sha256 FROM delivery_checks WHERE object_id=?`, id).Scan(&hash)
		}))
		return hash
	}
	held, end, done := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	go func() {
		_ = v.r.catalogue.write(t.Context(), func(*sql.Tx) error { close(held); <-end; return nil })
	}()
	<-held
	keep(hashes[0])
	go func() { done <- checks.store(t.Context()) }()
	time.Sleep(50 * time.Millisecond)
	keep(hashes[1])
	close(end)
	if !<-done || stored() != hashes[1] || len(checks.pending) != 0 {
		t.Fatal("an earlier result stored after a later one")
	}
	keep(hashes[0])
	checks.wait("synthetic", deliveryRow{hash: "not allowed", facts: pictureFacts})
	if checks.store(t.Context()) || stored() != hashes[1] || len(checks.pending) != 2 {
		t.Fatal("a failed attempt lost results")
	}
	checks.settled("synthetic")
	if !checks.store(t.Context()) || stored() != hashes[0] {
		t.Fatal("not stored afterwards")
	}
	// A result that can't be stored stays usable when the others are read again.
	checks.unload()
	checks.keep(id, deliveryRow{hash: hashes[1], facts: pictureFacts}, true, &intentFile{})
	if again := v.use(t.Context()); again.known[id] == nil || again.known[id].hash != hashes[1] {
		t.Fatal("a result in memory replaced by an earlier one")
	}
}

// Whatever happens in whatever order, a feed finds only what was found out
// last, nothing that was dropped, and nothing of another activation. The
// catalogue has the same as soon as everything is stored.
func TestFeedChecksInAnyOrderNative(t *testing.T) {
	v := newCheckedArchive(t)
	d := v.g.delivery
	d.stopAndWait()
	seed := time.Now().UnixNano()
	random := rand.New(rand.NewSource(seed))
	t.Log("seed", seed)
	name := func(n int) string { return fmt.Sprintf("%032x", n) }
	facts := strings.Repeat("0", 64)
	read := func() map[string]string {
		rows := map[string]string{}
		catMust(t, v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			all, e := q.QueryContext(t.Context(), `SELECT object_id,sha256 FROM delivery_checks WHERE podcast_id=?`, v.id)
			if e != nil {
				return e
			}
			defer all.Close()
			for all.Next() {
				var id, hash string
				if e := all.Scan(&id, &hash); e != nil {
					return e
				}
				rows[id] = hash
			}
			return all.Err()
		}))
		return rows
	}
	clean := func() { v.write(`DELETE FROM delivery_checks`) }
	clean()
	d.checks = deliveryArchive{}
	truth := map[string]string{}
	feeds := make([]*feedChecks, 4)
	for n := range feeds {
		feeds[n] = v.use(t.Context())
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	var steps []string
	for step := range 1500 {
		n, id := random.Intn(len(feeds)), name(random.Intn(4))
		feed := feeds[n]
		record := feeds[0].deliveryChecks
		current := feed.began == record.activation
		var op string
		switch k := random.Intn(100); {
		case k < 20:
			op = "keep"
			hash := fmt.Sprintf("%064x", step)
			feed.keep(id, deliveryRow{hash: hash, facts: facts}, false, &intentFile{})
			if current {
				truth[id] = hash
			}
		case k < 45:
			op = "forget"
			if feed.forget(id); current {
				delete(truth, id)
			}
		case k < 60:
			op = "use"
			feeds[n] = v.use(t.Context())
		case k < 75:
			op = "unload"
			record.unload()
		case k < 82:
			op = "fail to store"
			record.store(cancelled)
		case k < 94:
			op = "store"
			if !record.store(t.Context()) {
				t.Fatal("not stored")
			}
			if rows := read(); !maps.Equal(rows, truth) {
				t.Fatal("stored:", rows, "found out:", truth, "after", steps)
			}
		case k < 97:
			op = "off and on"
			v.write(`DELETE FROM delivery_checks`)
			v.write(`UPDATE rss_podcasts SET activation_id=? WHERE podcast_id=?`, name(step+1), v.id)
			clear(truth)
			feeds[n] = v.use(t.Context())
		default:
			op = "stop"
			if k == 97 {
				op = "kill"
				truth = read()
			} else {
				d.checks.storeAll(t.Context())
			}
			d.checks = deliveryArchive{}
			for n := range feeds {
				feeds[n] = v.use(t.Context())
			}
		}
		if steps = append(steps, op); len(steps) > 30 {
			steps = steps[1:]
		}
		check := func(feed *feedChecks, complete bool) {
			t.Helper()
			for n := range 4 {
				id := name(n)
				c := feed.known[id]
				if c == nil {
					if complete && truth[id] != "" {
						t.Fatal("result lost after", steps)
					}
					continue
				}
				_, found := feed.find(id, c.hash, facts)
				if want := feed.began == feed.activation && truth[id] == c.hash; found != want {
					t.Fatal("found:", found, "want:", want, "after", steps)
				}
			}
		}
		for _, feed := range feeds {
			check(feed, false)
		}
		if random.Intn(2) == 0 {
			feeds[n] = v.use(t.Context())
			check(feeds[n], true)
		}
	}
}

// The same while everything happens at once.
func TestFeedChecksAllAtOnceNative(t *testing.T) {
	v := newCheckedArchive(t)
	d := v.g.delivery
	d.stopAndWait()
	v.write(`DELETE FROM delivery_checks`)
	d.checks = deliveryArchive{}
	record := v.use(t.Context()).deliveryChecks
	facts := strings.Repeat("0", 64)
	type file struct {
		mu   sync.Mutex
		hash string
	}
	var files [6]file
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var work sync.WaitGroup
	for n := range 4 {
		work.Go(func() {
			for step := n; ctx.Err() == nil; step += 4 {
				checks, began, e := d.deliveryChecks(t.Context(), v.id)
				if e != nil {
					t.Error(e)
					return
				}
				feed := &feedChecks{deliveryChecks: checks, d: d, began: began}
				for i := range files {
					f, id := &files[(i+n)%len(files)], fmt.Sprintf("%032x", (i+n)%len(files))
					f.mu.Lock()
					feed.mu.Lock()
					c := feed.known[id]
					if c != nil && c.hash != f.hash {
						t.Errorf("a feed uses %q instead of %q", c.hash, f.hash)
					}
					feed.mu.Unlock()
					switch (step/4 + i) % 3 {
					case 0:
						f.hash = fmt.Sprintf("%064x", step)
						feed.keep(id, deliveryRow{hash: f.hash, facts: facts}, false, &intentFile{})
					case 1:
						f.hash = ""
						feed.forget(id)
					}
					f.mu.Unlock()
				}
			}
		})
	}
	for n := range 4 {
		work.Go(func() {
			for ctx.Err() == nil {
				switch n {
				case 0, 1:
					record.store(t.Context())
				case 2:
					limit, cancel := context.WithTimeout(t.Context(), time.Millisecond)
					record.store(limit)
					cancel()
				case 3:
					record.unload()
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	work.Wait()
	if !record.store(t.Context()) || len(record.pending) != 0 || record.bytes != 0 {
		t.Fatal("something is left")
	}
	for i := range files {
		var hash string
		e := v.r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT coalesce(max(sha256),'') FROM delivery_checks WHERE podcast_id=? AND object_id=?`, v.id, fmt.Sprintf("%032x", i)).Scan(&hash)
		})
		if catMust(t, e); hash != files[i].hash {
			t.Errorf("stored %q, found out %q", hash, files[i].hash)
		}
	}
}

// Podcasts whose results stay loaded grow with every new file. Together they
// keep to the limit all the same, and only the one in use is spared.
func TestLoadedFeedChecksKeepToTheLimitNative(t *testing.T) {
	v := newCheckedArchive(t)
	_ = v.list()
	d := v.g.delivery
	total := func() (n int) {
		for _, c := range d.checks.all() {
			c.mu.Lock()
			n += len(c.known)
			c.mu.Unlock()
		}
		return n
	}
	var others []*deliveryChecks
	for n := range 2 {
		c := d.checks.of(v.r.catalogue, fmt.Sprint("synthetic-", n))
		c.used, c.loaded = time.Now(), true
		others = append(others, c)
	}
	grow := func(c *deliveryChecks, n int) {
		feed := &feedChecks{deliveryChecks: c, d: d}
		for i := range n {
			feed.keep(fmt.Sprint(len(c.known), "-", i), deliveryRow{}, true, &intentFile{})
		}
	}
	for _, c := range others {
		grow(c, maxDeliveryChecks/2-10)
	}
	feed := v.use(t.Context())
	if n := total(); n < maxDeliveryChecks-20 {
		t.Fatal("results unloaded although there is room", n)
	}
	grow(others[1], 100)
	if again := v.use(t.Context()); again.loads != feed.loads || len(again.known) == 0 {
		t.Fatal("the podcast in use was unloaded")
	}
	if n := total(); n > maxDeliveryChecks || others[0].loaded || !others[1].loaded {
		t.Fatal("a feed left too many results in memory", n)
	}
	grow(others[0], maxDeliveryChecks/2)
	d.checks.makeRoom()
	if n := total(); n > maxDeliveryChecks || len(feed.known) == 0 {
		t.Fatal("too many results in memory without a request", n)
	}
	// A feed can find out a lot after it began. The end of it makes room.
	feed.ready(feed.began)
	grow(others[1], maxDeliveryChecks)
	feed.forget(v.episode())
	d.storeSoon(context.WithValue(t.Context(), feedChecksKey{}, feed), true)
	v.stored()
	if n := total(); n > maxDeliveryChecks {
		t.Fatal("too many results in memory after a feed", n)
	}
	others[1].used = time.Now()
	grow(others[1], maxDeliveryChecks+1)
	d.checks.makeRoom()
	if n := total(); n != len(others[1].known) || n <= maxDeliveryChecks {
		t.Fatal("the podcast used last is not held completely", n)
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

var textSamples = []struct{ kind, representation, body string }{
	{transcriptKind, "text/vtt", "WEBVTT\n\nNOTE made by hand\n\n00:00.000 --> 00:02.000\n<v Synthetic Host>Good evening</v> and welcome, code opal%41-77\n\n00:02.000 --> 00:04.000\nSee https://show.example/page/one for more\n"},
	{transcriptKind, "application/x-subrip", "1\n00:00:00,000 --> 00:00:02,000\n<i>Good</i> evening from the studio\n\n2\n00:00:02,000 --> 00:00:04,000\nAbout quartz-lantern-9 today\n"},
	{transcriptKind, "text/srt; charset=utf-8", "1\n00:00:00,000 --> 00:00:02,000\nOnly one line\n"},
	{transcriptKind, "text/plain", strings.Repeat("Good evening from the studio, this is about quartz-lantern-9 and other things. ", 1700)},
	{transcriptKind, "text/plain; charset=iso-8859-1", "Good evening from the caf\xe9 of the synthetic show"},
	{transcriptKind, "text/html", "<p>Good <b>evening</b> from the studio</p><script>hidden-value-1</script><p>second part &amp; more</p>"},
	{transcriptKind, "application/json", `{"version":"1.0.0","segments":[{"startTime":0,"endTime":2,"body":"Good evening from the studio","speaker":"Synthetic Host"}]}`},
	{chaptersKind, "application/json+chapters", `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Opening words","url":"https://show.example/page/one"},{"startTime":60,"title":"Second part"}]}`},
}

func inspectText(ctx context.Context, i int, secrets []string, urls map[string]bool, record *comparedText) (string, error) {
	s := textSamples[i]
	m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets, metadataMatcher: newSecretMatcher(secrets), privateNoteURLs: urls, compared: record}
	_, typ, e := projectSmallCompanion(ctx, nil, "", "", "", false, companionAsset{kind: s.kind, mime: s.representation, body: []byte(s.body)}, m)
	return typ, e
}

// A stored result for a transcript or chapter document holds for later private
// values only if these are looked for in the same windows.
func TestStoredTextNeverAcceptsMore(t *testing.T) {
	ctx := t.Context()
	r := rand.New(rand.NewSource(11))
	for i, s := range textSamples {
		found := &comparedText{}
		typ, e := inspectText(ctx, i, []string{"nowhere-0001"}, nil, found)
		if e != nil {
			t.Fatal(s.representation, e)
		}
		if typ != deliveredTextMIME(s.kind, s.representation) {
			t.Fatal(s.representation, "delivered as", typ)
		}
		facts := func(secrets []string) string {
			v := &feedChecks{overlap: disclosureOverlap(&PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets})}
			return v.textFacts(companionRSSRef{kind: s.kind}, s.representation, int64(len(s.body)))
		}
		packed, before, refused, reused := found.pack(""), facts([]string{"nowhere-0001"}), 0, 0
		lower := strings.ToLower(s.body)
		for k := range 300 {
			var secrets []string
			for n := range 1 + r.Intn(40) {
				secrets = append(secrets, fmt.Sprintf("absent-%d-%d", k, n))
			}
			if k%3 != 0 {
				from, longest := r.Intn(len(lower)-4), 24
				if k%10 == 1 {
					longest = 6000
				}
				if v := lower[from:min(len(lower), from+4+r.Intn(longest))]; strings.TrimSpace(v) != "" {
					secrets = append(secrets, v)
				}
			}
			urls := map[string]bool{"show.example/page/one": k%7 == 0}
			_, e := inspectText(ctx, i, secrets, urls, nil)
			m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets, metadataMatcher: newSecretMatcher(secrets), privateNoteURLs: urls}
			stored := facts(secrets) == before && stillPublic(ctx, &m, packed)
			if stored && e != nil {
				t.Fatalf("%s accepted without reading it: %q", s.representation, secrets)
			}
			if e != nil {
				refused++
			}
			if stored {
				reused++
			}
		}
		if reused < 50 || s.kind == transcriptKind && refused < 10 {
			t.Fatal(s.representation, "nothing compared", refused, reused)
		}
	}
}

// The texts of an ordinary transcript are stored once, though they are looked
// at with and without markup.
func TestTranscriptTextStoredOnce(t *testing.T) {
	var body strings.Builder
	body.WriteString("WEBVTT\n\n")
	for i := range 3000 {
		fmt.Fprintf(&body, "%02d:%02d.000 --> %02d:%02d.900\nLine %d of this synthetic transcript\n\n", i/60, i%60, i/60, i%60, i)
	}
	found := &comparedText{}
	m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, compared: found}
	if _, _, e := projectSmallCompanion(t.Context(), nil, "", "", "", false, companionAsset{kind: transcriptKind, mime: "text/vtt", body: []byte(body.String())}, m); e != nil {
		t.Fatal(e)
	}
	if found.size < body.Len()*9/10 || found.size > body.Len()*5/4 {
		t.Fatal(found.size, "of", body.Len())
	}
}

// What the inspectors compare is part of every stored result. If this digest
// changes, raise deliveryRules together with it, so that stored results of
// the earlier inspectors are not used any more.
func TestDeliveryRulesRevision(t *testing.T) {
	const want = "1:a858c20e026264d8ea9a8a8440c97307cfc0e5b31d08143e3583614a7b6eac1c"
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
	for i, s := range textSamples {
		found := &comparedText{}
		typ, e := inspectText(t.Context(), i, []string{"nowhere-0001"}, nil, found)
		fmt.Fprintf(&all, "%s %s %t %q %q\n", s.representation, typ, e == nil, found.texts, found.urls)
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
