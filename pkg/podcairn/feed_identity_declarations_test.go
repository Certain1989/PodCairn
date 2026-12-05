package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConflictingIdentityDeclarations(t *testing.T) {
	const fields = `<guid isPermaLink="false">publisher-1</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>`
	const enclosure = `<enclosure url="https://media.example/recording.mp3"/>`
	wrap := func(item string) []byte {
		return []byte(`<rss><channel><title>Series</title><item>` + item + `</item></channel></rss>`)
	}
	for _, tc := range []struct{ name, fields string }{
		{"identical", fields + fields},
		{"identical-reordered", `<title>Recording</title>` + fields + `<pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := ParseFeed(wrap(tc.fields + enclosure))
			catMust(t, e)
			if len(f.Channel.Items) != 1 || f.Channel.Items[0].GUID != "publisher-1" {
				t.Fatal("identical declaration changed identity")
			}
		})
	}
	for _, tc := range []struct{ name, fields string }{
		{"guid-after", fields + `<guid>publisher-2</guid>`},
		{"guid-before", `<guid>publisher-2</guid>` + fields},
		{"empty-guid", fields + `<guid/>`},
		{"guid-attribute", fields + `<guid isPermaLink="true">publisher-1</guid>`},
		{"title", fields + `<title>Different</title>`},
		{"date", fields + `<pubDate>Tue, 06 Jan 2026 10:00:00 GMT</pubDate>`},
		{"nested-guid", strings.Replace(fields, "publisher-1", `publisher-<b>2</b>1`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if f, e := ParseFeed(wrap(tc.fields + enclosure)); f != nil || !errors.Is(e, errAmbiguousIdentity) {
				t.Fatal("contradictory identity was accepted")
			}
		})
	}
}

func TestConflictingIdentityRefreshPreservesArchive(t *testing.T) {
	ctx := context.Background()
	const first = `<item><guid>publisher-one</guid><title>First</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example/first.mp3"/></item>`
	const second = `<item><guid>publisher-two</guid><title>Second</title><pubDate>Tue, 06 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://media.example/second.mp3"/></item>`
	wrap := func(items string) []byte {
		return []byte(`<rss><channel><title>Series</title>` + items + `</channel></rss>`)
	}
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	body := wrap(first + second)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "media.example" {
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		}
		return syntheticResponse(req, body, "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://publisher.example/series.xml")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	pending, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	before, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	// Whole-snapshot rejection is deliberate: the current catalogue cannot
	// assign one item with two different GUID declarations to either
	// identity without inventing authority. Existing accepted work remains.
	for _, bad := range []string{
		strings.Replace(first, `</guid>`, `</guid><guid>publisher-three</guid>`, 1) + second,
		first + strings.Replace(second, `<guid>publisher-two</guid>`, `<guid>publisher-three</guid><guid>publisher-two</guid>`, 1),
	} {
		body = wrap(bad)
		if e = refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errAmbiguousIdentity) {
			t.Fatal("ambiguous refresh accepted", e)
		}
		catalogueCount(t, r.catalogue, "episodes", 2)
		catalogueCount(t, r.catalogue, "accepted_items", 2)
		after, e := loadCatalogueMeta(ctx, r.catalogue, id)
		catMust(t, e)
		if after.Generation != before.Generation {
			t.Fatal("rejected refresh advanced accepted scope")
		}
		job, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		if job.id != pending.id || job.ep.EnclosureURL != pending.ep.EnclosureURL {
			t.Fatal("rejected refresh introduced a job or changed prior work")
		}
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	body = wrap(first + second)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	job, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if job.id != pending.id {
		t.Fatal("correction created a different pending identity")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	if _, e = nextCatalogueJob(ctx, r.catalogue, id); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("duplicate acquisition survived correction", e)
	}
	after, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	if after.name != v.name || after.hash != v.hash || after.folder != v.folder {
		t.Fatal("previously archived identity changed")
	}
	assertUpgradeBytes(t, filepath.Join(media, v.folder, v.name), raw)
}
