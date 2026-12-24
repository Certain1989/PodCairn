package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// Artwork shares the scheduler's network and disk budgets. A complete
// reencoded JPEG is staged under the masked private tree, never in the
// consumer directory. Until the sidecar claim commits, a crash may leave
// an unknown stage/final name; inventory holds it, never adopts/unlinks it.
func (s *archiveScheduler) acquireCover(ctx context.Context, id string, budget *passBudget) (bool, error) {
	r := s.app.Roots
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if m.Paused || m.Invalid || m.MetadataContextRestricted || m.ImageURL == "" {
		return true, nil
	}
	release, e := reserveArchiveDisk(ctx, r, r.media, 2*maxCoverBytes+s.app.budgets.effective().artworkBytes())
	if e != nil {
		return false, e
	}
	defer release()
	cfgRelease, e := reserveSharedDisk(r.config, 64<<20)
	if e != nil {
		release()
		return false, recordArchiveDiskError(ctx, r, e)
	}
	defer cfgRelease()
	unlock, ok := tryLockPodcast(id)
	if !ok {
		return false, errWriterBusy
	}
	defer unlock()
	ctx, activity := s.app.activity.begin(ctx, "Archive artwork", id, "")
	complete, err := acquireCatalogueCover(ctx, r, podcastClient(ctx, r.catalogue, s.app.Client, budget, id), id, budget)
	state := "Artwork work advanced"
	if complete {
		state = "Artwork pass complete"
	}
	activity.finish(activityOutcome(err, state))
	return complete, err
}

// The stored image URL alone is not authority to contact it: rotation and
// settings changes invalidate the accepted feed, but retain old metadata.
func acceptedArtwork(p feedControl) bool {
	scope := feedScope{requested: p.locator, effective: p.effective, source: p.source, generation: p.generation}
	return p.image != "" && !p.metadataUnknown && !p.indexUnknown && p.effective != "" && p.current(scope) && p.accepted(scope)
}

func currentArtwork(ctx context.Context, q catalogueQuery, id string, expected feedControl) bool {
	p, e := loadFeedControl(ctx, q, id)
	limited, limitErr := capacityLimited(ctx, q, id)
	return e == nil && limitErr == nil && !limited && ctx.Err() == nil && acceptedArtwork(p) && p.source == expected.source && p.generation == expected.generation && p.locator == expected.locator && p.effective == expected.effective && p.hash == expected.hash && p.image == expected.image
}

func acquireCatalogueCover(ctx context.Context, r *archiveRoots, client HTTPClient, id string, budget *passBudget) (done bool, result error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()

	if e := finishArtwork(ctx, r, id, nil); e != nil {
		return false, e
	}

	var scope feedControl
	e := r.catalogue.read(ctx, func(c *sql.Conn) error {
		var e error
		scope, e = loadFeedControl(ctx, c, id)
		if e != nil {
			return e
		}
		meta, e := catalogueMeta(ctx, c, id)
		if e != nil {
			return e
		}
		if e = r.catalogue.classify(ctx, c, id, &meta); e != nil {
			return e
		}
		limited, e := capacityLimited(ctx, c, id)
		if e != nil {
			return e
		}
		if limited || meta.MetadataHistoryUnknown || meta.MetadataContextRestricted {
			scope.image = ""
		}
		return nil
	})
	if e != nil {
		return false, e
	}
	// Retained sidecars are independent of current publisher authority. Verify
	// the established claim before any decision to acquire or replace artwork.
	status, _, e := verifyOwnedCoverLocked(ctx, r, id, maxCoverBytes, false)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return false, e
	}
	if e == nil {
		if status != "verified" {
			return true, errAcquisitionHeld
		}
		return true, nil
	}
	if !acceptedArtwork(scope) {
		return true, nil
	}
	stillCurrent := func() bool {
		return r.catalogue.read(ctx, func(c *sql.Conn) error {
			if !currentArtwork(ctx, c, id, scope) {
				return errAcquisitionHeld
			}
			return nil
		}) == nil
	}
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	if e != nil {
		return false, e
	}
	if e = checkFolderName(ctx, r.media, folder); e != nil {
		return false, e
	}
	target, e := r.openMediaDirectory(folder)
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
		// A claim without committed artwork evidence is not healthy material.
		return true, errAcquisitionHeld
	}
	if occupied {
		return true, errOccupied
	}
	if e = checkFinalNames(ctx, target, coverFilename, false); e != nil {
		return errors.Is(e, errOccupied), e
	}
	if !stillCurrent() {
		return false, errAcquisitionHeld
	}
	if !budget.attempt() {
		return false, errBudget
	}
	defer func() {
		if result != nil && notificationActualFailure(result) && ctx.Err() == nil {
			result = errors.Join(result, recordSubscriptionFailure(ctx, r.catalogue, id, "cover", scope.source, scope.generation, result, time.Now()))
		}
	}()
	limit := clientResourceBudgets(client).artworkBytes()
	resp, e := fetchAncillary(ctx, r.catalogue, limitAcquisitionWire(client, limit), id, scope.image, time.Minute)
	if e != nil {
		return false, safeFetchFailure(e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, upstreamHTTPFailure(resp)
	}
	if resp.ContentLength > limit {
		if limit < maxArtworkInputBytes {
			return false, errObjectCapacity
		}
		return false, errCover
	}
	if resp.Uncompressed {
		return false, errCover
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return false, errCover
	}
	data, e := readBounded(resp.Body, limit)
	if errors.Is(e, errBodyLimit) && limit < maxArtworkInputBytes {
		return false, errObjectCapacity
	}
	closeErr := resp.Body.Close()
	if e != nil || closeErr != nil || resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
		return false, errBodyRead
	}
	data, e = safeCoverBounded(ctx, data, limit)
	if e != nil {
		return false, e
	}

	return acquireArtworkV4(ctx, r, id, folder, target, scope, data, nil)

}
