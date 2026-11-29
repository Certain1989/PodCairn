package podstash

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/bogem/id3v2/v2"
	"golang.org/x/sys/unix"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const migrationPlanName = "migration-plan.json"

type clonePlan struct {
	Version                         int    `json:"version"`
	ID                              string `json:"id"`
	ArchiveID                       string `json:"archive_id"`
	BackupSHA256                    string `json:"backup_sha256"`
	Legacy, Config, Media, Restored treeInventory
}

// The clone and the independently restored proof must be distinct from
// each other and from the original root captured in the backup manifest.
func inspectClone(ctx context.Context, cfg Config, backup, proof string, requireMount bool) (*legacyRoot, *archiveRoots, *os.File, clonePlan, error) {
	var p clonePlan
	l, e := acquireLegacyRoot(cfg.DataDir, requireMount, cfg.LegacyRootID)
	if e != nil {
		return nil, nil, nil, p, e
	}
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		l.Close()
		return nil, nil, nil, p, e
	}
	fail := func(d *os.File, e error) (*legacyRoot, *archiveRoots, *os.File, clonePlan, error) {
		if d != nil {
			d.Close()
		}
		r.Close()
		l.Close()
		return nil, nil, nil, p, e
	}
	child, e := openChildDir(l.dir, podcastsDir)
	if e != nil {
		return fail(nil, e)
	}
	a, e := child.Stat()
	b, e2 := r.media.Stat()
	child.Close()
	if e != nil || e2 != nil || !os.SameFile(a, b) || !emptyDir(r.config) {
		return fail(nil, errUnsafePath)
	}
	d, e := externalRoot(backup, l.dir, r.config, r.media)
	if e != nil {
		return fail(nil, e)
	}
	m, digest, e := readBackup(ctx, d, "legacy")
	if e != nil || m.ArchiveID != l.binding {
		return fail(d, errCatalogue)
	}
	proofDir, e := externalRoot(proof, d, l.dir, r.config, r.media)
	if e != nil {
		return fail(d, e)
	}
	defer proofDir.Close()
	if p.Legacy, e = inventoryTree(ctx, l.dir); e != nil {
		return fail(d, e)
	}
	if p.Config, e = inventoryTree(ctx, r.config); e != nil {
		return fail(d, e)
	}
	if p.Media, e = inventoryTree(ctx, r.media); e != nil {
		return fail(d, e)
	}
	if p.Restored, e = inventoryTree(ctx, proofDir); e != nil {
		return fail(d, e)
	}
	original := m.Trees["legacy"]
	if samePhysicalRoot(original, p.Legacy) || samePhysicalRoot(original, p.Restored) || samePhysicalRoot(p.Legacy, p.Restored) || !samePortableInventory(original, p.Legacy) || !samePortableInventory(original, p.Restored) {
		return fail(d, errUnsafePath)
	}
	p.Version = 1
	p.BackupSHA256 = digest
	return l, r, d, p, nil
}
func planClone(ctx context.Context, cfg Config, backup, proof string, requireMount bool) (string, error) {
	l, r, d, p, e := inspectClone(ctx, cfg, backup, proof, requireMount)
	if e != nil {
		return "", e
	}
	defer l.Close()
	defer r.Close()
	defer d.Close()
	p.ID, e = randomName("")
	if e != nil {
		return "", e
	}
	p.ArchiveID, e = randomName("")
	if e != nil {
		return "", e
	}
	raw, e := json.Marshal(p)
	if e != nil || len(raw) > 4*maxInventoryManifest {
		return "", errBudget
	}
	if e = privateOutput(d, migrationPlanName, func(w io.Writer) error { _, e := w.Write(raw); return e }); e != nil {
		return "", e
	}
	return catalogueDigest(raw), nil
}
func readLegacyInventoryFile(ctx context.Context, root *os.File, v inventoryEntry, max int64) ([]byte, error) {
	if v.Kind != "file" || v.Links != 1 || v.Size > max || v.Size < 0 {
		return nil, errLegacyState
	}
	d, n, e := inventoryParent(root, v.Path)
	if e != nil {
		return nil, e
	}
	defer d.Close()
	f, e := openRegularAt(d, n, unix.O_RDONLY, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	raw, e := readBounded(f, max)
	if e != nil || catalogueDigest(raw) != v.SHA256 {
		return nil, errAcquisitionHeld
	}
	return raw, nil
}
func importCloneCatalogue(ctx context.Context, r *archiveRoots, p clonePlan, planHash string) ([]inventoryEntry, error) {
	var moves []inventoryEntry
	byPath := map[string]inventoryEntry{}
	folders := map[string][]inventoryEntry{}
	children := map[string][]inventoryEntry{}
	for _, v := range p.Media.Entries {
		byPath[v.Path] = v
		parts := strings.Split(v.Path, "/")
		if len(parts) == 1 {
			folders[foldName(v.Path)] = append(folders[foldName(v.Path)], v)
		} else if len(parts) == 2 {
			children[parts[0]] = append(children[parts[0]], v)
		}
	}
	if len(folders) > maxDirectoryEntries {
		return nil, errBudget
	}
	e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `INSERT INTO migration_records VALUES(?,'pending',?,?,?)`, p.ID, planHash, []byte(p.BackupSHA256), []byte(p.Restored.Root.Device+":"+p.Restored.Root.Inode)); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `UPDATE archive SET migration_id=?`, p.ID); e != nil {
			return e
		}
		for key, group := range folders {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			v := group[0]
			folder := v.Path
			if len(group) != 1 || v.Kind != "dir" || folder == archivePrivate {
				reason := "unknown"
				if len(group) > 1 {
					reason = "ambiguous"
				}
				if _, e := tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES(?,?,NULL,?)`, key, folder, reason); e != nil {
					return e
				}
				for _, a := range group[1:] {
					if _, e := tx.ExecContext(ctx, `INSERT INTO folder_aliases VALUES(?,?)`, key, a.Path); e != nil {
						return e
					}
				}
				continue
			}
			mv, mok := byPath[folder+"/"+metaFilename]
			iv, iok := byPath[folder+"/"+indexFilename]
			if !mok || !iok {
				if _, e := tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES(?,?,NULL,'unknown')`, key, folder); e != nil {
					return e
				}
				continue
			}
			metaRaw, me := readLegacyInventoryFile(ctx, r.media, mv, maxMetaJSON)
			indexRaw, ie := readLegacyInventoryFile(ctx, r.media, iv, maxLegacyJSON)
			var meta PodcastMeta
			var idx EpisodeIndex
			if me != nil || ie != nil || strictLegacyJSON(metaRaw, &meta) != nil || strictLegacyJSON(indexRaw, &idx) != nil || len(meta.FeedURL) == 0 || len(meta.FeedURL) > 8192 || !validFilters(meta.SkipPatterns) {
				if _, e := tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES(?,?,NULL,'unknown')`, key, folder); e != nil {
					return e
				}
				continue
			}
			if len(idx.Episodes) > maxLegacyEpisodes {
				return errBudget
			}
			id, e := randomName("")
			if e != nil {
				return e
			}
			filters, e := json.Marshal(catalogueFilters{Version: 1, SkipPatterns: meta.SkipPatterns, DownloadAfter: meta.DownloadAfter})
			if e != nil {
				return e
			}
			// All migrated subscriptions begin paused. Unknown history and overflow
			// are sticky holds, never silently reset into a trusted source generation.
			gen, source := meta.Generation, meta.SourceGeneration
			var hold any
			if gen > math.MaxInt64 || source > math.MaxInt64 {
				gen, source = 0, 0
				hold = "legacy-generation-overflow"
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO podcasts(podcast_id,folder_name,folder_claim_key,source_url,paused,filters,generation,source_generation,title,author,description,image_url,added_at,last_changed_at,metadata_history_unknown,index_history_unknown,legacy_order_unknown,held_reason) VALUES(?,?,?,?,1,?,?,?,?,?,?,?,?,?,?,?,1,?)`, id, folder, key, meta.FeedURL, string(filters), gen, source, meta.Title, meta.Author, meta.Description, meta.ImageURL, dbTime(meta.AddedAt), dbTime(meta.LastChangedAt), meta.MetadataHistoryUnknown, idx.MetadataHistoryUnknown, hold); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO folder_claims VALUES(?,?,?,'owned')`, key, folder, id); e != nil {
				return e
			}
			fileIDs := []string{}
			for i, item := range []struct {
				v    inventoryEntry
				raw  []byte
				kind string
			}{{mv, metaRaw, "meta"}, {iv, indexRaw, "index"}} {
				fid, e := randomName("")
				if e != nil {
					return e
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO legacy_files VALUES(?,?,?,?,?,?,?)`, fid, id, item.v.Path, item.v.Device+":"+item.v.Inode, item.v.SHA256, item.kind, item.raw); e != nil {
					return e
				}
				fileIDs = append(fileIDs, fid)
				if _, e = tx.ExecContext(ctx, `INSERT INTO migration_files VALUES(?,?,?,?,?,'planned')`, p.ID, item.v.Path, item.v.Device+":"+item.v.Inode, item.v.SHA256, "legacy/podcasts/"+item.v.Path); e != nil {
					return e
				}
				_ = i
				moves = append(moves, item.v)
			}
			var rawRows struct {
				Episodes []json.RawMessage `json:"episodes"`
			}
			if json.Unmarshal(indexRaw, &rawRows) != nil || len(rawRows.Episodes) != len(idx.Episodes) {
				return errLegacyState
			}
			counts, guids, stems := map[string]int{}, map[string]int{}, map[string]int{}
			physical := map[string][]inventoryEntry{}
			for _, entry := range children[folder] {
				name := filepath.Base(entry.Path)
				physical[foldName(name)] = append(physical[foldName(name)], entry)
			}
			for _, ep := range idx.Episodes {
				if ep.GUID != "" {
					guids[ep.GUID]++
				}
				for _, n := range []string{ep.Filename, ep.ReservedFilename} {
					if n != "" {
						counts[foldName(n)]++
						stems[claimStem(n)]++
					}
				}
			}
			classifyMetadata(&meta, &idx)
			locators := map[string]bool{meta.FeedURL: true, meta.ImageURL: true}
			claimed := map[string]bool{}
			for i, ep := range idx.Episodes {
				eid, e := randomName("")
				if e != nil {
					return e
				}
				locators[ep.GUID] = true
				locators[ep.EnclosureURL] = true
				phase, disp, reason, verify := "held", "held", "legacy-identity-unresolved", "unbaselined"
				var claim any
				name := ep.Filename
				if name == "" {
					name = ep.ReservedFilename
				}
				key := foldName(name)
				actual := physical[key]
				valid := validLegacyEpisode(ep)
				unique := name != "" && safeComponent(name) && counts[key] == 1 && stems[claimStem(name)] == 1 && len(actual) <= 1 && (len(actual) == 0 || filepath.Base(actual[0].Path) == name && actual[0].Kind == "file" && actual[0].Links == 1) && (ep.GUID == "" || guids[ep.GUID] == 1) && name != metaFilename && name != indexFilename
				if valid && unique && ep.Filename != "" && ep.HeldReason == "" {
					phase, disp, reason = "archived", "owned", ""
					claim = eid
					if len(actual) == 0 {
						verify = "missing"
					}
				}
				if valid && ep.Filename == "" && ep.ReservedFilename == "" && ep.HeldReason == "" && ep.DownloadedAt.IsZero() && ep.FileSize == 0 && (ep.GUID == "" || guids[ep.GUID] == 1) {
					if ep.Skipped {
						disp = "skipped"
						phase = "skipped"
					} else {
						disp = "pending"
						phase = "pending"
					}
					reason = "legacy-awaiting-corroboration"
				}
				if ep.LocatorHistoryUnknown || meta.MetadataHistoryUnknown || idx.MetadataHistoryUnknown {
					if phase != "archived" {
						phase = "held"
						disp = "held"
						reason = "legacy-context-unknown"
					}
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,exact_locator,first_title,first_published,advisory_length,locator_history_unknown,title,description,published,phase,tag_status,verification_status,error_code) VALUES(?,?,?,'legacy',?,?,?,?,?,?,?, ?,?,'legacy_unknown',?,?)`, eid, id, time.Now().UTC().Format(time.RFC3339Nano), dbText(ep.EnclosureURL), ep.Title, dbTime(ep.PubDate), dbPositive(ep.EnclosureLength), ep.LocatorHistoryUnknown, ep.Title, ep.Description, dbTime(ep.PubDate), phase, verify, dbText(reason)); e != nil {
					return e
				}
				if phase == "archived" && len(actual) == 1 && strings.EqualFold(filepath.Ext(name), ".mp3") {
					v := actual[0]
					if qualifiedLegacyMP3(ctx, r.media, v) {
						if _, e = tx.ExecContext(ctx, `UPDATE episodes SET format='mp3',final_size=?,final_sha256=?,hash_origin='legacy_observed',verification_status='observed_baseline' WHERE episode_id=?`, v.Size, v.SHA256, eid); e != nil {
							return e
						}
					}
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO legacy_rows(file_id,row_ordinal,raw_row,raw_guid,raw_locator,raw_identity_kind,podcast_id,episode_id,disposition,reason,claim_group) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, fileIDs[1], i, []byte(rawRows.Episodes[i]), dbText(ep.GUID), dbText(ep.EnclosureURL), dbText(ep.IdentityKind), id, eid, disp, dbText(reason), dbText(key)); e != nil {
					return e
				}
				if name != "" && safeComponent(name) && !claimed[key] {
					why := "ambiguous"
					if claim != nil {
						why = "owned"
					}
					if _, e = tx.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,episode_id,reason,legacy) VALUES(?,?,?,?,?,?,1)`, id, name, key, claimStem(name), claim, why); e != nil {
						return e
					}
					claimed[key] = true
				}
			}
			for _, entry := range children[folder] {
				name := filepath.Base(entry.Path)
				if name == metaFilename || name == indexFilename {
					continue
				}
				key := foldName(name)
				if !claimed[key] {
					if _, e = tx.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason,legacy) VALUES(?,?,?,?,'unknown',1)`, id, name, key, claimStem(name)); e != nil {
						return e
					}
					claimed[key] = true
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO path_aliases VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, id, name, key, claimStem(name), "legacy-inventory"); e != nil {
					return e
				}
			}
			for _, entry := range children[folder] {
				if filepath.Base(entry.Path) == metaFilename || filepath.Base(entry.Path) == indexFilename {
					continue
				}
				status, reason := auditLegacyEntry(ctx, r.media, entry, &meta)
				if _, e = tx.ExecContext(ctx, `INSERT INTO legacy_audit VALUES(?,?,?)`, entry.Path, status, reason); e != nil {
					return e
				}
			}
			if e = retainPrivateLocators(ctx, tx, id, locators); e != nil {
				return e
			}
		}
		// Every unqualified path, including unknown directories and nested
		// files, receives a private exposure hold rather than disappearing.
		for _, entry := range p.Media.Entries {
			if _, e := tx.ExecContext(ctx, `INSERT INTO legacy_audit VALUES(?,'held','unqualified-path') ON CONFLICT DO NOTHING`, entry.Path); e != nil {
				return e
			}
		}
		return nil
	})
	return moves, e
}
func applyClone(ctx context.Context, cfg Config, backup, proof, approved string, requireMount bool) error {
	l, r, d, p, e := inspectClone(ctx, cfg, backup, proof, requireMount)
	if e != nil {
		return e
	}
	defer l.Close()
	defer r.Close()
	defer d.Close()
	raw, e := privateInput(d, migrationPlanName, 4*maxInventoryManifest)
	if e != nil || catalogueDigest(raw) != approved {
		return errCatalogue
	}
	var old clonePlan
	if json.Unmarshal(raw, &old) != nil || old.Version != 1 || !validRootBinding(old.ID) || !validRootBinding(old.ArchiveID) {
		return errCatalogue
	}
	p.ID = old.ID
	p.ArchiveID = old.ArchiveID
	computed, e := json.Marshal(p)
	if e != nil || catalogueDigest(computed) != approved {
		return errAcquisitionHeld
	}
	// The exact approved clone, backup and restored proof were re-inventoried
	// before taking config -> media locks. Any incomplete apply remains held.
	if pathExistsAt(r.media, archivePrivate) {
		return errOccupied
	}
	r.configLock, e = takeStableArchiveLock(r.config, true)
	if e != nil {
		return e
	}
	r.private, e = mkdirOwned(r.media, archivePrivate)
	if e != nil {
		return e
	}
	r.mediaLock, e = takeStableArchiveLock(r.private, true)
	if e != nil {
		return e
	}
	r.staging, e = mkdirOwned(r.private, archiveStaging)
	if e != nil {
		return e
	}
	r.recovery, e = mkdirOwned(r.private, archiveRecovery)
	if e != nil {
		return e
	}
	r.id = p.ArchiveID
	r.catalogue, e = initCatalogue(ctx, r.config, r.id)
	if e != nil {
		return e
	}
	moves, e := importCloneCatalogue(ctx, r, p, approved)
	if e != nil {
		return e
	}
	if e = writeArchiveConfig(r, cfg, true); e != nil {
		return e
	}
	// Only the two recognized private metadata names, with original exact
	// hash and identity, are removed from the media tree. Backup verified above.
	for _, v := range moves {
		if _, e = readLegacyInventoryFile(ctx, r.media, v, maxLegacyJSON); e != nil {
			return e
		}
		parent, name, e := inventoryParent(r.media, v.Path)
		if e != nil {
			return e
		}
		var st unix.Stat_t
		if unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || inventoryStat(v.Path, v.Kind, st) != (inventoryEntry{Path: v.Path, Kind: v.Kind, Mode: v.Mode, UID: v.UID, GID: v.GID, Size: v.Size, MtimeSec: v.MtimeSec, MtimeNsec: v.MtimeNsec, Device: v.Device, Inode: v.Inode, Links: v.Links}) {
			parent.Close()
			return errAcquisitionHeld
		}
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE migration_files SET phase='backed_up' WHERE migration_id=? AND relative_path=? AND phase='planned'`, p.ID, v.Path))
		}); e != nil {
			parent.Close()
			return e
		}
		e = unix.Unlinkat(int(parent.Fd()), name, 0)
		e = errors.Join(e, parent.Sync(), parent.Close())
		if e != nil {
			return e
		}
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE migration_files SET phase='removed' WHERE migration_id=? AND relative_path=? AND phase='backed_up'`, p.ID, v.Path))
		}); e != nil {
			return e
		}
	}
	// Unknown folders, legacy bytes and unsafe references are deliberately
	// not certified for exposure. A private marker is mandatory for migration.
	if e = privateOutput(r.config, "legacy-exposure-held", func(w io.Writer) error {
		_, e := io.WriteString(w, "Legacy media exposure requires separate scoped review and owner approval.\n")
		return e
	}); e != nil {
		return e
	}
	if e = writeArchiveID(r.private, r.id); e != nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `UPDATE migration_records SET phase='active' WHERE migration_id=?`, p.ID); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `UPDATE archive SET state='active' WHERE singleton=1`)
		return e
	})
}
func PlanClone(cfg Config, backup, proof string) (string, error) {
	return planClone(context.Background(), cfg, backup, proof, true)
}
func ApplyClone(cfg Config, backup, proof, approved string) error {
	return applyClone(context.Background(), cfg, backup, proof, approved, true)
}

func qualifiedLegacyMP3(ctx context.Context, root *os.File, v inventoryEntry) bool {
	if v.Kind != "file" || v.Links != 1 || v.Size <= 0 || v.Size > maxEpisodeBytes {
		return false
	}
	d, n, e := inventoryParent(root, v.Path)
	if e != nil {
		return false
	}
	defer d.Close()
	f, e := openRegularAt(d, n, unix.O_RDONLY, 0)
	if e != nil {
		return false
	}
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return false
	}
	if inventoryStat(v.Path, v.Kind, st).Inode != v.Inode || inventoryStat(v.Path, v.Kind, st).Device != v.Device || st.Size != v.Size {
		return false
	}
	a, b, e := mp3AudioRange(f, v.Size)
	if e != nil {
		return false
	}
	if copyMP3Frames(ctx, io.Discard, io.NewSectionReader(f, a, b-a), b-a) != nil {
		return false
	}
	h, e := hashInventoryFile(ctx, d, n, st, nil)
	return e == nil && h == v.SHA256
}
func auditLegacyEntry(ctx context.Context, root *os.File, v inventoryEntry, meta *PodcastMeta) (string, string) {
	if v.Kind != "file" || v.Links != 1 {
		return "held", "nonregular-or-alias"
	}
	if !meta.metadataClassified || meta.SourceGeneration != 0 {
		return "held", "privacy-context-incomplete"
	}
	if strings.EqualFold(filepath.Ext(v.Path), ".mp3") {
		if !qualifiedLegacyMP3(ctx, root, v) {
			return "held", "unqualified-mp3"
		}
		d, n, e := inventoryParent(root, v.Path)
		if e != nil {
			return "held", "unreadable"
		}
		defer d.Close()
		f, e := openRegularAt(d, n, unix.O_RDONLY, 0)
		if e != nil {
			return "held", "unreadable"
		}
		defer f.Close()
		tag, e := id3v2.ParseReader(f, id3v2.Options{Parse: true})
		if e != nil {
			return "held", "metadata-unreadable"
		}
		for id, frames := range tag.AllFrames() {
			if id == "COMM" || strings.HasPrefix(id, "W") {
				return "held", "comment-or-url-frame"
			}
			for _, frame := range frames {
				text, ok := frame.(id3v2.TextFrame)
				if !ok || publicText(meta, text.Text, "\x00") == "\x00" {
					return "held", "unsafe-or-unqualified-tag"
				}
			}
		}
		return "inspected", "bounded-mp3-fields-only"
	}
	if filepath.Base(v.Path) == "metadata.json" {
		raw, e := readLegacyInventoryFile(ctx, root, v, maxMetaJSON)
		if e != nil {
			return "held", "sidecar-unreadable"
		}
		if strings.Contains(strings.ToLower(string(raw)), "imageurl") || publicText(meta, string(raw), "\x00") == "\x00" {
			return "held", "unsafe-sidecar-reference"
		}
		return "held", "unqualified-sidecar"
	}
	return "held", "unqualified-format-or-path"
}
