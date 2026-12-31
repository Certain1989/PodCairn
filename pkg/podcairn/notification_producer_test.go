package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestNotificationOwnedCoverFailureAndRecovery(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	var count atomic.Int32
	count.Store(1)
	var reject atomic.Bool
	client := nativeTestClient(t, ctx, &count, &reject)
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	path := filepath.Join(media, folder, coverFilename)
	done, e := acquireCatalogueCover(ctx, r, client, id, newPassBudget())
	catMust(t, e)
	if !done {
		t.Fatal("cover not acquired")
	}
	original, e := os.ReadFile(path)
	catMust(t, e)
	check := func(rule string, want notificationObservation) {
		t.Helper()
		if got := notificationEvidenceForTest(t, r.catalogue, id, rule, time.Now()); got != want {
			t.Fatalf("%s: got %+v want %+v", rule, got, want)
		}
	}
	check("integrity", notificationHealthy)
	catMust(t, os.Remove(path))
	done, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget())
	if !done || !errors.Is(e, errAcquisitionHeld) {
		t.Fatal("missing owned cover not held", done, e)
	}
	check("integrity", notificationImpaired(2, 1))
	check("cover", notificationUnknown)
	problems, e := readProblemOverview(ctx, &App{Roots: r, Heartbeat: NewPollHeartbeat()}, "cover", "")
	catMust(t, e)
	if len(problems.rows()) != 1 || problems.rows()[0].Integrity.CoverStatus != "missing" || problems.rows()[0].Integrity.Health != "Degraded" {
		t.Fatal("owned cover fault not visible in Problems", problems.rows())
	}
	// Projection uses the same durable occurrence; no duplicate alerts.
	catMust(t, saveNotificationSettings(ctx, r.catalogue, notificationSettingsChange{Provider: "webhook", Endpoint: "https://notify.example.invalid/events", CredentialAction: "clear", Enabled: true, Recovery: true}))
	project := func() notificationIncident {
		t.Helper()
		var v notificationIncident
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			s, e := readNotificationSettings(ctx, tx)
			if e != nil {
				return e
			}
			if e = observePodcastNotifications(ctx, tx, s, id, time.Now()); e != nil {
				return e
			}
			v, e = scanNotificationIncident(tx.QueryRowContext(ctx, `SELECT `+notificationIncidentColumns+` FROM notification_incidents WHERE scope=? AND rule='integrity'`, id))
			return e
		}))
		return v
	}
	opened := project()
	if opened.pending != "opening" || project().occurrence != opened.occurrence {
		t.Fatal("cover incident not deduplicated")
	}
	catMust(t, finishNotification(ctx, r.catalogue, opened, notificationResult{Status: "accepted"}, time.Now()))
	_, e = setCataloguePause(ctx, r, id, true, nil)
	catMust(t, e)
	check("cover", notificationSuppressed)
	check("integrity", notificationImpaired(2, 1))
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check("integrity", notificationImpaired(2, 1))
	// A same-size mismatch, unreadable mode, and ambiguous path are not recovery.
	bad := append([]byte(nil), original...)
	bad[len(bad)-1] ^= 1
	catMust(t, os.WriteFile(path, bad, 0640))
	verify := func(want string) {
		t.Helper()
		report, e := verifyPodcast(ctx, r, id, "")
		catMust(t, e)
		if report.CoverStatus != want {
			t.Fatalf("actual cover verification got %q want %q", report.CoverStatus, want)
		}
	}
	verify("mismatch")
	check("integrity", notificationImpaired(2, 1))
	catMust(t, os.Chmod(path, 0600))
	verify("unreadable")
	check("integrity", notificationImpaired(2, 1))
	catMust(t, os.Remove(path))
	catMust(t, os.Symlink("foreign", path))
	verify("ambiguous")
	check("integrity", notificationImpaired(2, 1))
	catMust(t, os.Remove(path))
	catMust(t, os.WriteFile(path, original, 0640))
	check("integrity", notificationImpaired(2, 1))
	// Explicit reinspection can recover a paused archive without any upstream work.
	verify("verified")
	check("integrity", notificationHealthy)
	recovered := project()
	if recovered.occurrence != opened.occurrence || recovered.pending != "recovery" {
		t.Fatal("wrong recovery", recovered)
	}
	catMust(t, finishNotification(ctx, r.catalogue, recovered, notificationResult{Status: "accepted"}, time.Now()))
	// The scheduled queue also includes the owned sidecar, even when paused.
	catMust(t, os.Remove(path))
	now := time.Now().Add(48 * time.Hour)
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now, verificationPassBytes, func() bool { return false }))
	check("integrity", notificationImpaired(2, 1))
	catMust(t, os.WriteFile(path, original, 0640))
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now.Add(25*time.Hour), verificationPassBytes, func() bool { return false }))
	check("integrity", notificationHealthy)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestNotificationStorageDenialBeforeProjectionRestart(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	available, _, e := availableDisk(r.media)
	catMust(t, e)
	const mib int64 = 1 << 20
	if available < 1024*mib {
		t.Fatal("insufficient capacity for controlled reserve fixture")
	}
	policy := diskReservePolicy{absolute: available - 256*mib}
	catMust(t, sharedDisk.setDeploymentPolicy(policy))
	defer func() { catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve())) }()
	read := func(want string, need int64) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return readGlobalNotificationEvidence(ctx, q, storageNotificationSnapshot{devices: operationalStorage(r), rootReady: true}, notificationUnknown, false, func(_, rule string, o notificationObservation) error {
				if rule == "storage" && (o.state != want || o.storageConfig != need || o.storageMedia != need || want == "active" && o.count != 1) {
					t.Fatalf("storage: %+v want %s/%d", o, want, need)
				}
				return nil
			})
		}))
	}
	read("healthy", 0)
	deny := func(n int64) {
		t.Helper()
		release, e := reserveArchiveDisk(ctx, r, r.media, n)
		if release != nil {
			release()
			t.Fatal("unexpected admission")
		}
		if !errors.Is(e, errBudget) || errors.Is(e, errStorageEvidenceUnavailable) {
			t.Fatal("denial not durably recorded", e)
		}
	}
	deny(512 * mib)
	read("active", 512*mib)
	// A later smaller denial and an actual close/reopen before any worker
	// projection cannot erase the larger still-unmet requirement.
	deny(384 * mib)
	catMust(t, r.Close())
	r, e = acquireConfiguredRoots(ctx, Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", preferenceOverrides: preferenceValues{"DISK_RESERVE_BYTES": strconv.FormatInt(policy.absolute, 10), "DISK_RESERVE_PERCENT": "0"}}, false, false, false)
	catMust(t, e)
	defer r.Close()
	read("active", 512*mib)
	// A new worker projection still sees the recorded requirement.
	w := newNotificationWorker(ctx, &App{Roots: r, Heartbeat: NewPollHeartbeat()})
	catMust(t, w.reconcile(time.Now(), ""))
	read("active", 512*mib)
	catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve()))
	read("healthy", 0)
	catMust(t, w.reconcile(time.Now(), ""))
	catalogueCount(t, r.catalogue, "notification_incidents", 0)
	// If the catalogue itself cannot reserve its transaction, fail closed and
	// explicitly report that persistence is unavailable rather than bypass it.
	catMust(t, sharedDisk.setDeploymentPolicy(diskReservePolicy{absolute: available + 1, rest: available + 1}))
	_, e = reserveArchiveDisk(ctx, r, r.media, 512*mib)
	if !errors.Is(e, errBudget) || !errors.Is(e, errStorageEvidenceUnavailable) {
		t.Fatal("unrecordable denial was not explicit", e)
	}
	catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve()))
}

func TestNotificationScheduledVerificationFailureWithQueue(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	id := seedAcquisition(t, r, media)
	syntheticPrepared(t, r, id)
	catMust(t, finishAcquisition(ctx, r, id, nil))
	now := time.Now().UTC()
	check := func(want string) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return readGlobalNotificationEvidence(ctx, q, storageNotificationSnapshot{}, notificationUnknown, true, func(_, rule string, o notificationObservation) error {
				if rule == "verification" && o.state != want {
					t.Fatalf("verification got %s want %s", o.state, want)
				}
				return nil
			})
		}))
	}
	check("healthy")
	available, _, e := availableDisk(r.media)
	catMust(t, e)
	policy := diskReservePolicy{absolute: available + 1}
	defer func() { catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve())) }()
	calls := 0
	worked, complete, _, result := scheduledVerificationTurnWithProbe(ctx, r, 24*time.Hour, now, defaultVerificationPassBudget(), func(turnCtx context.Context) error {
		calls++
		catMust(t, sharedDisk.setDeploymentPolicy(policy))
		_, denied := reserveArchiveDisk(turnCtx, r, r.media, 512<<20)
		catMust(t, sharedDisk.setDeploymentPolicy(defaultDiskReserve()))
		return denied
	})
	if !worked || !complete || !errors.Is(result, errBudget) || calls != 1 {
		t.Fatal("actual write failure not reached", result, calls)
	}
	check("active")
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check("active")
	// A genuine pre-admission yield neither records a failure nor clears one.
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now.Add(25*time.Hour), verificationPassBytes, func() bool { return true }))
	check("active")
	// The restart forgot which file it was, so the mark ends with the next round.
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now.Add(25*time.Hour), verificationPassBytes, func() bool { return false }))
	check("active")
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now.Add(50*time.Hour), verificationPassBytes, func() bool { return false }))
	check("healthy")
	catMust(t, runScheduledVerification(ctx, r, 24*time.Hour, now.Add(75*time.Hour), verificationPassBytes, func() bool { return true }))
	check("healthy")
}

func TestNotificationStorageSplitDeviceEvidence(t *testing.T) {
	available, reserved, floor := int64(400), int64(20), int64(100)
	mediaAvailable := int64(200)
	config := operationalDevice{Roots: []string{"config"}, State: "available", AvailableBytes: &available, ReservedBytes: &reserved, ReserveBytes: &floor}
	media := operationalDevice{Roots: []string{"media"}, State: "available", AvailableBytes: &mediaAvailable, ReservedBytes: &reserved, ReserveBytes: &floor}
	physical := storageNotificationSnapshot{devices: []operationalDevice{config, media}, rootReady: true}
	o := storageNotificationEvidence(physical, 200, 300)
	if o.state != "active" || o.count != 1 || o.storageConfig != 0 || o.storageMedia != 300 {
		t.Fatal("independent devices", o)
	}
	physical.devices[1].LastDeferral = &diskDeferral{Bytes: 100, Reason: "insufficient-headroom", Observed: time.Now()}
	o = storageNotificationEvidence(physical, 0, 300)
	if o.state != "active" || o.storageMedia != 300 {
		t.Fatal("smaller denial erased requirement", o)
	}
	physical.devices[1].State = "unknown"
	o = storageNotificationEvidence(physical, 0, 300)
	if o.state != "uncertain" || o.storageMedia != 300 {
		t.Fatal("unknown capacity cleared requirement", o)
	}
	physical.devices[1].State = "available"
	mediaAvailable = 500
	o = storageNotificationEvidence(physical, 0, 300)
	if o != notificationHealthy {
		t.Fatal("positive capacity did not recover", o)
	}
}
