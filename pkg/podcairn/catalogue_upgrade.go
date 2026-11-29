package podcairn

import (
	"context"
	"database/sql"
	"time"
)

// Explicit offline upgrade: both archive locks and exact v2 schema are
// validated before any SQL change. No archive path or media byte is changed.
// The caller must have created and verified a backup before invoking this.
func UpgradeCatalogue(cfg Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return upgradeCatalogue(ctx, cfg, true)
}
func upgradeCatalogue(ctx context.Context, cfg Config, requireMount bool) error {
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return e
	}
	defer r.Close()
	if r.catalogue.version == catalogueVersion {
		return nil
	}
	if r.catalogue.version != 2 {
		return errCatalogue
	}
	// A physical staging entry without a catalogue claim is also unresolved.
	for _, name := range []string{archiveStaging, archiveRecovery} {
		d, err := openChildDir(r.private, name)
		if err != nil {
			return err
		}
		empty := emptyDir(d)
		d.Close()
		if !empty {
			return errAcquisitionHeld
		}
	}
	if e = r.catalogue.fullIntegrity(ctx); e != nil {
		return e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		var busy bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM intents) OR EXISTS(SELECT 1 FROM staging_holds)`).Scan(&busy); e != nil {
			return e
		}
		if busy {
			return errAcquisitionHeld
		}
		if _, e := tx.ExecContext(ctx, catalogueMigrationV3); e != nil {
			return e
		}
		return validateCatalogueQuery(ctx, tx, r.id, false, true)
	})
	if e != nil {
		return e
	}
	r.catalogue.version = catalogueVersion
	if e = r.config.Sync(); e != nil {
		return errCatalogueUncertain
	}
	return r.catalogue.fullIntegrity(ctx)
}
