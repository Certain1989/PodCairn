package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryRootInventoryProvenance(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, os.Mkdir(filepath.Join(media, "Temporary"), 0750))
	catMust(t, os.Mkdir(filepath.Join(media, "TEMPORARY"), 0750))
	catMust(t, os.WriteFile(filepath.Join(media, "Unrelated"), []byte("untouched"), 0600))
	// Old unowned absent reservation and genuinely ambiguous history.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO folder_claims VALUES('retired','Retired',NULL,'unknown'),('ambiguous','Ambiguous',NULL,'ambiguous')`)
		return e
	}))
	catMust(t, inventoryRootClaims(ctx, r))
	catalogueCount(t, r.catalogue, "folder_claims", 4)
	catalogueCount(t, r.catalogue, "folder_aliases", 1)
	catMust(t, os.Remove(filepath.Join(media, "Temporary")))
	catMust(t, inventoryRootClaims(ctx, r))
	catalogueCount(t, r.catalogue, "folder_claims", 4) // alias still physically present
	catMust(t, r.Close())
	var e error
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, os.Remove(filepath.Join(media, "TEMPORARY")))
	s := newScheduler(ctx, &App{Roots: r, Heartbeat: NewPollHeartbeat()})
	if pass := s.startPollV2(); pass == nil {
		t.Fatal("poll failed")
	}
	catalogueCount(t, r.catalogue, "folder_aliases", 0)
	catalogueCount(t, r.catalogue, "folder_claims", 3) // owned, intentional/legacy, unrelated physical
	repairBytes(t, filepath.Join(media, "Unrelated"), []byte("untouched"))
}

func TestRecoveryLegacyHistoryScope(t *testing.T) {
	for _, flag := range []string{"metadata_history_unknown", "index_history_unknown", "locator_history_unknown"} {
		t.Run(flag, func(t *testing.T) {
			ctx := context.Background()
			r, config, media := syntheticArchive(t)
			raw := nativeIngestFixture(t, r, media, 2)
			var first, second string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				if e := q.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid='sample-0'`).Scan(&first); e != nil {
					return e
				}
				return q.QueryRowContext(ctx, `SELECT episode_id FROM episodes WHERE guid='sample-1'`).Scan(&second)
			}))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				var e error
				if flag == "locator_history_unknown" {
					_, e = tx.Exec(`UPDATE episodes SET locator_history_unknown=1 WHERE episode_id=?`, first)
				} else {
					_, e = tx.Exec(`UPDATE podcasts SET `+flag+`=1 WHERE podcast_id=?`, testPodcastID)
				}
				return e
			}))
			catMust(t, r.Close())
			var e error
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			if !job.meta.MetadataContextRestricted || job.meta.metadataClassified {
				t.Fatal("history became descriptive authority")
			}
			if flag == "locator_history_unknown" && job.id != second {
				t.Fatal("wrong scoped episode")
			}
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), job))
			status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, job.id, 1<<30)
			catMust(t, e)
			if status != "verified" {
				t.Fatal(status)
			}
			g := newRSSNativeTLS(t, r)
			defer g.server.Close()
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			// Generic MP3 acquisition is independently qualified and distributable.
			doc := g.feed(t, testPodcastID, cred, 1)
			if doc.Channel.Title != "Podcast" || doc.Channel.Items[0].Title != "Episode" {
				t.Fatal("descriptive metadata returned")
			}
			if flag == "locator_history_unknown" {
				if _, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
					t.Fatal("affected locator admitted without fresh proof", e)
				}
				a := sampleItem("sample-0", "Episode 0", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/media/0-rotated")
				b := sampleItem("sample-1", "Episode 1", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/media/1")
				a.Enclosure.Length = fmt.Sprint(len(raw))
				b.Enclosure.Length = a.Enclosure.Length
				wrong := a
				wrong.Title = "Other identity"
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(wrong, b)))
				if _, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID); !errors.Is(e, sql.ErrNoRows) {
					t.Fatal("contradiction admitted", e)
				}
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(2), feedWith(a, b)))
				recovered, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				if recovered.id != first || recovered.ep.EnclosureURL != a.Enclosure.URL || !recovered.meta.MetadataContextRestricted {
					t.Fatal("independent proof not used")
				}
				catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), recovered))
				status, _, e = verifyCatalogueEpisode(ctx, r, testPodcastID, first, 1<<30)
				catMust(t, e)
				if status != "verified" {
					t.Fatal(status)
				}
				g.feed(t, testPodcastID, cred, 2)
				var unknown bool
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return q.QueryRowContext(ctx, `SELECT locator_history_unknown FROM episodes WHERE episode_id=?`, first).Scan(&unknown)
				}))
				if !unknown {
					t.Fatal("history erased")
				}
			}
		})
	}
}

func TestRecoveryNormalizedRawIdentityEvidence(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	a := sampleItem("raw-normalized", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/a")
	b := a
	b.PubDate = "Mon, 05 Jan 2026 01:00:00 +0100"
	b.Enclosure.Length = ""
	b.Enclosure.URL = "https://example.invalid/b"
	c := a
	c.PubDate = "Mon, 05 Jan 2026 02:00:00 +0200"
	c.Enclosure.URL = "https://example.invalid/c"
	remember := func(item RSSItem) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return insertFeedObservation(ctx, tx, testPodcastID, "", 0, "conflict", "identity-conflict", item)
		}))
	}
	remember(a)
	remember(b)
	remember(c)
	catalogueCount(t, r.catalogue, "observations", 1)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(c)))
	catalogueCount(t, r.catalogue, "observations", 0)
	catalogueCount(t, r.catalogue, "episodes", 2)
	d := sampleItem("true-conflict", "First", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/d")
	f := d
	f.Title = "Other"
	f.Enclosure.URL = "https://example.invalid/f"
	g := d
	g.Enclosure.Length = "200"
	g.Enclosure.URL = "https://example.invalid/g"
	remember(d)
	remember(f)
	remember(g)
	catalogueCount(t, r.catalogue, "observations", 2)
	catalogueCount(t, r.catalogue, "identity_overflow", 1)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(c, d)))
	catalogueCount(t, r.catalogue, "episodes", 2)
}
