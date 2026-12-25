package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Probe exceptions are exact, read-only routes. The authentication middleware
// still applies its transport, host, trusted-peer and request-admission checks.
func minimalProbe(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.RawPath == "" && r.URL.RawQuery == "" && !r.URL.ForceQuery && (r.URL.Path == "/livez" || r.URL.Path == "/readyz")
}

func probeResponse(w http.ResponseWriter, r *http.Request, code int, body string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body + "\n"))
	}
}

func (app *App) handleLivez(w http.ResponseWriter, r *http.Request) {
	probeResponse(w, r, http.StatusOK, `{"status":"live"}`)
}

func sameProbeObject(opened, held *os.File) bool {
	if opened == nil || held == nil {
		return false
	}
	a, e := opened.Stat()
	b, e2 := held.Stat()
	return e == nil && e2 == nil && os.SameFile(a, b)
}

// Recheck only the fixed retained root objects, binding marker and active
// catalogue row, not media inventory, upstream or optional tasks. Readiness
// is not liveness; a busy catalogue or a failed binding check may be temporary.
func archiveRootBindingReady(r *archiveRoots) bool {
	if r == nil || !ownedPrivateDir(r.config) || !r.permissions.directory(r.media) {
		return false
	}
	for _, d := range []struct {
		parent, held *os.File
		name         string
	}{{r.media, r.private, archivePrivate}, {r.private, r.staging, archiveStaging}, {r.private, r.recovery, archiveRecovery}} {
		if !ownedPrivateDir(d.held) {
			return false
		}
		f, e := openChildDir(d.parent, d.name)
		if e != nil {
			return false
		}
		ok := sameProbeObject(f, d.held)
		if f.Close() != nil || !ok {
			return false
		}
	}
	for _, d := range []struct{ parent, held *os.File }{{r.config, r.configLock}, {r.private, r.mediaLock}} {
		if !privateRegular(d.held) {
			return false
		}
		f, e := openRegularAt(d.parent, archiveLock, unix.O_RDONLY, 0)
		if e != nil {
			return false
		}
		ok := sameProbeObject(f, d.held) && privateRegular(f)
		if f.Close() != nil || !ok {
			return false
		}
	}
	id, e := readArchiveID(r.private)
	if e != nil || id != r.id {
		return false
	}
	return true
}

func archiveReady(ctx context.Context, r *archiveRoots) bool {
	if r == nil || r.catalogue == nil || r.catalogue.recoveryRequired() || !archiveRootBindingReady(r) {
		return false
	}
	return r.catalogue.read(ctx, func(q *sql.Conn) error {
		var present int
		return q.QueryRowContext(ctx, `SELECT 1 FROM archive WHERE singleton=1 AND archive_id=? AND state='active' AND permission_profile=? AND owner_uid=? AND owner_gid=?`, r.id, r.permissions.profile, r.permissions.uid, r.permissions.gid).Scan(&present)
	}) == nil
}

func (app *App) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if !archiveReady(ctx, app.Roots) {
		probeResponse(w, r, http.StatusServiceUnavailable, `{"status":"unavailable"}`)
		return
	}
	probeResponse(w, r, http.StatusOK, `{"status":"ready"}`)
}

// A media operation can legitimately receive a bounded response for an hour
// and subsequently decode and publish it. Treat stalls as advisory elapsed
// progress observations, not proof of failure or grounds for restart.
const schedulerBusyWindow = 90 * time.Minute

type schedulerObservation struct {
	state                  string
	last, deadline         time.Time
	window                 time.Duration
	verificationConfigured bool
}

func (s *schedulerObservation) advance(now time.Time) {
	if s.state == "busy" {
		s.last, s.deadline = now, now.Add(s.window)
	}
}

func (a *acquisitionActivity) markCoordinator(state string, now time.Time, window time.Duration, verify bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.coordinator = schedulerObservation{state, now, now.Add(window), window, verify}
}

func (a *acquisitionActivity) markCoordinatorStopped() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.coordinator.state = "stopped"
	a.coordinator.last = time.Now()
	a.coordinator.deadline = time.Time{}
}

type operationalScheduler struct {
	State        string     `json:"state"`
	LastProgress *time.Time `json:"last_progress,omitempty"`
	Verification string     `json:"scheduled_verification"`
	PassStarted  *time.Time `json:"verification_pass_started,omitempty"`
	PassBytes    int64      `json:"verification_pass_bytes,omitempty"`
	PassObjects  int64      `json:"verification_pass_objects,omitempty"`
	PassClass    string     `json:"verification_pass_class,omitempty"`
	PassWrapped  int        `json:"verification_pass_wrapped_classes,omitempty"`
	PassComplete *bool      `json:"verification_budget_complete,omitempty"`
}

func (a *acquisitionActivity) schedulerStatus(now time.Time, recorded *operationalRecorded) operationalScheduler {
	a.mu.Lock()
	s := a.coordinator
	a.mu.Unlock()
	out := operationalScheduler{State: s.state, Verification: "disabled"}
	if s.state == "" {
		out.State, out.Verification = "unknown", "unknown"
		return out
	}
	last := s.last.UTC()
	out.LastProgress = &last
	if s.verificationConfigured {
		out.Verification = "configured"
	}
	if !s.deadline.IsZero() && now.After(s.deadline) {
		out.State = "stalled"
	} else if s.state == "idle" && recorded != nil && !recorded.ActiveSubscriptions && recorded.PausedSubscriptions {
		out.State = "paused"
	}
	return out
}

// The flags describe recorded evidence only. They are intentionally existence
// observations, not complete integrity proofs, counts or current file checks.
type operationalRecorded struct {
	ActiveSubscriptions    bool       `json:"active_subscriptions"`
	PausedSubscriptions    bool       `json:"paused_subscriptions"`
	PendingAudio           bool       `json:"pending_audio"`
	EpisodeFaults          bool       `json:"recorded_episode_faults"`
	UnretainedCompanions   bool       `json:"recorded_unretained_companions"`
	CompanionMismatch      bool       `json:"recorded_companion_mismatch"`
	ArchivedUnchecked      bool       `json:"recorded_archived_unchecked"`
	VerificationStale      bool       `json:"recorded_verification_stale"`
	EvidenceRestricted     bool       `json:"recorded_evidence_restricted"`
	OperationIntents       bool       `json:"operation_intents"`
	UnknownStaging         bool       `json:"unknown_staging"`
	RootInventoryPartial   bool       `json:"root_inventory_incomplete"`
	StageInventoryPartial  bool       `json:"staging_inventory_incomplete"`
	OldestKnownObservation *time.Time `json:"oldest_known_observation"`
}

const operationalRecordedSQL = `SELECT
 EXISTS(SELECT 1 FROM podcasts INDEXED BY podcast_operational_active WHERE paused=0 AND retired=0),
 EXISTS(SELECT 1 FROM podcasts INDEXED BY podcast_operational_paused WHERE paused=1 AND retired=0),
 EXISTS(SELECT 1 FROM episodes INDEXED BY episode_operational_pending WHERE phase IN ('pending','acquiring','prepared')),
 EXISTS(SELECT 1 FROM episodes INDEXED BY episode_operational_fault WHERE phase='held' OR error_code IS NOT NULL OR verification_status IN ('missing','mismatch','unreadable','unstable','ambiguous','unsupported','unbaselined','observed_baseline')),
 EXISTS(SELECT 1 FROM companion_assets INDEXED BY companion_operational_unretained WHERE state!='retained' AND kind!='note-image'),
 (EXISTS(SELECT 1 FROM companion_verifications INDEXED BY companion_operational_fault WHERE status!='verified') OR EXISTS(SELECT 1 FROM companion_file_observations INDEXED BY companion_file_operational_fault WHERE status!='verified')),
 EXISTS(SELECT 1 FROM episodes INDEXED BY episode_operational_unchecked WHERE phase='archived' AND (verification_status!='verified' OR checked_at IS NULL)),
 (EXISTS(SELECT 1 FROM episodes INDEXED BY episode_operational_checked WHERE phase='archived' AND verification_status='verified' AND checked_at<?1) OR EXISTS(SELECT 1 FROM episodes INDEXED BY episode_operational_checked WHERE phase='archived' AND verification_status='verified' AND checked_at>?2)),
 (EXISTS(SELECT 1 FROM podcasts INDEXED BY podcast_operational_restricted WHERE held_reason IS NOT NULL OR metadata_history_unknown=1 OR index_history_unknown=1) OR EXISTS(SELECT 1 FROM media_context_restrictions) OR EXISTS(SELECT 1 FROM identity_overflow) OR EXISTS(SELECT 1 FROM feed_capacity_limits) OR EXISTS(SELECT 1 FROM companion_limits) OR EXISTS(SELECT 1 FROM companion_overflow)),
 (EXISTS(SELECT 1 FROM intents) OR EXISTS(SELECT 1 FROM companion_file_intents) OR EXISTS(SELECT 1 FROM companion_file_repairs) OR EXISTS(SELECT 1 FROM companion_removals) OR EXISTS(SELECT 1 FROM artwork_intents) OR EXISTS(SELECT 1 FROM protected_promotions) OR EXISTS(SELECT 1 FROM deletion_intents)),
 EXISTS(SELECT 1 FROM staging_holds),
 (SELECT min(at) FROM (
 SELECT (SELECT checked_at FROM episodes INDEXED BY episode_observation_age WHERE phase='archived' AND checked_at IS NOT NULL AND checked_at<=?2 ORDER BY checked_at LIMIT 1) AS at
 UNION ALL SELECT (SELECT checked_at FROM artwork_evidence INDEXED BY artwork_observation_age WHERE checked_at IS NOT NULL AND checked_at<=?2 ORDER BY checked_at LIMIT 1)
 UNION ALL SELECT (SELECT checked_at FROM companion_verifications INDEXED BY companion_verification_age WHERE checked_at<=?2 ORDER BY checked_at LIMIT 1)
 UNION ALL SELECT (SELECT checked_at FROM companion_file_observations INDEXED BY companion_file_observation_age WHERE checked_at<=?2 ORDER BY checked_at LIMIT 1)))`

func readOperationalRecorded(ctx context.Context, r *archiveRoots, now time.Time) *operationalRecorded {
	if r == nil || r.catalogue == nil {
		return nil
	}
	v := &operationalRecorded{RootInventoryPartial: r.rootInventoryIncomplete.Load(), StageInventoryPartial: r.stagingInventoryIncomplete.Load()}
	var oldest sql.NullInt64
	if e := r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, operationalRecordedSQL, catalogueDeadline(now.Add(-r.catalogue.freshness())), now.UnixMilli()).Scan(&v.ActiveSubscriptions, &v.PausedSubscriptions, &v.PendingAudio, &v.EpisodeFaults, &v.UnretainedCompanions, &v.CompanionMismatch, &v.ArchivedUnchecked, &v.VerificationStale, &v.EvidenceRestricted, &v.OperationIntents, &v.UnknownStaging, &oldest)
	}); e != nil {
		return nil
	}
	if oldest.Valid {
		at := catalogueTime(oldest)
		v.OldestKnownObservation = &at
	}
	return v
}

type operationalDevice struct {
	Roots          []string      `json:"roots"`
	State          string        `json:"state"`
	CapacityBytes  *int64        `json:"capacity_bytes,omitempty"`
	AvailableBytes *int64        `json:"available_bytes,omitempty"`
	ReservedBytes  *int64        `json:"reserved_bytes,omitempty"`
	ReserveBytes   *int64        `json:"effective_reserve_bytes,omitempty"`
	LastDeferral   *diskDeferral `json:"last_denied_reservation,omitempty"`
}

// Group by the same device identity used for admission. Report unknown when
// evidence is unavailable, rather than a zero capacity or reservation.
func operationalStorage(r *archiveRoots) []operationalDevice {
	var out []operationalDevice
	if r == nil {
		return out
	}
	devices := make(map[uint64]int)
	for _, root := range []struct {
		name string
		dir  *os.File
	}{{"config", r.config}, {"media", r.media}} {
		v := operationalDevice{Roots: []string{root.name}, State: "unknown"}
		var st unix.Stat_t
		if root.dir == nil || unix.Fstat(int(root.dir.Fd()), &st) != nil {
			out = append(out, v)
			continue
		}
		device := uint64(st.Dev)
		if i, ok := devices[device]; ok {
			out[i].Roots = append(out[i].Roots, root.name)
			continue
		}
		devices[device] = len(out)
		snapshot := sharedDisk.storageSnapshot(device, func() (int64, int64, error) { return availableDisk(root.dir) }, root.name)
		v.LastDeferral = snapshot.Deferral
		if snapshot.Known {
			v.CapacityBytes, v.AvailableBytes, v.ReserveBytes, v.ReservedBytes = &snapshot.Capacity, &snapshot.Available, &snapshot.Floor, &snapshot.Reserved
			v.State = "available"
			if snapshot.Headroom == 0 {
				v.State = "reserve-reached"
			}
		}
		out = append(out, v)
	}
	return out
}

type operationalStatus struct {
	ObservedAt    time.Time                `json:"observed_at"`
	Readiness     string                   `json:"readiness"`
	Scheduler     operationalScheduler     `json:"scheduler"`
	Recorded      *operationalRecorded     `json:"recorded"`
	Storage       []operationalDevice      `json:"storage"`
	Backup        string                   `json:"catalogue_backup"`
	RestoreReview *restoreReviewProjection `json:"restore_review"`
}

type verificationProgress struct {
	started  *time.Time
	bytes    int64
	objects  int64
	class    string
	wrapped  int
	complete bool
}

func readVerificationProgress(ctx context.Context, c *catalogue) (v verificationProgress, result error) {
	var started sql.NullInt64
	var class int
	result = c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_started,verification_bytes,verification_objects,verification_class,verification_wrapped,verification_pass_complete FROM archive WHERE singleton=1`).Scan(&started, &v.bytes, &v.objects, &class, &v.wrapped, &v.complete)
	})
	if result != nil {
		return v, result
	}
	if started.Valid {
		at := time.UnixMilli(started.Int64).UTC()
		v.started = &at
	}
	if class < verificationClassAudio || class >= verificationClassCount {
		return v, errCatalogue
	}
	v.class = []string{"audio", "cover", "companion"}[class]
	return v, nil
}

func (app *App) operationalStatus(ctx context.Context, now time.Time) operationalStatus {
	v := operationalStatus{ObservedAt: now.UTC(), Readiness: "unavailable", Backup: "unknown"}
	if archiveReady(ctx, app.Roots) {
		v.Recorded = readOperationalRecorded(ctx, app.Roots, now)
		if review, e := readRestoreReview(ctx, app.Roots); e == nil {
			v.RestoreReview = &review
		}
		v.Scheduler = app.activity.schedulerStatus(now, v.Recorded)
		if v.Scheduler.Verification == "configured" {
			progress, err := readVerificationProgress(ctx, app.Roots.catalogue)
			if err == nil && progress.started != nil {
				v.Scheduler.PassStarted = progress.started
				v.Scheduler.PassBytes = progress.bytes
				v.Scheduler.PassObjects = progress.objects
				v.Scheduler.PassClass = progress.class
				v.Scheduler.PassWrapped = progress.wrapped
				v.Scheduler.PassComplete = &progress.complete
			}
		}
		if b, e := loadSnapshotSchedule(ctx, app.Roots.catalogue); e == nil {
			if !b.Configured {
				v.Backup = "not-configured"
			} else {
				v.Backup = b.Result
				if b.Result == "never" && !b.Enabled {
					v.Backup = "disabled"
				}
			}
		}
		if v.Recorded != nil {
			v.Readiness = "ready"
		}
	}
	if v.Scheduler.State == "" {
		v.Scheduler = app.activity.schedulerStatus(now, v.Recorded)
	}
	v.Storage = operationalStorage(app.Roots)
	return v
}

func (app *App) handleOperationalStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	v := app.operationalStatus(ctx, time.Now())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if v.Readiness != "ready" {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(v)
	}
}
