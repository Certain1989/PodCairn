package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Artwork shares the scheduler's network and disk budgets. A complete
// reencoded JPEG is staged under the masked private tree, never in the
// consumer directory. Until the sidecar claim commits, a crash may leave
// an unknown stage/final name; inventory holds it, never adopts/unlinks it.
func (s *legacyScheduler) acquireCoverV2(id string, budget *passBudget) (bool, error) {
	r := s.app.Roots
	m, e := loadCatalogueMeta(s.ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if m.Paused || m.Invalid || m.ImageURL == "" {
		return true, nil
	}
	release, e := reserveSharedDisk(r.media, 3*maxCoverBytes)
	if e != nil {
		return false, e
	}
	defer release()
	cfgRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		return false, e
	}
	defer cfgRelease()
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()
	ctx, done := s.begin(id)
	defer done()
	return acquireCatalogueCover(ctx, r, scopedClient(ctx, s.app.Client, budget), id, budget)
}

func acquireCatalogueCover(ctx context.Context, r *archiveRoots, client HTTPClient, id string, budget *passBudget) (done bool, result error) {
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if m.Paused || m.Invalid || m.ImageURL == "" {
		return true, nil
	}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return false, e
	}
	target, e := openChildDir(r.media, folder)
	if e != nil {
		return false, e
	}
	defer target.Close()
	// Only the exact current podcast folder claim may receive a sidecar.
	var claimed, occupied, sidecar bool
	e = r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM folder_claims WHERE podcast_id=? AND exact_name=? AND reason='owned' AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=folder_claims.claim_key)),EXISTS(SELECT 1 FROM path_claims WHERE podcast_id=? AND (claim_key=? OR stem_key=?)),EXISTS(SELECT 1 FROM path_claims WHERE podcast_id=? AND exact_name=? AND reason='sidecar')`, id, folder, id, foldName(coverFilename), claimStem(coverFilename), id, coverFilename).Scan(&claimed, &occupied, &sidecar)
	})
	if e != nil {
		return false, e
	}
	if !claimed {
		return false, errUnsafePath
	}
	if sidecar {
		f, e := inspectIntentFile(target, coverFilename)
		if e != nil || f == nil || f.links != 1 || f.size <= 0 || f.size > maxCoverBytes {
			f.close()
			return true, errAcquisitionHeld
		}
		f.close()
		return true, nil
	}
	if occupied {
		return true, errOccupied
	}
	if e = checkFinalNames(ctx, target, coverFilename, false); e != nil {
		return errors.Is(e, errOccupied), e
	}
	if !budget.attempt() {
		return false, errBudget
	}
	resp, e := fetchURL(client, m.ImageURL, time.Minute)
	if e != nil {
		return false, safeFetchFailure(e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, &mediaHTTPFailure{status: resp.StatusCode}
	}
	if resp.ContentLength > maxCoverBytes || resp.Uncompressed {
		return false, errCover
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return false, errCover
	}
	data, e := readBounded(resp.Body, maxCoverBytes)
	closeErr := resp.Body.Close()
	if e != nil || closeErr != nil || resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
		return false, errBodyRead
	}
	data, e = safeCover(data)
	if e != nil {
		return false, e
	}
	name, e := randomName("cover-")
	if e != nil {
		return false, e
	}
	stage, e := openRegularAt(r.staging, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if e != nil {
		return false, e
	}
	// If ownership cannot be proven, leave the stage as unknown evidence.
	var created unix.Stat_t
	createdMount, mountErr := mountIdentity(stage)
	statErr := unix.Fstat(int(stage.Fd()), &created)
	known, e := inspectIntentFile(r.staging, name)
	if e != nil || known == nil || statErr != nil || mountErr != nil || known.id != (intentIdentity{strconv.FormatUint(createdMount, 10), strconv.FormatUint(uint64(created.Dev), 10), strconv.FormatUint(created.Ino, 10)}) || known.links != 1 {
		known.close()
		stage.Close()
		return false, errAcquisitionHeld
	}
	identity := known.id
	known.close()
	cleanup := false
	defer func() {
		if !cleanup {
			return
		}
		current, err := inspectIntentFile(r.staging, name)
		if err == nil && current.matches(identity) {
			current.close()
			if unix.Unlinkat(int(r.staging.Fd()), name, 0) == nil && r.staging.Sync() == nil {
				return
			}
		} else {
			current.close()
		}
		// Never claim a clean operation if owned cleanup is unconfirmed.
		result = errors.Join(result, errAcquisitionHeld)
		done = false
	}()
	n, we := stage.Write(data)
	pe := stage.Chmod(0640)
	se, ce := stage.Sync(), stage.Close()
	if n != len(data) || we != nil || pe != nil || se != nil || ce != nil || r.staging.Sync() != nil {
		return false, errAcquisitionHeld
	}
	current, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil || current.Generation != m.Generation || current.SourceGeneration != m.SourceGeneration || current.ImageURL != m.ImageURL || current.Paused || current.Invalid || ctx.Err() != nil {
		cleanup = true
		return false, errAcquisitionHeld
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		cleanup = true
		return false, e
	}
	if e = checkFinalNames(ctx, target, coverFilename, false); e != nil {
		cleanup = true
		return false, e
	}
	prepared, e := inspectIntentFile(r.staging, name)
	if e != nil || !prepared.matches(identity) || prepared.links != 1 || prepared.size != int64(len(data)) || prepared.mode != 0640 {
		prepared.close()
		return false, errAcquisitionHeld
	}
	prepared.close()
	currentTarget, e := openChildDir(r.media, folder)
	if e != nil {
		return false, e
	}
	a, ae := currentTarget.Stat()
	b, be := target.Stat()
	currentTarget.Close()
	if ae != nil || be != nil || !os.SameFile(a, b) {
		return false, errAcquisitionHeld
	}
	if e = unix.Linkat(int(r.staging.Fd()), name, int(target.Fd()), coverFilename, 0); e != nil {
		cleanup = true
		return false, e
	}
	final, e := inspectIntentFile(target, coverFilename)
	if e != nil || !final.matches(identity) || final.links != 2 || final.size != int64(len(data)) || final.mode != 0640 {
		final.close()
		return false, errAcquisitionHeld
	}
	final.close()
	if target.Sync() != nil {
		return false, errAcquisitionHeld
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO path_claims(podcast_id,exact_name,claim_key,stem_key,reason) VALUES(?,?,?,?,'sidecar')`, id, coverFilename, foldName(coverFilename), claimStem(coverFilename))
		if e == nil && r.catalogue.version == 3 {
			_, e = tx.ExecContext(ctx, `INSERT INTO artwork_evidence(podcast_id,claim_key,sha256,size) VALUES(?,?,?,?)`, id, foldName(coverFilename), catalogueDigest(data), len(data))
		}
		return e
	})
	if e != nil {
		return false, e
	}
	cleanup = true
	return true, nil
}
