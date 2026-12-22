package podcairn

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// A portable restore deliberately preserves original journal identities. Only
// explicit offline approval against the original in-flight backup can bind a
// copied journal to a new physical identity. Byte equality alone cannot prove
// that the original transaction owned the backed-up name.
type companionCloneReport struct {
	Kind     string `json:"kind"`
	Subject  string `json:"subject"`
	Phase    string `json:"phase"`
	Manifest string `json:"backup_manifest_sha256"`
	Token    string `json:"confirmation_token,omitempty"`
	Status   string `json:"status"`
}
type cloneProof struct {
	inv        treeInventory
	manifest   string
	identities []string
}

func (p *cloneProof) entry(ctx context.Context, path string) (*inventoryEntry, error) {
	v, ok, e := p.inv.entry(ctx, path)
	if e != nil {
		return nil, e
	}
	if !ok {
		return nil, nil
	}
	return &v, nil
}
func (p *cloneProof) originalID(e *inventoryEntry) intentIdentity {
	if e == nil {
		return intentIdentity{}
	}
	return intentIdentity{strconv.FormatUint(p.inv.Mount, 10), e.Device, e.Inode}
}
func identityParts(id intentIdentity) []string { return []string{id.mount, id.device, id.inode} }
func (p *cloneProof) record(path string, old, new intentIdentity, hash string) {
	p.identities = append(p.identities, path)
	p.identities = append(p.identities, identityParts(old)...)
	p.identities = append(p.identities, identityParts(new)...)
	p.identities = append(p.identities, hash)
}
func (p *cloneProof) directory(ctx context.Context, d *os.File, path string, want intentIdentity) (intentIdentity, error) {
	e, entryErr := p.entry(ctx, path)
	id, err := directoryIdentity(d)
	if entryErr != nil || err != nil || e == nil || e.Kind != "dir" || p.originalID(e) != want || want.inode == "" {
		return intentIdentity{}, errRepairHeld
	}
	var st unix.Stat_t
	if unix.Fstat(int(d.Fd()), &st) != nil || st.Mode&07777 != e.Mode || st.Uid != uint32(os.Geteuid()) {
		return intentIdentity{}, errRepairHeld
	}
	p.record(path, want, id, "")
	return id, nil
}

// Confirm identical presence/absence, independent digest, single-link and
// mode evidence at a selected name in the restored archive. Record both
// physical identities. Original ownership is checked separately by the caller.
func (p *cloneProof) file(ctx context.Context, d *os.File, path, name string) (*inventoryEntry, intentIdentity, error) {
	e, entryErr := p.entry(ctx, path)
	if entryErr != nil {
		return nil, intentIdentity{}, errRepairHeld
	}
	f, err := inspectIntentFile(d, name)
	defer f.close()
	if err != nil {
		return nil, intentIdentity{}, errRepairHeld
	}
	if e == nil {
		if f != nil {
			return nil, intentIdentity{}, errRepairHeld
		}
		p.record(path, intentIdentity{}, intentIdentity{}, "")
		return nil, intentIdentity{}, nil
	}
	if e.Kind != "file" || e.Alias != "" || e.Links != 1 || f == nil || f.links != 1 || f.size != e.Size || uint32(f.mode) != e.Mode || e.Mode != privateFileMode || !privateRegular(f.file) || f.size < 0 || f.size > maxRetainedCompanionBytes+1 {
		return nil, intentIdentity{}, errRepairHeld
	}
	var st unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &st) != nil || st.Uid != uint32(os.Geteuid()) {
		return nil, intentIdentity{}, errRepairHeld
	}
	h, err := hashInventoryFile(ctx, d, name, st, nil)
	if err != nil || h != e.SHA256 {
		return nil, intentIdentity{}, errRepairHeld
	}
	p.record(path, p.originalID(e), f.id, h)
	return e, f.id, nil
}
func cloneExact(e *inventoryEntry, size int64, hash string) bool {
	return e != nil && e.Mode == privateFileMode && e.UID == uint32(os.Geteuid()) && e.GID == uint32(os.Getegid()) && e.Size == size && e.SHA256 == hash
}
func (p *cloneProof) owns(e *inventoryEntry, id intentIdentity) bool {
	return e != nil && id.inode != "" && p.originalID(e) == id
}
func cloneProofDigest(p cloneProof, r *archiveRoots, kind, podcast, subject, phase, authority string) (string, string) {
	// Bind the new approval to this stopped archive, current filesystem
	// observations, source journal and exact verified backup manifest.
	b, _ := json.Marshal(append([]string{r.id, kind, podcast, subject, phase, authority, p.manifest}, p.identities...))
	return catalogueDigest(b), string(b)
}
func runCompanionClone(ctx context.Context, r *archiveRoots, podcast string, req localRequest, qualify exchangeQualification, fault acquisitionFault) (report companionCloneReport, result error) {
	kind := req.RepairMode
	report = companionCloneReport{Kind: kind, Subject: req.Transaction, Status: "held"}
	if kind != "acquisition" && kind != "repair" {
		return report, errSettings
	}
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return report, errWriterBusy
	}
	defer unlock()
	// The operator supplies the original, independently verified in-flight
	// backup, not an arbitrary new backup of the held clone.
	bd, e := externalRoot(r.configuration.RepairBackupDir, r.config, r.media)
	if e != nil {
		return report, e
	}
	defer bd.Close()
	digest, e := currentManifestDigest(ctx, bd)
	if e != nil {
		return report, errRepairHeld
	}
	manifest, e := readBackup(ctx, bd)
	if e != nil || manifest.ArchiveID != r.id {
		manifest.close()
		return report, errRepairHeld
	}
	defer manifest.close()
	again, e := currentManifestDigest(ctx, bd)
	if e != nil || again != digest {
		return report, errRepairHeld
	}
	proof := cloneProof{inv: manifest.Trees["media"], manifest: digest}
	report.Manifest = proof.manifest
	bc, e := openChildDir(bd, "config")
	if e != nil {
		return report, e
	}
	defer bc.Close()
	original, e := openCatalogueMode(ctx, bc, r.id, false, true)
	if e != nil {
		return report, e
	}
	defer original.Close()

	// Recheck the original database against its manifest entry, not simply
	// a valid database opened at the same path after the inventory check.
	dbEntry, e := manifestEntry(ctx, manifest.Trees["config"], catalogueName)
	if e != nil || dbEntry.Kind != "file" || dbEntry.Alias != "" || dbEntry.Links != 1 || dbEntry.Mode != 0600 {
		return report, errRepairHeld
	}
	checkSource := func() error {
		digest, e := upgradeDBDigest(ctx, original.file, dbEntry.Size)
		if e != nil || hex.EncodeToString(digest[:]) != dbEntry.SHA256 || original.checkFile() != nil {
			return errRepairHeld
		}
		return nil
	}
	if e = checkSource(); e != nil {
		return report, e
	}

	// Verify the exact archived journal and original name-to-inode topology.
	target, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return report, e
	}
	defer target.Close()
	prefix := archivePrivate + "/" + protectedFolder(podcast)
	stagePrefix := archivePrivate + "/" + archiveStaging + "/"
	var phase, subject, authority string
	var apply func(*sql.Tx) error
	var finish func() error
	if kind == "acquisition" {
		v, e := loadCompanionFileIntent(ctx, r.catalogue, podcast)
		if e != nil || !v.restored {
			return report, errRepairHeld
		}
		prior, e := loadCompanionFileIntent(ctx, original, podcast)
		if e != nil || prior.restored {
			return report, errRepairHeld
		}
		copyV := v
		copyV.restored = false
		if copyV != prior || req.Transaction != v.stage && (req.Action != "companion-clone-plan" || req.Transaction != "") {
			return report, errRepairHeld
		}
		phase, subject, authority = v.phase, v.stage, v.declaration
		parent, e := proof.directory(ctx, target, prefix, v.dirID)
		if e != nil {
			return report, e
		}
		s, sid, e := proof.file(ctx, r.staging, stagePrefix+v.stage, v.stage)
		if e != nil {
			return report, e
		}
		stageID := v.stageID
		if s != nil {
			if !proof.owns(s, v.stageID) {
				return report, errRepairHeld
			}
			stageID = sid
		}
		if phase == "prepared" || phase == "duplicate_cleanup" {
			if !validCompanionID(v.asset) || !validCompanionID(v.hash) {
				return report, errRepairHeld
			}
			name := companionFilename(v.asset)
			if e = checkFinalNames(ctx, target, name, true); e != nil {
				return report, e
			}
			f, fid, e := proof.file(ctx, target, prefix+"/"+name, name)
			if e != nil {
				return report, e
			}
			var owned bool
			if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.podcast_id=? AND a.asset_id=? AND f.size=? AND a.sha256=?`+companionRepresentationMatch("a")+`)`, podcast, v.asset, v.size, v.hash, v.representation).Scan(&owned)
			}); e != nil {
				return report, e
			}
			if phase == "duplicate_cleanup" || owned {
				if !owned || !cloneExact(f, v.size, v.hash) || s != nil && !cloneExact(s, v.size, v.hash) || phase == "prepared" && s == nil {
					return report, errRepairHeld
				}
			} else if f == nil {
				if !cloneExact(s, v.size, v.hash) {
					return report, errRepairHeld
				}
			} else {
				if s != nil || !proof.owns(f, v.stageID) || !cloneExact(f, v.size, v.hash) {
					return report, errRepairHeld
				}
				stageID = fid
			}
		} else if phase != "receiving" {
			return report, errRepairHeld
		}
		apply = func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_intents SET dir_mount=?,dir_device=?,dir_inode=?,stage_mount=?,stage_device=?,stage_inode=?,restored=0 WHERE podcast_id=? AND phase=? AND stage=? AND restored=1`, parent.mount, parent.device, parent.inode, dbText(stageID.mount), dbText(stageID.device), dbText(stageID.inode), podcast, phase, subject))
		}
		finish = func() error { return finishCompanionFile(ctx, r, podcast, fault) }
	} else {
		if !validRootBinding(req.Transaction) {
			return report, errSettings
		}
		v, e := loadCompanionFileRepair(ctx, r.catalogue, req.Transaction)
		if e != nil || !v.restored || v.podcast != podcast || v.id != req.Companion {
			return report, errRepairHeld
		}
		prior, e := loadCompanionFileRepair(ctx, original, req.Transaction)
		if e != nil || prior.restored {
			return report, errRepairHeld
		}
		copyV := v
		copyV.restored = false
		copyV.held = prior.held
		if copyV != prior {
			return report, errRepairHeld
		}
		phase, subject, authority = v.phase, v.txn, v.authority
		parent, e := proof.directory(ctx, target, prefix, v.parent)
		if e != nil {
			return report, e
		}
		name := companionFilename(v.id)
		if e = checkFinalNames(ctx, target, name, true); e != nil {
			return report, e
		}
		scratch := companionRepairStage(v.txn)
		s, sid, e := proof.file(ctx, r.staging, stagePrefix+scratch, scratch)
		if e != nil {
			return report, e
		}
		f, fid, e := proof.file(ctx, target, prefix+"/"+name, name)
		if e != nil {
			return report, e
		}
		stageID, oldID := v.stage, v.old
		pre := false
		post := false
		// Cancellation is safe only when the original candidate was positively
		// identified; an unrecorded file is unknown even inside a copied backup.
		if phase == "receiving" || phase == "preview" || phase == "cancel_cleanup" {
			if s != nil {
				if !proof.owns(s, v.stage) || s.Size > v.size || phase != "receiving" && !cloneExact(s, v.size, v.hash) {
					return report, errRepairHeld
				}
				stageID = sid
			} else if phase == "preview" {
				return report, errRepairHeld
			}
			if v.mode == "missing-exact" {
				if f != nil {
					return report, errRepairHeld
				}
			} else {
				if !proof.owns(f, v.old) || !cloneExact(f, v.oldSize, v.oldHash) {
					return report, errRepairHeld
				}
				oldID = fid
			}
		} else if phase == "approved" || phase == "cleanup" {
			pre = proof.owns(s, v.stage) && cloneExact(s, v.size, v.hash) && (v.mode == "missing-exact" && f == nil || v.mode == "damaged-exact" && proof.owns(f, v.old) && cloneExact(f, v.oldSize, v.oldHash))
			post = proof.owns(f, v.stage) && cloneExact(f, v.size, v.hash) && (v.mode == "missing-exact" && s == nil || v.mode == "damaged-exact" && (proof.owns(s, v.old) && cloneExact(s, v.oldSize, v.oldHash) || phase == "cleanup" && s == nil))
			if pre && phase == "approved" {
				stageID = sid
				if f != nil {
					oldID = fid
				}
				if v.mode == "damaged-exact" && (qualify == nil || qualify(r.staging, target) != nil) {
					return report, errRepairUnsupported
				}
			} else if post {
				stageID = fid
				if s != nil {
					oldID = sid
				}
			} else {
				return report, errRepairHeld
			}
		} else {
			return report, errRepairHeld
		}
		current, e := readCompanionRepairClaim(ctx, r.catalogue, podcast, v.id)
		if e != nil || current.hash != v.hash || current.size != v.size || pre && (current.generation != v.generation || current.source != v.source) {
			return report, errRepairHeld
		}
		// Old preview tokens must never be resurrected on the clone. Fresh
		// approval cancels a copied preview; only already approved work resumes.
		newPhase := phase
		if phase == "preview" {
			newPhase = "cancel_cleanup"
		}
		apply = func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_file_repairs SET dir_mount=?,dir_device=?,dir_inode=?,stage_mount=?,stage_device=?,stage_inode=?,old_mount=?,old_device=?,old_inode=?,phase=?,restored=0,held=1 WHERE txn_id=? AND phase=? AND restored=1`, parent.mount, parent.device, parent.inode, dbText(stageID.mount), dbText(stageID.device), dbText(stageID.inode), dbText(oldID.mount), dbText(oldID.device), dbText(oldID.inode), newPhase, subject, phase))
		}
		finish = func() error {
			now, e := loadCompanionFileRepair(ctx, r.catalogue, v.txn)
			if e != nil {
				return e
			}
			if now.phase == "approved" || now.phase == "cleanup" {
				return finishCompanionFileRepair(ctx, r, now, qualify, fault)
			}
			return cancelCompanionFileRepair(ctx, r, now)
		}
	}
	if e = checkSource(); e != nil {
		return report, e
	}
	report.Phase, report.Subject = phase, subject
	token, evidence := cloneProofDigest(proof, r, kind, podcast, subject, phase, authority)
	if req.Action == "companion-clone-plan" {
		report.Token = token
		report.Status = "awaiting-confirmation"
		return report, nil
	}
	if req.Action != "companion-clone-confirm" || !req.Confirm || subtle.ConstantTimeCompare([]byte(req.Token), []byte(token)) != 1 {
		return report, errRepairHeld
	}
	// Preserve the original and new inode evidence and fresh confirmation in
	// the same transaction that makes ordinary native recovery eligible.
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := apply(tx); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO companion_clone_rebindings(confirmation_sha256,podcast_id,kind,subject,manifest_sha256,evidence,confirmed_at) VALUES(?,?,?,?,?,?,?)`, token, podcast, kind, subject, proof.manifest, evidence, time.Now().UnixMilli())
		return e
	}); e != nil {
		return report, e
	}
	if e = tripAcquisition(fault, "companion-clone-rebound"); e != nil {
		return report, e
	}
	if e = finish(); e != nil {
		return report, e
	}
	if e = recoverStagingInventory(ctx, r); e != nil {
		return report, e
	}
	report.Status = "reconciled"
	return report, nil
}

// Validate the narrowly permitted prepublication topology in a backup's
// original inventory. A copied, unverified journal is not proof of ownership.
func verifyCompanionRepairBackup(ctx context.Context, q catalogueQuery, inv treeInventory, claim companionFileClaim, p archivePermissions) bool {
	var v companionFileRepair
	v.companionFileClaim = claim
	var restored bool
	e := q.QueryRowContext(ctx, `SELECT txn_id,mode,phase,dir_mount,dir_device,dir_inode,coalesce(stage_mount,''),coalesce(stage_device,''),coalesce(stage_inode,''),coalesce(old_mount,''),coalesce(old_device,''),coalesce(old_inode,''),coalesce(old_sha256,''),coalesce(old_size,0),restored FROM companion_file_repairs WHERE asset_id=? AND podcast_id=? AND expected_sha256=? AND size=?`, claim.id, claim.podcast, claim.hash, claim.size).Scan(&v.txn, &v.mode, &v.phase, &v.parent.mount, &v.parent.device, &v.parent.inode, &v.stage.mount, &v.stage.device, &v.stage.inode, &v.old.mount, &v.old.device, &v.old.inode, &v.oldHash, &v.oldSize, &restored)
	if e != nil || restored || v.phase == "cleanup" {
		return false
	}
	proof := cloneProof{inv: inv}
	path := archivePrivate + "/" + protectedFolder(v.podcast)
	dir, ok, e := inv.entry(ctx, path)
	if e != nil || !ok || dir.Kind != "dir" || !proof.owns(&dir, v.parent) {
		return false
	}
	stage, exists, e := inv.entry(ctx, archivePrivate+"/"+archiveStaging+"/"+companionRepairStage(v.txn))
	if e != nil {
		return false
	}
	if exists {
		if !proof.owns(&stage, v.stage) || stage.Kind != "file" || stage.Alias != "" || stage.Links != 1 || stage.Size < 0 || stage.Size > v.size || stage.Mode != privateFileMode || stage.UID != p.uid || stage.GID != p.gid {
			return false
		}
		if v.phase != "receiving" && !cloneExact(&stage, v.size, v.hash) {
			return false
		}
	} else if v.phase == "preview" || v.phase == "approved" {
		return false
	}
	final, exists, e := inv.entry(ctx, path+"/"+companionFilename(v.id))
	if e != nil {
		return false
	}
	if v.mode == "missing-exact" {
		return !exists
	}
	return exists && final.Kind == "file" && final.Links == 1 && final.Alias == "" && proof.owns(&final, v.old) && cloneExact(&final, v.oldSize, v.oldHash)
}
