package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestHistoricalEpisodePublisherConflictAndLocalDamage(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	job, err := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, err)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), job))
	target, err := loadVerificationTarget(ctx, r.catalogue, job.podcast, job.id)
	catMust(t, err)
	path := filepath.Join(media, target.folder, target.name)
	item := sampleItem("sample-0", "Episode 0", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/media/0")
	item.Enclosure.Length = fmt.Sprint(len(raw))
	corrected := item
	corrected.PubDate = "Tue, 06 Jan 2026 00:00:00 GMT"
	merge := func(items ...RSSItem) {
		t.Helper()
		meta, err := loadCatalogueMeta(ctx, r.catalogue, job.podcast)
		catMust(t, err)
		catMust(t, mergeCatalogueFeed(ctx, r.catalogue, job.podcast, feedScope{requested: meta.FeedURL, effective: meta.FeedURL, source: int64(meta.SourceGeneration), generation: int64(meta.Generation)}, feedWith(items...)))
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(job.podcast) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	basic := g.action(t, manage, "create", "", 200)
	grant := issueURLGrant(t, g, job.podcast, "")
	resource := "/media/" + job.id
	check := func(eligible bool) {
		t.Helper()
		want, count := http.StatusNotFound, 0
		if eligible {
			want, count = http.StatusOK, 1
		}
		for _, auth := range []struct {
			path string
			cred rssTestCredential
		}{{"/archive/" + job.podcast + "/feed.xml", basic}, {rssURLPath(grant, job.podcast, "/feed.xml"), rssTestCredential{}}} {
			code, _, body := rssProofExchange(t, g, "GET", auth.path, auth.cred, nil)
			var doc rssDocument
			if code != http.StatusOK || xml.Unmarshal(body, &doc) != nil || len(doc.Channel.Items) != count {
				t.Fatalf("historical feed status=%d count=%d want=%d", code, len(doc.Channel.Items), count)
			}
			if eligible && doc.Channel.Items[0].GUID.Value != "urn:podcairn:"+job.id {
				t.Fatal("local archive identity changed")
			}
		}
		for _, auth := range []struct {
			path string
			cred rssTestCredential
		}{{"/archive/" + job.podcast + resource, basic}, {rssURLPath(grant, job.podcast, resource), rssTestCredential{}}} {
			code, h, body := rssProofExchange(t, g, "GET", auth.path, auth.cred, nil)
			if code != want || eligible && !bytes.Equal(body, raw) {
				t.Fatalf("historical resource status=%d want=%d", code, want)
			}
			if eligible {
				code, _, _ = rssProofExchange(t, g, "GET", auth.path, auth.cred, http.Header{"If-None-Match": {h.Get("ETag")}})
				if code != http.StatusNotModified {
					t.Fatal("historical resource lost conditional access", code)
				}
			}
		}
	}
	verify := func(want string, consumed int64) {
		t.Helper()
		status, n, err := verifyCatalogueEpisode(ctx, r, job.podcast, job.id, verificationPassBytes)
		catMust(t, err)
		if status != want || n != consumed {
			t.Fatalf("local verification %q/%d, expected %q/%d", status, n, want, consumed)
		}
	}
	check(true)
	merge(corrected)
	check(true)
	verify("verified", int64(len(raw)))
	if _, _, err = loadUpstreamRepairJob(ctx, r.catalogue, job.podcast, job.id); !errors.Is(err, errRepairHeld) {
		t.Fatal("disputed publisher authorized repair", err)
	}
	merge()
	check(true)
	// Reappearance of the conflicting item must not conceal real local damage.
	merge(corrected)
	damaged := bytes.Clone(raw)
	damaged[len(damaged)/2] ^= 1
	catMust(t, os.WriteFile(path, damaged, os.FileMode(r.permissions.fileMode(false))))
	code, _, body := rssProofExchange(t, g, "GET", "/archive/"+job.podcast+"/feed.xml", basic, nil)
	var omitted rssDocument
	if code != http.StatusOK || xml.Unmarshal(body, &omitted) != nil || len(omitted.Channel.Items) != 0 {
		t.Fatal("damaged history advertised")
	}
	for _, auth := range []struct {
		path string
		cred rssTestCredential
	}{{"/archive/" + job.podcast + resource, basic}, {rssURLPath(grant, job.podcast, resource), rssTestCredential{}}} {
		code, _, body := rssProofExchange(t, g, "GET", auth.path, auth.cred, nil)
		if code != http.StatusNotFound && code != http.StatusServiceUnavailable || bytes.Equal(body, damaged) {
			t.Fatal("unverified damage exposed", code)
		}
	}
	verify("mismatch", int64(len(raw)))
	check(false)
	merge(item)
	check(false)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var status, hash string
		var code sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT verification_status,final_sha256,error_code FROM episodes WHERE episode_id=?`, job.id).Scan(&status, &hash, &code); err != nil {
			return err
		}
		if status != "mismatch" || hash != catalogueDigest(raw) || code.Valid {
			t.Fatal("publisher correction overwrote local evidence or retained disagreement")
		}
		return nil
	}))
	merge(corrected)
	catMust(t, os.Remove(path))
	verify("missing", 0)
	check(false)
	// Synthetic restoration of exact bytes is not by itself verification.
	catMust(t, os.WriteFile(path, raw, os.FileMode(r.permissions.fileMode(false))))
	check(false)
	verify("verified", int64(len(raw)))
	check(true)
	// Non-publisher operational holds must remain fail-closed even in the
	// presence of publisher disagreement.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET error_code='physical-name-alias' WHERE episode_id=?`, job.id))
	}))
	check(false)
	// A conflict referring to another publisher identity is not evidence
	// that this episode merely has a disagreement about its own metadata.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET error_code='identity-conflict' WHERE episode_id=?`, job.id)); err != nil {
			return err
		}
		other := corrected
		other.GUID = "different-publication"
		return insertFeedObservation(ctx, tx, job.podcast, job.id, int64(job.source), "conflict", "identity-conflict", other)
	}))
	check(false)
	verify("ambiguous", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
