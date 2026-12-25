package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRSSRetainsEffectiveMediaProtection(t *testing.T) {
	for _, scenario := range []string{"success", "upstream-status", "redirect-dial-failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			const first = "SyntheticRedirectOnlySentinel9"
			const second = "SyntheticSecondRedirectSentinel8"
			raw, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			item := sampleItem("synthetic-redirect", "Episode "+first+" "+second, "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.com/audio")
			item.Enclosure.Length = fmt.Sprint(len(raw))
			feed := feedWith(item)
			feed.Channel.Title = "Podcast " + first + " " + second
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				switch q.URL.Path {
				case "/audio":
					http.Redirect(w, q, "/hop?token="+first, 302)
				case "/hop":
					host := "https://example.com"
					if scenario == "redirect-dial-failure" {
						host = "https://missing.example.com"
					}
					http.Redirect(w, q, host+"/final?token="+second, 302)
				case "/final":
					if scenario == "upstream-status" {
						http.Error(w, "synthetic failure", 503)
						return
					}
					w.Header().Set("Content-Type", "audio/mpeg")
					w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
					_, _ = w.Write(raw)
				default:
					http.NotFound(w, q)
				}
			}))
			defer upstream.Close()
			tr := upstream.Client().Transport.(*http.Transport).Clone()
			defer tr.CloseIdleConnections()
			tr.DisableCompression = true
			tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != "example.com:443" {
					return nil, errOutboundFetch
				}
				return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
			}
			client := &checkedClient{ctx: ctx, http: &http.Client{Transport: tr, CheckRedirect: checkedRedirect}}
			e = ingestCatalogueEpisode(ctx, r, client, j)
			if scenario == "success" {
				catMust(t, e)
			} else if e == nil {
				t.Fatal("failed transfer accepted")
			}
			// The accepted enclosure remains the only acquisition authority. Both
			// redirect destinations survive failed transfers as protection history.
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				var locator string
				var n int
				if e := c.QueryRowContext(ctx, `SELECT current_locator FROM episodes WHERE episode_id=?`, j.id).Scan(&locator); e != nil {
					return e
				}
				if locator != item.Enclosure.URL {
					t.Fatal("redirect became acquisition authority")
				}
				if e := c.QueryRowContext(ctx, `SELECT count(*) FROM private_locators WHERE podcast_id=? AND (value LIKE ? OR value LIKE ?)`, testPodcastID, "%"+first, "%"+second).Scan(&n); e != nil {
					return e
				}
				if n != 2 {
					t.Fatal("redirect protection history missing", n)
				}
				return nil
			}))
			if scenario != "success" {
				j, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
			}
			var name string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
			}))
			data, e := os.ReadFile(filepath.Join(media, j.folder, name))
			catMust(t, e)
			safe := func(b []byte) {
				t.Helper()
				low := strings.ToLower(string(b))
				if strings.Contains(low, strings.ToLower(first)) || strings.Contains(low, strings.ToLower(second)) {
					t.Fatal("known redirect credential propagated")
				}
			}
			safe([]byte(name))
			safe(data)
			g := newRSSNativeTLS(t, r)
			manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			feedPath := "/archive/" + testPodcastID + "/feed.xml"
			g.action(t, "/settings/distribution", "enable", "", 303)
			g.action(t, manage, "enable", "", 303)
			cred := g.action(t, manage, "create", "", 200)
			verify := func(g *rssTestGateway, cred rssTestCredential) {
				t.Helper()
				code, _, b := g.exchange(t, "GET", feedPath, cred, nil, nil)
				if code != 200 {
					t.Fatal("feed status", code)
				}
				safe(b)
				doc := g.feed(t, testPodcastID, cred, 1)
				if doc.Channel.Items[0].GUID.Value != "urn:podcairn:"+j.id {
					t.Fatal("identity changed")
				}
				code, _, b = g.exchange(t, "POST", "/distribution/opml", rssTestCredential{}, nil, url.Values{})
				if code != 200 {
					t.Fatal("OPML status", code)
				}
				safe(b)
				for _, path := range []string{"/", manage, "/podcasts/" + publicID(testPodcastID)} {
					code, _, b = g.exchange(t, "GET", path, rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
					if code != 200 {
						t.Fatal("management status", code)
					}
					safe(b)
				}
			}
			verify(g, cred)
			g.server.Close()
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			g = newRSSNativeTLS(t, r)
			verify(g, cred)
			g.server.Close()
			catMust(t, r.Close())
			if scenario != "success" {
				return
			}
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			for _, logical := range []bool{false, true} {
				t.Run(fmt.Sprint("logical-", logical), func(t *testing.T) {
					rcfg := cfg
					base := t.TempDir()
					rcfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
					rcfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), rcfg.MediaPermissionProfile)
					catMust(t, restoreArchiveMode(ctx, rcfg, backup, false, logical))
					rest, e := acquireArchiveRoots(ctx, rcfg.ConfigDir, rcfg.MediaDir, false)
					catMust(t, e)
					defer rest.Close()
					g := newRSSNativeTLS(t, rest)
					g.action(t, "/settings/distribution", "enable", "", 303)
					g.action(t, manage, "enable", "", 303)
					fresh := g.action(t, manage, "create", "", 200)
					verify(g, fresh)
					repairBytes(t, filepath.Join(rcfg.MediaDir, j.folder, name), data)
				})
			}
		})
	}
}

// Exercise a real kernel descriptor-exhaustion boundary without modifying
// the archive. Restore the process limit before reporting or retrying.
func TestRSSFeedDescriptorExhaustion(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	d := newRSSDelivery(ctx, r, g.server.URL)
	d.feedPatience = time.Second // the length of the wait is not the subject
	item, e := d.episode(ctx, testPodcastID, j.id)
	catMust(t, e)
	dir, e := openChildDir(r.media, j.folder)
	catMust(t, e)
	defer dir.Close()
	run := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		d.feed(w, httptest.NewRequest("GET", g.server.URL+"/archive/"+testPodcastID+"/feed.xml", nil), testPodcastID, rssCredential{rssBasic, cred.user, cred.secret})
		return w
	}
	before := run()
	if before.Code != 200 || !bytes.Contains(before.Body.Bytes(), []byte(j.id)) {
		t.Fatal("baseline feed missing episode", before.Code)
	}
	var old unix.Rlimit
	catMust(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &old))
	limit := old
	limit.Cur = min(old.Cur, 128)
	var descriptors []int
	var inspection error
	var during *httptest.ResponseRecorder
	func() {
		catMust(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
		defer func() {
			for _, fd := range descriptors {
				_ = unix.Close(fd)
			}
			catMust(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &old))
		}()
		for {
			fd, e := unix.Dup(int(dir.Fd()))
			if errors.Is(e, unix.EMFILE) {
				break
			}
			catMust(t, e)
			descriptors = append(descriptors, fd)
			if len(descriptors) > 128 {
				t.Fatal("descriptor limit not enforced")
			}
		}
		if len(descriptors) == 0 {
			t.Fatal("test lacks spare descriptors")
		}
		f, e := rssOpenAt(dir, item, sharedFileMode)
		f.close()
		inspection = e
		catMust(t, unix.Close(descriptors[len(descriptors)-1]))
		descriptors = descriptors[:len(descriptors)-1]
		during = run()
	}()
	if !errors.Is(inspection, errInspectionUncertain) {
		t.Fatal("descriptor failure not distinguished", inspection)
	}
	if during.Code != 503 || bytes.Contains(during.Body.Bytes(), []byte("<rss")) {
		t.Fatal("partial feed under exhaustion", during.Code)
	}
	after := run()
	if after.Code != 200 || !bytes.Contains(after.Body.Bytes(), []byte(j.id)) {
		t.Fatal("feed failed to recover", after.Code)
	}
}

func TestMediaProtectionOverflow(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	const retained = "https://example.invalid/protection?token=SyntheticRetainedHistory"
	catMust(t, retainMediaProtection(ctx, r.catalogue, testPodcastID, retained))
	if e := retainMediaProtection(ctx, r.catalogue, testPodcastID, "https://example.invalid/?token="+strings.Repeat("x", maxLocatorBytes)); !errors.Is(e, errXMLBounds) {
		t.Fatal("oversized history was not refused", e)
	}
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		var unknown, n int
		if e := c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=podcasts.podcast_id),(SELECT count(*) FROM private_locators WHERE podcast_id=? AND value=?) FROM podcasts WHERE podcast_id=?`, testPodcastID, retained, testPodcastID).Scan(&unknown, &n); e != nil {
			return e
		}
		if unknown != 1 || n != 1 {
			t.Fatal("history fallback not durable", unknown, n)
		}
		return nil
	}))
	code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatal("restricted context disabled entire feed", code)
	}
}
