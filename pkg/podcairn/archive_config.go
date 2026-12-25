package podcairn

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
)

// Resolve saved preferences and external configuration before catalogue
// recovery, inventory or service admission. No bootstrap values are read
// from the local store.
func (r *archiveRoots) resolveSettings(ctx context.Context, cfg Config, readOnly bool) error {
	return r.resolveAdmittedSettings(ctx, cfg, readOnly, nil)
}

func (r *archiveRoots) resolveAdmittedSettings(ctx context.Context, cfg Config, readOnly bool, admit func(Config, settingsRecord) error) error {
	var effective localPreferences
	prepare := func(record settingsRecord) error {
		var err error
		_, effective, err = resolveLocalPreferences(record.saved, cfg.preferenceOverrides)
		if err != nil {
			return err
		}
		resolved := cfg.withPreferences(effective, record.revision)
		if err = validateExternalBootstrap(resolved); err != nil {
			return err
		}
		if err = sharedDisk.setDeploymentPolicy(effective.reserve); err != nil {
			return err
		}
		r.configuration = resolved
		if admit != nil {
			return admit(resolved, record)
		}
		return nil
	}
	if r.settings == nil {
		var err error
		r.settings, err = openAdmittedSettingsStore(ctx, r.config, r.id, readOnly, cfg.preferenceOverrides, prepare)
		if err != nil {
			return err
		}
	} else {
		record, err := r.settings.read(ctx)
		if err != nil {
			return err
		}
		if err = prepare(record); err != nil {
			return err
		}
	}
	// Recovery temporarily reinstates its conservative scratch reserve.
	return sharedDisk.setDeploymentPolicy(effective.reserve)
}

func validateExternalBootstrap(cfg Config) error {
	for _, v := range []string{cfg.AuthHashFile, cfg.TLSCertFile, cfg.TLSKeyFile} {
		if v != "" && (!filepath.IsAbs(v) || filepath.Clean(v) != v) {
			return errManagementConfig
		}
	}
	_, err := managementGate(cfg)
	return err
}

// Snapshot restore acquires the roots independently; the retained local
// store, not a copied catalogue, determines the destination preferences.
func readArchiveConfig(ctx context.Context, r *archiveRoots, cfg Config) (Config, error) {
	if err := r.permissions.checkRequested(cfg); err != nil {
		return cfg, err
	}
	if err := r.resolveSettings(ctx, cfg, true); err != nil {
		return cfg, err
	}
	return r.permissions.effectiveConfig(r.configuration), nil
}
func openRuntimeArchive(ctx context.Context, cfg Config, requireMount bool) (*archiveRoots, Config, error) {
	r, e := acquireAdmittedRoots(ctx, cfg, requireMount, false, false, func(_ *archiveRoots, resolved Config, _ settingsRecord) error {
		if err := validateInitialListener(ctx, resolved); err != nil {
			return err
		}
		_, err := managementTLSConfig(resolved)
		return err
	})
	if e != nil {
		return nil, cfg, e
	}
	cfg = r.configuration
	if r.catalogue.version != catalogueVersion {
		InitLogger(cfg.LogFormat) // the upgrade is the first thing that is logged
	}
	e = upgradeLockedCatalogue(ctx, r)
	if e != nil {
		_ = r.Close()
		return nil, cfg, e
	}
	return r, cfg, nil
}

// Provisioning requires operator-confirmed, mounted, empty roots. No normal
// implicit startup path invokes it. Complete management settings are validated
// before provisioning, including the runtime-only environment credential.
func InitializeArchive(cfg Config) (string, error) {
	return initializeArchiveConfig(context.Background(), cfg, true)
}
func initializeArchiveConfig(ctx context.Context, cfg Config, requireMount bool) (string, error) {
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return "", e
	}
	if !emptyDir(r.config) || !emptyDir(r.media) {
		_ = r.Close()
		return "", errOccupied
	}
	r, e = provisionConfiguredRoots(ctx, r, cfg)
	if e != nil {
		return "", e
	}
	defer r.Close()
	return r.id, nil
}

// Provision only a pair already checked empty, using its retained descriptors.
// A failed attempt is never retried as an ordinary startup in this invocation.
func provisionConfiguredRoots(ctx context.Context, r *archiveRoots, cfg Config) (*archiveRoots, error) {
	_, effective, e := resolveLocalPreferences(nil, cfg.preferenceOverrides)
	if e == nil {
		cfg = cfg.withPreferences(effective, "")
		e = validateExternalBootstrap(cfg)
	}
	if e == nil {
		e = validateInitialListener(ctx, cfg)
	}
	if e == nil {
		_, e = managementTLSConfig(cfg)
	}
	if e != nil {
		_ = r.Close()
		return nil, e
	}
	permissions, e := requestedArchivePermissions(cfg)
	if e != nil {
		_ = r.Close()
		return nil, e
	}
	if e = sharedDisk.setDeploymentPolicy(effective.reserve); e != nil {
		_ = r.Close()
		return nil, e
	}
	r, e = initializeVerifiedEmptyRoots(ctx, r, permissions)
	if e != nil {
		return nil, e
	}
	record, e := r.settings.read(ctx)
	if e != nil {
		_ = r.Close()
		return nil, e
	}
	r.configuration = r.permissions.effectiveConfig(cfg.withPreferences(effective, record.revision))
	return r, nil
}

// Only the explicit startup option may provision. Existing or uncertain state
// takes the normal validated open path, never an initialize-on-error fallback.
// An empty root paired with any nonempty root is always refused.
//
// A config root that holds only one catalogue backup folder is an operator's
// request to move that archive here, with or without the option.
func openStartupArchive(ctx context.Context, cfg Config, requireMount, initIfEmpty bool) (*archiveRoots, Config, error) {
	if name, e := movedSnapshot(cfg, requireMount); e != nil {
		return nil, cfg, e
	} else if name != "" {
		if e = restoreCatalogueSnapshot(ctx, cfg, filepath.Join(cfg.ConfigDir, name), requireMount, nil); e != nil {
			return nil, cfg, &movedArchiveError{e}
		}
		slog.Info("catalogue backup restored", "next", "review network rules and RSS credentials, then resume the podcasts", "cleanup", "the backup folder in the config directory can be removed")
		return openRuntimeArchive(ctx, cfg, requireMount)
	}
	if !initIfEmpty {
		return openRuntimeArchive(ctx, cfg, requireMount)
	}
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return nil, cfg, e
	}
	configEmpty, mediaEmpty := emptyDir(r.config), emptyDir(r.media)
	if configEmpty && mediaEmpty {
		r, e = provisionConfiguredRoots(ctx, r, cfg)
		if e == nil {
			cfg = r.configuration
		}
		return r, cfg, e
	}
	_ = r.Close()
	if configEmpty != mediaEmpty {
		return nil, cfg, errOccupied
	}
	return openRuntimeArchive(ctx, cfg, requireMount)
}

// movedArchiveError marks a refused move, which has its own instructions.
type movedArchiveError struct{ cause error }

func (e *movedArchiveError) Error() string { return "move to this installation refused" }
func (e *movedArchiveError) Unwrap() error { return e.cause }

func movedSnapshot(cfg Config, requireMount bool) (string, error) {
	r, e := openDistinctRoots(cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return "", e
	}
	defer r.Close()
	name, e := placedSnapshot(r.config)
	if errors.Is(e, errPlacedSnapshot) {
		e = &movedArchiveError{e}
	}
	return name, e
}

// Normal open never recreates missing local settings.
func openConfiguredArchive(ctx context.Context, cfg Config, requireMount bool) (*archiveRoots, Config, error) {
	return openConfiguredArchiveMode(ctx, cfg, requireMount, false)
}
func openConfiguredArchiveMode(ctx context.Context, cfg Config, requireMount, readOnly bool) (*archiveRoots, Config, error) {
	return openConfiguredArchivePolicy(ctx, cfg, requireMount, readOnly, false)
}
func openConfiguredArchivePolicy(ctx context.Context, cfg Config, requireMount, readOnly, refuseJournal bool) (*archiveRoots, Config, error) {
	r, e := acquireConfiguredRoots(ctx, cfg, requireMount, readOnly, refuseJournal)
	if e != nil {
		return nil, cfg, e
	}
	return r, r.configuration, nil
}
