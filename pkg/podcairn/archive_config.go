package podcairn

import (
	"context"
	"encoding/json"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const archiveConfigName = "config.json"

type archiveConfigFile struct {
	Version          int    `json:"version"`
	ArchiveID        string `json:"archive_id"`
	PollInterval     string `json:"poll_interval"`
	VerifyInterval   string `json:"verify_interval,omitempty"`
	DownloadWorkers  int    `json:"download_workers"`
	LogFormat        string `json:"log_format"`
	ManagementMode   string `json:"management_mode"`
	ListenAddr       string `json:"listen_addr"`
	PublicOrigin     string `json:"public_origin,omitempty"`
	AuthUser         string `json:"auth_user,omitempty"`
	AuthHashFile     string `json:"auth_hash_file,omitempty"`
	TrustedProxyIP   string `json:"trusted_proxy_ip,omitempty"`
	TrustedProxyHost string `json:"trusted_proxy_host,omitempty"`
	TLSCertFile      string `json:"tls_cert_file,omitempty"`
	TLSKeyFile       string `json:"tls_key_file,omitempty"`
}

func settingsFile(cfg Config, id string) archiveConfigFile {
	verify := "off"
	if cfg.VerifyInterval != 0 {
		verify = cfg.VerifyInterval.String()
	}
	return archiveConfigFile{VerifyInterval: verify, Version: 1, ArchiveID: id, PollInterval: cfg.PollInterval.String(), DownloadWorkers: cfg.DownloadWorkers, LogFormat: cfg.LogFormat, ManagementMode: cfg.ManagementMode, ListenAddr: cfg.ListenAddr, PublicOrigin: cfg.PublicOrigin, AuthUser: cfg.AuthUser, AuthHashFile: cfg.AuthHashFile, TrustedProxyIP: cfg.TrustedProxyIP, TrustedProxyHost: cfg.TrustedProxyHost, TLSCertFile: cfg.TLSCertFile, TLSKeyFile: cfg.TLSKeyFile}
}
func checkedSettings(s archiveConfigFile, cfg Config, id string) (Config, error) {
	if s.Version != 1 || s.ArchiveID != id || !validRootBinding(id) {
		return cfg, errManagementConfig
	}
	d, e := time.ParseDuration(s.PollInterval)
	if e != nil || d < time.Minute || s.DownloadWorkers < 1 || s.DownloadWorkers > 2 || s.LogFormat != "text" && s.LogFormat != "json" {
		return cfg, errManagementConfig
	}
	cfg.PollInterval = d
	cfg.VerifyInterval = 0
	if s.VerifyInterval != "" && s.VerifyInterval != "off" {
		interval, e := time.ParseDuration(s.VerifyInterval)
		if e != nil || interval < 24*time.Hour {
			return cfg, errManagementConfig
		}
		cfg.VerifyInterval = interval
	}
	cfg.DownloadWorkers = s.DownloadWorkers
	cfg.LogFormat = s.LogFormat
	cfg.ManagementMode = s.ManagementMode
	cfg.ListenAddr = s.ListenAddr
	cfg.PublicOrigin = s.PublicOrigin
	cfg.AuthUser = s.AuthUser
	// The saved hash-file reference selects file mode. Basic with no saved
	// reference requires the runtime environment verifier on every open.
	// Never copy the environment password or verifier into settingsFile.
	cfg.AuthHashFile = s.AuthHashFile
	cfg.TrustedProxyIP = s.TrustedProxyIP
	cfg.TrustedProxyHost = s.TrustedProxyHost
	cfg.TLSCertFile = s.TLSCertFile
	cfg.TLSKeyFile = s.TLSKeyFile
	// Credential/hash and TLS references must be explicit. A file outside
	// the private configuration root is an external reference; its bytes
	// are not implicitly included in a portable recovery bundle.
	for _, v := range []string{cfg.AuthHashFile, cfg.TLSCertFile, cfg.TLSKeyFile} {
		if v != "" && (!filepath.IsAbs(v) || filepath.Clean(v) != v) {
			return cfg, errManagementConfig
		}
	}
	if _, e = managementGate(cfg); e != nil {
		return cfg, e
	}
	return cfg, nil
}

// Explicitly saved deployment settings are the fallback and backup representation.
// Environment overlays are effective for this invocation only.
func readArchiveSettings(r *archiveRoots) (archiveConfigFile, error) {
	var s archiveConfigFile
	if pathExistsAt(r.config, metadataHoldName) {
		return s, errMetadataUncertain
	}
	f, e := openRegularAt(r.config, archiveConfigName, unix.O_RDONLY, 0)
	if e != nil {
		return s, errManagementConfig
	}
	if !privateRegular(f) {
		_ = f.Close()
		return s, errManagementConfig
	}
	raw, e := readBounded(f, maxMetaJSON)
	ce := f.Close()
	if e != nil || ce != nil || strictLegacyJSON(raw, &s) != nil {
		return s, errManagementConfig
	}
	return s, nil
}
func readArchiveConfig(r *archiveRoots, cfg Config) (Config, error) {
	if e := r.permissions.checkRequested(cfg); e != nil {
		return cfg, e
	}
	cfg = r.permissions.effectiveConfig(cfg)
	s, e := readArchiveSettings(r)
	if e != nil {
		return cfg, e
	}
	return effectiveDeploymentSettings(s, cfg, r.id)
}
func effectiveDeploymentSettings(s archiveConfigFile, cfg Config, id string) (Config, error) {
	o := cfg.deploymentOverrides
	if o["MANAGEMENT_MODE"] {
		s.ManagementMode = cfg.ManagementMode
	}
	if o["PUBLIC_ORIGIN"] {
		s.PublicOrigin = cfg.PublicOrigin
	}
	if o["AUTH_USER"] {
		s.AuthUser = cfg.AuthUser
	}
	if o["AUTH_HASH_FILE"] {
		s.AuthHashFile = cfg.AuthHashFile
	}
	if o["AUTH_PASSWORD"] {
		// Explicit password selects runtime mode, never saves the verifier.
		if cfg.authPasswordHash == nil || o["AUTH_HASH_FILE"] && cfg.AuthHashFile != "" {
			return cfg, errManagementConfig
		}
		s.AuthHashFile = ""
	}
	if o["TRUSTED_PROXY_IP"] {
		s.TrustedProxyIP = cfg.TrustedProxyIP
		if cfg.TrustedProxyIP != "" && !o["TRUSTED_PROXY_HOST"] {
			s.TrustedProxyHost = ""
		}
	}
	if o["TRUSTED_PROXY_HOST"] {
		s.TrustedProxyHost = cfg.TrustedProxyHost
		if cfg.TrustedProxyHost != "" && !o["TRUSTED_PROXY_IP"] {
			s.TrustedProxyIP = ""
		}
	}
	if o["TLS_CERT_FILE"] {
		s.TLSCertFile = cfg.TLSCertFile
	}
	if o["TLS_KEY_FILE"] {
		s.TLSKeyFile = cfg.TLSKeyFile
	}
	if o["LISTEN_ADDR"] || o["PORT"] {
		s.ListenAddr = cfg.ListenAddr
	}
	if o["POLL_INTERVAL"] {
		s.PollInterval = cfg.PollInterval.String()
	}
	if o["VERIFY_INTERVAL"] {
		s.VerifyInterval = "off"
		if cfg.VerifyInterval != 0 {
			s.VerifyInterval = cfg.VerifyInterval.String()
		}
	}
	if o["DOWNLOAD_WORKERS"] {
		s.DownloadWorkers = cfg.DownloadWorkers
	}
	if o["LOG_FORMAT"] {
		s.LogFormat = cfg.LogFormat
	}
	return checkedSettings(s, cfg, id)
}
func openRuntimeArchive(ctx context.Context, cfg Config, requireMount bool) (*archiveRoots, Config, error) {
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, requireMount)
	if e != nil {
		return nil, cfg, e
	}
	cfg, e = readArchiveConfig(r, cfg)
	if e == nil {
		e = validateInitialListener(ctx, cfg)
	}
	if e == nil {
		_, e = managementTLSConfig(cfg)
	}
	if e == nil {
		e = upgradeLockedCatalogue(ctx, r)
	}
	if e != nil {
		_ = r.Close()
		return nil, cfg, e
	}
	return r, cfg, nil
}
func writeArchiveConfig(r *archiveRoots, cfg Config, initial bool) error {
	s := settingsFile(cfg, r.id)
	if _, e := checkedSettings(s, cfg, r.id); e != nil {
		return e
	}
	return writeArchiveSettings(r, s, initial)
}

// Persist explicitly validated saved settings, never the transient overlay.
// Restoration may remap the saved file references without persisting the
// effective deployment configuration used for validation.
func writeArchiveSettings(r *archiveRoots, s archiveConfigFile, initial bool) error {
	if s.Version != 1 || s.ArchiveID != r.id || !validRootBinding(r.id) {
		return errManagementConfig
	}
	raw, e := json.MarshalIndent(s, "", "  ")
	if e != nil {
		return e
	}
	raw = append(raw, '\n')
	if initial {
		f, e := openRegularAt(r.config, archiveConfigName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
		if e != nil {
			return e
		}
		n, we := f.Write(raw)
		se, ce := f.Sync(), f.Close()
		if n != len(raw) || we != nil || se != nil || ce != nil || r.config.Sync() != nil {
			return errMetadataUncertain
		}
		return nil
	}
	f, e := openRegularAt(r.config, archiveConfigName, unix.O_RDONLY, 0)
	if e != nil {
		return e
	}
	ok := privateRegular(f)
	ce := f.Close()
	if !ok || ce != nil {
		return errManagementConfig
	}
	return writeLegacyJSON(filepath.Join(anchorDir(r.config), archiveConfigName), raw)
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
	fakeID := "00000000000000000000000000000000"
	checked, e := checkedSettings(settingsFile(cfg, fakeID), cfg, fakeID)
	if e == nil {
		e = validateInitialListener(ctx, checked)
	}
	if e == nil {
		_, e = managementTLSConfig(checked)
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
	r, e = initializeVerifiedEmptyRoots(ctx, r, permissions)
	if e != nil {
		return nil, e
	}
	if e = writeArchiveConfig(r, cfg, true); e != nil {
		_ = r.Close()
		return nil, e
	}
	return r, nil
}

// Only the explicit startup option may provision. Existing or uncertain state
// takes the normal validated open path, never an initialize-on-error fallback.
// An empty root paired with any nonempty root is always refused.
func openStartupArchive(ctx context.Context, cfg Config, requireMount, initIfEmpty bool) (*archiveRoots, Config, error) {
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
			cfg = r.permissions.effectiveConfig(cfg)
		}
		return r, cfg, e
	}
	_ = r.Close()
	if configEmpty != mediaEmpty {
		return nil, cfg, errOccupied
	}
	return openRuntimeArchive(ctx, cfg, requireMount)
}

func ConfigureArchive(cfg Config) error {
	r, e := acquireArchiveRoots(context.Background(), cfg.ConfigDir, cfg.MediaDir, true)
	if e != nil {
		return e
	}
	defer r.Close()
	return configureLockedArchive(context.Background(), r, cfg)
}

// A stopped-writer configuration change deliberately replaces the saved
// deployment settings, but must pass the same admission checks as startup.
func configureLockedArchive(ctx context.Context, r *archiveRoots, cfg Config) error {
	if e := r.permissions.checkRequested(cfg); e != nil {
		return e
	}
	checked, e := checkedSettings(settingsFile(cfg, r.id), cfg, r.id)
	if e != nil {
		return e
	}
	if e = validateInitialListener(ctx, checked); e != nil {
		return e
	}
	if _, e = managementTLSConfig(checked); e != nil {
		return e
	}
	return writeArchiveConfig(r, checked, false)
}

// Open v2 only. The legacy writer is not available through normal startup or
// local management. Missing configuration is never regenerated implicitly.
func openConfiguredArchive(ctx context.Context, cfg Config, requireMount bool) (*archiveRoots, Config, error) {
	return openConfiguredArchiveMode(ctx, cfg, requireMount, false)
}
func openConfiguredArchiveMode(ctx context.Context, cfg Config, requireMount, readOnly bool) (*archiveRoots, Config, error) {
	return openConfiguredArchivePolicy(ctx, cfg, requireMount, readOnly, false)
}
func openConfiguredArchivePolicy(ctx context.Context, cfg Config, requireMount, readOnly, refuseJournal bool) (*archiveRoots, Config, error) {
	r, e := acquireArchiveRootsPolicy(ctx, cfg.ConfigDir, cfg.MediaDir, requireMount, readOnly, refuseJournal)
	if e != nil {
		return nil, cfg, e
	}
	cfg, e = readArchiveConfig(r, cfg)
	if e != nil {
		_ = r.Close()
		return nil, cfg, e
	}
	return r, cfg, nil
}
