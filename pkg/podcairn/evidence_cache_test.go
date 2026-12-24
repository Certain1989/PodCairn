package podcairn

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"modernc.org/sqlite"
)

// What the cache gives must always be what collecting it again gives, and it
// must survive the writes that have nothing to do with it.
func TestEvidenceCacheFollowsCatalogue(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(fmt.Sprint("large=", large), func(t *testing.T) {
			ctx := t.Context()
			r, _, _ := syntheticArchive(t)
			c := r.catalogue
			seedCatalogue(t, c)
			write := func(query string, args ...any) {
				t.Helper()
				catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(query, args...); return e }))
			}
			if large { // more than is kept in memory
				write(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?) INSERT INTO private_locators SELECT ?,'https://example.invalid/synthetic/?token=synthetic'||printf('%08x',x),'locator' FROM seq`, maxDescriptiveSecrets+1, testPodcastID)
			}
			// check compares both ways and tells whether the kept result was used.
			check := func() bool {
				t.Helper()
				var kept bool
				work, done := withMetadataScope(ctx)
				defer done()
				catMust(t, c.read(work, func(q *sql.Conn) error {
					cached, e := catalogueMeta(work, q, testPodcastID)
					catMust(t, e)
					fresh := cached
					before := c.evidence.entries[testPodcastID]
					catMust(t, c.classify(work, q, testPodcastID, &cached))
					catMust(t, classifyCatalogue(work, q, testPodcastID, &fresh))
					if (fresh.metadataIndex != nil) != large {
						t.Fatal("fixture has the wrong size")
					}
					if archiveProofContext(&cached) != archiveProofContext(&fresh) || archiveProofContext(&cached) != hashProofContext(&cached) {
						t.Fatal("the kept result is not up to date")
					}
					kept = before != nil && before == cached.evidence
					return nil
				}))
				return kept
			}
			check()
			steps := []struct {
				keeps bool
				query string
			}{
				{true, `UPDATE podcasts SET feed_failures=0`},
				{true, `UPDATE episodes SET title='Another title',error_code='synthetic'`},
				{true, `UPDATE episodes SET error_code=NULL`},
				{true, `INSERT INTO private_locators(podcast_id,value,role) SELECT podcast_id,value,role FROM private_locators WHERE 1 ON CONFLICT DO NOTHING`},
				{false, `INSERT INTO private_locators(podcast_id,value,role) VALUES('` + testPodcastID + `','https://example.invalid/new?token=Another4Secret8Value','link')`},
				{false, `UPDATE private_locators SET role='locator' WHERE value LIKE '%Another4%'`},
				{false, `DELETE FROM private_locators WHERE value LIKE '%Another4%'`},
				{false, `INSERT INTO private_locators(podcast_id,value,role) VALUES('` + testPodcastID + `','1234567','link')`},
				{false, `INSERT INTO identity_overflow(podcast_id,identity_sha256,title_sha256,published_sha256,partial_locator_sha256,advisory_length,partial_source_generation,ambiguous) VALUES('` + testPodcastID + `','` + compactIdentity("1234567", "", false) + `','','','',0,0,0)`},
				{false, `UPDATE podcasts SET source_url='https://example.invalid/other?key=Yet9Another3Value'`},
			}
			if large {
				steps = append(steps[:1:1], steps[4:6]...)
			}
			for _, v := range steps {
				if kept := func() bool { write(v.query); return check() }(); kept != v.keeps {
					t.Errorf("kept %v after %s", kept, v.query)
				}
				if !check() {
					t.Error("not kept at all")
				}
			}
			// The strict setting is no part of the kept result.
			write(`UPDATE podcasts SET strict_metadata=1`)
			check()
			// A write that is rolled back or not observed must not leave more
			// behind than there is.
			_ = c.write(ctx, func(tx *sql.Tx) error {
				_, _ = tx.Exec(`DELETE FROM private_locators WHERE value='1234567'`)
				return errSettings
			})
			check()
			catMust(t, c.writeValidated(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`DELETE FROM private_locators WHERE value='1234567'`)
				return e
			}, checkCatalogueInvariants))
			if check() {
				t.Error("kept after an unobserved write")
			}
		})
	}
}

// Every table and column the evidence is read from must drop the kept result.
func TestEvidenceTablesComplete(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO identity_overflow(podcast_id,identity_sha256,title_sha256,published_sha256,partial_locator_sha256,advisory_length,partial_source_generation,ambiguous) VALUES('` + testPodcastID + `','` + compactIdentity("x", "", false) + `','','','',0,0,0)`)
		return e
	}))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		meta, e := catalogueMeta(ctx, q, testPodcastID)
		catMust(t, e)
		reads := map[string]bool{}
		observe := func(on bool) {
			catMust(t, q.Raw(func(raw any) error {
				return raw.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, column, _, _ string) sqlite.AuthorizerReturnCode {
					if on && action == sqlite.AuthRead {
						reads[table] = true
						if column != "" && !slices.Contains(evidenceTables[table], column) {
							t.Errorf("%s.%s is not observed", table, column)
						}
					}
					return sqlite.AuthorizerOK
				})
			}))
		}
		observe(true)
		catMust(t, classifyNativeEvidence(ctx, q, testPodcastID, &meta))
		observe(false)
		if len(reads) != len(evidenceTables) {
			t.Error("other tables than expected", reads)
		}
		for table := range evidenceTables {
			if _, podcast := invariantKeyPositions(table); podcast < 0 {
				t.Error("no podcast position", table)
			}
		}
		return nil
	}))
}
