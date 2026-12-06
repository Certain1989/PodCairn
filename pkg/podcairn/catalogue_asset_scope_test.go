package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Both observation predicates partition by the same asset identity in every
// joined table, including the reverse lookup of an inline observation from a
// file row. Exercise real authorizer/preupdate observations and compare each
// predicate as well as the complete selected and full invariant verdicts.
func TestCatalogueCompanionAssetScope(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	note, spare, file := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	other := strings.Repeat("d", 32)
	body := []byte("Synthetic note")
	digest, different := catalogueDigest(body), catalogueDigest([]byte("Different"))
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url) VALUES(?,'Second','second','https://example.invalid/second')`, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO folder_claims VALUES('second','Second',?,'owned')`, other); e != nil {
			return e
		}
		for _, id := range []string{note, spare} {
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,'notes','inline:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id, testPodcastID, testEpisodeID, body, digest); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,'artwork','https://example.invalid/art','image/png','',0,0,'retained','file',?)`, file, other, digest); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, file, len(body)); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_file_observations VALUES(?,?,'verified',1)`, file, digest); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',1)`, note, digest, digest); e != nil {
			return e
		}
		// More than the observation budget, in a different podcast.
		for i := 0; i <= maxInvariantRows; i++ {
			id := fmt.Sprintf("%064x", i+1)
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,'notes','inline:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id, other, body, digest); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',1)`, id, digest, digest); e != nil {
				return e
			}
		}
		return nil
	}))
	catMust(t, c.fullIntegrity(ctx))
	type statement struct {
		sql  string
		args []any
	}
	stmt := func(q string, args ...any) statement { return statement{q, args} }
	for _, tc := range []struct {
		name                string
		statements          []statement
		ids                 []string
		invalid, wide, full bool
	}{
		{name: "valid upsert", statements: []statement{stmt(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',2) ON CONFLICT(asset_id) DO UPDATE SET checked_at=excluded.checked_at`, note, digest, digest)}, ids: []string{note}},
		{name: "invalid insert", statements: []statement{stmt(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',2)`, spare, different, different)}, ids: []string{spare}, invalid: true},
		{name: "asset digest reverse dependency", statements: []statement{stmt(`UPDATE companion_assets SET sha256=? WHERE asset_id=?`, different, note)}, ids: []string{note}, invalid: true},
		{name: "asset state reverse dependency", statements: []statement{stmt(`UPDATE companion_assets SET state='unavailable',storage_kind='none',body=NULL,sha256=NULL WHERE asset_id=?`, note)}, ids: []string{note}, invalid: true},
		{name: "verification move", statements: []statement{stmt(`UPDATE companion_verifications SET asset_id=? WHERE asset_id=?`, spare, note)}, ids: []string{note, spare}},
		{name: "verification move onto file", statements: []statement{stmt(`UPDATE companion_verifications SET asset_id=? WHERE asset_id=?`, file, note)}, ids: []string{note, file}, invalid: true},
		{name: "replace inline verification", statements: []statement{stmt(`INSERT OR REPLACE INTO companion_verifications VALUES(?,?,?,'verified',2)`, note, different, different)}, ids: []string{note}, invalid: true},
		{name: "add conflicting observation", statements: []statement{stmt(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',2)`, file, digest, digest)}, ids: []string{file}, invalid: true},
		{name: "delete inline observation", statements: []statement{stmt(`DELETE FROM companion_verifications WHERE asset_id=?`, note)}, ids: []string{note}},
		{name: "delete note asset cascade", statements: []statement{stmt(`DELETE FROM companion_assets WHERE asset_id=?`, note)}, ids: []string{note}},
		{name: "replace file row cascade", statements: []statement{stmt(`INSERT OR REPLACE INTO companion_files(asset_id,size) VALUES(?,?)`, file, len(body))}, ids: []string{file}},
		{name: "mixed valid and invalid", statements: []statement{stmt(`UPDATE companion_verifications SET checked_at=2 WHERE asset_id=?`, note), stmt(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',2)`, file, digest, digest)}, ids: []string{note, file}, invalid: true},
		{name: "wide update", statements: []statement{stmt(`UPDATE companion_verifications SET checked_at=2`)}, wide: true},
		{name: "wide invalid update", statements: []statement{stmt(`UPDATE companion_verifications SET baseline_sha256=?,observed_sha256=?`, different, different)}, wide: true, invalid: true},
		{name: "unknown pragma", statements: []statement{stmt(`PRAGMA defer_foreign_keys=ON`), stmt(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',2)`, file, digest, digest)}, full: true, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apply := func(tx *sql.Tx) error {
				for _, s := range tc.statements {
					if _, e := tx.Exec(s.sql, s.args...); e != nil {
						return e
					}
				}
				return nil
			}
			catMust(t, c.read(ctx, func(q *sql.Conn) error {
				m := newCatalogueMutation(ctx)
				if m == nil {
					t.Fatal("missing dependency plan")
				}
				observeCatalogueWrites(q, catalogueVersion, false, false, m)
				tx, e := q.BeginTx(ctx, nil)
				if e != nil {
					return e
				}
				defer tx.Rollback()
				if e = apply(tx); e != nil {
					return e
				}
				if m.full != tc.full || m.wide != tc.wide {
					t.Fatalf("unexpected fallback full=%t wide=%t", m.full, m.wide)
				}
				if tc.name == "delete note asset cascade" {
					k := m.keys["companion_verifications"]
					if k == nil || !k.assets[note] || !m.changed["companion_verifications"][""] {
						t.Fatal("cascade lost deleted verification key")
					}
				}
				found := 0
				for _, check := range m.plan {
					if check.anchor != "v.asset_id" && check.anchor != "f.asset_id" {
						continue
					}
					if !strings.Contains(check.query, "companion_verifications") || (!m.full && !check.reads.overlaps(m.changed)) {
						continue
					}
					found++
					query, args := m.validationSQL(check)
					if tc.full || tc.wide {
						if query != check.query || len(args) != 0 {
							t.Fatal("fallback was scoped")
						}
					} else {
						var actual []string
						for _, arg := range args {
							actual = append(actual, arg.(string))
						}
						if tc.name == "delete note asset cascade" && query == check.query && len(actual) == 0 {
							// Potential FK actions without observed keys conservatively
							// select the full predicate. Verify actual cascade separately.
						} else if query == check.query || len(actual) == 0 {
							t.Fatal("affected predicate not scoped")
						}
						for _, id := range actual {
							if !slices.Contains(tc.ids, id) {
								t.Fatalf("unexpected asset scope %v", actual)
							}
						}
						// Each affected dependency contributes its old and new identity.
						if strings.Contains(tc.name, "move") && !slices.Equal(actual, tc.ids) {
							t.Fatalf("lost old/new asset keys: %v", actual)
						}
					}
					scoped, full := checkCatalogueInvariant(ctx, tx, check.catalogueInvariant, query, args...), checkCatalogueInvariant(ctx, tx, check.catalogueInvariant, check.query)
					if (scoped != nil) != (full != nil) {
						t.Fatalf("predicate disagreement %v / %v", scoped, full)
					}
					if !tc.full && !tc.wide {
						// A missing observation must conservatively revert to the same full predicate.
						saved := m.keys
						m.keys = nil
						fallback, params := m.validationSQL(check)
						m.keys = saved
						if fallback != check.query || len(params) != 0 {
							t.Fatal("missing keys did not fall back")
						}
					}
				}
				if found == 0 {
					t.Fatal("affected companion predicates not selected")
				}
				got, full := m.validate(ctx, tx), checkCatalogueInvariants(ctx, tx)
				if (got != nil) != tc.invalid || (full != nil) != tc.invalid {
					t.Fatalf("selected=%v full=%v invalid=%t", got, full, tc.invalid)
				}
				return nil
			}))
			if tc.invalid {
				if e := c.write(ctx, apply); !errors.Is(e, errCatalogue) {
					t.Fatalf("ordinary write did not reject invalid state: %v", e)
				}
			}
			catMust(t, c.fullIntegrity(ctx))
		})
	}
	// The preservation trigger remains authoritative even before validation.
	for _, query := range []string{`DELETE FROM companion_assets WHERE asset_id=?`, `DELETE FROM companion_files WHERE asset_id=?`} {
		if e := c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(query, file); return e }); e == nil {
			t.Fatal("retained file deletion admitted")
		}
	}
	catMust(t, c.fullIntegrity(ctx))
	// An episode-scoped asset cannot be assigned to an unrelated podcast.
	if e := c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_assets SET podcast_id=? WHERE asset_id=?`, other, note)
		return e
	}); e == nil {
		t.Fatal("cross-podcast episode asset admitted")
	}
	catMust(t, c.fullIntegrity(ctx))
	// Deliberate external corruption in this disposable catalogue only:
	// lifecycle admission must still run the complete original predicates.
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		_, e := q.ExecContext(ctx, `UPDATE companion_verifications SET baseline_sha256=?,observed_sha256=? WHERE asset_id=?`, different, different, fmt.Sprintf("%064x", 1))
		return e
	}))
	if e := c.fullIntegrity(ctx); !errors.Is(e, errCatalogue) {
		t.Fatalf("full integrity admitted unrelated corruption: %v", e)
	}
	catMust(t, r.Close())
	if reopened, e := acquireArchiveRoots(ctx, config, media, false); e == nil {
		reopened.Close()
		t.Fatal("startup admitted unrelated corruption")
	}
}
