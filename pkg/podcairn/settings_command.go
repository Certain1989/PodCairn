package podcairn

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"golang.org/x/sys/unix"
)

const settingsRecoveryPending = "settings-recovery-pending"

// Stopped administrative operations require the two existing writer locks and
// filesystem ownership, not a working HTTP authentication provider.
func stoppedSettingsConfig(cfg Config) Config {
	return Config{ConfigDir: cfg.ConfigDir, MediaDir: cfg.MediaDir,
		ManagementMode: "headless", MediaPermissionProfile: cfg.MediaPermissionProfile,
		MediaReaderGID: cfg.MediaReaderGID, deploymentOverrides: cfg.deploymentOverrides,
		preferenceOverrides: cfg.preferenceOverrides}
}

type settingsCommand struct {
	ArchiveID string             `json:"archive_id"`
	Revision  string             `json:"revision,omitempty"`
	Values    map[string]*string `json:"values,omitempty"`
	Fields    []string           `json:"fields,omitempty"`
	Confirm   bool               `json:"confirm,omitempty"`
}

type settingsStatus struct {
	ArchiveID string           `json:"archive_id"`
	Revision  string           `json:"revision"`
	Saved     preferenceValues `json:"saved"`
	Effective preferenceValues `json:"effective"`
	Defaults  preferenceValues `json:"defaults"`
	Locked    preferenceValues `json:"locked"`
}

func describeSettings(id string, record settingsRecord, overrides preferenceValues) (settingsStatus, error) {
	_, effective, err := resolveLocalPreferences(record.saved, overrides)
	if err != nil {
		return settingsStatus{}, err
	}
	return settingsStatus{id, record.revision, record.saved, effective.values(), defaultLocalPreferences().values(), overrides}, nil
}

func RunConfigure(cfg Config, action string, input io.Reader, output io.Writer) error {
	return runConfigure(context.Background(), cfg, action, input, output, true)
}

var errSettingsValid = errors.New("the saved settings can be read; use reset")

// errSavedUnanswered: the change is saved, only the answer is missing.
var errSavedUnanswered = errors.New("the settings are saved, but the answer could not be written")

// ConfigureDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func ConfigureDiagnostic(e error) string {
	switch {
	case errors.Is(e, errSavedUnanswered):
		return errSavedUnanswered.Error()
	case errors.Is(e, errSettingsUncertain), errors.Is(e, errCatalogueUncertain):
		return OfflineDiagnostic(e)
	case errors.Is(e, errSettingsConflict), errors.Is(e, errStaleSettings):
		return "the settings were not changed: they have changed since they were read; read them again"
	case errors.Is(e, errSettingsValid):
		return "the settings were not changed: " + errSettingsValid.Error()
	}
	return "the settings were not changed" + knownRefusal(e)
}

// ManageDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func ManageDiagnostic(e error) string {
	return "the action did not finish; look at the podcast before you repeat it" + knownRefusal(e)
}

// knownRefusal gives a reason that is certain and that the user can end.
func knownRefusal(e error) string {
	switch {
	case errors.Is(e, errCatalogueUncertain), errors.Is(e, errSettingsUncertain):
		return ": " + failureCategory(e)
	case errors.Is(e, context.Canceled): // whatever failed after that says nothing else
		return ": it was interrupted"
	case errors.Is(e, errWriterBusy), errors.Is(e, errBudget), errors.Is(e, errUnfinishedStart), errors.Is(e, errCatalogueNewer), errors.Is(e, errCatalogueSkipped), errors.Is(e, errCatalogueOlder):
		return ": " + failureCategory(e)
	}
	return ""
}

// answer writes what a command has read, or what holds after its change.
func answer(output io.Writer, v any, saved bool) error {
	e := json.NewEncoder(output).Encode(v)
	if e != nil && saved {
		return errors.Join(errSavedUnanswered, e)
	}
	return e
}

func runConfigure(ctx context.Context, cfg Config, action string, input io.Reader, output io.Writer, requireMount bool) error {
	cfg = stoppedSettingsConfig(cfg)
	if action == "backup-policy-list" || action == "backup-policy-set" {
		return stoppedBackupPolicy(ctx, cfg, action, input, output, requireMount)
	}
	var request settingsCommand
	switch action {
	case "list":
	case "patch", "reset", "recover-defaults":
		raw, err := readBounded(input, 16<<10)
		if err != nil || strictJSONDocument(raw, &request) != nil || !validRootBinding(request.ArchiveID) {
			return errLocalSettings
		}
	default:
		return errLocalSettings
	}
	if action == "recover-defaults" {
		if !request.Confirm || request.Revision != "" || request.Values != nil || request.Fields != nil {
			return errLocalSettings
		}
		return recoverLocalDefaults(ctx, cfg, request.ArchiveID, requireMount)
	}
	patch := request.Values
	if action != "list" {
		if !validRootBinding(request.Revision) || request.Confirm {
			return errLocalSettings
		}
		if action == "reset" {
			if len(request.Fields) == 0 || request.Values != nil {
				return errLocalSettings
			}
			patch = make(map[string]*string, len(request.Fields))
			for _, name := range request.Fields {
				if _, exists := patch[name]; exists {
					return errLocalSettings
				}
				patch[name] = nil
			}
		} else if len(patch) == 0 || request.Fields != nil {
			return errLocalSettings
		}
	}
	r, err := acquireAdmittedRoots(ctx, cfg, requireMount, action == "list", action == "list", func(r *archiveRoots, _ Config, record settingsRecord) error {
		if action == "list" {
			return nil
		}
		if request.ArchiveID != r.id {
			return errLocalSettings
		}
		_, _, err := validateSettingsPatch(record, request.Revision, patch, cfg.preferenceOverrides)
		return err
	})
	if err != nil {
		return err
	}
	defer r.Close()
	record, err := r.settings.read(ctx)
	if err != nil {
		return err
	}
	if action != "list" {
		record, err = r.settings.save(ctx, request.Revision, patch, cfg.preferenceOverrides)
		if err != nil {
			return err
		}
	}
	status, err := describeSettings(r.id, record, cfg.preferenceOverrides)
	if err != nil {
		return err
	}
	return answer(output, status, action != "list")
}

// Recovery is an explicit no-clobber operation. First prove an intact, bound,
// journal-free catalogue without writing to it. Never replace a valid store.
// A durable pending marker prevents admission after interrupted preservation.
func recoverLocalDefaults(ctx context.Context, cfg Config, id string, requireMount bool) error {
	_, effective, err := resolveLocalPreferences(nil, cfg.preferenceOverrides)
	if err != nil {
		return err
	}
	r, err := lockBoundArchiveRoots(ctx, cfg, requireMount)
	if err != nil {
		return err
	}
	defer r.Close()
	if r.id != id {
		return errLocalSettings
	}
	r.catalogue, err = openCatalogueMode(ctx, r.config, id, false, true)
	if err != nil {
		return err
	}
	if err = r.catalogue.fullIntegrity(ctx); err != nil {
		return err
	}
	if err = r.loadPermissions(ctx); err != nil {
		return err
	}
	if err = r.permissions.checkRequested(cfg); err != nil {
		return err
	}
	if pathExistsAt(r.config, settingsRecoveryScratch) {
		return errSettingsUncertain
	}
	if existing, e := openSettingsStore(ctx, r.config, id, true); e == nil {
		existing.Close()
		return errSettingsValid
	} else if errors.Is(e, errSettingsVersion) {
		return e
	}
	// Do not discard a journal that may contain a recoverable generation.
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if pathExistsAt(r.config, settingsName+suffix) {
			return errSettingsUncertain
		}
	}
	if err = sharedDisk.setDeploymentPolicy(effective.reserve); err != nil {
		return err
	}
	release, err := reserveEssentialDisk(r.config, settingsWriteHeadroom)
	if err != nil {
		return err
	}
	release()
	exists := pathExistsAt(r.config, settingsName)
	if exists {
		f, e := openRegularAt(r.config, settingsName, unix.O_RDONLY, 0)
		if e != nil {
			return e
		}
		safe := privateRegular(f)
		closeErr := f.Close()
		if !safe || closeErr != nil {
			return errLocalSettings
		}
	}
	name, err := randomName("settings-preserved-")
	if err != nil {
		return err
	}
	// Marker contains the identity of the recovery evidence directory. On any
	// failure it and all bytes remain for explicit operator reconciliation.
	if err = privateOutput(r.config, settingsRecoveryPending, func(w io.Writer) error { _, e := io.WriteString(w, name+"\n"); return e }); err != nil {
		if pathExistsAt(r.config, settingsRecoveryPending) {
			err = errors.Join(errSettingsUncertain, err)
		}
		return err
	}
	if exists {
		d, e := mkdirOwned(r.config, name)
		if e != nil {
			return errors.Join(errSettingsUncertain, e)
		}
		defer d.Close()
		if unix.Renameat2(int(r.config.Fd()), settingsName, int(d.Fd()), settingsName, unix.RENAME_NOREPLACE) != nil || d.Sync() != nil || r.config.Sync() != nil {
			return errSettingsUncertain
		}
	}
	s, err := initSettingsStore(ctx, r.config, id)
	if err != nil {
		return errors.Join(errSettingsUncertain, err)
	}
	if s.Close() != nil {
		return errSettingsUncertain
	}
	if err = unix.Unlinkat(int(r.config.Fd()), settingsRecoveryPending, 0); err != nil || r.config.Sync() != nil {
		return errSettingsUncertain
	}
	return nil
}

// Only the existing catalogue schedule is editable; no path, manual attempt,
// arbitrary action or retention operation is admitted by this command.
type stoppedBackupPolicyRequest struct {
	ArchiveID string  `json:"archive_id"`
	Revision  string  `json:"revision"`
	Enabled   *bool   `json:"enabled"`
	Weekdays  *int    `json:"weekdays"`
	Minute    *int    `json:"minute"`
	Keep      *int    `json:"keep"`
	Zone      *string `json:"zone"`
}
type stoppedBackupPolicyStatus struct {
	ArchiveID string `json:"archive_id"`
	Revision  string `json:"revision"`
	Enabled   bool   `json:"enabled"`
	Weekdays  int    `json:"weekdays"`
	Minute    int    `json:"minute"`
	Keep      int    `json:"keep"`
	Zone      string `json:"zone"`
}

func stoppedBackupPolicy(ctx context.Context, cfg Config, action string, input io.Reader, output io.Writer, requireMount bool) error {
	var req stoppedBackupPolicyRequest
	if action == "backup-policy-set" {
		raw, err := readBounded(input, 4096)
		if err != nil || strictJSONDocument(raw, &req) != nil || !validRootBinding(req.ArchiveID) || len(req.Revision) != 64 || req.Enabled == nil || req.Weekdays == nil || req.Minute == nil || req.Keep == nil || req.Zone == nil {
			return errSnapshotPolicy
		}
		if _, err = hex.DecodeString(req.Revision); err != nil {
			return errSnapshotPolicy
		}
	}
	r, err := acquireConfiguredRoots(ctx, cfg, requireMount, action == "backup-policy-list", true)
	if err != nil {
		return err
	}
	defer r.Close()
	if action == "backup-policy-set" {
		if r.id != req.ArchiveID {
			return errSnapshotPolicy
		}
		state, e := loadSnapshotSchedule(ctx, r.catalogue)
		if e != nil || state.Result == "running" {
			return errSnapshotPolicy
		}
		p := snapshotPolicy{*req.Enabled, *req.Weekdays, *req.Minute, *req.Keep, *req.Zone}
		if p.Keep == 0 {
			p.Enabled = false
		}
		if _, err = p.location(); err != nil {
			return err
		}
		// Enabling a scheduled writer requires the separately mounted, checked
		// backup destination. Inspect only; do not create backup owner state here.
		if p.Enabled {
			d, e := externalRoot(catalogueSnapshotRoot, r.config, r.media)
			if e != nil {
				return e
			}
			if requireMount {
				_, e = qualifiedMount(d, catalogueSnapshotRoot)
			}
			closeErr := d.Close()
			if errors.Join(e, closeErr) != nil {
				return errSnapshotPolicy
			}
		}
		s := newSnapshotScheduler(ctx, r, catalogueSnapshotRoot, requireMount)
		if err = s.configure(ctx, p, time.Now(), req.Revision); err != nil {
			return err
		}
	}
	state, err := loadSnapshotSchedule(ctx, r.catalogue)
	if err != nil && action == "backup-policy-set" {
		return errors.Join(errSavedUnanswered, err)
	}
	if err != nil {
		return err
	}
	return answer(output, stoppedBackupPolicyStatus{r.id, state.snapshotPolicy.token(), state.Enabled, state.Weekdays, state.Minute, state.Keep, state.Zone}, action == "backup-policy-set")
}
