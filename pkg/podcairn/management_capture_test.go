package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

func TestPagedMetadataCaptureScopes(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		preview, relevant, malformed bool
		want                         error
	}{
		{"management maintenance", false, false, false, errManagementChanged},
		{"preview maintenance", true, false, false, nil},
		{"management changed evidence", false, true, false, errManagementChanged},
		{"preview changed evidence", true, true, false, errPreviewChanged},
		{"management incomplete evidence", false, false, true, nil},
		{"preview incomplete evidence", true, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, releaseMetadata := withMetadataScope(context.Background())
			defer releaseMetadata()
			r, _, _ := syntheticArchive(t)
			c := r.catalogue
			seedCatalogue(t, c)
			catMust(t, c.write(ctx, func(tx *sql.Tx) error {
				if _, e := tx.Exec(`UPDATE podcasts SET title='synthetic-late-credential' WHERE podcast_id=?`, testPodcastID); e != nil {
					return e
				}
				for i := 0; i < 130; i++ {
					if _, e := tx.Exec(`INSERT INTO private_locators VALUES(?,?)`, testPodcastID, fmt.Sprintf("https://example.invalid/synthetic/%04d", i)); e != nil {
						return e
					}
				}
				locator := "https://example.invalid/zzz?token=synthetic-late-credential"
				if tc.malformed {
					locator = "https://example.invalid/zzz?token=%XX"
				}
				_, e := tx.Exec(`INSERT INTO private_locators VALUES(?,?)`, testPodcastID, locator)
				return e
			}))
			var read metadataPageReader
			if tc.preview {
				var release func()
				read, release = beginFilterPreviewRead(ctx, c)
				defer release()
			} else {
				s, releaseCapture := beginManagementCapture(c)
				defer releaseCapture()
				read = func(fn func(*sql.Conn) error) error { return s.read(ctx, fn) }
			}
			pages := 0
			wrapped := func(fn func(*sql.Conn) error) error {
				if e := read(fn); e != nil {
					return e
				}
				pages++
				if pages != 2 || tc.malformed {
					return nil
				}
				// Synchronize a concurrent writer between two evidence pages.
				// The reader has released the connection; no sleep or timing assumption.
				result := make(chan error, 1)
				go func() {
					result <- c.write(ctx, func(tx *sql.Tx) error {
						if tc.relevant {
							_, e := tx.Exec(`INSERT INTO private_locators VALUES(?,?)`, testPodcastID, "https://example.invalid/zzzz?token=synthetic-new-credential")
							return e
						}
						_, e := tx.Exec(`UPDATE episodes SET checked_at='2026-01-02T00:00:00Z' WHERE episode_id=?`, testEpisodeID)
						return e
					})
				}()
				return <-result
			}
			m, e := capturePagedMetadata(ctx, testPodcastID, wrapped, nil)
			if !errors.Is(e, tc.want) {
				t.Fatalf("capture error = %v, want %v", e, tc.want)
			}
			if tc.want != nil {
				if m.metadataClassified {
					t.Fatal("mixed evidence qualified")
				}
				return
			}
			catMust(t, read(func(*sql.Conn) error { return ctx.Err() }))
			// The initial metadata and first 64 locators share one read;
			// more than two pages of evidence must still yield twice.
			if pages != 3 || podcastLabel(&m) != "Podcast" {
				t.Fatalf("late evidence not reflected in safe title or wrong read count: %d", pages)
			}
			if m.metadataClassified == tc.malformed {
				t.Fatal("incomplete evidence classification mismatch")
			}
			if tc.malformed && !m.MetadataContextRestricted {
				t.Fatal("incomplete context not marked restricted")
			}
			if !tc.malformed && publicText(&m, "Ordinary episode", "fallback") != "Ordinary episode" {
				t.Fatal("ordinary text not qualified")
			}
		})
	}
}

func TestManagementCaptureWriteObservation(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	catMust(t, mergeCatalogueFeed(ctx, c, testPodcastID, testCatalogueFeedScope(0), feedWith(sampleItem("synthetic-guid", "Example", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3"))))
	check := func(name string, changed bool, fn func(*sql.Tx) error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			s, release := beginManagementCapture(c)
			defer release()
			catMust(t, s.check(ctx))
			catMust(t, c.write(ctx, fn))
			e := s.check(ctx)
			if changed && !errors.Is(e, errManagementChanged) || !changed && e != nil {
				t.Fatalf("management capture changed=%t: %v", changed, e)
			}
		})
	}
	statement := func(query string, args ...any) func(*sql.Tx) error {
		return func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }
	}
	check("no mutation", false, func(*sql.Tx) error { return nil })
	check("HTTP validators", false, statement(`UPDATE podcasts SET etag='synthetic-validator',last_modified=NULL WHERE podcast_id=?`, testPodcastID))
	check("scheduler cursor", false, statement(`UPDATE archive SET verification_started=42,verification_cursor=? WHERE singleton=1`, testEpisodeID))
	check("scheduler priority", false, statement(`INSERT INTO companion_verification_schedule VALUES(1,1)`))
	check("activity timestamp", true, statement(`UPDATE podcasts SET last_changed_at='2026-01-02T00:00:00Z' WHERE podcast_id=?`, testPodcastID))
	check("verification outcome", true, statement(`UPDATE episodes SET checked_at='2026-01-02T00:00:00Z',verification_status='missing' WHERE episode_id=?`, testEpisodeID))
	check("retry", true, statement(`INSERT INTO upstream_retry(podcast_id,operation,failures,retry_at) VALUES(?,'feed',1,42)`, testPodcastID))
	check("private evidence", true, statement(`INSERT INTO private_locators VALUES(?,?)`, testPodcastID, "https://example.invalid/late?key=synthetic"))
	check("mixed validator and title", true, statement(`UPDATE podcasts SET etag='different',title='Different publisher' WHERE podcast_id=?`, testPodcastID))
	// Prepared trigger actions cannot inherit the initiating write exemption.
	check("trigger definition", true, statement(`CREATE TRIGGER synthetic_management_change AFTER UPDATE OF etag ON podcasts BEGIN UPDATE podcasts SET title='Trigger changed title' WHERE podcast_id=NEW.podcast_id; END;`))
	check("trigger effect", true, statement(`UPDATE podcasts SET etag='other' WHERE podcast_id=?`, testPodcastID))
	if c.managementCaptures.Load() != 0 {
		t.Fatal("capture observer leaked")
	}
}
