package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/xml"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPrivateRSSNative(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	app := &App{Roots: r, DataDir: media, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	g := testGate(t, app)
	app.rss = newRSSDelivery(ctx, r, g.origin)
	app.rss.feedPatience, app.rss.grantWait = time.Second, 200*time.Millisecond
	g.rss = app.rss
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	feedPath := "/archive/" + testPodcastID + "/feed.xml"
	mediaPath := "/archive/" + testPodcastID + "/media/" + j.id
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	post := func(path, action, grant string) *http.Response {
		form := url.Values{"action": {action}, "grant": {grant}}
		if action == "rotate" || action == "revoke" || action == "disable" {
			prep := request(h, postRequest(path, s, url.Values{"action": {"prepare-" + action}, "grant": {grant}}))
			if prep.Code != 200 {
				t.Fatal("prepare", prep.Code)
			}
			form.Set("confirmation", managementHidden(t, prep.Body.String(), "confirmation"))
			form.Set("activation", managementHidden(t, prep.Body.String(), "activation"))
		}
		w := request(h, postRequest(path, s, form))
		return w.Result()
	}
	// Auth is independent even before explicit enablement.
	if w := request(h, protectedRequest("GET", feedPath, nil)); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(h, postRequest(manage, s, url.Values{"action": {"create"}})); w.Code != 200 {
		t.Fatal(w.Code)
	} else {
		match := regexp.MustCompile(`Username: <code>([A-Za-z0-9._-]{1,32})</code>.*Password: <code>([A-Za-z0-9_-]{43})</code>`).FindStringSubmatch(w.Body.String())
		if len(match) != 3 {
			t.Fatal("missing one-time grant")
		}
		user, secret := match[1], match[2]
		var grantID string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT grant_id FROM rss_grants WHERE login_name=?`, user).Scan(&grantID)
		}))
		get := func(method, path, rng string) *http.Request {
			q := protectedRequest(method, path, nil)
			q.SetBasicAuth(user, secret)
			if rng != "" {
				q.Header.Set("Range", rng)
			}
			return q
		}
		if w := request(h, get("GET", feedPath, "")); w.Code != 401 {
			t.Fatal("enabled by default", w.Code)
		}
		if res := post("/settings/distribution", "enable", ""); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		if w := request(h, get("GET", feedPath, "")); w.Code != 401 {
			t.Fatal("per-feed default", w.Code)
		}
		if res := post(manage, "enable", ""); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		w := request(h, get("GET", feedPath, ""))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal(w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "example.invalid") || strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), user) {
			t.Fatal("private data in feed")
		}
		var doc rssDocument
		catMust(t, xml.Unmarshal(w.Body.Bytes(), &doc))
		if len(doc.Channel.Items) != 1 || doc.Channel.Items[0].GUID.Value != "urn:podcairn:"+j.id || doc.Channel.Items[0].Enclosure.Type != "audio/mpeg" {
			t.Fatal("wrong feed entries")
		}
		before := bytes.Clone(w.Body.Bytes())
		audioBefore := request(h, get("GET", mediaPath, ""))
		if audioBefore.Code != 200 {
			t.Fatal(audioBefore.Code)
		}
		catMust(t, mutateAdminLabel(ctx, r.catalogue, "create", "", "Synthetic private grouping"))
		label := testAdminLabels(t, r.catalogue, "")[0]
		catMust(t, setAdminLabels(ctx, r.catalogue, testPodcastID, nil, []string{label.ID}))
		labelled := request(h, get("GET", feedPath, ""))
		audioAfter := request(h, get("GET", mediaPath, ""))
		if labelled.Code != 200 || !bytes.Equal(before, labelled.Body.Bytes()) || audioAfter.Code != 200 || !bytes.Equal(audioBefore.Body.Bytes(), audioAfter.Body.Bytes()) {
			t.Fatal("label changed RSS or media bytes")
		}
		var name string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
		}))
		full, e := os.ReadFile(filepath.Join(media, j.folder, name))
		catMust(t, e)
		w = request(h, get("GET", mediaPath, "bytes=4-19"))
		if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), full[4:20]) || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("range", w.Code)
		}
		w = request(h, get("HEAD", mediaPath, ""))
		if w.Code != 200 || w.Body.Len() != 0 {
			t.Fatal("HEAD", w.Code)
		}
		if w = request(h, get("GET", mediaPath, "bytes=0-1,2-3")); w.Code != 416 {
			t.Fatal("multi range", w.Code)
		}
		if w = request(h, get("GET", "/", "")); w.Code != 401 {
			t.Fatal("grant authorized management", w.Code)
		}
		if w = request(h, get("GET", "/archive/"+strings.Repeat("f", 32)+"/feed.xml", "")); w.Code != 401 {
			t.Fatal("cross-feed", w.Code)
		}
		q := get("GET", mediaPath, "")
		q.RemoteAddr = "192.0.2.2:1234"
		if w = request(h, q); w.Code != 403 {
			t.Fatal("untrusted proxy", w.Code)
		}
		var exported bytes.Buffer
		catMust(t, exportLogical(ctx, r.catalogue, &exported))
		if bytes.Contains(exported.Bytes(), []byte(secret)) {
			t.Fatal("plaintext credential persisted")
		}
		if res := post(manage, "revoke", grantID); res.StatusCode != 303 {
			t.Fatal(res.StatusCode)
		}
		if w = request(h, get("GET", mediaPath, "")); w.Code != 401 {
			t.Fatal("revocation", w.Code)
		}
	}
}
