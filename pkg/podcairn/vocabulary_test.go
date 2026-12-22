package podcairn

import (
	"database/sql"
	"strings"
	"testing"
)

// The schema admits any bounded token in these columns; the application's word
// lists decide in the same transaction, both for scoped and for wide writes.
func TestCatalogueVocabularyIsEnforcedPerTransaction(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	const asset = `INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,?,?,?,'',0,0,?,?,?,?)`
	id := strings.Repeat("a", 64)
	hash := catalogueDigest([]byte("note"))
	pending := func(kind string) []any {
		return []any{id, testPodcastID, testEpisodeID, kind, "https://example.invalid/a", "", "pending", "none", nil, nil}
	}
	inline := func(kind, mime string) []any {
		return []any{id, testPodcastID, testEpisodeID, kind, "inline:" + hash, mime, "retained", "inline", []byte("note"), hash}
	}
	for _, probe := range []struct {
		name, statement string
		args            []any
		allowed         bool
	}{
		{"known audio format", `UPDATE podcasts SET audio_format='flac'`, nil, true},
		{"unknown audio format", `UPDATE podcasts SET audio_format='xyz'`, nil, false},
		{"known retry", `INSERT INTO upstream_retry VALUES(?,'feed',1,1)`, []any{testPodcastID}, true},
		{"unknown retry", `INSERT INTO upstream_retry VALUES(?,'other',1,1)`, []any{testPodcastID}, false},
		{"known restriction", `INSERT INTO media_context_restrictions VALUES(?,'locator-capacity')`, []any{testPodcastID}, true},
		{"unknown restriction", `INSERT INTO media_context_restrictions VALUES(?,'other')`, []any{testPodcastID}, false},
		{"known companion kind", asset, pending("transcript"), true},
		{"unknown companion kind", asset, pending("video"), false},
		{"inline note", asset, inline("notes", "text/plain"), true},
		{"inline note of another type", asset, inline("notes", "text/vtt"), false},
		{"inline transcript", asset, inline("transcript", "text/plain"), false},
		{"feed image role of an episode", `INSERT INTO artwork_roles(podcast_id,episode_key,role,source_generation,role_key,first_generation,last_generation) VALUES(?,?,'rss',0,'',0,0)`, []any{testPodcastID, testEpisodeID}, false},
		{"podcast incident without podcast", `INSERT INTO notification_incidents(scope,rule,occurrence,first_at,state,severity,affected_count,delivery_revision,delivered_severity,pending,attempts) VALUES('','feed',?,0,'active',1,1,'',0,'',0)`, []any{strings.Repeat("a", 32)}, false},
		{"archive incident", `INSERT INTO notification_incidents(scope,rule,occurrence,first_at,state,severity,affected_count,delivery_revision,delivered_severity,pending,attempts) VALUES('','storage',?,0,'active',1,1,'',0,'',0)`, []any{strings.Repeat("a", 32)}, true},
		{"backup result", `INSERT INTO catalogue_backup_policy(singleton,enabled,weekdays,minute_of_day,timezone,retain_count,last_attempt,result) VALUES(1,0,1,0,'UTC',1,1,'other')`, nil, false},
	} {
		// Roll the accepted probes back through a sentinel so that each one
		// starts from the same archive.
		var wideErr error
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			tx, e := q.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			if _, e = tx.Exec(probe.statement, probe.args...); e != nil {
				t.Errorf("%s: the schema itself refused it: %v", probe.name, e)
				return nil
			}
			wideErr = checkCatalogueInvariants(ctx, tx)
			return nil
		}))
		if (wideErr == nil) != probe.allowed {
			t.Errorf("%s: complete check returned %v", probe.name, wideErr)
		}
		if !probe.allowed {
			if e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(probe.statement, probe.args...)
				return e
			}); e == nil {
				t.Errorf("%s: an ordinary write stored it", probe.name)
			}
		}
	}
}

func TestVocabularyWordsAreBoundedTokens(t *testing.T) {
	for _, v := range catalogueVocabulary() {
		seen := map[string]bool{}
		for _, w := range v.words {
			if len(w) == 0 || len(w) > 64 || strings.Trim(w, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" || seen[w] {
				t.Errorf("%s.%s: %q is not a unique bounded token", v.table, v.column, w)
			}
			seen[w] = true
		}
	}
}
