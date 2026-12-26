package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"time"
)

var errStorageEvidenceUnavailable = errors.New("storage denial evidence could not be committed")

// Archive work uses the same physical reservation as all other consumers.
// A confirmed denial is committed at the producer, before returning to the
// scheduler or operator. Never call this from inside a catalogue transaction
// or while holding the disk ledger. Read-only response spools and bootstrap /
// restore reservations retain their existing non-mutating behavior.
func reserveArchiveDisk(ctx context.Context, r *archiveRoots, dir *os.File, n int64) (func(), error) {
	release, err := reserveSharedDisk(dir, n)
	return release, recordArchiveDiskError(ctx, r, err)
}

func recordArchiveDiskError(ctx context.Context, r *archiveRoots, err error) error {
	var denied *diskReservationDenied
	if !errors.As(err, &denied) || denied.deferral.Reason != "insufficient-headroom" {
		return err
	}
	if e := recordArchiveStorageDenial(ctx, r, denied); e != nil {
		// In particular, if the configuration device cannot reserve the
		// journal, the catalogue cannot safely record this observation. The
		// original admission still fails; external monitoring is necessary.
		slog.Warn("a lack of disk space could not be recorded", "reason", failureReason(e))
		return errors.Join(err, errStorageEvidenceUnavailable, e)
	}
	return err
}

func recordArchiveStorageDenial(ctx context.Context, r *archiveRoots, denied *diskReservationDenied) error {
	configDevice, configKnown := rootDevice(r.config)
	mediaDevice, mediaKnown := rootDevice(r.media)
	config := configKnown && configDevice == denied.device
	media := mediaKnown && mediaDevice == denied.device
	if r.catalogue == nil || !config && !media || denied.deferral.Bytes <= 0 {
		return errStorageEvidenceUnavailable
	}
	// Recording actual evidence is independent of request cancellation, but
	// bounded by normal write admission and never a retry loop.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return r.catalogue.write(context.WithValue(ctx, catalogueQueuedContext{}, true), func(tx *sql.Tx) error {
		var configNeed, mediaNeed int64
		e := tx.QueryRowContext(ctx, `SELECT storage_config_need,storage_media_need FROM notification_incidents WHERE scope='' AND rule='storage'`).Scan(&configNeed, &mediaNeed)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if config {
			configNeed = max(configNeed, denied.deferral.Bytes)
		}
		if media {
			mediaNeed = max(mediaNeed, denied.deferral.Bytes)
		}
		// Preserve prior unmet requirements and coalesce shared devices. A
		// fresh successful capacity observation can recover another root, but
		// this known denial must not disappear before durable admission.
		o := storageNotificationEvidence(storageNotificationSnapshot{operationalStorage(r), archiveRootBindingReady(r)}, configNeed, mediaNeed)
		if o.state != "active" {
			o.state, o.severity, o.count = "active", 2, 1
		}
		if config {
			o.storageConfig = max(o.storageConfig, configNeed)
		}
		if media {
			o.storageMedia = max(o.storageMedia, mediaNeed)
		}
		s, e := readNotificationSettings(ctx, tx)
		if e != nil {
			return e
		}
		return observeNotification(ctx, tx, s, "", "storage", o, denied.deferral.Observed)
	})
}
