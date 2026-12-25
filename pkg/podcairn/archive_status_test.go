package podcairn

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestArchiveStatusCompanionObservationCounts(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	c := r.catalogue
	seedCatalogue(t, c)
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	cutoff := catalogueDeadline(now.Add(-verificationFreshness))
	until := now.UnixMilli()
	body := []byte("Synthetic original")
	digest := catalogueDigest(body)
	otherDigest := catalogueDigest([]byte("Different"))
	other := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var fileID string
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url) VALUES(?,'Second','second','https://example.invalid/second')`, other); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO folder_claims VALUES('second','Second',?,'owned')`, other); e != nil {
			return e
		}
		for i, v := range []struct {
			status string
			at     int64
		}{
			{"", 0}, {"verified", cutoff}, {"verified", until}, {"verified", cutoff - 1}, {"verified", until + 1}, {"mismatch", until}, {"missing", until}, {"unreadable", until},
		} {
			for _, file := range []bool{false, true} {
				if !file && (v.status == "missing" || v.status == "unreadable") {
					continue
				}
				id := fmt.Sprintf("%064x", i*2+1)
				if file {
					id = fmt.Sprintf("%064x", i*2+2)
					fileID = id
					if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,?,'artwork','https://example.invalid/art','image/png','',0,0,'retained','file',?)`, id, testPodcastID, testEpisodeID, digest); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, id, len(body)); e != nil {
						return e
					}
				} else if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,episode_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,?,'notes','inline:notes:description:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id, testPodcastID, testEpisodeID, body, digest); e != nil {
					return e
				}
				if v.status == "" {
					continue
				}
				var observed any = digest
				if v.status == "mismatch" {
					observed = otherDigest
				} else if v.status == "missing" || v.status == "unreadable" {
					observed = nil
				}
				if file {
					if _, e := tx.Exec(`INSERT INTO companion_file_observations VALUES(?,?,?,?)`, id, observed, v.status, v.at); e != nil {
						return e
					}
				} else if _, e := tx.Exec(`INSERT INTO companion_verifications VALUES(?,?,?,?,?)`, id, digest, observed, v.status, v.at); e != nil {
					return e
				}
			}
		}
		id := fmt.Sprintf("%064x", 100)
		if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,'notes','inline:notes:description:synthetic','text/plain','',0,0,'retained','inline',?,?)`, id, other, body, digest); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',?)`, id, digest, digest, cutoff-2)
		return e
	}))
	// Two observation kinds cannot coexist in an admitted catalogue.
	if e := c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO companion_verifications VALUES(?,?,?,'verified',?)`, fileID, digest, digest, until)
		return e
	}); !errors.Is(e, errCatalogue) {
		t.Fatalf("inline observation for file asset: %v", e)
	}
	catMust(t, c.fullIntegrity(ctx))
	catMust(t, c.read(ctx, func(q *sql.Conn) error {
		for _, v := range []struct {
			id   string
			want [4]int
		}{{testPodcastID, [4]int{4, 2, 4, 4}}, {other, [4]int{0, 0, 1, 0}}, {"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", [4]int{0, 0, 0, 0}}} {
			a, e := readArchiveStatus(ctx, q, v.id, now, false, verificationFreshness)
			if e != nil {
				return e
			}
			wantOldest := time.Time{}
			if v.id == testPodcastID {
				wantOldest = time.UnixMilli(cutoff - 1).UTC()
			} else if v.id == other {
				wantOldest = time.UnixMilli(cutoff - 2).UTC()
			}
			if !a.OldestKnownObservation.Equal(wantOldest) {
				t.Fatalf("scoped oldest: %v, want %v", a.OldestKnownObservation, wantOldest)
			}
			got := [4]int{a.CompanionDamaged, a.CompanionUnchecked, a.CompanionStale, a.CompanionVerified}
			var old [4]int
			if e = q.QueryRowContext(ctx, `SELECT coalesce(sum(v.status!='verified'),0),coalesce(sum(v.asset_id IS NULL),0),coalesce(sum(v.status='verified' AND (v.checked_at<? OR v.checked_at>?)),0),coalesce(sum(v.status='verified' AND v.checked_at>=? AND v.checked_at<=?),0) FROM companion_assets a LEFT JOIN companion_all_verifications v ON v.asset_id=a.asset_id WHERE a.podcast_id=? AND a.state='retained'`, cutoff, until, cutoff, until, v.id).Scan(&old[0], &old[1], &old[2], &old[3]); e != nil {
				return e
			}
			if got != old || got != v.want {
				t.Fatalf("counts %v; union %v; expected %v", got, old, v.want)
			}
		}
		return nil
	}))
	if got := readOperationalRecorded(ctx, r, now); got == nil || got.OldestKnownObservation == nil || got.OldestKnownObservation.UnixMilli() != cutoff-2 {
		t.Fatalf("global oldest: %+v", got)
	}
	// Future observations cannot provide a known age, even when verified.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE companion_verifications SET checked_at=?`, until+1); e != nil {
			return e
		}
		_, e := tx.Exec(`UPDATE companion_file_observations SET checked_at=?`, until+1)
		return e
	}))
	if got := readOperationalRecorded(ctx, r, now); got == nil || got.OldestKnownObservation != nil {
		t.Fatalf("future-only observation: %+v", got)
	}
}

func TestArchiveStatusOwnedCoverFreshness(t *testing.T) {
	ctx := t.Context()
	r, _ := rssScaleArchive(t, 1, 0)
	c := r.catalogue
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	cutoff, until := catalogueDeadline(now.Add(-verificationFreshness)), now.UnixMilli()
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE episodes SET checked_at=? WHERE podcast_id=?`, until, testPodcastID)
		return err
	}))
	check := func(status, health string, problems int) {
		t.Helper()
		catMust(t, c.read(ctx, func(q *sql.Conn) error {
			a, err := readArchiveStatus(ctx, q, testPodcastID, now, false, verificationFreshness)
			if err != nil {
				return err
			}
			if a.CoverStatus != status || a.Health != health || (problemArchive{Integrity: a}).count("cover") != problems {
				t.Fatalf("cover=%q health=%q, want %q/%q", a.CoverStatus, a.Health, status, health)
			}
			return nil
		}))
	}
	check("", "Healthy", 0)
	catMust(t, c.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'sidecar')`, testPodcastID, coverFilename, foldName(coverFilename), claimStem(coverFilename)); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO artwork_evidence(podcast_id,claim_key,sha256,size) VALUES(?,?,?,?)`, testPodcastID, foldName(coverFilename), catalogueDigest([]byte("synthetic cover")), 15)
		return err
	}))
	check("unchecked", "Unchecked", 1)
	for _, tc := range []struct {
		status, stored, health string
		checked                int64
		problems               int
	}{
		{"verified", "verified", "Healthy", cutoff, 0},
		{"stale", "verified", "Stale", cutoff - 1, 1},
		{"future", "verified", "Stale", until + 1, 1},
		{"mismatch", "mismatch", "Degraded", cutoff - 1, 1},
		{"verified", "verified", "Healthy", until, 0},
	} {
		catMust(t, c.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE artwork_evidence SET verification_status=?,checked_at=? WHERE podcast_id=?`, tc.stored, tc.checked, testPodcastID)
			return err
		}))
		check(tc.status, tc.health, tc.problems)
	}
}
