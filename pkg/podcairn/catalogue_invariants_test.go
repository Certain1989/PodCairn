package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"modernc.org/sqlite"
)

func TestCatalogueInvariantDependencyPlan(t *testing.T) {
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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

func TestCatalogueInvariantKeyScope(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	labelFixtureArchives(t, c, 3, maxInvariantRows+3)
	other := fmt.Sprintf("%032x", 3)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 9; i++ {
			owner := other
			if i == 9 {
				owner = testPodcastID
			}
			if _, e := tx.Exec(`INSERT INTO rss_grants(grant_id,podcast_id,salt,verifier,created_at,login_name) VALUES(?1,?2,?3,?4,1,'user'||substr(?1,-2))`, fmt.Sprintf("%032x", i), owner, catalogueDigest([]byte("synthetic salt")), catalogueDigest([]byte("synthetic verifier"))); e != nil {
				return e
			}
		}
		return nil
	}))
	observe := func(query string, args []any, inspect func(*catalogueMutation, *sql.Tx)) {
		t.Helper()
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
			if _, e = tx.Exec(query, args...); e != nil {
				return e
			}
			inspect(m, tx)
			return nil
		}))
	}
	observe(`UPDATE episodes SET phase='acquiring' WHERE episode_id=?`, []any{testEpisodeID}, func(m *catalogueMutation, tx *sql.Tx) {
		if m.full || m.wide {
			t.Fatal("single episode took full fallback")
		}
		found := false
		for _, check := range m.plan {
			if check.domain != episodeDomain || !check.reads.overlaps(m.changed) {
				continue
			}
			q, args := m.validationSQL(check)
			if len(args) != 1 || args[0] != testEpisodeID || q == check.query {
				t.Fatalf("unbounded episode check: %s %v", q, args)
			}
			found = true
			rows, e := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
			catMust(t, e)
			for rows.Next() {
				var a, b, d int
				var detail string
				catMust(t, rows.Scan(&a, &b, &d, &detail))
				if strings.Contains(detail, "SCAN e") || strings.Contains(detail, "SCAN n") {
					t.Errorf("unbounded history plan: %s", detail)
				}
			}
			catMust(t, rows.Err())
			catMust(t, rows.Close())
		}
		if !found || !errors.Is(m.validate(ctx, tx), errCatalogue) || !errors.Is(checkCatalogueInvariants(ctx, tx), errCatalogue) {
			t.Fatal("scoped phase check did not match full check")
		}
	})
	observe(`UPDATE rss_grants SET podcast_id=? WHERE grant_id=?`, []any{other, fmt.Sprintf("%032x", 9)}, func(m *catalogueMutation, tx *sql.Tx) {
		if m.full || m.wide {
			t.Fatal("ownership move took full fallback")
		}
		for _, check := range m.plan {
			if check.domain != podcastDomain || !check.reads.overlaps(m.changed) {
				continue
			}
			_, args := m.validationSQL(check)
			if len(args) != 2 || args[0] != testPodcastID || args[1] != other {
				t.Fatalf("missing old/new owner: %v", args)
			}
		}
		if !errors.Is(m.validate(ctx, tx), errCatalogue) || !errors.Is(checkCatalogueInvariants(ctx, tx), errCatalogue) {
			t.Fatal("moved grant count not checked")
		}
	})
	observe(`UPDATE podcasts SET held_reason='deletion-in-progress'`, nil, func(m *catalogueMutation, tx *sql.Tx) {
		if !m.wide || m.full || m.keys != nil {
			t.Fatal("wide transaction did not bound observations")
		}
		if !errors.Is(m.validate(ctx, tx), errCatalogue) || !errors.Is(checkCatalogueInvariants(ctx, tx), errCatalogue) {
			t.Fatal("wide invalid mutation admitted")
		}
	})
	// Many rows of one podcast are checked through that podcast alone, with
	// the same verdict as the complete check.
	const many = `WITH RECURSIVE s(i) AS (SELECT 10 UNION ALL SELECT i+1 FROM s WHERE i<200) `
	for _, tc := range []struct {
		query string
		valid bool
	}{
		{many + `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase) SELECT printf('%032x',i+4096),?,1767225600000,'guid','wide-'||i,'Example','pending' FROM s`, true},
		{many + `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase,ordinal) SELECT printf('%032x',i+4096),?,1767225600000,'guid','wide-'||i,'Example','pending',i FROM s`, false},
		{many + `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,phase) SELECT printf('%032x',i+4096),?,1767225600000,'guid','wide-'||i,'Example',iif(i=150,'acquiring','pending') FROM s`, false},
		{many + `INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256,effective) SELECT printf('%064x',i),?,iif(i=150,'artwork','notes'),'inline:'||i,'text/plain','',0,0,'retained','inline',x'61',printf('%064x',i),'inline:'||i FROM s`, false},
	} {
		observe(tc.query, []any{testPodcastID}, func(m *catalogueMutation, tx *sql.Tx) {
			if !m.wide || m.full || m.keys == nil {
				t.Fatal("changes in one podcast took the complete fallback")
			}
			for _, check := range m.plan {
				if check.domain == globalDomain || !check.reads.overlaps(m.changed) {
					continue
				}
				if q, args := m.validationSQL(check); len(args) != 1 || args[0] != testPodcastID || q == check.query {
					t.Fatalf("unbounded check: %s %v", q, args)
				}
			}
			scoped, complete := m.validate(ctx, tx), checkCatalogueInvariants(ctx, tx)
			if (scoped == nil) != tc.valid || (complete == nil) != tc.valid {
				t.Fatalf("scoped=%v complete=%v: %.300s", scoped, complete, tc.query[len(many):])
			}
		})
	}
	// The wide fallback does not permanently disable ordinary optimization.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE podcasts SET title='Wide synthetic update'`); return e }))
	if c.scopeDisabled {
		t.Fatal("wide legitimate write disabled canonical plan")
	}
	catMust(t, c.fullIntegrity(ctx))
}

func TestCatalogueInvariantCascadeKeys(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO feed_capacity_limits VALUES(?)`, testPodcastID); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO capacity_revalidations VALUES(?,?,0,0,'https://example.invalid/synthetic')`, testEpisodeID, testPodcastID)
		return e
	}))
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
		if _, e = tx.Exec(`DELETE FROM episodes WHERE episode_id=?`, testEpisodeID); e != nil {
			return e
		}
		k := m.keys["capacity_revalidations"]
		if k == nil || !k.episodes[testEpisodeID] || !k.podcasts[testPodcastID] || !m.changed["capacity_revalidations"][""] {
			t.Fatal("cascade lost deleted row keys")
		}
		if e = m.validate(ctx, tx); e != nil {
			return e
		}
		return checkCatalogueInvariants(ctx, tx)
	}))
	catalogueCount(t, c, "episodes", 1)
	catalogueCount(t, c, "capacity_revalidations", 1)
}
