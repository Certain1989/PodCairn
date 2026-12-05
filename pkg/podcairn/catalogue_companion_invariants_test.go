package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestCatalogueAcquisitionRuleIntegrity(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	id := strings.Repeat("a", 32)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO acquisition_rules(rule_id,podcast_id,position,pattern) VALUES(?,?,0,'example')`, id, testPodcastID)
		return err
	}))
	change := func(pattern string) error {
		return c.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE acquisition_rules SET pattern=? WHERE rule_id=?`, pattern, id)
			return err
		})
	}
	catMust(t, change(`^example\b`))
	if err := change("["); !errors.Is(err, errCatalogue) {
		t.Fatalf("malformed rule write: %v", err)
	}
	catMust(t, c.fullIntegrity(ctx))
	meta, err := loadCatalogueMeta(ctx, c, testPodcastID)
	catMust(t, err)
	if len(meta.SkipPatterns) != 1 || meta.SkipPatterns[0] != `^example\b` {
		t.Fatal("valid rule was not preserved")
	}
	// Simulate malformed catalogue bytes outside the checked write path.
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		_, err := q.ExecContext(ctx, `UPDATE acquisition_rules SET pattern='[' WHERE rule_id=?`, id)
		return err
	}))
	if err := c.fullIntegrity(ctx); !errors.Is(err, errCatalogue) {
		t.Fatalf("integrity admitted malformed rule: %v", err)
	}
	catMust(t, r.Close())
	reopened, err := acquireArchiveRoots(ctx, config, media, false)
	if err == nil {
		reopened.Close()
		t.Fatal("startup admitted malformed rule")
	}
}

func TestCatalogueCompanionObservationIntegrity(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	id := strings.Repeat("b", 64)
	digest := catalogueDigest([]byte("synthetic"))
	other := catalogueDigest([]byte("other"))
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,sha256,storage_kind) VALUES(?,?,?,'artwork','https://example.invalid/art','image/png','',0,0,'retained',?,'file')`, id, testPodcastID, testEpisodeID, digest); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,9)`, id)
		return err
	}))
	for _, tc := range []struct {
		name, status string
		observed     any
		valid        bool
	}{
		{"verified", "verified", digest, true}, {"size mismatch", "mismatch", digest, true}, {"digest mismatch", "mismatch", other, true}, {"missing", "missing", nil, true}, {"unreadable", "unreadable", nil, true},
		{"missing digest", "missing", digest, false}, {"unreadable digest", "unreadable", digest, false}, {"mismatch null", "mismatch", nil, false}, {"verified null", "verified", nil, false}, {"verified different", "verified", other, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.write(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO companion_file_observations VALUES(?,?,?,1) ON CONFLICT(asset_id) DO UPDATE SET observed_sha256=excluded.observed_sha256,status=excluded.status`, id, tc.observed, tc.status)
				return err
			})
			if (err == nil) != tc.valid {
				t.Fatalf("write=%v; valid=%t", err, tc.valid)
			}
			catMust(t, c.fullIntegrity(ctx))
		})
	}
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE companion_file_observations SET status='verified',observed_sha256=? WHERE asset_id=?`, digest, id)
		return err
	}))
	// The asset's digest is also an input to the observation predicate.
	if err := c.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE companion_assets SET sha256=? WHERE asset_id=?`, other, id)
		return err
	}); !errors.Is(err, errCatalogue) {
		t.Fatalf("asset digest change admitted: %v", err)
	}
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		m := newCatalogueMutation(ctx)
		if m == nil {
			t.Fatal("missing dependency plan")
		}
		observeCatalogueWrites(q, catalogueVersion, false, false, m)
		tx, err := q.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.Exec(`UPDATE companion_file_observations SET checked_at=2 WHERE asset_id=?`, id); err != nil {
			return err
		}
		found := false
		for _, check := range m.plan {
			if check.domain != assetDomain || !check.reads.overlaps(m.changed) {
				continue
			}
			found = true
			query, args := m.validationSQL(check)
			if len(args) != 1 || args[0] != id || query == check.query {
				t.Fatalf("unscoped asset check: %s %v", query, args)
			}
			rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var a, b, d int
				var detail string
				catMust(t, rows.Scan(&a, &b, &d, &detail))
				if strings.Contains(detail, "SCAN v") || strings.Contains(detail, "SCAN a") {
					t.Errorf("unbounded asset check: %s", detail)
				}
			}
			catMust(t, rows.Err())
			catMust(t, rows.Close())
		}
		if !found {
			t.Fatal("missing asset dependency")
		}
		catMust(t, m.validate(ctx, tx))
		return checkCatalogueInvariants(ctx, tx)
	}))
}

func TestCatalogueRejectsEmptyRetainedInlineBody(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	insert := func(id, kind, mime, locator string, body []byte) error {
		return c.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,?,?,?,'',0,0,'retained','inline',?,?)`, strings.Repeat(id, 64), testPodcastID, testEpisodeID, kind, locator, mime, body, catalogueDigest(body))
			return err
		})
	}
	for _, bad := range []struct{ kind, mime, locator, body string }{
		{"artwork", "image/png", "inline:synthetic", ""},
		{"artwork", "image/png", "inline:synthetic", "not an inline role"},
		{"transcript", "text/plain", "inline:synthetic", "External transcript"},
		{"chapters", "application/json+chapters", "inline:synthetic", `{"chapters":[]}`},
		{"chapters", simpleChaptersMIME, "https://example.invalid/chapters", `{"chapters":[]}`},
		{"notes", "text/plain", "inline:synthetic", ""},
		{"notes", "image/png", "inline:synthetic", "not a note"},
	} {
		if err := insert("c", bad.kind, bad.mime, bad.locator, []byte(bad.body)); err == nil {
			t.Fatalf("unsupported inline role admitted: %s %s", bad.kind, bad.mime)
		}
	}
	catMust(t, insert("c", "notes", "text/plain", "inline:synthetic", []byte("Synthetic note")))
	catMust(t, insert("d", "chapters", simpleChaptersMIME, "inline:synthetic-chapters", []byte(`{"chapters":[{"start":"00:00","title":"Synthetic chapter"}]}`)))
	catMust(t, c.fullIntegrity(ctx))
}
