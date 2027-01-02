package podcairn

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// The publisher's current file cannot replace a damaged original.
var (
	errReplacementSame   = fmt.Errorf("the publisher offers the same file: %w", errMediaHeld)
	errReplacementFormat = fmt.Errorf("the publisher offers another audio format: %w", errMediaHeld)
)

// explainReplacement turns such an answer into a finished report: the search
// was done and changed nothing. Any other error remains one.
func explainReplacement(c *catalogue, report *repairReport, e error) error {
	if e == nil || c.recoveryRequired() || report.Mode != repairDefective && report.Status != "upstream-unavailable" && report.Status != "unreadable" {
		return e
	}
	switch {
	case report.Status == "unreadable" && !errors.Is(e, errRepairHeld):
		return e
	case report.Status == "unreadable" && repairDamaged(report.Mode):
		report.Note = "The stored file can’t be read, so nobody can tell what is wrong with it. To put a good file in its place, choose “The file is missing or can’t be read”."
	case report.Status == "unreadable":
		report.Note = "PodCairn can’t read the stored file, but the disk reports no read error. Check the owner and the permissions of the file and its folder."
	case report.Status == "upstream-unavailable" && report.Note != "":
	case errors.Is(e, errReplacementSame):
		report.Status, report.Note = "same-file", "The publisher still offers exactly the same file."
	case errors.Is(e, errReplacementFormat):
		report.Status, report.Note = "other-format", "The publisher now offers this episode in another audio format. The file name of an archived episode stays, so this version can’t replace it."
	case errors.Is(e, errMediaLength):
		report.Status, report.Note = "incomplete-transfer", "The publisher’s server did not show that the file arrived completely, so it can’t replace the stored one. You can try again later."
	case errors.Is(e, errMediaHeld):
		report.Status, report.Note = "not-healthy", "The publisher’s current file did not pass every check either, so it can’t replace the stored one."
	case errors.Is(e, errRepairUnsupported):
		report.Note = "The media folder’s file system can’t exchange two files safely. Use a local disk with a supported file system."
	case report.Status == "missing" || report.Status == "mismatch":
		report.Note = "The stored file is missing, or it is no longer the one that was archived. Repair that first."
	case report.Status == "healthy":
		report.Note = "The stored file passed every check, so it is not replaced."
	default:
		return e
	}
	report.Note += " Nothing was changed."
	report.Token = ""
	return nil
}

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
	Note          string `json:"note,omitempty"`
	Unreadable    bool   `json:"sets_unreadable_aside,omitempty"`
}

type repairIntent struct {
	expires sql.NullInt64
	acquisitionIntent
	mode, sourceKind, sourceRef, authority, token, approved, fingerprint, expected, origin string
	expectedSize, reserved                                                                 int64
	parent, old                                                                            intentIdentity
	oldHash                                                                                string
	oldSize                                                                                int64
	rawRemoval                                                                             bool
	stageStamp                                                                             string
	aside                                                                                  asideFile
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

// repairDefective replaces an intact private original whose audio the publisher
// already delivered damaged. Only a version that passes every check may do so.
const repairDefective = "defective-replacement"

// repairDamaged tells whether there is a file to exchange.
func repairDamaged(mode string) bool {
	return mode == "damaged-exact" || mode == "damaged-replacement" || mode == repairDefective
}
func repairReplacement(mode string) bool {
	return mode == "missing-replacement" || mode == "damaged-replacement" || mode == repairDefective
}
func validRepairMode(mode string) bool {
	return mode == "missing-exact" || mode == "damaged-exact" || repairReplacement(mode)
}
func validRepairCandidate(v repairIntent) bool {
	if !validRepairMode(v.mode) || !validRepairAuthority(v.authority) || v.hash == "" || v.size <= 0 || v.size > v.reserved || v.rawID.inode != "" || !validQualifiedMedia(v.format, v.final) {
		return false
	}
	if v.sourceKind != "backup" && v.sourceKind != "upstream" {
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
		return conn.QueryRowContext(ctx, `SELECT coalesce(i.repair_mode,''),coalesce(i.repair_source_kind,''),coalesce(i.repair_source_ref,''),coalesce(i.repair_authority,''),coalesce(i.preview_token_sha256,''),i.preview_expires_at,coalesce(i.approved_sha256,''),coalesce(i.confirmation_fingerprint,''),coalesce(i.expected_old_sha256,''),coalesce(i.expected_old_size,0),i.reserved_bytes,coalesce(i.target_dir_mount,''),coalesce(i.target_dir_device,''),coalesce(i.target_dir_inode,''),coalesce(i.expected_old_origin,''),coalesce(i.old_mount,''),coalesce(i.old_device,''),coalesce(i.old_inode,''),coalesce(i.damaged_sha256,''),coalesce(i.damaged_size,0),i.phase='repair_preview' AND i.cancel_raw_sha256 IS NOT NULL,coalesce(i.cancel_stage_stamp,'') FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE i.txn_id=? AND i.kind='repair'`, id).Scan(&v.mode, &v.sourceKind, &v.sourceRef, &v.authority, &v.token, &v.expires, &v.approved, &v.fingerprint, &v.expected, &v.expectedSize, &v.reserved, &v.parent.mount, &v.parent.device, &v.parent.inode, &v.origin, &v.old.mount, &v.old.device, &v.old.inode, &v.oldHash, &v.oldSize, &v.rawRemoval, &v.stageStamp)
	})
	v.authority, v.aside = splitAside(v.authority)
	return v, e
}

func repairDirIdentity(d *os.File) (intentIdentity, error) {
	var st unix.Stat_t
	m, e := mountIdentity(d)
	if e != nil || unix.Fstat(int(d.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || !serviceOwned(st) || !noExtendedACL(int(d.Fd()), true) {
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
	if e != nil || !r.permissions.directory(r.media) || !r.permissions.directory(d) || want.inode != "" && id != want {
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
	m, digest, e := readBackupManifest(ctx, b)
	if e != nil || m.ArchiveID != r.id {
		m.close()
		return nil, st, "", errRepairHeld
	}
	defer m.close()
	relative := v.folder + "/" + v.name
	if v.protected {
		relative = archivePrivate + "/" + protectedFolder(v.podcast) + "/" + v.name
	}
	entry, ok, e := m.Trees["media"].entry(ctx, relative)
	if e != nil || !ok || entry.Kind != "file" || entry.Alias != "" || entry.Links != 1 || entry.Size != v.size || entry.Mode != r.permissions.fileMode(v.protected) || entry.SHA256 != v.hash || ctx.Err() != nil {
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
	if unix.Fstatat(int(d.Fd()), v.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != v.size || !serviceOwned(st) || st.Mode&07777 != r.permissions.fileMode(v.protected) {
		d.Close()
		return nil, st, "", errRepairHeld
	}
	return d, st, digest, nil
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
		e := conn.QueryRowContext(ctx, `SELECT coalesce(e.format,'') FROM episodes e WHERE e.episode_id=? AND e.podcast_id=?`, episode, podcast).Scan(&v.format)
		if e != nil {
			return e
		}
		if !validQualifiedMedia(v.format, v.name) {
			v.held = true
		}
		return nil
	})
	return v, e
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
	report.Unreadable = old.aside.set()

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

type repairPreviewRequest struct {
	podcast, episode, backupRoot string
	mode, sourceKind, authority  string
}

// Preview reserves disk before taking the podcast lock, then reserves a
// durable intent before any stage creation. The caller owns the archive roots.
func prepareRepairPreview(ctx context.Context, r *archiveRoots, req repairPreviewRequest, client HTTPClient, qualify exchangeQualification, fault acquisitionFault) (report repairReport, result error) {
	podcast, episode := req.podcast, req.episode
	requestedMode, sourceKind, authority := req.mode, req.sourceKind, req.authority
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	if !validRepairAuthority(authority) || !validRepairMode(requestedMode) || sourceKind != "backup" && sourceKind != "upstream" || sourceKind == "backup" && repairReplacement(requestedMode) {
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
	initialTarget, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return report, e
	}
	if initialTarget.held || initialTarget.size <= 0 || initialTarget.size > maxEpisodeBytes {
		return report, errRepairHeld
	}
	reserved, disk := initialTarget.size, initialTarget.size
	if sourceKind == "upstream" {
		reserved = maxEpisodeBytes
		disk = 2*maxEpisodeBytes + 1
	}
	release, e := reserveArchiveDisk(ctx, r, r.staging, disk)
	if e != nil {
		return report, e
	}
	defer release()
	configRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		release()
		return report, recordArchiveDiskError(ctx, r, e)
	}
	defer configRelease()
	unlock, ok := claimPodcast(ctx, podcast)
	if !ok {
		return report, errWriterBusy
	}
	defer unlock()
	target, e := loadRepairTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return report, e
	}
	if target != initialTarget {
		return report, errRepairHeld
	}
	report = repairReport{Episode: episode, Path: target.folder + "/" + target.name, Expected: target.hash, Size: target.size, Status: "held", Source: sourceKind, Mode: requestedMode}
	d, old, status, e := observeRepairTarget(ctx, r, target, requestedMode, qualify)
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
	report.Unreadable = old.aside.set()

	var bd *os.File
	var bs unix.Stat_t
	var source string
	var job catalogueJob
	if sourceKind == "backup" {
		bd, bs, source, e = repairBackupEntry(ctx, r, req.backupRoot, target)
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
		if job.generation != target.generation {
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

		count, total, e = companionRepairReservations(ctx, tx)

		if e != nil {
			return e
		}
		if count >= 2 || total > maxRepairReservationBytes-reserved {
			return errBudget
		}
		if e := exactlyOne(tx.ExecContext(ctx, `INSERT INTO intents(txn_id,episode_id,kind,phase,source_generation,generation,staged_basename,final_name,expected_old_sha256,expected_old_size,expected_old_origin,reserved_bytes,repair_mode,repair_source_kind,repair_source_ref,repair_authority,target_dir_mount,target_dir_device,target_dir_inode,old_mount,old_device,old_inode,damaged_sha256,damaged_size) SELECT ?,e.episode_id,'repair','repair_preview',p.source_generation,p.generation,?,n.exact_name,e.final_sha256,e.final_size,e.hash_origin,?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),? FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived' AND e.final_sha256=? AND e.final_size=? AND p.generation=? AND e.error_code IS NULL AND p.held_reason IS NULL AND e.format=?`, id, id+".mp3", reserved, requestedMode, sourceKind, source, authority+old.aside.String(), parent.mount, parent.device, parent.inode, old.id.mount, old.id.device, old.id.inode, old.hash, report.ObservedSize, episode, podcast, target.hash, target.size, target.generation, target.format)); e != nil {
			return e
		}
		if job.selectedAlternate != "" {
			if _, e := tx.ExecContext(ctx, `INSERT INTO repair_alternate_sources(txn_id,locator,source_generation) VALUES(?,?,?)`, id, job.selectedAlternate, job.source); e != nil {
				return e
			}
		}
		return exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET verification_status=?,checked_at=? WHERE episode_id=? AND phase='archived'`, status, time.Now().UnixMilli(), episode))
	})
	if e != nil {
		return report, e
	}
	// From this point the durable intent owns cleanup. Do not remove scratch
	// on an interruption or an uncertain catalogue outcome.
	// Failure after a durable intent cannot make the service continue blindly.
	// Startup will preserve partial/unproved candidates or safely expire a
	// completed preview. This also covers an uncertain database commit.
	defer func() {
		if result != nil {
			// A failed candidate never grants publication authority. Resolve an
			// positively owned private partial, or hold uncertain scratch.
			if !interrupted && !r.catalogue.recoveryRequired() {
				cleanupCtx, stop := context.WithTimeout(recording(ctx), verificationTimeout)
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
	// Receive and qualify the complete candidate under the reserved identity.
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
		// One missing recording says nothing about the others.
		var missing *mediaHTTPFailure
		if !interrupted && !r.catalogue.recoveryRequired() && !(errors.As(e, &missing) && answerCause(missing.status) == causeGone) {
			e = nativeUpstreamOutcome(ctx, r.catalogue, podcast, "media", e, time.Now())
		}
		if e != nil {
			return report, e
		}
		if requestedMode == repairDefective && rawHash == target.hash {
			return report, errReplacementSame
		}
		if rawHash == target.hash && rawSize == target.size {
			job.transfer = transferFramed // the archived bytes prove themselves
		} else if job.transfer == transferUnproven {
			return report, errMediaLength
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
	if sourceKind == "backup" {
		h, e = hashInventoryFile(ctx, bd, target.name, bs, f)
		if e != nil || h != target.hash {
			return report, errRepairHeld
		}
	} else {
		job.allowProtected = target.protected && requestedMode != repairDefective
		if requestedMode == repairDefective {
			job.reserved = "" // recognise any format, and compare it below
		}
		ctx := r.withPictureResults(ctx, podcast)
		qualified, qualErr := qualifyCatalogueMedia(ctx, f, raw, rawSize, declared, job, fault)
		e = qualErr
		if e != nil {
			return report, e
		}
		qualified, e = qualifyDecodedCandidate(ctx, r.staging, name, f, qualified, job.allowProtected)
		if e != nil {
			return report, e
		}
		if requestedMode == repairDefective && qualified.format != target.format {
			return report, errReplacementFormat
		}
		if qualified.protected && !target.protected || qualified.format != target.format {
			return report, errMediaHeld
		}
		if e = raw.Close(); e != nil {
			return report, e
		}
	}
	// Synchronize the staged bytes before proving their final identity.
	if e = f.Chmod(os.FileMode(r.permissions.fileMode(target.protected))); e != nil {
		return report, e
	}
	if e = errors.Join(f.Sync(), f.Close(), r.staging.Sync()); e != nil {
		return report, e
	}
	if e = tripAcquisition(fault, "after-preview-sync"); e != nil {
		return report, e
	}
	fresh, e := inspectIntentFile(r.staging, name)
	if e != nil || !fresh.matches(st.id) || fresh.links != 1 || fresh.mode != r.permissions.fileMode(target.protected) || fresh.size <= 0 || fresh.size > reserved {
		fresh.close()
		return report, errRepairHeld
	}
	candidateSize := fresh.size
	h, e = digestIntentFile(ctx, fresh)
	fresh.close()
	if e != nil {
		return report, e
	}
	// The staged candidate is an original-byte copy of the downloaded raw.
	if sourceKind == "upstream" && h != rawHash {
		return report, errMediaHeld
	}
	equal := h == target.hash && candidateSize == target.size
	if sourceKind == "backup" && !equal {
		return report, errRepairHeld
	}
	// A non-identical candidate requires a distinct replacement confirmation.
	// The preview never silently substitutes it under an exact approval.
	var candidateMode string
	if requestedMode == repairDefective {
		candidateMode = repairDefective
	} else if repairDamaged(requestedMode) {
		candidateMode = "damaged-exact"
		if !equal {
			candidateMode = "damaged-replacement"
		}
	} else {
		candidateMode = "missing-exact"
		if !equal {
			candidateMode = "missing-replacement"
		}
	}
	report.Mode = candidateMode
	// Do not issue approval for a candidate whose target has changed.
	current, nowOld, _, e := observeRepairTarget(ctx, r, target, candidateMode, qualify)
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
		if present, check := checkRepairScratch(ctx, r, repairScratch{name: name, id: st.id, proof: repairScratchProof{h, candidateSize, r.permissions.fileMode(target.protected), ready.stageStamp}}); check != nil || !present {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, errRepairHeld
		}
	}
	expires := time.Now().Add(repairPreviewLifetime).UnixMilli()
	ready.hash = h
	ready.size = candidateSize
	ready.mode = candidateMode
	ready.expires = sql.NullInt64{Int64: expires, Valid: true}
	fingerprint := repairTokenDigest(ready, token)
	// The ready transition consumes the raw-removal proof and clears the
	// raw identity in the very same commit that makes confirmation possible.
	e = recordRepair(ctx, func(ctx context.Context) error {
		// A new occupant must not be mistaken for the already removed raw.
		if sourceKind == "upstream" {
			raw, e := inspectIntentFile(r.staging, id+".raw")
			raw.close()
			if e != nil || raw != nil {
				return errRepairHeld
			}
		}
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			if e := exactlyOne(tx.ExecContext(ctx, `UPDATE intents SET repair_mode=?,prepared_sha256=?,prepared_size=?,prepared_format=?,preview_expires_at=?,preview_token_sha256=?,raw_mount=NULL,raw_device=NULL,raw_inode=NULL,cancel_stage_sha256=NULL,cancel_stage_size=NULL,cancel_stage_mode=NULL,cancel_stage_stamp=NULL,cancel_raw_sha256=NULL,cancel_raw_size=NULL,cancel_raw_stamp=NULL WHERE txn_id=? AND kind='repair' AND phase='repair_preview' AND stage_inode=? AND held_reason IS NULL AND prepared_sha256 IS NULL AND ((repair_source_kind='backup' AND raw_inode IS NULL AND cancel_raw_sha256 IS NULL) OR (repair_source_kind='upstream' AND raw_inode IS NOT NULL AND cancel_raw_sha256=? AND cancel_raw_size=? AND cancel_stage_sha256=? AND cancel_stage_size=?))`, candidateMode, h, candidateSize, target.format, expires, fingerprint, id, st.id.inode, rawHash, rawSize, h, candidateSize)); e != nil {
				return e
			}
			if !equal {
				// Beside that of the archived file until the owner decides.
				if e := forgetOtherReceipts(ctx, tx, episode); e != nil {
					return e
				}
				if e := recordMediaReceipt(ctx, tx, episode, h, job.receipt); e != nil {
					return e
				}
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
	report.Expires = time.UnixMilli(expires).UTC().Format(time.RFC3339Nano)
	return report, nil
}

type exchangeQualification func(*os.File, *os.File) error

func qualifiedRepairExchange(stage, target *os.File) error {
	a, e := mountIdentity(stage)
	b, e2 := mountIdentity(target)
	var x, y unix.Statfs_t
	if e != nil || e2 != nil || a != b || unix.Fstatfs(int(stage.Fd()), &x) != nil || unix.Fstatfs(int(target.Fd()), &y) != nil || x.Type != y.Type || !supportedFilesystem(x.Type) || checkSameVolume(stage, target) != nil {
		return errRepairUnsupported
	}
	return nil
}

type damagedEvidence struct {
	id    intentIdentity
	hash  string
	size  int64
	aside asideFile // of a file the disk can't read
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
	want := "missing"
	if mode == repairDefective {
		want = "verified"
	} else if repairDamaged(mode) {
		want = "mismatch"
	}
	if mode == repairDefective && !v.protected {
		status = "healthy"
	}
	unreadable := status == "unreadable" && !repairDamaged(mode)
	if status != want && !unreadable {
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
	if unreadable {
		if f == nil || f.links != 1 || f.mode != r.permissions.fileMode(v.protected) || !diskRefuses(ctx, f) {
			return fail(status, errRepairHeld)
		}
		old.aside = asideOf(f)
	} else if !repairDamaged(mode) {
		if f != nil {
			return fail("held", errRepairHeld)
		}
	} else {
		if qualify == nil || qualify(r.staging, d) != nil {
			return fail("exchange-unqualified", errRepairUnsupported)
		}
		if f == nil || f.mode != r.permissions.fileMode(v.protected) || f.links != 1 {
			return fail("held", errRepairHeld)
		}
		h, e := digestIntentFile(ctx, f)
		if e != nil || (h == v.hash && f.size == v.size) != (mode == repairDefective) {
			return fail("held", errRepairHeld)
		}
		old = damagedEvidence{id: f.id, hash: h, size: f.size}
		named, e := inspectIntentFile(d, v.name)
		if e != nil || !validRepairFile(ctx, named, old.id, old.hash, old.size, 1, r.permissions.fileMode(v.protected)) {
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
	fields := []string{v.id, v.episode, v.podcast, v.folder, v.final, v.stage, v.mode, v.sourceKind, v.sourceRef, v.authority, v.expected, v.origin, strconv.FormatInt(v.expectedSize, 10), v.hash, strconv.FormatInt(v.size, 10), v.stageID.mount, v.stageID.device, v.stageID.inode, v.parent.mount, v.parent.device, v.parent.inode, strconv.FormatInt(v.source, 10), strconv.FormatInt(v.generation, 10), strconv.FormatInt(v.expires.Int64, 10), v.old.mount, v.old.device, v.old.inode, v.oldHash, strconv.FormatInt(v.oldSize, 10), token}
	if v.aside.set() {
		fields = append(fields, v.aside.String())
	}
	b, _ := json.Marshal(fields)
	return catalogueDigest(b)
}
func validRepairFile(ctx context.Context, f *intentFile, id intentIdentity, h string, size int64, links uint64, mode uint32) bool {
	if !f.matches(id) || f.size != size || f.links != links || f.mode != mode {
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
	return repairExpiryValid(v.expires, now)
}

// Validate archived ownership, provenance, privacy, and generation without
// rejecting this repair's own intent. No other intent may exist for the row.
func repairBaseline(ctx context.Context, c *catalogue, v repairIntent) error {
	return repairBaselineFor(ctx, c, v, false)
}

func repairBaselineFor(ctx context.Context, c *catalogue, v repairIntent, alreadyPublished bool) error {
	hash, size, origin := v.expected, v.expectedSize, v.origin
	if v.phase == "published_cleanup" && repairReplacement(v.mode) {
		hash, size, origin = v.hash, v.size, "approved_replacement"
	}
	return c.read(ctx, func(conn *sql.Conn) error {
		var valid bool
		e := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id JOIN path_claims n ON n.episode_id=e.episode_id AND n.podcast_id=e.podcast_id AND n.reason='owned' WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived' AND e.final_sha256=? AND e.final_size=? AND e.hash_origin=? AND e.format=? AND e.error_code IS NULL AND NOT EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict') AND p.held_reason IS NULL AND (? OR (p.source_generation=? AND p.generation=?)) AND n.exact_name=? AND NOT EXISTS(SELECT 1 FROM folder_aliases f WHERE f.claim_key=p.folder_claim_key) AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=e.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key)))`, v.episode, v.podcast, hash, size, origin, v.format, alreadyPublished, v.source, v.generation, v.final).Scan(&valid)
		if e != nil {
			return e
		}
		if !valid {
			return errRepairHeld
		}
		return nil
	})
}

func confirmRepair(ctx context.Context, r *archiveRoots, podcast, episode, id, token, mode, authority string, qualify exchangeQualification, fault acquisitionFault) (result error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	if !validRootBinding(id) || !validRootBinding(token) {
		return errSettings
	}
	configRelease, e := reserveArchiveDisk(ctx, r, r.config, 64<<20)
	if e != nil {
		return e
	}
	defer configRelease()
	unlock, ok := claimPodcast(ctx, podcast)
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
	// An approval covers only what its preview showed: no file, or this one.
	if want := map[bool]string{false: "pre", true: "unreadable"}[v.aside.set()]; e != nil || state != want {
		return errRepairHeld
	}
	if final != nil && state == "pre" {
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
			current, e := loadRepair(recording(ctx), r.catalogue, id)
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

// finishReplacement lets a healthy replacement leave private storage, and with
// it the repaired copy of the old file. The podcast can be in use for a moment;
// what does not succeed at all now is left to the next sweep.
func finishReplacement(ctx context.Context, r *archiveRoots, episode, mode string) {
	if mode != repairDefective {
		return
	}
	for range 5 {
		if !examineStoredOriginal(ctx, r, episode) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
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
		if v.hash == "" && v.token == "" && !v.expires.Valid {
			return beginRepairCancellation(ctx, r, v, true, nil)
		}
		expires := catalogueTime(v.expires)
		now := time.Now()
		if !v.expires.Valid || !repairRawAbsent(r, v) || !validRepairCandidate(v) || v.token == "" || now.Before(expires.Add(-repairPreviewLifetime)) {
			return holdRepair(ctx, r, id, "repair-preview-invalid")
		}
		if !now.Before(expires) {
			return cancelRepairPreview(ctx, r, v)
		}
		s, e := inspectIntentFile(r.staging, v.stage)
		valid := e == nil && validRepairFile(ctx, s, v.stageID, v.hash, v.size, 1, r.permissions.fileMode(v.protected))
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
		rows, e := conn.QueryContext(ctx, `SELECT i.txn_id,e.podcast_id FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE i.kind='repair' AND i.phase='repair_preview' AND i.held_reason IS NULL AND i.preview_expires_at<=? ORDER BY i.preview_expires_at LIMIT 64`, now.UnixMilli())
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
	var result error
	for _, a := range rowsToExpire {
		unlock, ok := tryLockPodcast(a.podcast)
		if !ok {
			continue
		}
		v, e := loadRepair(ctx, r.catalogue, a.id)
		if e == nil && v.phase == "repair_preview" && v.hold == "" {
			if v.expires.Valid && !now.Before(catalogueTime(v.expires)) {
				e = cancelRepairPreview(ctx, r, v)
			}
			if e != nil && !markOperationalJournal(ctx, r, a.id) {
				current, check := loadRepair(recording(ctx), r.catalogue, a.id)
				if !errors.Is(check, sql.ErrNoRows) && (check != nil || current.hold == "") {
					r.catalogue.requireRecovery()
				}
			}
		}
		unlock()
		if e != nil && !errors.Is(e, errRepairHeld) {
			if ctx.Err() != nil || r.catalogue.recoveryRequired() {
				return e
			}
			slog.Warn("an expired repair preview could not be removed", "reason", failureReason(e), "podcast", publicID(a.podcast))
			result = errors.Join(result, e)
		}
	}
	return result
}

func runLocalRepair(ctx context.Context, r *archiveRoots, client HTTPClient, podcast string, req localRequest) (repairReport, error) {
	if !validRootBinding(req.Episode) {
		return repairReport{}, errSettings
	}
	root := r.configuration.RepairBackupDir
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
		unlock, ok := claimPodcast(ctx, podcast)
		if !ok {
			return repairReport{}, errWriterBusy
		}
		defer unlock()
		report, e := planRepair(ctx, r, podcast, req.Episode, root, mode, source, qualifiedRepairExchange)
		e = explainReplacement(r.catalogue, &report, e)
		return report, e
	case "repair-preview":
		report, e := prepareRepairPreview(ctx, r, repairPreviewRequest{
			podcast: podcast, episode: req.Episode, backupRoot: root,
			mode: mode, sourceKind: source, authority: localRepairAuthority(),
		}, podcastClient(ctx, r.catalogue, client, newRepairBudget(), podcast), qualifiedRepairExchange, nil)
		e = explainReplacement(r.catalogue, &report, e)
		return report, e
	case "repair-confirm":
		if !req.Confirm {
			return repairReport{}, errSettings
		}
		aside := approvedAside(ctx, r.catalogue, req.Transaction)
		e := confirmRepair(ctx, r, podcast, req.Episode, req.Transaction, req.Token, mode, localRepairAuthority(), qualifiedRepairExchange, nil)
		if e != nil {
			return repairReport{}, e
		}
		finishReplacement(ctx, r, req.Episode, mode)
		status := "restored"
		if repairReplacement(mode) {
			status = "replaced"
		}
		return repairReport{Episode: req.Episode, Status: status, Transaction: req.Transaction, Mode: mode, Note: aside.note(r, req.Transaction)}, nil
	case "repair-cancel":
		unlock, ok := claimPodcast(ctx, podcast)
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
