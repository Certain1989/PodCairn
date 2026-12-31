package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Synthetic but genuinely selected current declarations and actual independent
// files. Each episode has the same synthetic recorded audio and the same set
// of publisher representations; sharing locators across episodes is valid
// archive history and does not manufacture duplicate refs within an episode.
// This bulk seed tests delivery capacity, not the native acquisition path
// (covered separately by the native companion/episode regressions).
func rssScaleArchive(t *testing.T, episodes, representations int) (*archiveRoots, string) {
	t.Helper()
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	hash := catalogueDigest(raw)
	for i := 1; i <= episodes; i++ {
		catMust(t, os.WriteFile(filepath.Join(media, "Example", fmt.Sprintf("synthetic-%d.mp3", i)), raw, 0640))
	}
	if representations > 0 {
		d, e := protectedDirectory(ctx, r, testPodcastID, true)
		catMust(t, e)
		for i := 1; i <= episodes; i++ {
			for n := 1; n <= representations; n++ {
				body := []byte(fmt.Sprintf("Synthetic transcript representation number %d.\n", n))
				catMust(t, os.WriteFile(filepath.Join(anchorDir(d), companionFilename(fmt.Sprintf("%064x", i*1000+n))), body, privateFileMode))
			}
		}
		catMust(t, d.Close())
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`DELETE FROM episodes`); e != nil {
			return e
		}
		if _, e := tx.Exec(`UPDATE podcasts SET next_ordinal=? WHERE podcast_id=?`, episodes+1, testPodcastID); e != nil {
			return e
		}
		for i := 1; i <= episodes; i++ {
			id := fmt.Sprintf("%032x", i)
			name := fmt.Sprintf("synthetic-%d.mp3", i)
			guid := strconv.Itoa(i)
			if _, e := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,format,final_size,final_sha256,hash_origin,verification_status) VALUES(?,?,1767225600000,'guid',?,'Synthetic episode','Synthetic episode',1767225600000,'archived',?,'mp3',?,?,'acquired_final','verified')`, id, testPodcastID, guid, i, len(raw), hash); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO path_claims VALUES(?,?,?,?,?,'owned')`, testPodcastID, name, foldName(name), claimStem(name), id); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO private_locators VALUES(?,?,'locator') ON CONFLICT DO NOTHING`, testPodcastID, guid); e != nil {
				return e
			}
		}
		// Cross join the actual episode set with one bounded publisher-style
		// representation table. Keep each version association and exact digest.
		if _, e := tx.Exec(`CREATE TEMP TABLE rss_scale_representations(n INTEGER PRIMARY KEY,locator TEXT,body BLOB,sha TEXT)`); e != nil {
			return e
		}
		for n := 1; n <= representations; n++ {
			locator := fmt.Sprintf("https://example.invalid/transcripts/edition-%d.txt", n)
			body := []byte(fmt.Sprintf("Synthetic transcript representation number %d.\n", n))
			if _, e := tx.Exec(`INSERT INTO rss_scale_representations VALUES(?,?,?,?)`, n, locator, body, catalogueDigest(body)); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO private_locators VALUES(?,?,'locator') ON CONFLICT DO NOTHING`, testPodcastID, locator); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256,effective) SELECT printf('%064x',e.ordinal*1000+r.n),e.podcast_id,e.episode_id,'transcript',r.locator,'text/plain','en',0,0,'retained','file',r.sha,r.locator FROM episodes e CROSS JOIN rss_scale_representations r WHERE e.podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_files(asset_id,size) SELECT a.asset_id,length(r.body) FROM companion_assets a JOIN rss_scale_representations r ON r.locator=a.locator WHERE a.podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_declarations(declaration_id,recognition_key,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,current_id) SELECT 'b'||substr(asset_id,2),asset_id,podcast_id,episode_id,kind,locator,mime,language,0,0,asset_id FROM companion_assets WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_version_links(declaration_id,asset_id,podcast_id,role_scope,mime,language) SELECT declaration_id,current_id,podcast_id,role_scope,mime,language FROM companion_declarations WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_versions SELECT declaration_id,current_id,podcast_id,source_generation,locator,generation,generation FROM companion_declarations WHERE podcast_id=?`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`DROP TABLE rss_scale_representations`)
		return e
	}))
	// The temporary table made this handle fall back to complete checks;
	// ordinary writes check what they changed.
	r.catalogue.scopeDisabled = false
	catalogueCount(t, r.catalogue, "companion_assets", episodes*representations)
	catalogueCount(t, r.catalogue, "companion_declarations", episodes*representations)
	return r, media
}

const rssMaxCompanionStressEpisodes = 1150

func readRSSScaleFeed(t *testing.T, g *rssTestGateway, cred rssTestCredential, episodes, representations int, wantMissing string) int64 {
	t.Helper()
	client := *g.server.Client()
	client.Timeout = 75 * time.Second
	budget := 90 * time.Second
	if episodes == rssMaxCompanionStressEpisodes {
		// The maximum companion fixture delivers the entire 68 MB feed.
		// Bound the whole operation, including retries and body parsing,
		// without making its correctness depend on a 75-second client limit.
		budget = 5 * time.Minute
		client.Timeout = 0 // The shared request context owns the deadline.
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "GET", g.server.URL+"/archive/"+testPodcastID+"/feed.xml", nil)
	catMust(t, e)
	req.SetBasicAuth(cred.user, cred.secret)
	started := time.Now()
	var res *http.Response
	for {
		res, e = client.Do(req)
		catMust(t, e)
		if res.StatusCode == 200 {
			break
		}
		message, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		res.Body.Close()
		if res.StatusCode != 503 && res.StatusCode != 429 {
			t.Fatalf("complete feed unavailable after %s: %d %q", time.Since(started), res.StatusCode, message)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("complete feed unavailable after %s: %d %q (%v)", time.Since(started), res.StatusCode, message, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
	defer res.Body.Close()
	t.Logf("complete feed response headers after %s (operation budget %s)", time.Since(started), budget)
	if res.ContentLength < 1 || res.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatal("unstaged or unqualified response")
	}
	dec := xml.NewDecoder(res.Body)
	n, refCount, within := 0, 0, 0
	expected := map[string]bool{}
	for {
		token, e := dec.Token()
		if e == io.EOF {
			break
		}
		catMust(t, e)
		switch v := token.(type) {
		case xml.StartElement:
			if v.Name.Local == "item" {
				n++
				within = 0
				expected = map[string]bool{}
				for k := 1; k <= representations; k++ {
					id := fmt.Sprintf("%064x", n*1000+k)
					if id != wantMissing {
						expected[g.server.URL+"/archive/"+testPodcastID+"/asset/"+id] = true
					}
				}
			}
			if v.Name.Space == podcastNamespace && v.Name.Local == "transcript" {
				var link, mime, language string
				for _, a := range v.Attr {
					switch a.Name.Local {
					case "url":
						link = a.Value
					case "type":
						mime = a.Value
					case "language":
						language = a.Value
					}
				}
				if !expected[link] || mime != "text/plain; charset=utf-8" || language != "en" {
					t.Fatalf("wrong or duplicate qualified transcript in item %d", n)
				}
				delete(expected, link)
				within++
				refCount++
			}
		case xml.EndElement:
			if v.Name.Local == "item" && len(expected) != 0 {
				t.Fatalf("item %d missing %d references; got %d", n, len(expected), within)
			}
		}
	}
	want := episodes * representations
	if wantMissing != "" {
		want--
	}
	if n != episodes || refCount != want || dec.InputOffset() != res.ContentLength {
		t.Fatalf("incomplete XML: %d/%d items, %d/%d refs, %d/%d bytes", n, episodes, refCount, want, dec.InputOffset(), res.ContentLength)
	}
	t.Logf("complete feed: %d items, %d references, %d bytes in %s", n, refCount, res.ContentLength, time.Since(started))
	return res.ContentLength
}

func TestRSSCurrentCompanionPages(t *testing.T) {
	episodes, representations := 17, 256
	switch os.Getenv("PODCAIRN_RSS_COMPANION_STRESS") {
	case "1":
		episodes = 201
	case "2":
		episodes = rssMaxCompanionStressEpisodes
	}
	r, _ := rssScaleArchive(t, episodes, representations)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	n := readRSSScaleFeed(t, g, cred, episodes, representations, "")
	if episodes > 17 && (episodes*representations <= maxRSSCompanionRefs || n <= rssSpoolMemory) {
		t.Fatal("stress did not exceed former reference limit")
	}
	if episodes == rssMaxCompanionStressEpisodes && n <= maxRSSOutputBytes {
		t.Fatal("stress did not exceed former output ceiling")
	}
	// A previously cached positive proof cannot hide changed original bytes.
	// This is synthetic fault injection, not a supported write to an archive.
	damaged := fmt.Sprintf("%064x", episodes*1000+representations)
	pathName := filepath.Join(anchorDir(r.private), protectedFolder(testPodcastID), companionFilename(damaged))
	old, e := os.ReadFile(pathName)
	catMust(t, e)
	catMust(t, os.WriteFile(pathName, bytes.Repeat([]byte("x"), len(old)), privateFileMode))
	readRSSScaleFeed(t, g, cred, episodes, representations, damaged)
	g.action(t, path, "revoke", cred.user, 303)
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 401 {
		t.Fatal("revoked grant admitted", code)
	}
}

func TestRSSAnonymousSpool(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &rssSpool{ctx: ctx, dir: r.private}
	defer s.close()
	block := bytes.Repeat([]byte("synthetic\n"), 1<<17)
	want := int64(0)
	// Exercise the previous memory ceiling without allocating a large buffer.
	for want <= maxRSSOutputBytes {
		n, e := s.Write(block)
		catMust(t, e)
		want += int64(n)
	}
	if s.file == nil {
		t.Fatal("large response not anonymously staged")
	}
	var st unix.Stat_t
	catMust(t, unix.Fstat(int(s.file.Fd()), &st))
	if st.Nlink != 0 || st.Mode&0777 != 0600 || s.mem.Len() != 0 || s.size != want {
		t.Fatal("unsafe spool identity or memory accounting")
	}
	rd, e := s.reader()
	catMust(t, e)
	n, e := io.Copy(io.Discard, rd)
	catMust(t, e)
	if n != want {
		t.Fatal("truncated spool")
	}
	cancel()
	if _, e = s.Write([]byte("late")); e == nil {
		t.Fatal("cancelled response accepted more data")
	}
	s.close()
	if s.reserved != 0 || s.release != nil {
		t.Fatal("spool reservation leaked")
	}
	// Explicit fallback has the previous memory limit and does not silently
	// truncate when no anonymous spool is available.
	fallback := &rssSpool{ctx: t.Context(), dir: r.private, noSpill: true, size: maxRSSOutputBytes}
	if _, e = fallback.Write([]byte("extra")); e == nil {
		t.Fatal("fallback exceeded budget")
	}
}

// The first file also takes what was in memory until then.
func TestSpoolReservesWhatItWrites(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	s := &rssSpool{ctx: t.Context(), dir: r.private}
	defer s.close()
	for range 3 {
		_, e := s.Write(make([]byte, 700<<10))
		catMust(t, e)
		if s.file == nil {
			continue
		}
		var promised int64
		sharedDisk.Lock()
		for _, n := range sharedDisk.needed {
			promised += n
		}
		sharedDisk.Unlock()
		if promised != rssSpoolReservation || s.reserved != rssSpoolReservation || s.size > s.reserved {
			t.Fatal("promised", promised, "for", s.reserved, "with", s.size)
		}
	}
	if s.file == nil {
		t.Fatal("still in memory")
	}
}

// Regression/diagnostic collector. The delivery path consumes pages directly.
func loadCompanionRSSRefs(ctx context.Context, c *catalogue, podcast string) (map[string][]companionRSSRef, error) {
	refs := map[string][]companionRSSRef{}
	e := visitCompanionRSSRefs(ctx, c, podcast, nil, func(page []companionRSSRow) error {
		for _, row := range page {
			refs[row.episode] = append(refs[row.episode], row.ref)
		}
		return nil
	})
	return refs, e
}

// Admin mutations use the actual authenticated management route and its
// confirmation flow. A long assembly has cancellable ownership, not authority
// to keep the administrator out until a large response completes.
func TestRSSLongAssemblyPreemption(t *testing.T) {
	r, _ := rssScaleArchive(t, 1, 1)
	budgets := defaultResourceBudgets()
	budgets.RSSLongAssemblies = 1
	g := newRSSNativeTLSWithBudgets(t, r, budgets, nil)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	unlock, ok := tryLockPodcast(testPodcastID)
	if !ok {
		t.Fatal("fixture lock unavailable")
	}
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if got, release, admitted := g.delivery.beginLongAssembly(expired, testPodcastID, unlock); admitted {
		release()
		t.Fatal("cancelled request admitted")
	} else if got != expired || release != nil {
		unlock()
		t.Fatal("refused admission replaced ordinary context or cleanup")
	}
	ctx, finish, ok := g.delivery.beginLongAssembly(t.Context(), testPodcastID, unlock)
	if !ok {
		unlock()
		t.Fatal("long assembly admission failed")
	}
	defer finish()
	if _, otherFinish, ok := g.delivery.beginLongAssembly(t.Context(), "different-synthetic-podcast", func() {}); ok {
		otherFinish()
		t.Fatal("second long assembly admitted")
	}
	stopped := make(chan struct{})
	go func() { <-ctx.Done(); finish(); close(stopped) }()
	g.action(t, path, "revoke", cred.user, 303)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("assembly did not yield to management")
	}
	if _, nextFinish, ok := g.delivery.beginLongAssembly(t.Context(), "different-synthetic-podcast", func() {}); !ok {
		t.Fatal("assembly slot leaked")
	} else {
		nextFinish()
	}
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 401 {
		t.Fatal("revoked grant admitted", code)
	}
}

func TestRSSLargeEpisodeHistory(t *testing.T) {
	if os.Getenv("PODCAIRN_RSS_EPISODE_STRESS") != "1" {
		t.Skip("enable large physical-file history stress explicitly")
	}
	r, _ := rssScaleArchive(t, maxDirectoryEntries+1, 0)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	readRSSScaleFeed(t, g, cred, maxDirectoryEntries+1, 0, "")
}

func TestRSSUnlinkedStaging(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f, e := openUnlinkedSpool(r.private)
	catMust(t, e)
	s := &rssSpool{ctx: ctx, dir: r.private, file: f}
	defer s.close()
	var st unix.Stat_t
	catMust(t, unix.Fstat(int(f.Fd()), &st))
	if st.Nlink != 0 || st.Mode&0777 != 0600 || st.Size != 0 {
		t.Fatal("fallback not unlinked before writing")
	}
	block := bytes.Repeat([]byte("synthetic\n"), 1<<17)
	for s.size <= maxRSSOutputBytes {
		_, e = s.Write(block)
		catMust(t, e)
	}
	rd, e := s.reader()
	catMust(t, e)
	n, e := io.Copy(io.Discard, rd)
	catMust(t, e)
	if n != s.size || s.mem.Len() != 0 {
		t.Fatal("fallback truncated or memory resident")
	}
	cancel()
	if _, e = s.Write(block); e == nil {
		t.Fatal("cancelled fallback accepted bytes")
	}
	s.close()
	if s.release != nil {
		t.Fatal("fallback reservation leaked")
	}
}

// A deterministic response setup fault, rather than a real client timing out.
// The recorder captures any unexpected response bytes.
type rssDeadlineRecorder struct {
	*httptest.ResponseRecorder
	calls int
}

func (w *rssDeadlineRecorder) SetWriteDeadline(_ time.Time) error {
	w.calls++
	return errors.New("synthetic response deadline failure")
}

func assertRSSLongSetupCleanup(t *testing.T, g *rssTestGateway, cred rssTestCredential) {
	t.Helper()
	w := &rssDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodGet, "/archive/"+testPodcastID+"/feed.xml", nil).WithContext(t.Context())
	g.delivery.feed(w, r, testPodcastID, rssCredential{kind: rssBasic, id: cred.user, secret: cred.secret})
	if w.calls != 1 || w.Body.Len() != 0 {
		t.Fatal("response setup failure did not abort the response")
	}
	g.delivery.mu.Lock()
	active := len(g.delivery.assemblies)
	g.delivery.mu.Unlock()
	if active != 0 || len(g.delivery.longFeeds) != 0 {
		t.Fatal("response setup failure leaked assembly state or slot")
	}
	unlock, ok := tryLockPodcast(testPodcastID)
	if !ok {
		t.Fatal("response setup failure leaked podcast lock")
	}
	defer unlock()
	_, finish, ok := g.delivery.beginLongAssembly(t.Context(), testPodcastID, unlock)
	if !ok {
		t.Fatal("slot not reusable after response setup failure")
	}
	finish()
}

func TestRSSAdaptiveLongAdmission(t *testing.T) {
	r, _ := rssScaleArchive(t, 1, 1)
	budgets := defaultResourceBudgets()
	budgets.RSSLongAssemblies = 1
	g := newRSSNativeTLSWithBudgets(t, r, budgets, nil)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	// Reuse the same advisory hint recorded when an authorized short
	// assembly exhausts its budget. The count is below every large threshold.
	g.delivery.noteLongFeed(testPodcastID)
	// The advisory hint attempts long admission before catalogue cardinality.
	assertRSSLongSetupCleanup(t, g, cred)
	if !g.delivery.prefersLongFeed(testPodcastID) {
		t.Fatal("failed response setup cleared retry hint")
	}
	_, finish, ok := g.delivery.beginLongAssembly(t.Context(), "synthetic-other", func() {})
	if !ok {
		t.Fatal("slot unavailable")
	}
	defer finish()
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || len(body) == 0 || g.delivery.prefersLongFeed(testPodcastID) {
		t.Fatal("warm ordinary feed blocked by stale hint", code)
	}
	finish()
	g.feed(t, testPodcastID, cred, 1)
	g.action(t, path, "revoke", cred.user, 303)
	code, _, _ = g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 401 {
		t.Fatal("hint bypassed revocation", code)
	}
}

// Counts are admission hints, not an entitlement to or requirement for the
// expensive slot. Exercise a complete cold and warm feed on the ordinary path
// with a different assembly holding that slot, including current-byte proof
// and grant checks on the fallback path.
func TestRSSCountSelectedOrdinaryFallback(t *testing.T) {
	const count = rssLargeEpisodeThreshold + 1
	r, media := rssScaleArchive(t, count, 1)
	budgets := defaultResourceBudgets()
	budgets.RSSLongAssemblies = 1
	g := newRSSNativeTLSWithBudgets(t, r, budgets, nil)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	feed := "/archive/" + testPodcastID + "/feed.xml"
	// Without a hint, cardinality triggers the same three-outcome admission.
	if g.delivery.prefersLongFeed(testPodcastID) {
		t.Fatal("unexpected cost hint in cardinality fixture")
	}
	assertRSSLongSetupCleanup(t, g, cred)
	_, finish, ok := g.delivery.beginLongAssembly(t.Context(), "other-synthetic-archive", func() {})
	if !ok {
		t.Fatal("rival slot unavailable")
	}
	defer finish()
	var baseline []byte
	for _, phase := range []string{"cold", "warm"} {
		code, h, body := g.exchange(t, "GET", feed, cred, nil, nil)
		var doc rssDocument
		if code != 200 {
			t.Fatalf("%s cheap count-selected feed rejected: %d", phase, code)
		}
		catMust(t, xml.Unmarshal(body, &doc))
		if len(doc.Channel.Items) != count || h.Get("Content-Length") != strconv.Itoa(len(body)) {
			t.Fatal("ordinary fallback sent incomplete history")
		}
		if baseline != nil && !bytes.Equal(baseline, body) {
			t.Fatal("warm fallback changed complete response")
		}
		baseline = body
	}
	name := filepath.Join(media, "Example", "synthetic-1.mp3")
	raw, e := os.ReadFile(name)
	catMust(t, e)
	damaged := bytes.Clone(raw)
	damaged[len(damaged)-1] ^= 1
	catMust(t, os.WriteFile(name, damaged, 0640))
	g.feed(t, testPodcastID, cred, count-1)
	catMust(t, os.WriteFile(name, raw, 0640))
	g.feed(t, testPodcastID, cred, count)
	g.action(t, path, "revoke", cred.user, 303)
	code, _, _ := g.exchange(t, "GET", feed, cred, nil, nil)
	if code != 401 {
		t.Fatal("ordinary fallback bypassed revocation", code)
	}
}

// Exercise the actual scoped batch reader with more than a batch of selected
// references, including bodies which cannot share its byte budget. These
// synthetic rows test proof inputs, not publisher admission.
func TestRSSInlineProofBatchScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	other := "dddddddddddddddddddddddddddddddd"
	small := []byte("Synthetic note")
	large := bytes.Repeat([]byte("x"), 7<<20)
	var page []companionRSSRow
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url) VALUES(?,'Second','second','https://example.invalid/second')`, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO folder_claims VALUES('second','Second',?,'owned')`, other); e != nil {
			return e
		}
		for i := 0; i < 35; i++ {
			id, body := fmt.Sprintf("%064x", i+1), small
			if i < 2 {
				body = large
			}
			podcast := testPodcastID
			var episode any
			if i == 32 {
				podcast = other
			}
			if i == 33 {
				episode = testEpisodeID
			}
			hash := catalogueDigest(body)
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,'notes','inline:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id, podcast, episode, body, hash); e != nil {
				return e
			}
			if i == 34 {
				hash = catalogueDigest([]byte("Different"))
			}
			page = append(page, companionRSSRow{ref: companionRSSRef{id: id, kind: "notes", hash: hash}})
		}
		return nil
	}))
	d := newRSSDelivery(ctx, r, "https://example.invalid")
	defer d.stopAndWait()
	i := 0
	catMust(t, d.visitInlineProofInputs(ctx, testPodcastID, page, func(row companionRSSRow, input *companionAsset) error {
		if row.ref.id != page[i].ref.id || input == nil || validInlineProof(*input, row.ref) != (i < 32) {
			t.Fatalf("unexpected proof input %d", i)
		}
		if i < 2 && len(input.body) != len(large) {
			t.Fatal("large body lost or truncated")
		}
		if i >= 32 && len(input.body) != 0 {
			t.Fatal("ineligible body exposed")
		}
		// An unrelated catalogue operation must complete during projection.
		if i == 0 {
			if e := r.catalogue.read(ctx, func(q *sql.Conn) error {
				var n int
				return q.QueryRowContext(ctx, "SELECT count(*) FROM podcasts").Scan(&n)
			}); e != nil {
				return e
			}
		}
		i++
		return nil
	}))
	if i != len(page) {
		t.Fatalf("visited %d of %d", i, len(page))
	}
}
