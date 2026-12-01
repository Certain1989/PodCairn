package podcairn

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Repair candidates are restricted to an operator-provisioned native backup
// or a corroborated current upstream observation. No arbitrary request path or URL.
const repairPreviewLifetime = 15 * time.Minute

var errRepairHeld = errors.New("repair evidence unavailable or held")

type repairReport struct {
	Episode       string `json:"episode"`
	Path          string `json:"path"`
	Status        string `json:"status"`
	Expected      string `json:"expected_sha256,omitempty"`
	Size          int64  `json:"expected_size"`
	Candidate     string `json:"candidate_sha256,omitempty"`
	CandidateSize int64  `json:"candidate_size,omitempty"`
	Transaction   string `json:"transaction,omitempty"`
	Token         string `json:"confirmation_token,omitempty"`
	Expires       string `json:"expires_at,omitempty"`
	Source        string `json:"source_kind,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Observed      string `json:"observed_sha256,omitempty"`
	ObservedSize  *int64 `json:"observed_size,omitempty"`
}

type repairIntent struct {
	acquisitionIntent
	mode, sourceKind, sourceRef, authority, token, expires, approved, fingerprint, expected, origin, oldRaw string
	expectedSize, reserved                                                                                  int64
	parent, old                                                                                             intentIdentity
	oldHash                                                                                                 string
	oldSize                                                                                                 int64
	rawRemoval                                                                                              bool
	stageStamp                                                                                              string
}

func localRepairAuthority() string { return "local:" + strconv.Itoa(os.Geteuid()) }
func browserRepairAuthority(session string) string {
	if session == "" {
		return ""
	}
	return "web:" + strconv.Itoa(os.Geteuid()) + ":" + catalogueDigest([]byte(session))
}
func validRepairAuthority(authority string) bool {
	if authority == localRepairAuthority() {
		return true
	}
	prefix := "web:" + strconv.Itoa(os.Geteuid()) + ":"
	suffix, ok := strings.CutPrefix(authority, prefix)
	return ok && len(suffix) == 64 && strings.Trim(suffix, "0123456789abcdef") == ""
}
func repairDamaged(mode string) bool { return mode == "damaged-exact" || mode == "damaged-replacement" }
func repairReplacement(mode string) bool {
	return mode == "missing-replacement" || mode == "damaged-replacement"
}
func validRepairMode(mode string) bool {
	return mode == "missing-exact" || mode == "damaged-exact" || repairReplacement(mode)
}
func validRepairCandidate(v repairIntent) bool {
	if !validRepairMode(v.mode) || !validRepairAuthority(v.authority) || v.hash == "" || v.size <= 0 || v.size > v.reserved || v.rawID.inode != "" || v.oldRaw == "" || !validQualifiedMedia(v.format, v.tag, v.final) {
		return false
	}
	if v.sourceKind != "backup" && v.sourceKind != "upstream" || v.sourceKind == "upstream" && (v.raw == "" || v.tag == "passthrough" && v.raw != v.hash) {
		return false
	}
	equal := v.hash == v.expected && v.size == v.expectedSize
	if repairReplacement(v.mode) {
		return !equal && v.sourceKind == "upstream"
	}
	return equal
}

func loadRepair(ctx context.Context, c *catalogue, id string) (repairIntent, error) {
	var v repairIntent
	a, e := loadAcquisitionIntent(ctx, c, id)
	if e != nil {
		return v, e
	}
	v.acquisitionIntent = a
	if a.kind != "repair" {
		return v, errRepairHeld
	}
	e = c.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT coalesce(i.repair_mode,''),coalesce(i.repair_source_kind,''),coalesce(i.expected_old_raw_sha256,''),coalesce(i.repair_source_ref,''),coalesce(i.repair_authority,''),coalesce(i.preview_token_sha256,''),coalesce(i.preview_expires_at,''),coalesce(i.approved_sha256,''),coalesce(i.confirmation_fingerprint,''),coalesce(i.expected_old_sha256,''),coalesce(i.expected_old_size,0),i.reserved_bytes,coalesce(i.target_dir_mount,''),coalesce(i.target_dir_device,''),coalesce(i.target_dir_inode,''),coalesce(i.expected_old_origin,''),coalesce(i.old_mount,''),coalesce(i.old_device,''),coalesce(i.old_inode,''),coalesce(i.damaged_sha256,''),coalesce(i.damaged_size,0),i.phase='repair_preview' AND i.cancel_raw_sha256 IS NOT NULL,coalesce(i.cancel_stage_stamp,'') FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE i.txn_id=? AND i.kind='repair'`, id).Scan(&v.mode, &v.sourceKind, &v.oldRaw, &v.sourceRef, &v.authority, &v.token, &v.expires, &v.approved, &v.fingerprint, &v.expected, &v.expectedSize, &v.reserved, &v.parent.mount, &v.parent.device, &v.parent.inode, &v.origin, &v.old.mount, &v.old.device, &v.old.inode, &v.oldHash, &v.oldSize, &v.rawRemoval, &v.stageStamp)
	})
	return v, e
}

func repairDirIdentity(d *os.File) (intentIdentity, error) {
	var st unix.Stat_t
	m, e := mountIdentity(d)
	if e != nil || unix.Fstat(int(d.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) {
		return intentIdentity{}, errRepairHeld
	}
	return intentIdentity{strconv.FormatUint(m, 10), strconv.FormatUint(uint64(st.Dev), 10), strconv.FormatUint(st.Ino, 10)}, nil
}
func repairTargetDir(ctx context.Context, r *archiveRoots, folder string, want intentIdentity) (*os.File, intentIdentity, error) {
	if e := checkFolderName(ctx, r.media, folder); e != nil {
		return nil, intentIdentity{}, e
	}
	d, e := verificationOpen(r.media, folder, unix.O_DIRECTORY)
	if e != nil {
		return nil, intentIdentity{}, errRepairHeld
	}
	id, e := repairDirIdentity(d)
	if e != nil || want.inode != "" && id != want {
		d.Close()
		return nil, intentIdentity{}, errRepairHeld
	}
	return d, id, nil
}
func repairOwnedDir(ctx context.Context, r *archiveRoots, folder, podcast string, protected bool, want intentIdentity) (*os.File, intentIdentity, error) {
	if !protected {
		return repairTargetDir(ctx, r, folder, want)
	}
	d, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return nil, intentIdentity{}, errRepairHeld
	}
	id, e := repairDirIdentity(d)
	if e != nil || want.inode != "" && want != id {
		d.Close()
		return nil, intentIdentity{}, errRepairHeld
	}
	return d, id, nil
}
func recheckRepairDir(ctx context.Context, r *archiveRoots, v repairIntent) error {
	d, _, e := repairOwnedDir(ctx, r, v.folder, v.podcast, v.protected, v.parent)
	if d != nil {
		d.Close()
	}
	return e
}

// Manifest selection is scoped to one catalogue-owned path. The backup root
// is supplied by the stopped writer's operator, not the request. Only this
// entry is verified; this is not a whole-backup restore qualification.
func repairBackupEntry(ctx context.Context, r *archiveRoots, root string, v verificationTarget) (*os.File, unix.Stat_t, string, error) {
	var st unix.Stat_t
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || !safeComponent(v.folder) || !safeComponent(v.name) {
		return nil, st, "", errRepairHeld
	}
	b, e := externalRoot(root, r.config, r.media)
	if e != nil {
		return nil, st, "", errRepairHeld
	}
	defer b.Close()
	raw, e := privateInput(b, backupManifestName, 2*maxInventoryManifest)
	if e != nil {
		return nil, st, "", errRepairHeld
	}
	var m backupManifest
	if preflightLegacyJSON(raw, false) != nil || json.Unmarshal(raw, &m) != nil || m.Version != 1 || m.Kind != "v2" || m.ArchiveID != r.id {
		return nil, st, "", errRepairHeld
	}
	media, ok := m.Trees["media"]
	if !ok || len(media.Entries) > maxInventoryEntries {
		return nil, st, "", errRepairHeld
	}
	n := 0
	relative := v.folder + "/" + v.name
	if v.protected {
		relative = archivePrivate + "/" + protectedFolder(v.podcast) + "/" + v.name
	}
	for _, entry := range media.Entries {
		if entry.Path != relative {
			continue
		}
		n++
		if entry.Kind != "file" || entry.Alias != "" || entry.Links != 1 || entry.Size != v.size || entry.SHA256 != v.hash {
			return nil, st, "", errRepairHeld
		}
	}
	if n != 1 || ctx.Err() != nil {
		return nil, st, "", errRepairHeld
	}
	md, e := verificationOpen(b, "media", unix.O_DIRECTORY)
	if e != nil {
		return nil, st, "", errRepairHeld
	}
	defer md.Close()
	parent, folder := md, v.folder
	if v.protected {
		parent, e = verificationOpen(md, archivePrivate, unix.O_DIRECTORY)
		if e != nil {
			return nil, st, "", errRepairHeld
		}
		defer parent.Close()
		folder = protectedFolder(v.podcast)
	}
	d, e := verificationOpen(parent, folder, unix.O_DIRECTORY)
	if e != nil {
		return nil, st, "", errRepairHeld
	}
	// Return the validated parent, so the copy uses the same anchored path.
	if unix.Fstatat(int(d.Fd()), v.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != v.size || st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
		d.Close()
		return nil, st, "", errRepairHeld
	}
	return d, st, catalogueDigest(raw), nil
}

// Only acquisition-qualified native bytes may be restored. Unknown
// locator history does not invalidate an exact owned digest in v4. Upstream
// repair separately requires independently corroborated current identity.
func loadRepairTarget(ctx context.Context, c *catalogue, podcast, episode string) (verificationTarget, error) {
	v, e := loadVerificationTarget(ctx, c, podcast, episode)
	if e != nil {
		return v, e
	}
	e = c.read(ctx, func(conn *sql.Conn) error {
		var qualified bool
		e := conn.QueryRowContext(ctx, `SELECT coalesce(e.format,''),e.tag_status, ((SELECT user_version FROM pragma_user_version)>=4 OR e.locator_history_unknown=0) AND ((SELECT user_version FROM pragma_user_version)>=4 OR NOT EXISTS(SELECT 1 FROM episodes u WHERE u.podcast_id=e.podcast_id AND u.locator_history_unknown=1)) FROM episodes e WHERE e.episode_id=? AND e.podcast_id=?`, episode, podcast).Scan(&v.format, &v.tag, &qualified)
		if e != nil {
			return e
		}
		if !qualified || !validQualifiedMedia(v.format, v.tag, v.name) {
			v.held = true
		}
		return nil
	})
	return v, e
}

func planMissingRepair(ctx context.Context, r *archiveRoots, podcast, episode, root string) (repairReport, verificationTarget, error) {
	return planExactRepair(ctx, r, podcast, episode, root, "missing-exact", qualifiedRepairExchange)
}
func planExactRepair(ctx context.Context, r *archiveRoots, podcast, episode, root, mode string, qualify exchangeQualification) (repairReport, verificationTarget, error) {
	v, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	report := repairReport{Episode: episode, Path: v.folder + "/" + v.name, Expected: v.hash, Size: v.size, Status: "held", Source: "backup", Mode: mode}
	if e != nil {
		return report, v, e
	}
	d0, old, status, e := observeRepairTarget(ctx, r, v, mode, qualify)
	if d0 != nil {
		d0.Close()
	}
	report.Status = status
	if e != nil {
		return report, v, e
	}
	if old.id.inode != "" {
		report.Observed = old.hash
		report.ObservedSize = &old.size
	}

	d, st, _, e := repairBackupEntry(ctx, r, root, v)
	if e != nil {
		report.Status = "backup-unavailable"
		return report, v, e
	}
	defer d.Close()
	h, e := hashInventoryFile(ctx, d, v.name, st, nil)
	if e != nil || h != v.hash {
		report.Status = "backup-mismatch"
		return report, v, errRepairHeld
	}
	report.Status = "exact-backup-available"
	report.Candidate = h
	report.CandidateSize = v.size
	return report, v, nil
}

// Preview reserves a durable slot before any stage creation. The headless
// caller holds exclusive root locks and the podcast lock; no repair overlaps
// acquisition. Actual disk and journal admission use the existing ledger.
func previewMissingRepair(ctx context.Context, r *archiveRoots, podcast, episode, root string, fault acquisitionFault) (repairReport, error) {
	return previewExactRepair(ctx, r, podcast, episode, root, "missing-exact", qualifiedRepairExchange, fault)
}
func previewExactRepair(ctx context.Context, r *archiveRoots, podcast, episode, root, mode string, qualify exchangeQualification, fault acquisitionFault) (repairReport, error) {
	return previewRepair(ctx, r, podcast, episode, root, mode, "backup", localRepairAuthority(), nil, qualify, fault)
}
func previewRepair(ctx context.Context, r *archiveRoots, podcast, episode, root, mode, sourceKind, authority string, client HTTPClient, qualify exchangeQualification, fault acquisitionFault) (report repairReport, result error) {
	if !validRepairAuthority(authority) || !validRepairMode(mode) || sourceKind != "backup" && sourceKind != "upstream" || sourceKind == "backup" && repairReplacement(mode) {
		return report, errSettings
	}
	// Fault hooks model an interrupted process only when they actually return
	// an interruption. Ordinary errors/cancellation still use live cleanup.
	interrupted := false
	if fault != nil {
		inject := fault
		fault = func(step string) error {
			err := inject(step)
			interrupted = interrupted || err != nil
			return err
		}
	}
	// Reserve disk before taking the podcast job lock. Re-read the exact
	// target under that lock so admission cannot authorize a stale baseline.
	initial, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return report, e
	}
	if initial.held || initial.size <= 0 || initial.size > maxEpisodeBytes {
		return report, errRepairHeld
	}
	reserved, disk := initial.size, initial.size
	if sourceKind == "upstream" {
		reserved = maxEpisodeBytes
		disk = 2*maxEpisodeBytes + 1
	}
	release, e := reserveSharedDisk(r.staging, disk)
	if e != nil {
		return report, e
	}
	defer release()
	configRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		return report, e
	}
	defer configRelease()
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return report, errWriterBusy
	}
	defer unlock()
	v, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return report, e
	}
	if v != initial {
		return report, errRepairHeld
	}
	report = repairReport{Episode: episode, Path: v.folder + "/" + v.name, Expected: v.hash, Size: v.size, Status: "held", Source: sourceKind, Mode: mode}
	d, old, status, e := observeRepairTarget(ctx, r, v, mode, qualify)
	report.Status = status
	if e != nil {
		return report, e
	}
	defer d.Close()
	parent, e := repairDirIdentity(d)
	if e != nil {
		return report, e
	}
	if old.id.inode != "" {
		report.Observed = old.hash
		report.ObservedSize = &old.size
	}

	var bd *os.File
	var bs unix.Stat_t
	var source string
	var job catalogueJob
	if sourceKind == "backup" {
		bd, bs, source, e = repairBackupEntry(ctx, r, root, v)
		if e != nil {
			return report, e
		}
		defer bd.Close()
	} else {
		if client == nil {
			return report, errRepairHeld
		}
		if e = nativeRetryGate(ctx, r.catalogue, podcast, "media", time.Now()); e != nil {
			return report, e
		}
		job, source, e = loadUpstreamRepairJob(ctx, r.catalogue, podcast, episode)
		if e != nil {
			return report, e
		}
		if job.generation != v.generation {
			return report, errRepairHeld
		}
	}
	id, e := randomName("")
	if e != nil {
		return report, e
	}
	token, e := randomName("")
	if e != nil {
		return report, e
	}
	// Generation is checked again in the reservation transaction. The same
	// transaction limits active previews and their summed candidate bytes.
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var count int
		var total int64
		var e error
		if r.catalogue.version >= 9 {
			count, total, e = companionRepairReservations(ctx, tx)
		} else {
			e = tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE held_reason IS NULL),coalesce(sum(reserved_bytes) FILTER(WHERE held_reason IS NULL),0) FROM intents WHERE kind='repair'`).Scan(&count, &total)
		}
		if e != nil {
			return e
		}
		if count >= 2 || total > maxPassBytes-reserved {
			return errBudget
		}
		if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO intents(txn_id,episode_id,kind,phase,source_generation,generation,staged_basename,final_name,expected_old_sha256,expected_old_size,expected_old_origin,expected_old_raw_sha256,reserved_bytes,repair_mode,repair_source_kind,repair_source_ref,repair_authority,target_dir_mount,target_dir_device,target_dir_inode,old_mount,old_device,old_inode,damaged_sha256,damaged_size) SELECT ?,e.episode_id,'repair','repair_preview',p.source_generation,p.generation,?,n.exact_name,e.final_sha256,e.final_size,e.hash_origin,e.raw_sha256,?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),? FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived' AND e.final_sha256=? AND e.final_size=? AND p.generation=? AND e.error_code IS NULL AND p.held_reason IS NULL AND ((SELECT user_version FROM pragma_user_version)>=4 OR (p.metadata_history_unknown=0 AND p.index_history_unknown=0)) AND ((SELECT user_version FROM pragma_user_version)>=4 OR e.locator_history_unknown=0) AND e.format=? AND e.tag_status=? AND ((SELECT user_version FROM pragma_user_version)>=4 OR NOT EXISTS(SELECT 1 FROM episodes u WHERE u.podcast_id=e.podcast_id AND u.locator_history_unknown=1))`, id, id+".mp3", reserved, mode, sourceKind, source, authority, parent.mount, parent.device, parent.inode, old.id.mount, old.id.device, old.id.inode, old.hash, report.ObservedSize, episode, podcast, v.hash, v.size, v.generation, v.format, v.tag)); e != nil {
			return e
		}
		if r.catalogue.version >= 4 && job.selectedAlternate != "" {
			if _, e := tx.ExecContext(ctx, `INSERT INTO repair_alternate_sources VALUES(?,?,?)`, id, job.selectedAlternate, job.source); e != nil {
				return e
			}
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET verification_status=?,checked_at=? WHERE episode_id=? AND phase='archived'`, status, time.Now().UTC().Format(time.RFC3339Nano), episode))
	})
	if e != nil {
		return report, e
	}
	// Failure after a durable intent cannot make the service continue blindly.
	// Startup will preserve partial/unproved candidates or safely expire a
	// completed preview. This also covers an uncertain database commit.
	defer func() {
		if result != nil {
			// A failed candidate never grants publication authority. Resolve an
			// positively owned private partial, or hold uncertain scratch.
			if !interrupted && !r.catalogue.recoveryRequired() {
				cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), verificationTimeout)
				defer stop()
				current, check := loadRepairForCleanup(cleanupCtx, r.catalogue, id)
				if check == nil && current.phase == "repair_preview" && current.hold == "" && current.hash == "" {
					if beginRepairCancellation(cleanupCtx, r, current, true, nil) == nil {
						return
					}
					current, check = loadRepairForCleanup(cleanupCtx, r.catalogue, id)
					if check == nil && current.hold != "" {
						return
					}
				}
			}
			if !interrupted && markOperationalJournal(ctx, r, id) {
				return
			}
			r.catalogue.requireRecovery()
		}
	}()
	if e = tripAcquisition(fault, "after-preview-intent"); e != nil {
		return report, e
	}
	var raw *os.File
	var rawSize int64
	var rawHash string
	var declared mediaFamily
	if sourceKind == "upstream" {
		raw, rawSize, rawHash, declared, e = receiveCatalogueRaw(ctx, r, client, &job, id, fault)
		if raw != nil {
			defer raw.Close()
		}
		// A fault hook models process interruption; do not make further
		// durable writes after the simulated crash boundary.
		if !interrupted && !r.catalogue.recoveryRequired() {
			e = nativeUpstreamOutcome(ctx, r.catalogue, podcast, "media", e, time.Now())
		}
		if e != nil {
			return report, e
		}
	}
	name := id + ".mp3"
	f, e := openRegularAt(r.staging, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return report, e
	}
	defer f.Close()
	if e = tripAcquisition(fault, "after-preview-create"); e != nil {
		return report, e
	}
	st, e := inspectIntentFile(r.staging, name)
	if e != nil || st == nil {
		return report, errRepairHeld
	}
	defer st.close()
	a, ae := f.Stat()
	b, be := st.file.Stat()
	if ae != nil || be != nil || !os.SameFile(a, b) || st.links != 1 || st.mode != 0600 {
		return report, errRepairHeld
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET stage_mount=?,stage_device=?,stage_inode=? WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND stage_inode IS NULL AND held_reason IS NULL`, st.id.mount, st.id.device, st.id.inode, id))
	})
	if e != nil {
		return report, e
	}
	if e = tripAcquisition(fault, "after-preview-identity"); e != nil {
		return report, e
	}
	var h string
	candidateTag := v.tag
	if sourceKind == "backup" {
		h, e = hashInventoryFile(ctx, bd, v.name, bs, f)
		if e != nil || h != v.hash {
			return report, errRepairHeld
		}
	} else {
		tagCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		job.legacyMP3 = v.tag == "verified"
		job.allowProtected = v.protected
		// A historical MP3 normalizer can reconstruct an old exact digest, but
		// its output must never become a newly approved replacement baseline.
		qualified, qualErr := qualifyCatalogueMedia(tagCtx, f, raw, rawSize, declared, job, fault)
		if job.legacyMP3 && r.catalogue.version >= 4 && (qualErr == nil || (fault == nil && tagCtx.Err() == nil && errors.Is(qualErr, errMediaHeld))) {
			candidate, check := inspectIntentFile(r.staging, name)
			if check != nil || !candidate.matches(st.id) {
				candidate.close()
				cancel()
				return report, errRepairHeld
			}
			digest, check := digestIntentFile(tagCtx, candidate)
			exact := qualErr == nil && check == nil && digest == v.hash && candidate.size == v.size
			candidate.close()
			if check != nil {
				cancel()
				return report, check
			}
			if !exact {
				if e = f.Truncate(0); e == nil {
					_, e = f.Seek(0, 0)
				}
				if e != nil {
					cancel()
					return report, e
				}
				job.legacyMP3 = false
				qualified, qualErr = qualifyCatalogueMedia(tagCtx, f, raw, rawSize, declared, job, fault)
			}
		}
		e = qualErr
		cancel()
		if e != nil {
			return report, e
		}
		if qualified.protected && !v.protected || qualified.format != v.format || qualified.tagStatus != v.tag && !(r.catalogue.version >= 4 && v.format == "mp3" && v.tag == "verified" && qualified.tagStatus == "passthrough") {
			return report, errMediaHeld
		}
		candidateTag = qualified.tagStatus
		if e = raw.Close(); e != nil {
			return report, e
		}
	}
	if e = f.Chmod(0640); e != nil {
		return report, e
	}
	if e = errors.Join(f.Sync(), f.Close(), r.staging.Sync()); e != nil {
		return report, e
	}
	if e = tripAcquisition(fault, "after-preview-sync"); e != nil {
		return report, e
	}
	fresh, e := inspectIntentFile(r.staging, name)
	if e != nil || !fresh.matches(st.id) || fresh.links != 1 || fresh.mode != 0640 || fresh.size <= 0 || fresh.size > reserved {
		fresh.close()
		return report, errRepairHeld
	}
	candidateSize := fresh.size
	h, e = digestIntentFile(ctx, fresh)
	fresh.close()
	if e != nil {
		return report, e
	}
	equal := h == v.hash && candidateSize == v.size
	if sourceKind == "upstream" && v.tag == "verified" && r.catalogue.version >= 4 && !equal && candidateTag != "passthrough" {
		return report, errMediaHeld
	}
	if equal {
		candidateTag = v.tag
	}
	if sourceKind == "backup" && !equal {
		return report, errRepairHeld
	}
	// A non-identical candidate requires a distinct replacement confirmation.
	// The preview never silently substitutes it under an exact approval.
	if repairDamaged(mode) {
		mode = "damaged-exact"
		if !equal {
			mode = "damaged-replacement"
		}
	} else {
		mode = "missing-exact"
		if !equal {
			mode = "missing-replacement"
		}
	}
	report.Mode = mode
	// Do not issue approval for a candidate whose target has changed.
	current, nowOld, _, e := observeRepairTarget(ctx, r, v, mode, qualify)
	if current != nil {
		defer current.Close()
	}
	if e != nil || nowOld != old {
		return report, errRepairHeld
	}
	nowParent, e := repairDirIdentity(current)
	if e != nil || nowParent != parent {
		return report, errRepairHeld
	}
	// Both scratch files are complete and synced. Journal their exact proof
	// before raw removal; an interrupted preview can then cancel safely.
	if sourceKind == "upstream" {
		if e = removeRepairRaw(ctx, r, id, rawHash, rawSize, h, candidateSize, fault); e != nil {
			return report, e
		}
	}
	ready, e := loadRepairForCleanup(ctx, r.catalogue, id)
	if e != nil {
		return report, e
	}
	if sourceKind == "upstream" {
		if present, check := checkRepairScratch(ctx, r, repairScratch{name: name, id: st.id, proof: repairScratchProof{h, candidateSize, 0640, ready.stageStamp}}); check != nil || !present {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, errRepairHeld
		}
	}
	expires := time.Now().UTC().Add(repairPreviewLifetime).Format(time.RFC3339Nano)
	ready.hash = h
	ready.size = candidateSize
	ready.mode = mode
	ready.raw = rawHash
	ready.expires = expires
	fingerprint := repairTokenDigest(ready, token)
	// The ready transition consumes the raw-removal proof and clears the
	// raw identity in the very same commit that makes confirmation possible.
	e = retryRepairCatalogue(ctx, func(ctx context.Context) error {
		// A new occupant must not be mistaken for the already removed raw.
		if sourceKind == "upstream" {
			raw, e := inspectIntentFile(r.staging, id+".raw")
			raw.close()
			if e != nil || raw != nil {
				return errRepairHeld
			}
		}
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET repair_mode=?,raw_sha256=NULLIF(?,''),prepared_sha256=?,prepared_size=?,prepared_format=?,prepared_tag_status=?,preview_expires_at=?,preview_token_sha256=?,raw_mount=NULL,raw_device=NULL,raw_inode=NULL,cancel_stage_sha256=NULL,cancel_stage_size=NULL,cancel_stage_mode=NULL,cancel_stage_stamp=NULL,cancel_raw_sha256=NULL,cancel_raw_size=NULL,cancel_raw_stamp=NULL WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND stage_inode=? AND held_reason IS NULL AND prepared_sha256 IS NULL AND ((repair_source_kind='backup' AND raw_inode IS NULL AND cancel_raw_sha256 IS NULL) OR (repair_source_kind='upstream' AND raw_inode IS NOT NULL AND cancel_raw_sha256=? AND cancel_raw_size=? AND cancel_stage_sha256=? AND cancel_stage_size=?))`, mode, rawHash, h, candidateSize, v.format, candidateTag, expires, fingerprint, id, st.id.inode, rawHash, rawSize, h, candidateSize)); e != nil {
				return e
			}
			if sourceKind == "upstream" {
				return tripAcquisition(fault, "before-raw-clear-commit")
			}
			return nil
		})
	})
	if e != nil {
		return report, e
	}
	if sourceKind == "upstream" {
		if e = tripAcquisition(fault, "after-raw-clear-commit"); e != nil {
			return report, e
		}
	}
	if e = tripAcquisition(fault, "after-preview-ready"); e != nil {
		return report, e
	}
	report.Status = "awaiting-confirmation"
	report.Candidate = h
	report.CandidateSize = candidateSize
	report.Transaction = id
	report.Token = token
	report.Expires = expires
	return report, nil
}

type exchangeQualification func(*os.File, *os.File) error

func qualifiedRepairExchange(stage, target *os.File) error {
	a, e := mountIdentity(stage)
	b, e2 := mountIdentity(target)
	var x, y unix.Statfs_t
	if e != nil || e2 != nil || a != b || unix.Fstatfs(int(stage.Fd()), &x) != nil || unix.Fstatfs(int(target.Fd()), &y) != nil || x.Type != y.Type || (x.Type != unix.EXT4_SUPER_MAGIC && x.Type != unix.XFS_SUPER_MAGIC) {
		return errRepairUnsupported
	}
	return nil
}

type damagedEvidence struct {
	id   intentIdentity
	hash string
	size int64
}

func observeRepairTarget(ctx context.Context, r *archiveRoots, v verificationTarget, mode string, qualify exchangeQualification) (*os.File, damagedEvidence, string, error) {
	var old damagedEvidence
	if v.held || v.size <= 0 || v.size > maxEpisodeBytes || v.hash == "" || !validRepairMode(mode) {
		return nil, old, "held", errRepairHeld
	}
	status, _, e := observeOwnedVerification(ctx, r, v, maxEpisodeBytes)
	if e != nil {
		return nil, old, status, e
	}
	if !repairDamaged(mode) && status != "missing" || repairDamaged(mode) && status != "mismatch" {
		return nil, old, status, errRepairHeld
	}
	d, parent, e := repairOwnedDir(ctx, r, v.folder, v.podcast, v.protected, intentIdentity{})
	if e != nil {
		return nil, old, "held", e
	}
	fail := func(status string, e error) (*os.File, damagedEvidence, string, error) {
		d.Close()
		return nil, old, status, e
	}
	f, e := inspectIntentFile(d, v.name)
	defer f.close()
	if e != nil || checkFinalNames(ctx, d, v.name, f != nil) != nil {
		return fail("held", errRepairHeld)
	}
	if !repairDamaged(mode) {
		if f != nil {
			return fail("held", errRepairHeld)
		}
	} else {
		if qualify == nil || qualify(r.staging, d) != nil {
			return fail("exchange-unqualified", errRepairUnsupported)
		}
		if f == nil || f.mode != 0640 || f.links != 1 {
			return fail("held", errRepairHeld)
		}
		h, e := digestIntentFile(ctx, f)
		if e != nil || h == v.hash && f.size == v.size {
			return fail("held", errRepairHeld)
		}
		old = damagedEvidence{f.id, h, f.size}
		named, e := inspectIntentFile(d, v.name)
		if e != nil || !validRepairFile(ctx, named, old.id, old.hash, old.size, 1) {
			named.close()
			return fail("held", errRepairHeld)
		}
		named.close()
	}
	check, _, e := repairOwnedDir(ctx, r, v.folder, v.podcast, v.protected, parent)
	if check != nil {
		check.Close()
	}
	if e != nil {
		return fail("held", e)
	}
	return d, old, status, nil
}
func repairTokenDigest(v repairIntent, token string) string {
	// Length-delimited JSON avoids ambiguity even if a path contains separators.
	b, _ := json.Marshal([]string{v.id, v.episode, v.podcast, v.folder, v.final, v.stage, v.mode, v.sourceKind, v.sourceRef, v.authority, v.expected, v.origin, v.oldRaw, v.raw, strconv.FormatInt(v.expectedSize, 10), v.hash, strconv.FormatInt(v.size, 10), v.stageID.mount, v.stageID.device, v.stageID.inode, v.parent.mount, v.parent.device, v.parent.inode, strconv.FormatInt(v.source, 10), strconv.FormatInt(v.generation, 10), v.expires, v.old.mount, v.old.device, v.old.inode, v.oldHash, strconv.FormatInt(v.oldSize, 10), token})
	return catalogueDigest(b)
}
func validRepairFile(ctx context.Context, f *intentFile, id intentIdentity, h string, size int64, links uint64) bool {
	if !f.matches(id) || f.size != size || f.links != links || f.mode != 0640 {
		return false
	}
	actual, e := digestIntentFile(ctx, f)
	return e == nil && actual == h
}
func holdRepair(ctx context.Context, r *archiveRoots, id, reason string) error {
	e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET held_reason=? WHERE txn_id=? AND kind='repair' AND held_reason IS NULL`, reason, id))
	})
	if e != nil {
		return e
	}
	return errRepairHeld
}
func repairRawAbsent(r *archiveRoots, v repairIntent) bool {
	f, e := inspectIntentFile(r.staging, v.id+".raw")
	defer f.close()
	return e == nil && f == nil && v.rawID.inode == ""
}
func repairExpiry(v repairIntent, now time.Time) bool {
	expires, e := time.Parse(time.RFC3339Nano, v.expires)
	return e == nil && now.Before(expires) && !now.Before(expires.Add(-repairPreviewLifetime))
}

// Validate archived ownership, provenance, privacy, and generation without
// rejecting this repair's own intent. No other intent may exist for the row.
func repairBaseline(ctx context.Context, c *catalogue, v repairIntent) error {
	return repairBaselineFor(ctx, c, v, false)
}

func repairBaselineFor(ctx context.Context, c *catalogue, v repairIntent, alreadyPublished bool) error {
	hash, size, origin, raw := v.expected, v.expectedSize, v.origin, v.oldRaw
	if v.phase == "published_cleanup" && repairReplacement(v.mode) {
		hash, size, origin, raw = v.hash, v.size, "approved_replacement", v.raw
	}
	return c.read(ctx, func(conn *sql.Conn) error {
		var valid bool
		e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.podcast_id=e.podcast_id AND n.reason='owned' WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived' AND e.final_sha256=? AND e.final_size=? AND e.hash_origin=? AND e.raw_sha256=? AND e.format=? AND (e.tag_status=? OR (? AND e.format='mp3' AND e.tag_status='verified')) AND e.error_code IS NULL AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict') AND ((SELECT user_version FROM pragma_user_version)>=4 OR e.locator_history_unknown=0) AND ((SELECT user_version FROM pragma_user_version)>=4 OR NOT EXISTS(SELECT 1 FROM episodes u WHERE u.podcast_id=e.podcast_id AND u.locator_history_unknown=1)) AND p.held_reason IS NULL AND ((SELECT user_version FROM pragma_user_version)>=4 OR (p.metadata_history_unknown=0 AND p.index_history_unknown=0)) AND (? OR (p.source_generation=? AND p.generation=?)) AND n.exact_name=? AND NOT EXISTS(SELECT 1 FROM folder_aliases f WHERE f.claim_key=p.folder_claim_key) AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=e.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key)))`, v.episode, v.podcast, hash, size, origin, raw, v.format, v.tag, c.version >= 4 && repairReplacement(v.mode) && v.phase != "published_cleanup" && v.tag == "passthrough", alreadyPublished && c.version >= 4, v.source, v.generation, v.final).Scan(&valid)
		if e != nil {
			return e
		}
		if !valid {
			return errRepairHeld
		}
		return nil
	})
}

func confirmMissingRepair(ctx context.Context, r *archiveRoots, podcast, episode, id, token string, fault acquisitionFault) error {
	return confirmExactRepair(ctx, r, podcast, episode, id, token, "missing-exact", qualifiedRepairExchange, fault)
}
func confirmExactRepair(ctx context.Context, r *archiveRoots, podcast, episode, id, token, mode string, qualify exchangeQualification, fault acquisitionFault) error {
	return confirmRepair(ctx, r, podcast, episode, id, token, mode, localRepairAuthority(), qualify, fault)
}
func confirmRepair(ctx context.Context, r *archiveRoots, podcast, episode, id, token, mode, authority string, qualify exchangeQualification, fault acquisitionFault) (result error) {
	if !validRootBinding(id) || !validRootBinding(token) {
		return errSettings
	}
	configRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		return e
	}
	defer configRelease()
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	v, e := loadRepair(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if v.podcast != podcast || v.episode != episode || v.hold != "" || v.mode != mode || v.phase != "repair_preview" || v.authority != authority || !repairExpiry(v, time.Now()) || subtle.ConstantTimeCompare([]byte(v.token), []byte(repairTokenDigest(v, token))) != 1 || !validRepairCandidate(v) {
		return errRepairHeld
	}
	if !repairRawAbsent(r, v) {
		return errRepairHeld
	}
	if e = repairBaseline(ctx, r.catalogue, v); e != nil {
		return e
	}
	if v.sourceKind == "upstream" {
		_, ref, check := loadUpstreamRepairJob(ctx, r.catalogue, podcast, episode)
		if check != nil || ref != v.sourceRef {
			return errRepairHeld
		}
	}
	d, _, e := repairOwnedDir(ctx, r, v.folder, v.podcast, v.protected, v.parent)
	if e != nil {
		return e
	}
	defer d.Close()
	if repairDamaged(mode) && (qualify == nil || qualify(r.staging, d) != nil) {
		return errRepairUnsupported
	}
	state, stage, final, e := inspectRepairTopology(ctx, r, d, v)
	defer stage.close()
	defer final.close()
	if e != nil || state != "pre" {
		return errRepairHeld
	}
	if final != nil {
		if e = final.file.Sync(); e != nil {
			return e
		}
	}
	if e = errors.Join(stage.file.Sync(), r.staging.Sync(), d.Sync()); e != nil {
		return e
	}

	if !repairExpiry(v, time.Now()) || ctx.Err() != nil {
		return errRepairHeld
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET phase='repair_approved',approved_sha256=prepared_sha256,confirmation_fingerprint=preview_token_sha256 WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND preview_token_sha256=? AND held_reason IS NULL`, id, v.token))
	})
	if e != nil {
		return e
	}
	defer func() {
		if result != nil {
			if fault == nil && markOperationalJournal(ctx, r, id) {
				return
			}
			current, e := loadRepair(ctx, r.catalogue, id)
			if !errors.Is(e, sql.ErrNoRows) && (e != nil || current.hold == "") {
				r.catalogue.requireRecovery()
			}
		}
	}()
	if e = tripAcquisition(fault, "after-repair-approval"); e != nil {
		return e
	}
	return finishExactRepair(ctx, r, id, qualify, fault)
}

func recoverRepair(ctx context.Context, r *archiveRoots, id string) error {
	return recoverRepairWithQualification(ctx, r, id, qualifiedRepairExchange)
}
func recoverRepairWithQualification(ctx context.Context, r *archiveRoots, id string, qualify exchangeQualification) error {
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	v, e := loadRepair(ctx, r.catalogue, id)
	if e != nil {
		return e
	}
	if v.hold != "" {
		return nil
	}
	if v.phase == "repair_cancel_cleanup" {
		return finishRepairCancellation(ctx, r, v, nil)
	}
	if v.phase == "repair_preview" {
		if v.hash == "" && v.token == "" && v.expires == "" {
			return beginRepairCancellation(ctx, r, v, r.catalogue.version >= 4, nil)
		}
		expires, parseErr := time.Parse(time.RFC3339Nano, v.expires)
		now := time.Now()
		if parseErr != nil || !repairRawAbsent(r, v) || !validRepairCandidate(v) || v.token == "" || now.Before(expires.Add(-repairPreviewLifetime)) {
			return holdRepair(ctx, r, id, "repair-preview-invalid")
		}
		if !now.Before(expires) {
			return cancelRepairPreview(ctx, r, v)
		}
		s, e := inspectIntentFile(r.staging, v.stage)
		valid := e == nil && validRepairFile(ctx, s, v.stageID, v.hash, v.size, 1)
		s.close()
		if valid {
			return nil
		}
		return holdRepair(ctx, r, id, "repair-preview-identity-changed")
	}

	return finishExactRepair(ctx, r, id, qualify, nil)
}

// Existing poll coordinator may expire unapproved candidates only. No repair
// publication is scheduled. Approval expiry is checked independently of this
// cleanup; a busy writer can defer the private cleanup to another poll.
func expireRepairPreviews(ctx context.Context, r *archiveRoots, now time.Time) error {
	if e := expireCompanionBlobPreviews(ctx, r.catalogue, now); e != nil {
		return e
	}
	type entry struct{ id, podcast string }
	var rowsToExpire []entry
	e := r.catalogue.read(ctx, func(conn *sql.Conn) error {
		rows, e := conn.QueryContext(ctx, `SELECT i.txn_id,e.podcast_id FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE i.kind='repair' AND i.phase='repair_preview' AND i.held_reason IS NULL AND julianday(i.preview_expires_at)<=julianday(?) ORDER BY i.preview_expires_at LIMIT 2`, now.UTC().Format(time.RFC3339Nano))
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var a entry
			if e = rows.Scan(&a.id, &a.podcast); e != nil {
				return e
			}
			rowsToExpire = append(rowsToExpire, a)
		}
		return rows.Err()
	})
	if e != nil {
		return e
	}
	for _, a := range rowsToExpire {
		unlock, ok := tryLockPodcast(a.podcast)
		if !ok {
			continue
		}
		v, e := loadRepair(ctx, r.catalogue, a.id)
		if e == nil && v.phase == "repair_preview" && v.hold == "" {
			expiry, parse := time.Parse(time.RFC3339Nano, v.expires)
			if parse == nil && !now.Before(expiry) {
				e = cancelRepairPreview(ctx, r, v)
			}
			if e != nil && !markOperationalJournal(ctx, r, a.id) {
				current, check := loadRepair(ctx, r.catalogue, a.id)
				if !errors.Is(check, sql.ErrNoRows) && (check != nil || current.hold == "") {
					r.catalogue.requireRecovery()
				}
			}
		}
		unlock()
		if e != nil && !errors.Is(e, errRepairHeld) {
			return e
		}
	}
	return nil
}

func runLocalRepair(ctx context.Context, r *archiveRoots, client HTTPClient, podcast string, req localRequest) (repairReport, error) {
	if !validRootBinding(req.Episode) {
		return repairReport{}, errSettings
	}
	root := os.Getenv("REPAIR_BACKUP_DIR")
	source := req.RepairSource
	if source == "" {
		source = "backup"
	}
	if source != "backup" && source != "upstream" {
		return repairReport{}, errSettings
	}
	mode := req.RepairMode
	if mode == "" {
		mode = "missing-exact"
	}
	if !validRepairMode(mode) {
		return repairReport{}, errSettings
	}
	switch req.Action {
	case "repair-plan":
		unlock, ok := tryLockPodcast(podcast)
		if !ok {
			return repairReport{}, errWriterBusy
		}
		defer unlock()
		report, e := planRepair(ctx, r, podcast, req.Episode, root, mode, source, qualifiedRepairExchange)
		return report, e
	case "repair-preview":
		return previewRepair(ctx, r, podcast, req.Episode, root, mode, source, localRepairAuthority(), scopedClient(ctx, client, newPassBudget(anchorDir(r.media))), qualifiedRepairExchange, nil)
	case "repair-confirm":
		if !req.Confirm {
			return repairReport{}, errSettings
		}
		e := confirmRepair(ctx, r, podcast, req.Episode, req.Transaction, req.Token, mode, localRepairAuthority(), qualifiedRepairExchange, nil)
		if e != nil {
			return repairReport{}, e
		}
		status := "restored"
		if repairReplacement(mode) {
			status = "replaced"
		}
		return repairReport{Episode: req.Episode, Status: status, Transaction: req.Transaction, Mode: mode}, nil
	case "repair-cancel":
		unlock, ok := tryLockPodcast(podcast)
		if !ok {
			return repairReport{}, errWriterBusy
		}
		defer unlock()
		v, e := loadRepair(ctx, r.catalogue, req.Transaction)
		if e != nil {
			return repairReport{}, e
		}
		if v.podcast != podcast || v.episode != req.Episode || v.authority != localRepairAuthority() {
			return repairReport{}, errRepairHeld
		}
		if e = cancelRepairPreview(ctx, r, v); e != nil {
			return repairReport{}, e
		}
		return repairReport{Episode: req.Episode, Status: "cancelled", Transaction: req.Transaction}, nil
	}
	return repairReport{}, errSettings
}
