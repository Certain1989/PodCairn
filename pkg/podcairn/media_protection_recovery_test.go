package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const protectionSentinel = "SyntheticInterruptedRedirectSecret9"
const protectionPrior = "https://example.com/retained?token=SyntheticEarlierProtection8"

// The first episode remains available throughout. The second is either a
// pending acquisition or an archived episode with its file deliberately
// absent. Only the private accepted title is changed for the privacy probe.
func protectionRecoveryFixture(t *testing.T, repair bool) (*archiveRoots, Config, string, string, []byte, rssTestCredential) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	first := sampleItem("synthetic-retained", "Retained episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.com/first")
	second := sampleItem("synthetic-protected", "Protected episode", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.com/audio")
	first.Enclosure.Length, second.Enclosure.Length = fmt.Sprint(len(raw)), fmt.Sprint(len(raw))
	if !repair {
		second.Title += " " + protectionSentinel
	}
	feed := feedWith(first, second)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	// First original carries qualified descriptive metadata, unlike the
	// second metadata-free input. Lost history must still exclude the first.
	retainedRaw := chapterTestTag(4, 0, chapterTestFrame(4, "TIT2", append([]byte{3}, []byte("Retained publisher title")...)), raw)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(retainedRaw), j))
	var retainedName string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&retainedName)
	}))
	retainedPath := filepath.Join(media, j.folder, retainedName)
	retained, e := os.ReadFile(retainedPath)
	catMust(t, e)
	j, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	target := j.id
	if repair {
		catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
		var name string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, target).Scan(&name)
		}))
		catMust(t, os.Remove(filepath.Join(media, j.folder, name)))
	}
	// Use a real accepted snapshot rather than merely changing a job's copy.
	feed.Channel.Title = "Podcast " + protectionSentinel
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT generation FROM podcasts WHERE podcast_id=?`, testPodcastID).Scan(&j.generation)
	}))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(j.generation), feed))
	catMust(t, retainMediaProtection(ctx, r.catalogue, testPodcastID, protectionPrior))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	g.server.Close()
	return r, cfg, target, retainedPath, retained, cred
}

// An actual checked HTTPS redirect, routed only to a local synthetic server.
// This helper also runs in a child that can be killed at an exact boundary.
func protectionRequest(t *testing.T, r *archiveRoots, target string, repair bool, fault acquisitionFault) error {
	t.Helper()
	ctx := t.Context()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/audio" {
			http.Redirect(w, req, "/final?token="+protectionSentinel, 302)
			return
		}
		if req.URL.Path != "/final" || req.URL.Query().Get("token") != protectionSentinel {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
		_, _ = w.Write(raw)
	}))
	defer s.Close()
	tr := s.Client().Transport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	tr.DisableCompression = true
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "example.com:443" {
			return nil, errOutboundFetch
		}
		return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
	}
	client := &checkedClient{ctx: ctx, http: &http.Client{Transport: tr, CheckRedirect: checkedRedirect}}
	if repair {
		_, e := previewRepair(ctx, r, testPodcastID, target, "", "missing-replacement", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, fault)
		return e
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	if e != nil {
		return e
	}
	if j.id != target {
		t.Fatal("wrong acquisition identity")
	}
	unlock := lockPodcast(j.podcast)
	defer unlock()
	return ingestCatalogueEpisodeWithFault(ctx, r, client, j, fault)
}

func assertMediaProtectionState(t *testing.T, r *archiveRoots, unknown, marker, newHistory int) {
	t.Helper()
	ctx := t.Context()
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		var u, m, prior, retained int
		e := c.QueryRowContext(ctx, `SELECT metadata_history_unknown OR EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=p.podcast_id),(SELECT count(*) FROM intents WHERE held_reason IN `+mediaProtectionStatesSQL+`),(SELECT count(*) FROM private_locators WHERE podcast_id=p.podcast_id AND value=?),(SELECT count(*) FROM private_locators WHERE podcast_id=p.podcast_id AND value=?) FROM podcasts p WHERE podcast_id=?`, protectionPrior, "https://example.com/final?token="+protectionSentinel, testPodcastID).Scan(&u, &m, &prior, &retained)
		if e != nil {
			return e
		}
		if u != unknown || m != marker || prior != 1 || retained != newHistory {
			t.Fatalf("unexpected protection state: unknown=%d marker=%d prior=%d retained=%d", u, m, prior, retained)
		}
		return nil
	}))
}

func assertMediaProtectionOutputsHeld(t *testing.T, r *archiveRoots, cred rssTestCredential, status int) {
	t.Helper()
	ctx := t.Context()
	g := newRSSNativeTLS(t, r)
	defer g.server.Close()
	base := "/archive/" + testPodcastID
	var archived string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE podcast_id=? AND phase='archived' ORDER BY ordinal LIMIT 1`, testPodcastID).Scan(&archived)
	}))
	for _, path := range []string{base + "/feed.xml", base + "/media/" + archived, base + "/asset/" + strings.Repeat("a", 64)} {
		code, _, b := g.exchange(t, "GET", path, cred, nil, nil)
		if code != status || bytes.Contains(b, []byte(protectionSentinel)) {
			t.Fatal("incomplete context admitted", code)
		}
	}
	code, _, _ := g.exchange(t, "GET", base+"/feed.xml", rssTestCredential{cred.user, strings.Repeat("x", 43)}, nil, nil)
	if code != 401 {
		t.Fatal("wrong credential disclosed temporary state", code)
	}
	code, _, b := g.exchange(t, "POST", "/distribution/opml", rssTestCredential{}, nil, url.Values{})
	if code != 200 || bytes.Contains(b, []byte(base)) || bytes.Contains(b, []byte(protectionSentinel)) {
		t.Fatal("incomplete context entered archive OPML", code)
	}
	manage := "/podcasts/" + publicID(testPodcastID)
	for _, path := range []string{"/", manage, manage + "/distribution"} {
		code, _, b := g.exchange(t, "GET", path, rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
		// While the request itself is open the owner still sees the publisher's
		// stored title. Once its result is lost, that title is withheld.
		if code != 200 || status != 503 && strings.Contains(strings.ToLower(string(b)), strings.ToLower(protectionSentinel)) {
			t.Fatal("incomplete context exposed in management", code)
		}
	}
	var out bytes.Buffer
	catMust(t, runCatalogueLocal(ctx, r, nil, localRequest{Action: "list"}, nil, &out))
	if status != 503 && strings.Contains(strings.ToLower(out.String()), strings.ToLower(protectionSentinel)) {
		t.Fatal("incomplete context exposed in headless list")
	}
	if _, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("incomplete context admitted new acquisition", e)
	}
}

func TestMediaProtectionKillHelper(t *testing.T) {
	if os.Getenv("PODCAIRN_TEST_MEDIA_PROTECTION") != "1" {
		return
	}
	r, e := acquireArchiveRoots(t.Context(), os.Getenv("PODCAIRN_TEST_CONFIG"), os.Getenv("PODCAIRN_TEST_MEDIA"), false)
	catMust(t, e)
	e = protectionRequest(t, r, os.Getenv("PODCAIRN_TEST_EPISODE"), os.Getenv("PODCAIRN_TEST_REPAIR") == "true", func(step string) error {
		if step == os.Getenv("PODCAIRN_TEST_STEP") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	})
	t.Fatalf("kill boundary not reached: %v", e)
}

func TestMediaProtectionDurableRecovery(t *testing.T) {
	for _, repair := range []bool{false, true} {
		for _, step := range []string{"double-rollback", "poisoned-first", "after-media-protection-begin", "after-media-redirect-observed", "before-media-history-commit", "before-media-protection-clear-commit"} {
			t.Run(fmt.Sprintf("repair=%t/%s", repair, step), func(t *testing.T) {
				ctx := t.Context()
				r, cfg, target, path, retained, cred := protectionRecoveryFixture(t, repair)
				if step == "double-rollback" || step == "poisoned-first" {
					first, fallback := false, false
					e := protectionRequest(t, r, target, repair, func(point string) error {
						switch point {
						case "after-media-redirect-observed":
							assertMediaProtectionState(t, r, 0, 1, 0)
							assertMediaProtectionOutputsHeld(t, r, cred, 503)
						case "before-media-history-commit":
							first = true
							if step == "poisoned-first" {
								r.catalogue.requireRecovery()
							}
							return errors.New("synthetic history rollback")
						case "before-media-history-fallback-commit":
							fallback = true
							return errors.New("synthetic fallback rollback")
						}
						return nil
					})
					if !errors.Is(e, errCatalogueUncertain) || !r.catalogue.recoveryRequired() || !first || fallback != (step == "double-rollback") {
						t.Fatal("failure did not stop writer", e, first, fallback)
					}
					catMust(t, r.Close())
				} else {
					catMust(t, r.Close())
					cmd := exec.Command(os.Args[0], "-test.run=^TestMediaProtectionKillHelper$")
					cmd.Env = append(os.Environ(), "PODCAIRN_TEST_MEDIA_PROTECTION=1", "PODCAIRN_TEST_CONFIG="+cfg.ConfigDir, "PODCAIRN_TEST_MEDIA="+cfg.MediaDir, "PODCAIRN_TEST_EPISODE="+target, fmt.Sprint("PODCAIRN_TEST_REPAIR=", repair), "PODCAIRN_TEST_STEP="+step)
					out, e := cmd.CombinedOutput()
					var exit *exec.ExitError
					if !errors.As(e, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
						t.Fatalf("child not killed: %v %s", e, out)
					}
				}
				newHistory := 0
				if step == "before-media-protection-clear-commit" {
					newHistory = 1
				}
				reopened, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				assertMediaProtectionState(t, reopened, 0, 1, newHistory)
				assertMediaProtectionOutputsHeld(t, reopened, cred, 503)
				catMust(t, recoverAcquisitions(ctx, reopened))
				// Only a destination that was never requested can be missing.
				assertMediaProtectionState(t, reopened, 0, 0, newHistory)
				catalogueCount(t, reopened.catalogue, "intents", 0)
				catalogueCount(t, reopened.catalogue, "repair_history", 0)
				catMust(t, reopened.catalogue.read(ctx, func(c *sql.Conn) error {
					var phase, name, digest string
					if e := c.QueryRowContext(ctx, `SELECT e.phase,coalesce(n.exact_name,''),coalesce(e.final_sha256,'') FROM episodes e LEFT JOIN path_claims n ON n.episode_id=e.episode_id WHERE e.episode_id=?`, target).Scan(&phase, &name, &digest); e != nil {
						return e
					}
					if repair {
						if phase != "archived" || name == "" || digest == "" {
							t.Fatal("repair lost archived ownership")
						}
						repairAbsent(t, filepath.Join(cfg.MediaDir, "Example", name))
					} else if phase != "pending" || name != "" || digest != "" {
						t.Fatal("interrupted request falsely published")
					}
					return nil
				}))
				repairBytes(t, path, retained)
				catMust(t, reopened.Close())
				reopened, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
				catMust(t, e)
				defer reopened.Close()
				catMust(t, recoverAcquisitions(ctx, reopened))
				assertMediaProtectionState(t, reopened, 0, 0, newHistory)
				// Actual useful work succeeds after a second restart, without
				// mutating the unrelated archive or approving replacement.
				catMust(t, protectionRequest(t, reopened, target, repair, nil))
				assertMediaProtectionState(t, reopened, 0, 0, 1)
				repairBytes(t, path, retained)
				assertUnrestrictedProtection(t, reopened, cred, repair)
			})
		}
	}
}

func TestMediaProtectionGuardRetry(t *testing.T) {
	for _, repair := range []bool{false, true} {
		t.Run(fmt.Sprint("repair=", repair), func(t *testing.T) {
			ctx := t.Context()
			r, cfg, target, path, retained, cred := protectionRecoveryFixture(t, repair)
			hit := false
			e := protectionRequest(t, r, target, repair, func(step string) error {
				if step == "before-media-protection-begin-commit" {
					hit = true
					return errors.New("synthetic pre-request rollback")
				}
				if step == "after-media-redirect-observed" {
					t.Fatal("network request escaped failed preflight")
				}
				return nil
			})
			if e == nil || !hit {
				t.Fatal("preflight rollback not exercised", e)
			}
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer r.Close()
			catMust(t, recoverAcquisitions(ctx, r))
			assertMediaProtectionState(t, r, 0, 0, 0)
			// The repair target's original bytes would be changed by classification
			// of the new title. A replacement preview is appropriate and remains
			// unapproved; the unrelated archived file must remain intact.
			catMust(t, protectionRequest(t, r, target, repair, nil))
			assertMediaProtectionState(t, r, 0, 0, 1)
			repairBytes(t, path, retained)
			assertUnrestrictedProtection(t, r, cred, repair)
		})
	}
}

func TestMediaProtectionInterruptedBackupRestore(t *testing.T) {
	for _, repair := range []bool{false, true} {
		t.Run(fmt.Sprint("repair=", repair), func(t *testing.T) {
			ctx := t.Context()
			r, cfg, target, path, retained, cred := protectionRecoveryFixture(t, repair)
			e := protectionRequest(t, r, target, repair, func(step string) error {
				if step == "after-media-redirect-observed" {
					return errors.New("synthetic interruption")
				}
				return nil
			})
			if !errors.Is(e, errCatalogueUncertain) {
				t.Fatal(e)
			}
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			for _, logical := range []bool{false, true} {
				t.Run(fmt.Sprint("logical=", logical), func(t *testing.T) {
					rcfg := cfg
					base := t.TempDir()
					rcfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
					rcfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), rcfg.MediaPermissionProfile)
					catMust(t, restoreArchiveMode(ctx, rcfg, backup, false, logical))
					rest, e := acquireArchiveRoots(ctx, rcfg.ConfigDir, rcfg.MediaDir, false)
					catMust(t, e)
					defer rest.Close()
					assertMediaProtectionState(t, rest, 0, 0, 0)
					catMust(t, recoverAcquisitions(ctx, rest))
					// No-file acquisitions need no copied inode authority.
					wantIntents := 0
					if repair {
						wantIntents = 1
					}
					catalogueCount(t, rest.catalogue, "intents", wantIntents)
					assertMediaProtectionState(t, rest, 0, 0, 0)
					catalogueCount(t, rest.catalogue, "rss_grants", 1)
					g := newRSSNativeTLS(t, rest)
					g.action(t, "/settings/distribution", "enable", "", 303)
					code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
					if code != 401 {
						t.Fatal("revoked grant resurrected", code)
					}
					manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
					g.action(t, manage, "enable", "", 303)
					newCred := g.action(t, manage, "create", "", 200)
					g.feed(t, testPodcastID, newCred, 1)
					repairBytes(t, filepath.Join(rcfg.MediaDir, "Example", filepath.Base(path)), retained)
				})
			}
		})
	}
}

// The recorded destination keeps the private value out of the feed, while the
// episodes stay in it.
func assertUnrestrictedProtection(t *testing.T, r *archiveRoots, cred rssTestCredential, repair bool) {
	t.Helper()
	g := newRSSNativeTLS(t, r)
	defer g.server.Close()
	want := 2
	if repair {
		want = 1
	}
	g.feed(t, testPodcastID, cred, want)
	code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || bytes.Contains(b, []byte(protectionSentinel)) {
		t.Fatal("successful retention did not restore safe distribution", code)
	}
}

// Earlier versions restricted a podcast for good after an interrupted request.
func TestInterruptedContextRestrictionLifted(t *testing.T) {
	for _, reason := range mediaRestrictionReasons {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			r, cfg, _, _, _, cred := protectionRecoveryFixture(t, false)
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, reason) }))
			assertRestrictedProtection(t, r, cred, 0)
			var id, hash string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT episode_id,final_sha256 FROM episodes WHERE phase='archived'`).Scan(&id, &hash)
			}))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				if _, e := tx.ExecContext(ctx, `INSERT INTO protected_originals VALUES(?,'unqualified-media-metadata')`, id); e != nil {
					return e
				}
				_, e := tx.ExecContext(ctx, `INSERT INTO delivery_copies(episode_id,original,rules,made_at,outcome) VALUES(?,?,?,1,'unrepairable')`, id, hash, mediaRules)
				return e
			}))
			catMust(t, r.Close())
			r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			defer r.Close()
			catMust(t, recoverAcquisitions(ctx, r))
			kept := 1
			if reason == "interrupted-context" {
				kept = 0
			}
			catalogueCount(t, r.catalogue, "media_context_restrictions", kept)
			catalogueCount(t, r.catalogue, "delivery_copies", kept)
			catalogueCount(t, r.catalogue, "protected_originals", 1)
		})
	}
}

func assertRestrictedProtection(t *testing.T, r *archiveRoots, cred rssTestCredential, want int) {
	t.Helper()
	ctx := t.Context()
	var legacy, restricted bool
	var archived string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		if e := c.QueryRowContext(ctx, `SELECT metadata_history_unknown,EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=p.podcast_id) FROM podcasts p WHERE podcast_id=?`, testPodcastID).Scan(&legacy, &restricted); e != nil {
			return e
		}
		return c.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE podcast_id=? AND phase='archived' ORDER BY ordinal LIMIT 1`, testPodcastID).Scan(&archived)
	}))
	if legacy || !restricted {
		t.Fatal("operational failure became legacy history ban")
	}
	g := newRSSNativeTLS(t, r)
	defer g.server.Close()
	base := "/archive/" + testPodcastID
	g.feed(t, testPodcastID, cred, want)
	code, _, body := g.exchange(t, "GET", base+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatalf("restricted feed status: got %d, want 200", code)
	}
	for _, forbidden := range []struct{ label, marker string }{
		{"current private metadata", protectionSentinel},
		{"prior private metadata", protectionPrior},
		{"unqualified historical metadata", "unqualified historical metadata"},
	} {
		if bytes.Contains(body, []byte(forbidden.marker)) {
			t.Fatalf("restricted feed disclosed %s", forbidden.label)
		}
	}
	if !bytes.Contains(body, []byte("<description></description>")) {
		t.Fatal("restricted feed lacks explicit empty description")
	}
	var feed rssDocument
	if xml.Unmarshal(body, &feed) != nil {
		t.Fatal("restricted feed is not valid RSS XML")
	}
	if feed.Channel.Title != "Podcast" {
		t.Fatal("restricted feed title is not generic")
	}
	if feed.Channel.Description != "" || feed.Channel.Summary != "" || feed.Channel.Encoded != "" {
		t.Fatal("restricted feed contains descriptive metadata")
	}
	if feed.Channel.Image != nil {
		t.Fatal("restricted feed contains an unqualified image")
	}
	if len(feed.Channel.Items) != want {
		t.Fatalf("restricted feed item count: got %d, want %d", len(feed.Channel.Items), want)
	}
	code, _, _ = g.exchange(t, "GET", base+"/media/"+archived, cred, nil, nil)
	if code != 404 {
		t.Fatal("unqualified archive admitted", code)
	}
	code, _, _ = g.exchange(t, "GET", base+"/cover.jpg", cred, nil, nil)
	if code != 404 {
		t.Fatal("unqualified cover admitted", code)
	}
	if want > 0 {
		var newest string
		catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE podcast_id=? AND phase='archived' ORDER BY ordinal DESC LIMIT 1`, testPodcastID).Scan(&newest)
		}))
		code, _, body = g.exchange(t, "GET", base+"/media/"+newest, cred, nil, nil)
		if code != 200 || bytes.Contains(body, []byte(protectionSentinel)) {
			t.Fatal("qualified generic media unavailable", code)
		}
	}
}

// An address that can't be kept is not followed. That refuses this request and
// nothing else, at every start.
func TestUnusableRedirectFailsOnlyItsRequest(t *testing.T) {
	var followed atomic.Int32
	target := "https://example.com/" + strings.Repeat("x", maxLocatorBytes)
	client := func(ctx context.Context) *checkedClient {
		return &checkedClient{ctx: ctx, http: &http.Client{CheckRedirect: checkedRedirect, Transport: acquisitionTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == target {
				followed.Add(1)
			}
			resp := syntheticResponse(req, nil, "text/plain")
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", target)
			return resp, nil
		})}}
	}
	check := func(t *testing.T, r *archiveRoots, e error) {
		t.Helper()
		var restricted, open bool
		catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
			return q.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM media_context_restrictions WHERE podcast_id=p.podcast_id),`+mediaProtectionIncompleteSQL+` FROM podcasts p WHERE podcast_id=?`, testPodcastID).Scan(&restricted, &open)
		}))
		if e == nil || r.catalogue.recoveryRequired() || !restricted || open || followed.Load() != 0 {
			t.Fatal(e, r.catalogue.recoveryRequired(), restricted, open, followed.Load())
		}
	}
	t.Run("download", func(t *testing.T) {
		r, cfg, _, _, _, _ := protectionRecoveryFixture(t, false)
		for range 3 {
			j, e := nextCatalogueJob(t.Context(), r.catalogue, testPodcastID)
			catMust(t, e)
			unlock := lockPodcast(j.podcast)
			e = ingestCatalogueEpisode(t.Context(), r, client(t.Context()), j)
			unlock()
			check(t, r, e)
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(context.Background(), cfg.ConfigDir, cfg.MediaDir, false)
			catMust(t, e)
			catMust(t, recoverAcquisitions(t.Context(), r))
		}
		catMust(t, r.Close())
	})
	t.Run("repair", func(t *testing.T) {
		r, _, target, _, _, _ := protectionRecoveryFixture(t, true)
		_, e := previewRepair(t.Context(), r, testPodcastID, target, "", "missing-replacement", "upstream", localRepairAuthority(), client(t.Context()), qualifiedRepairExchange, nil)
		check(t, r, e)
	})
	t.Run("cover", func(t *testing.T) {
		r, _, _ := syntheticArchive(t)
		seedCatalogue(t, r.catalogue)
		_, e := fetchAncillary(t.Context(), r.catalogue, client(t.Context()), testPodcastID, "https://example.com/cover.jpg", time.Second)
		check(t, r, e)
	})
}
