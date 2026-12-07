package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompanionBlobExactBackupRepair(t *testing.T) {
	t.Run("persisted-token-order", func(t *testing.T) {
		proof := companionBlobRepairProof{
			transaction: "transaction", podcast: "podcast", asset: "asset",
			expected: "expected", observed: "observed", manifest: "manifest", authority: "authority",
			expires: 101, observedSize: 202, candidateSize: 303,
			generation: 404, sourceGeneration: 505,
		}
		// SHA-256 of the fixed JSON array in the pre-existing token format.
		const want = "1df845544ff4d19dee31d70e7dc361c59ecd3b4ac1fd464500c274557e05cac9"
		if proof.tokenDigest("token") != want {
			t.Fatal("companion preview token serialization changed")
		}
	})
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<description>Original publisher note</description>`)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	var asset, baseline string
	var original []byte
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,body,sha256 FROM companion_assets WHERE kind='notes'`).Scan(&asset, &original, &baseline)
	}))
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	change := func(body []byte) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_assets SET body=? WHERE asset_id=?`, body, asset)
			return e
		}))
	}
	damaged := []byte("Damaged note")
	change(damaged)
	_, _, e = verifyCompanion(ctx, r, testPodcastID, asset, verificationPassBytes)
	catMust(t, e)
	catMust(t, r.Close())
	req := localRequest{Archive: publicID(testPodcastID), Companion: asset, RepairMode: "damaged-exact"}
	command := func(action string) (companionRepairReport, error) {
		t.Helper()
		req.Action = action
		raw, e := json.Marshal(req)
		catMust(t, e)
		var out bytes.Buffer
		e = runLocalWithMount(cfg, false, bytes.NewReader(raw), &out, false)
		var v companionRepairReport
		if out.Len() > 0 {
			catMust(t, json.Unmarshal(out.Bytes(), &v))
		}
		return v, e
	}
	plan, e := command("companion-repair-plan")
	catMust(t, e)
	if plan.Status != "exact-backup-available" || plan.Expected != baseline || plan.Observed != catalogueDigest(damaged) || plan.CandidateSize == nil || *plan.CandidateSize != int64(len(original)) {
		t.Fatal(plan)
	}
	// Read-only plan did not allocate a preview or change the retained bytes.
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	catalogueCount(t, r.catalogue, "companion_blob_repair_previews", 0)
	catMust(t, r.Close())
	preview, e := command("companion-repair-preview")
	catMust(t, e)
	if preview.Status != "awaiting-confirmation" || preview.Token == "" {
		t.Fatal(preview)
	}
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	// Each local invocation reopens the catalogue, including the actual
	// confirmation. It requires the token and a separate explicit decision.
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("unconfirmed repair accepted")
	}
	req.Confirm = true
	req.Token = "00000000000000000000000000000000"
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("wrong token accepted")
	}
	req.Token = preview.Token
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	change([]byte("Changed after preview"))
	catMust(t, r.Close())
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("stale observed damage accepted")
	}
	cancel, e := command("companion-repair-cancel")
	catMust(t, e)
	if cancel.Status != "cancelled" {
		t.Fatal(cancel)
	}
	preview, e = command("companion-repair-preview")
	catMust(t, e)
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET generation=generation+1 WHERE podcast_id=?`, testPodcastID)
		return e
	}))
	catMust(t, r.Close())
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("stale generation accepted")
	}
	_, e = command("companion-repair-cancel")
	catMust(t, e)
	preview, e = command("companion-repair-preview")
	catMust(t, e)
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	catMust(t, expireCompanionBlobPreviews(ctx, r.catalogue, time.Now().Add(repairPreviewLifetime+time.Minute)))
	catalogueCount(t, r.catalogue, "companion_blob_repair_previews", 0)
	catMust(t, r.Close())
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("expired token accepted")
	}
	preview, e = command("companion-repair-preview")
	catMust(t, e)
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	result, e := command("companion-repair-confirm")
	catMust(t, e)
	if result.Status != "restored" {
		t.Fatal(result)
	}
	if _, e = command("companion-repair-confirm"); e == nil {
		t.Fatal("confirmation replay accepted")
	}
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	var got []byte
	var hash, status, old string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.body,a.sha256,v.status,h.observed_sha256 FROM companion_assets a JOIN companion_verifications v ON v.asset_id=a.asset_id JOIN companion_blob_repair_history h ON h.asset_id=a.asset_id WHERE a.asset_id=?`, asset).Scan(&got, &hash, &status, &old)
	}))
	if !bytes.Equal(got, original) || hash != baseline || status != "verified" || old != catalogueDigest([]byte("Changed after preview")) {
		t.Fatal("exact bytes or history not restored")
	}
	catalogueCount(t, r.catalogue, "companion_blob_repair_history", 1)
	catalogueCount(t, r.catalogue, "companion_blob_repair_previews", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catMust(t, r.Close())
	// Preserve repair history in a real native backup and restore, without
	// carrying an active approval into a copied archive.
	repairedBackup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, repairedBackup, false))
	base := t.TempDir()
	restCfg := cfg
	restCfg.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
	restCfg.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), restCfg.MediaPermissionProfile)
	catMust(t, restoreArchive(ctx, restCfg, repairedBackup, false))
	rest, e := acquireArchiveRoots(ctx, restCfg.ConfigDir, restCfg.MediaDir, false)
	catMust(t, e)
	defer rest.Close()
	catalogueCount(t, rest.catalogue, "companion_blob_repair_history", 1)
	catMust(t, rest.catalogue.fullIntegrity(ctx))
	// Changing even an unrelated byte of the backup database invalidates the
	// manifest evidence; an exact row alone cannot qualify this source.
	f, e := os.OpenFile(filepath.Join(backup, "config", catalogueName), os.O_WRONLY|os.O_APPEND, 0)
	catMust(t, e)
	_, e = f.Write([]byte("tamper"))
	catMust(t, e)
	catMust(t, f.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	change(damaged)
	if _, _, e = backupCompanionBlob(ctx, r, testPodcastID, asset, baseline, backup); e == nil {
		t.Fatal("altered backup accepted")
	}
}
