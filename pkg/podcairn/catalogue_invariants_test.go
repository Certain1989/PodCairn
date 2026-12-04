package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"modernc.org/sqlite"
)

func TestCatalogueInvariantDependencyPlan(t *testing.T) {
	ctx := context.Background()
	plan, e := compileCatalogueInvariants(ctx)
	catMust(t, e)
	if len(plan) != len(catalogueInvariantQueries()) || len(plan) == 0 {
		t.Fatal("incomplete invariant dependency plan")
	}
	for _, v := range plan {
		if len(v.reads) == 0 {
			t.Fatal("unobserved invariant")
		}
	}
	// Verify the actual compiled dependency inventory, not a manually
	// declared list of permitted application statements.
	for _, tc := range []struct {
		table, column string
		want          bool
	}{
		{"podcasts", "title", false},
		{"episodes", "checked_at", false},
		{"episodes", "verification_status", false},
		{"episodes", "phase", true},
		{"podcasts", "next_ordinal", true},
		{"folder_claims", "podcast_id", true},
		{"accepted_items", "", true},
		{"rss_grants", "", true},
	} {
		m := invariantColumns{}
		m.add(tc.table, tc.column)
		got := false
		for _, check := range plan {
			got = got || check.reads.overlaps(m)
		}
		if got != tc.want {
			t.Errorf("unexpected dependency for %s.%s: %t", tc.table, tc.column, got)
		}
	}
}

func TestCatalogueInvariantObservedWrites(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	labelFixtureArchives(t, c, 3, 3)
	other := fmt.Sprintf("%032x", 3)
	// Each mutation executes against the actual checked driver, under the
	// same observer as ordinary writes. Compare the selected and complete
	// invariant check on the identical uncommitted state, then roll back.
	for _, tc := range []struct {
		name, query string
		args        []any
		invalid     bool
		full        bool
	}{
		{"unrelated title", `UPDATE podcasts SET title='Synthetic title' WHERE podcast_id=?`, []any{testPodcastID}, false, false},
		{"unrelated observation", `UPDATE episodes SET verification_status='missing',checked_at=1 WHERE episode_id=?`, []any{testEpisodeID}, false, false},
		{"missing intent", `UPDATE episodes SET phase='acquiring' WHERE episode_id=?`, []any{testEpisodeID}, true, false},
		{"missing folder claim", `DELETE FROM folder_claims WHERE podcast_id=?`, []any{other}, true, false},
		{"replacement removes owner", `INSERT OR REPLACE INTO folder_claims(claim_key,exact_name,podcast_id,reason) SELECT folder_claim_key,folder_name,NULL,'unknown' FROM podcasts WHERE podcast_id=?`, []any{other}, true, false},
		{"mismatched locator generation", `UPDATE episodes SET current_locator='https://example.invalid/other',locator_source_generation=999 WHERE episode_id=?`, []any{testEpisodeID}, true, false},
		{"archive deletion state", `UPDATE podcasts SET held_reason='deletion-in-progress' WHERE podcast_id=?`, []any{other}, true, false},
		{"unclassified pragma", `PRAGMA defer_foreign_keys=ON; UPDATE episodes SET phase='acquiring'`, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				if _, e = tx.Exec(tc.query, tc.args...); e != nil {
					return e
				}
				if m.full != tc.full {
					t.Fatalf("fallback=%t, want %t", m.full, tc.full)
				}
				got, full := m.validate(ctx, tx), checkCatalogueInvariants(ctx, tx)
				if (got != nil) != tc.invalid || (full != nil) != tc.invalid {
					t.Fatalf("selected=%v full=%v invalid=%t", got, full, tc.invalid)
				}
				return nil
			}))
		})
	}
	// Actual c.write must roll back a rejected state, not just detect it.
	if e := c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE episodes SET phase='acquiring' WHERE episode_id=?`, testEpisodeID)
		return e
	}); !errors.Is(e, errCatalogue) {
		t.Fatal("invalid ordinary write admitted", e)
	}
	catMust(t, c.fullIntegrity(ctx))
}

func TestCatalogueInvariantUnclassifiedFallback(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	if c.scopeDisabled {
		t.Fatal("canonical schema unexpectedly unclassified")
	}
	// A synthetic DDL operation is deliberately outside the canonical plan.
	// The committed change must not leave the old optimization enabled.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`CREATE TRIGGER synthetic_invariant_side_effect AFTER UPDATE OF title ON podcasts BEGIN UPDATE episodes SET phase='acquiring' WHERE podcast_id=NEW.podcast_id; END;`)
		return e
	}))
	if !c.scopeDisabled {
		t.Fatal("unclassified commit reused canonical plan")
	}
	if e := c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET title='Trigger test' WHERE podcast_id=?`, testPodcastID)
		return e
	}); !errors.Is(e, errCatalogue) {
		t.Fatal("trigger-induced invalid state admitted", e)
	}
	m := newCatalogueMutation(ctx)
	if m == nil {
		t.Fatal("missing plan")
	}
	m.statement(sqlite.AuthUpdate, "episodes", "phase", "temp")
	if !m.full {
		t.Fatal("unknown database did not select full validation")
	}
}
