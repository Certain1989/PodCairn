package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const referenceFixtureTitle = "sample-credential-729"
const referenceFixtureBase = "https://publisher.example/show/feed.xml"
const referenceFixtureMedia = `<item><guid>sample-recording</guid><title>Recording</title><enclosure url="https://media.example/recording.mp3"/></item>`

func referenceFixture(title, declarations string) string {
	return `<rss xmlns:p="https://podcastindex.org/namespace/1.0" xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:x="urn:example"><channel><title>` + title + `</title>` + declarations + referenceFixtureMedia + `</channel></rss>`
}

func assertReferencePrivacy(t *testing.T, r *archiveRoots, id, privateTitle string, locators ...string) {
	t.Helper()
	ctx := context.Background()
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		m, e := catalogueMeta(ctx, q, id)
		if e != nil {
			return e
		}
		if e = classifyCatalogue(ctx, q, id, &m); e != nil {
			return e
		}
		if m.Title != privateTitle || podcastLabel(&m) != "Podcast" {
			t.Fatal("publisher title lost or private label exposed")
		}
		var folder string
		if e = q.QueryRowContext(ctx, `SELECT folder_name FROM podcasts WHERE podcast_id=?`, id).Scan(&folder); e != nil {
			return e
		}
		if !validPodcastFolder(folder) || strings.Contains(folder, privateTitle) {
			t.Fatal("unsafe generated folder")
		}
		for _, v := range locators {
			var present bool
			if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=?)`, id, v).Scan(&present); e != nil {
				return e
			}
			if !present {
				t.Fatal("missing private locator evidence")
			}
		}
		return nil
	}))
}

func TestFeedPrivacyBeforeAllocation(t *testing.T) {
	const relative = "../caption.vtt?key=" + referenceFixtureTitle
	const resolved = "https://publisher.example/caption.vtt?key=" + referenceFixtureTitle
	for _, profile := range []string{"private", "shared"} {
		for _, tc := range []struct{ name, declaration string }{
			{"allocated", `<item><guid>caption-episode</guid><enclosure url="https://media.example/another.mp3"/><p:transcript url="` + relative + `" type="text/vtt"/></item>`},
			{"unallocated", `<item><guid>no-audio</guid><p:transcript url="` + relative + `" type="text/vtt"/></item>`},
			{"unknown-nested", `<item><x:unknown><x:inner href="` + relative + `"/></x:unknown></item>`},
			{"escaped-markup", `<item><description><![CDATA[<a href="` + relative + `">Caption</a>]]></description></item>`},
			{"discarded-artwork", `<i:image href="` + relative + `"/><i:image href="https://assets.example/cover.png"/>`},
		} {
			t.Run(profile+"/"+tc.name, func(t *testing.T) {
				r, _, media := syntheticArchiveWithProfile(t, profile)
				// Foreign occupants must remain untouched, including a neutral
				// fallback collision and an unrelated hidden entry.
				catMust(t, os.Mkdir(filepath.Join(media, "podcast"), 0700))
				catMust(t, os.WriteFile(filepath.Join(media, "podcast", "foreign.txt"), []byte("foreign"), 0600))
				catMust(t, os.WriteFile(filepath.Join(media, ".foreign"), []byte("hidden foreign"), 0600))
				client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != referenceFixtureBase {
						t.Fatal("context collection attempted network acquisition")
					}
					return syntheticResponse(req, []byte(referenceFixture(referenceFixtureTitle, tc.declaration)), "application/rss+xml"), nil
				})
				id, e := createCatalogueSubscription(context.Background(), r, client, referenceFixtureBase)
				catMust(t, e)
				assertReferencePrivacy(t, r, id, referenceFixtureTitle, relative, resolved)
				folder, e := catalogueFolder(context.Background(), r.catalogue, id)
				catMust(t, e)
				if folder == "podcast" || !strings.HasPrefix(folder, "podcast-") {
					t.Fatal("neutral fallback collision not safely allocated")
				}
				assertUpgradeBytes(t, filepath.Join(media, "podcast", "foreign.txt"), []byte("foreign"))
				assertUpgradeBytes(t, filepath.Join(media, ".foreign"), []byte("hidden foreign"))
			})
		}
	}
}

func TestFeedPrivacyDiscardedRoleRefresh(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	artwork := func(secret string) string {
		return `<i:image href="https://assets.example/discarded?token=` + secret + `"/><i:image href="https://assets.example/cover.png"/>`
	}
	body := referenceFixture("Ordinary title", artwork("earlier-key"))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, referenceFixtureBase)
	catMust(t, e)
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	body = referenceFixture("Ordinary title", artwork(referenceFixtureTitle))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	after, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if after.Generation != before.Generation+1 {
		t.Fatal("discarded role locator change bypassed retention")
	}
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	repeated, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if repeated.Generation != after.Generation {
		t.Fatal("identical reference evidence invalidated quiet refresh")
	}
	body = referenceFixture(referenceFixtureTitle, "")
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	assertReferencePrivacy(t, r, id, referenceFixtureTitle, "https://assets.example/discarded?token=earlier-key", "https://assets.example/discarded?token="+referenceFixtureTitle)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	if folder != "ordinary-title" {
		t.Fatal("existing owned path changed")
	}
}

func TestFeedPrivacyIncompleteContext(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	// The unknown role is not acquisition authority. Its unrepresentable
	// locator must nevertheless prevent all descriptive qualification.
	body := referenceFixture("Ordinary title", fmt.Sprintf(`<x:resource uri="https://assets.example/%s"/>`, strings.Repeat("a", maxLocatorBytes)))
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	ctx := context.Background()
	id, e := createCatalogueSubscription(ctx, r, client, referenceFixtureBase)
	catMust(t, e)
	assertReferencePrivacy(t, r, id, "Ordinary title")
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		restricted, e := contextRestricted(ctx, q, id)
		if e == nil && !restricted {
			t.Fatal("incomplete context not durably restricted")
		}
		return e
	}))
}
