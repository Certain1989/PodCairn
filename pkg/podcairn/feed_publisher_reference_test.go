package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual admitted publisher roles, not just the names in the
// reference classifier. None of the presentation references is a resource
// acquisition declaration. The typed fallback must use the same inventory.
func TestFeedPublisherReferenceRoles(t *testing.T) {
	const marker = "sample-reference-714"
	const raw = "../taxonomy?token=" + marker
	const resolved = "https://feeds.example/library/taxonomy?token=" + marker
	const effective = "https://feeds.example/redirect/feed.xml"
	const media = "https://media.example/recording.mp3"
	for _, tc := range []struct{ name, declaration string }{
		{"category-domain", `<category domain="` + raw + `">History</category>`},
		{"comments", `<comments>` + raw + `</comments>`},
		{"link", `<link>` + raw + `</link>`},
		{"funding", `<p:funding url="` + raw + `">Support</p:funding>`},
		{"license", `<p:license url="` + raw + `">License</p:license>`},
		{"person", `<p:person href="` + raw + `">Presenter</p:person>`},
		{"legacy-person", `<old:person href="` + raw + `">Presenter</old:person>`},
		{"private-source", `<source url="` + raw + `">Source</source>`},
		{"unknown-href", `<x:metadata><x:child href="` + raw + `"/></x:metadata>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `<rss xml:base="../library/" xmlns:p="https://podcastindex.org/namespace/1.0" xmlns:old="https://github.com/Podcastindex-org/podcast-namespace/blob/main/docs/1.0.md" xmlns:x="urn:example"><channel xml:base="shows/"><title>` + marker + `</title><item xml:base="../episodes/"><guid>sample-recording</guid><title>Recording</title><enclosure url="` + media + `"/>` + tc.declaration + `</item></channel></rss>`
			f, e := parseFeedScoped([]byte(body), nil, effective)
			catMust(t, e)
			if f.Channel.Items[0].Enclosure.URL != media || f.Channel.Items[0].CompanionJSON != "" {
				t.Fatal("presentation reference gained acquisition authority")
			}
			for _, typed := range []bool{false, true} {
				if typed {
					f.privateRefs = nil
				}
				evidence := collectFeedPrivacy(f, referenceFixtureBase, effective)
				if evidence.incomplete || evidence.refs[raw] == 0 || evidence.refs[resolved] == 0 {
					t.Fatalf("missing scoped raw/resolved evidence (typed=%t)", typed)
				}
				meta := &PodcastMeta{Title: marker, descriptiveMetadata: true}
				classifyFeedPrivacy(meta, evidence)
				if podcastLabel(meta) != "Podcast" || publicFolderName(meta) != "podcast" {
					t.Fatalf("unqualified descriptive reference (typed=%t)", typed)
				}
			}
		})
	}
	// Recognize query-independent path and authority evidence, not just a
	// query parameter. Keep valid ordinary web/URN controls descriptive.
	for _, tc := range []struct{ name, raw, resolved string }{
		{"userinfo", "//reader:" + marker + "@links.example/comments", "https://reader:" + marker + "@links.example/comments"},
		{"marked-path", "../token/" + marker + "/index", "https://feeds.example/token/" + marker + "/index"},
		{"encoded-query", "../index?key=sample%2Dreference%2D714", "https://feeds.example/index?key=sample%2Dreference%2D714"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := parseFeedScoped([]byte(referenceFixture(marker, `<comments>`+tc.raw+`</comments>`)), nil, effective)
			catMust(t, e)
			r := collectFeedPrivacy(f, referenceFixtureBase, effective)
			m := &PodcastMeta{Title: marker, descriptiveMetadata: true}
			classifyFeedPrivacy(m, r)
			if r.incomplete || r.refs[tc.raw] == 0 || r.refs[tc.resolved] == 0 || podcastLabel(m) != "Podcast" {
				t.Fatal("reference component not protected")
			}
		})
	}
	f, e := parseFeedScoped([]byte(referenceFixture("Ordinary collection", `<category domain="urn:taxonomy:history">History</category><category domain="../taxonomy">Science</category><comments>../discussion</comments>`)), nil, effective)
	catMust(t, e)
	r := collectFeedPrivacy(f, referenceFixtureBase, effective)
	m := &PodcastMeta{Title: f.Channel.Title, descriptiveMetadata: true}
	classifyFeedPrivacy(m, r)
	if r.incomplete || r.refs["../taxonomy"] != 0 || r.refs["../discussion"] != 0 || podcastLabel(m) != "Ordinary collection" {
		t.Fatal("ordinary metadata unnecessarily restricted")
	}
	// Mixed-content parts were previously inspected separately during
	// persistence. Preserve each reference even if adjacent text joins.
	f, e = parseFeedScoped([]byte(referenceFixture("Ordinary collection", `<x:extra>https://links.example/one?token=sample-one<x:part/>https://links.example/two?token=sample-two</x:extra>`)), nil, effective)
	catMust(t, e)
	r = collectFeedPrivacy(f, referenceFixtureBase, effective)
	for _, loc := range []string{"https://links.example/one?token=sample-one", "https://links.example/two?token=sample-two"} {
		if r.refs[loc] == 0 {
			t.Fatal("mixed-content evidence lost")
		}
	}
}

func TestFeedPublisherReferenceIncomplete(t *testing.T) {
	for _, tc := range []struct{ name, declaration string }{
		{"nested-scalar", `<comments><x:child>../private?token=sample-marker</x:child></comments>`},
		{"malformed-reference", `<category domain="invalid%zz">History</category>`},
		{"invalid-inherited-base", `<comments xml:base="https://feeds.example/%zz/">discussion</comments>`},
		{"over-bound", `<category domain="` + strings.Repeat("a", maxLocatorBytes+1) + `">History</category>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := syntheticArchive(t)
			body := referenceFixture("Ordinary collection", tc.declaration)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != referenceFixtureBase {
					t.Fatal("incomplete reference fetched")
				}
				return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
			})
			ctx := context.Background()
			id, e := createCatalogueSubscription(ctx, r, client, referenceFixtureBase)
			catMust(t, e)
			assertReferencePrivacy(t, r, id, "Ordinary collection")
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				restricted, e := contextRestricted(ctx, q, id)
				if e == nil && !restricted {
					t.Fatal("incomplete evidence was not durably restricted")
				}
				return e
			}))
			catMust(t, r.catalogue.fullIntegrity(ctx))
		})
	}
}

// The metadata references remain private while ordinary metadata and the
// exact qualified audio are served. A tagged original using a known private
// component must remain protected across both profiles and backup readers.
func TestFeedPublisherReferencePrivacyLifecycle(t *testing.T) {
	const source = "https://publisher.example/subscribe"
	const secondSource = "https://publisher.example/rotated"
	const effective = "https://feeds.example/redirect/feed.xml"
	const secondEffective = "https://other.example/redirect/feed.xml"
	const showMarker = "sample-category-925"
	const itemMarker = "sample-comment-826"
	const catRef = "../taxonomy?token=" + showMarker
	const commentRef = "../discussion?token=" + itemMarker
	const audioURL = "https://media.example/ordinary.mp3"
	const protectedURL = "https://media.example/tagged.mp3"
	body := `<rss xml:base="../library/"><channel xml:base="shows/"><title>` + showMarker + `</title><category domain="` + catRef + `">History</category><category domain="/topics">Science</category><link>https://public.example/show</link><comments>/public-discussion</comments><item xml:base="../episodes/"><guid>ordinary-recording</guid><title>` + itemMarker + `</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><description>Ordinary notes</description><comments>` + commentRef + `</comments><enclosure url="` + audioURL + `" type="audio/mpeg"/></item><item><guid>tagged-recording</guid><title>Tagged original</title><pubDate>Tue, 06 Jan 2026 10:00:00 GMT</pubDate><enclosure url="` + protectedURL + `" type="audio/mpeg"/></item></channel></rss>`
	for _, profile := range []string{"private", "shared"} {
		t.Run(profile, func(t *testing.T) {
			ctx := context.Background()
			currentBody := body
			presentationBase := "https://feeds.example/"
			r, config, media := syntheticArchiveWithProfile(t, profile)
			cfg := remapConfig(config, media, profile)
			catMust(t, writeArchiveConfig(r, cfg, true))
			plain, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			tagged := chapterTestTag(4, 0, chapterTestFrame(4, "TIT2", append([]byte{3}, []byte(itemMarker)...)), plain)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case source, secondSource:
					final := effective
					if req.URL.String() == secondSource {
						final = secondEffective
					}
					u, e := url.Parse(final)
					catMust(t, e)
					redirected := req.Clone(req.Context())
					redirected.URL = u
					return syntheticResponse(redirected, []byte(currentBody), "application/rss+xml"), nil
				case audioURL:
					return syntheticResponse(req, plain, "audio/mpeg"), nil
				case protectedURL:
					return syntheticResponse(req, tagged, "audio/mpeg"), nil
				default:
					t.Fatal("presentation reference became a network request")
					return nil, nil
				}
			})
			id, e := createCatalogueSubscription(ctx, r, client, source)
			catMust(t, e)
			locators := []string{catRef, commentRef, "https://feeds.example/library/taxonomy?token=" + showMarker, "https://feeds.example/library/discussion?token=" + itemMarker}
			assertReferencePrivacy(t, r, id, showMarker, locators...)
			initial, e := parseFeedScoped([]byte(body), nil, effective)
			catMust(t, e)
			ids := map[string]string{}
			for range 2 {
				j, e := nextCatalogueJob(ctx, r.catalogue, id)
				catMust(t, e)
				ids[j.ep.EnclosureURL] = j.id
				catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			}
			ordinaryID, protectedID := ids[audioURL], ids[protectedURL]
			ordinary, e := loadVerificationTarget(ctx, r.catalogue, id, ordinaryID)
			catMust(t, e)
			protected, e := loadVerificationTarget(ctx, r.catalogue, id, protectedID)
			catMust(t, e)
			if ordinary.protected || !protected.protected || strings.Contains(ordinary.name, itemMarker) || strings.Contains(ordinary.folder, showMarker) {
				t.Fatal("wrong original disclosure or allocation")
			}
			check := func(r *archiveRoots, media string) {
				t.Helper()
				assertReferencePrivacy(t, r, id, showMarker, locators...)
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					for _, b := range []string{initial.Channel.PublisherMetadata, initial.Channel.Items[0].PublisherMetadata} {
						var present bool
						if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE podcast_id=? AND mime=? AND body=?)`, id, publisherMetadataMIME, []byte(b)).Scan(&present); e != nil {
							return e
						}
						if !present {
							t.Fatal("original publisher observation lost")
						}
					}
					for _, loc := range locators {
						var n int
						if e := q.QueryRowContext(ctx, `SELECT count(*) FROM companion_declarations WHERE podcast_id=? AND locator=?`, id, loc).Scan(&n); e != nil {
							return e
						}
						if n != 0 {
							t.Fatal("metadata link gained resource authority")
						}
					}
					return nil
				}))
				for _, v := range []struct {
					id                 string
					name, folder, hash string
					data               []byte
					protected          bool
				}{{ordinaryID, ordinary.name, ordinary.folder, ordinary.hash, plain, false}, {protectedID, protected.name, protected.folder, protected.hash, tagged, true}} {
					actual, e := loadVerificationTarget(ctx, r.catalogue, id, v.id)
					catMust(t, e)
					if actual.name != v.name || actual.folder != v.folder || actual.hash != v.hash || actual.protected != v.protected {
						t.Fatal("original identity or path changed")
					}
					path := filepath.Join(media, v.folder, v.name)
					if v.protected {
						if _, e := os.Stat(path); !os.IsNotExist(e) {
							t.Fatal("protected original visible in consumer namespace")
						}
						path = filepath.Join(media, archivePrivate, protectedFolder(id), v.name)
					}
					assertUpgradeBytes(t, path, v.data)
				}
				catMust(t, r.catalogue.fullIntegrity(ctx))
			}
			checkView := func(r *archiveRoots) {
				t.Helper()
				g := newRSSNativeTLS(t, r)
				defer g.server.Close()
				defer g.delivery.stopAndWait()
				manage := "/podcasts/" + publicID(id)
				g.action(t, "/distribution", "enable", "", 303)
				g.action(t, manage+"/distribution", "enable", "", 303)
				cred := g.action(t, manage+"/distribution", "create", "", 200)
				code, _, b := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
				if code != 200 {
					t.Fatalf("feed %d", code)
				}
				for _, bad := range []string{showMarker, itemMarker, catRef, commentRef, "Tagged original"} {
					if strings.Contains(string(b), bad) {
						t.Fatal("private reference or protected episode exposed")
					}
				}
				for _, want := range []string{`<category domain="` + presentationBase + `topics">Science`, `<category>History`, `<comments>` + presentationBase + `public-discussion</comments>`, `<link>https://public.example/show</link>`, `Ordinary notes`} {
					if !strings.Contains(string(b), want) {
						t.Fatalf("safe metadata lost: %s", want)
					}
				}
				doc := g.feed(t, id, cred, 1)
				if doc.Channel.Items[0].Title != "Episode" {
					t.Fatal("private episode label exposed")
				}
				code, _, b = g.exchange(t, "GET", "/archive/"+id+"/media/"+ordinaryID, cred, nil, nil)
				if code != 200 || string(b) != string(plain) {
					t.Fatal("ordinary original not served byte-exact")
				}
				code, _, _ = g.exchange(t, "GET", "/archive/"+id+"/media/"+protectedID, cred, nil, nil)
				if code == 200 {
					t.Fatal("protected original served")
				}
				for _, path := range []string{manage, manage + "/episode/" + ordinaryID} {
					code, _, b = g.exchange(t, "GET", path, rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
					if code != 200 || strings.Contains(string(b), showMarker) || strings.Contains(string(b), itemMarker) {
						t.Fatalf("unsafe management presentation: %d", code)
					}
				}
			}
			check(r, media)
			checkView(r)
			before, e := loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, e)
			catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			quiet, e := loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, e)
			if quiet.Generation != before.Generation {
				t.Fatal("identical reference snapshot churn")
			}
			// Simulate malformed typed metadata after successful observation
			// validation. The new reference must roll back with the generation.
			const rejected = "../taxonomy?token=sample-rejected"
			bad, e := parseFeedScoped([]byte(strings.Replace(body, catRef, rejected, 1)), nil, effective)
			catMust(t, e)
			bad.Channel.PublisherMetadata = "malformed"
			_, _, _, e = validatedFeedObservations(bad)
			catMust(t, e)
			scope := feedScope{requested: source, effective: effective, generation: int64(before.Generation), source: int64(before.SourceGeneration)}
			if e = mergeCatalogueFeed(ctx, r.catalogue, id, scope, bad); !errors.Is(e, errXMLBounds) {
				t.Fatal("invalid publisher metadata accepted", e)
			}
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var n int
				var generation int64
				if e := q.QueryRowContext(ctx, `SELECT count(*) FROM private_locators WHERE podcast_id=? AND value IN (?,?)`, id, rejected, "https://feeds.example/library/taxonomy?token=sample-rejected").Scan(&n); e != nil {
					return e
				}
				if e := q.QueryRowContext(ctx, `SELECT generation FROM podcasts WHERE podcast_id=?`, id).Scan(&generation); e != nil {
					return e
				}
				if n != 0 || generation != int64(before.Generation) {
					t.Fatal("failed snapshot retained partial evidence")
				}
				return nil
			}))
			const refreshed = "../taxonomy?token=sample-refreshed"
			currentBody = strings.Replace(body, catRef, refreshed, 1)
			catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			changed, e := loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, e)
			if changed.Generation != before.Generation+1 {
				t.Fatal("changed reference did not advance the snapshot")
			}
			locators = append(locators, refreshed, "https://feeds.example/library/taxonomy?token=sample-refreshed")
			check(r, media)
			catMust(t, rotateCatalogueSource(ctx, r.catalogue, id, secondSource))
			catMust(t, refreshCatalogue(ctx, r, client, id, nil))
			presentationBase = "https://other.example/"
			locators = append(locators, "https://other.example/library/taxonomy?token=sample-refreshed", "https://other.example/library/discussion?token="+itemMarker)
			check(r, media)
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			check(r, media)
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			for _, logical := range []bool{false, true} {
				t.Run(fmt.Sprint("logical-", logical), func(t *testing.T) {
					base := t.TempDir()
					restCfg := cfg
					restCfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
					restCfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), profile)
					catMust(t, restoreArchiveMode(ctx, restCfg, backup, false, logical))
					rest, e := acquireArchiveRoots(ctx, restCfg.ConfigDir, restCfg.MediaDir, false)
					catMust(t, e)
					defer rest.Close()
					check(rest, restCfg.MediaDir)
					checkView(rest)
				})
			}
		})
	}
}

func TestDirectoryPreviewPublisherReferencePrivacy(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	gate := testGate(t, app)
	h := gate.middleware(app.routes())
	s := sessionFor(t, gate)
	app.directory = newDirectoryLookup(Config{DirectoryApple: "true"})
	const source = "https://publisher.example/directory-feed"
	for _, tc := range []struct{ name, title, declaration string }{
		{"private-category", referenceFixtureTitle, `<category domain="../taxonomy?token=` + referenceFixtureTitle + `">History</category>`},
		{"private-comments", referenceFixtureTitle, `<comments>../discussion?token=` + referenceFixtureTitle + `</comments>`},
		{"ordinary", "Ordinary collection", `<category domain="../taxonomy">History</category><comments>../discussion</comments>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			app.Client = fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.String() != source {
					t.Fatal("preview followed a metadata reference")
				}
				return syntheticResponse(req, []byte(referenceFixture(tc.title, tc.declaration)), "application/rss+xml"), nil
			})
			token, e := app.directory.putChoice(s.token, source, false)
			catMust(t, e)
			w := request(h, postRequest("/add/preview", s, url.Values{"choice": {token}}))
			if w.Code != 200 || calls != 1 || strings.Contains(w.Body.String(), referenceFixtureTitle) || tc.name == "ordinary" && !strings.Contains(w.Body.String(), tc.title) {
				t.Fatalf("unsafe or missing preview: %d", w.Code)
			}
			catalogueCount(t, app.Roots.catalogue, "podcasts", 1)
			if len(app.scheduler.queue) != 0 {
				t.Fatal("preview mutated scheduler")
			}
		})
	}
}
