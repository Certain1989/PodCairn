package podcairn

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Full bundles retain the source's local settings as recovery evidence, not
// as configuration authority over a destination writer.
type settingsBackupEvidence struct {
	Version int    `json:"version"`
	Schema  string `json:"schema"`
	SHA256  string `json:"sha256"`
}

type bootstrapReference struct {
	Path     string `json:"path"`
	External bool   `json:"external"`
	SHA256   string `json:"sha256,omitempty"`
}

type bootstrapEvidence struct {
	Mode       string                        `json:"management_mode"`
	Inputs     []string                      `json:"inputs"`
	References map[string]bootstrapReference `json:"references,omitempty"`
}

// Directory lookup credentials are external-only. An invalid optional path
// inside an archive root must not cause actual secret material to be copied
// with that root. Only a checked absence permits the backup to proceed.
func directoryReferenceRoot(cfg Config, path string) (root, relative string) {
	if !filepath.IsAbs(path) {
		return "", ""
	}
	for _, candidate := range []struct{ name, path string }{{"config", cfg.ConfigDir}, {"media", cfg.MediaDir}} {
		if candidate.path != "" && pathWithin(candidate.path, path) {
			relative, err := filepath.Rel(candidate.path, path)
			if err != nil {
				return candidate.name, ""
			}
			return candidate.name, relative
		}
	}
	return "", ""
}

func absentDirectoryReference(root *os.File, relative string) bool {
	if relative == "" {
		return false
	}
	// Never follow a symlink or cross a mount. Only ENOENT proves absence;
	// an inaccessible path, dangling link or any other occupant is unsafe.
	fd, err := unix.Openat2(int(root.Fd()), relative, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err == nil {
		_ = unix.Close(fd)
	}
	return errors.Is(err, unix.ENOENT)
}

// Also refuse material captured by the inventory if an invalid reference
// appeared after the initial absence check. Check before any output is made.
func verifyAbsentDirectoryReferences(ctx context.Context, cfg Config, trees map[string]treeInventory) error {
	for _, path := range []string{cfg.DirectoryIndexKeyFile, cfg.DirectoryIndexSecretFile} {
		root, relative := directoryReferenceRoot(cfg, path)
		if root == "" {
			continue
		}
		_, present, err := trees[root].entry(ctx, relative)
		if err != nil || present {
			return errManagementConfig
		}
	}
	return nil
}

// Only named external inputs and checked file references are described. The
// environment password, verifier, OIDC credentials and arbitrary variable
// values are not serialized into the manifest.
func collectBootstrapEvidence(r *archiveRoots) (bootstrapEvidence, error) {
	cfg := r.configuration
	b := bootstrapEvidence{Mode: cfg.ManagementMode, Inputs: []string{"CONFIG_DIR", "MEDIA_DIR", "MANAGEMENT_MODE", "MEDIA_PERMISSION_PROFILE"}, References: map[string]bootstrapReference{}}
	if cfg.MediaPermissionProfile == "shared" {
		b.Inputs = append(b.Inputs, "MEDIA_READER_GID")
	}
	if cfg.ManagementMode != "headless" {
		b.Inputs = append(b.Inputs, "PUBLIC_ORIGIN", "LISTEN_ADDR")
		if cfg.ManagementMode != "oidc" {
			b.Inputs = append(b.Inputs, "AUTH_USER")
		}
		if cfg.authPasswordHash != nil {
			b.Inputs = append(b.Inputs, "AUTH_PASSWORD")
		}
		if cfg.TrustedProxyIP != "" {
			b.Inputs = append(b.Inputs, "TRUSTED_PROXY_IP")
		}
		if cfg.TrustedProxyHost != "" {
			b.Inputs = append(b.Inputs, "TRUSTED_PROXY_HOST")
		}
	}
	if cfg.ManagementMode == "oidc" {
		b.Inputs = append(b.Inputs, "OIDC_ISSUER", "OIDC_CLIENT_ID")
		for _, v := range []struct{ name, value string }{{"OIDC_ALLOWED_SUBJECT", cfg.OIDCAllowedSubject}, {"OIDC_GROUP_CLAIM", cfg.OIDCGroupClaim}, {"OIDC_REQUIRED_GROUP", cfg.OIDCRequiredGroup}, {"OIDC_SCOPES", cfg.OIDCScopes}, {"OIDC_PROVIDER_NAME", cfg.OIDCProviderName}, {"OIDC_AUTO_LOGIN", cfg.OIDCAutoLogin}} {
			if v.value != "" {
				b.Inputs = append(b.Inputs, v.name)
			}
		}
	}
	if cfg.RepairBackupDir != "" {
		b.Inputs = append(b.Inputs, "REPAIR_BACKUP_DIR")
	}
	for _, v := range []struct {
		name, path       string
		secret, optional bool
	}{
		{"AUTH_HASH_FILE", cfg.AuthHashFile, true, false},
		{"TLS_CERT_FILE", cfg.TLSCertFile, false, false},
		{"TLS_KEY_FILE", cfg.TLSKeyFile, true, false},
		{"OIDC_CLIENT_SECRET_FILE", cfg.OIDCClientSecretFile, true, false},
		{"DIRECTORY_PODCAST_INDEX_KEY_FILE", cfg.DirectoryIndexKeyFile, true, true},
		{"DIRECTORY_PODCAST_INDEX_SECRET_FILE", cfg.DirectoryIndexSecretFile, true, true},
	} {
		if v.path == "" || cfg.ManagementMode == "headless" && !v.optional || v.name == "OIDC_CLIENT_SECRET_FILE" && cfg.ManagementMode != "oidc" || v.name == "AUTH_HASH_FILE" && cfg.ManagementMode != "basic" {
			continue
		}
		b.Inputs = append(b.Inputs, v.name)
		if v.optional {
			root, relative := directoryReferenceRoot(cfg, v.path)
			if root != "" {
				dir := r.config
				if root == "media" {
					dir = r.media
				}
				if !absentDirectoryReference(dir, relative) {
					return b, errManagementConfig
				}
				continue
			}
		}
		if !filepath.IsAbs(v.path) || filepath.Clean(v.path) != v.path || len(v.path) > 4096 {
			if v.optional {
				continue
			}
			return b, errManagementConfig
		}
		external := !pathWithin(cfg.ConfigDir, v.path)
		if pathWithin(cfg.MediaDir, v.path) {
			return b, errManagementConfig
		}
		if v.optional {
			if _, err := directoryCredential(cfg, v.path); err != nil {
				continue
			}
		}
		hash, err := referenceDigest(v.path, v.secret)
		if err != nil {
			if v.optional {
				continue
			}
			return b, err
		}
		b.References[v.name] = bootstrapReference{Path: v.path, External: external, SHA256: hash}
	}
	slices.Sort(b.Inputs)
	return b, nil
}

func validBackupSHA(s string) bool {
	return len(s) == 64 && strings.IndexFunc(s, func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') }) < 0
}

func (m backupManifest) verifyLocalEvidence(ctx context.Context) error {
	e, ok, err := m.Trees["config"].entry(ctx, settingsName)
	known := m.LocalSettings.Version == settingsVersion && m.LocalSettings.Schema == settingsSchemaFingerprint || m.LocalSettings.Version == 1 && m.LocalSettings.Schema == settingsV1SchemaFingerprint
	if err != nil || !ok || e.Kind != "file" || e.Mode != 0600 || e.Links != 1 || e.Size <= 0 || e.Size > settingsMaxBytes || e.SHA256 != m.LocalSettings.SHA256 || !validBackupSHA(e.SHA256) || !known {
		return errLocalSettings
	}
	return nil
}

// A source reference outside the bundle is evidence only: the destination
// can choose another management mode or new credentials. Internal protected
// files must still match the exact verified source inventory.
func (m backupManifest) verifyBootstrapEvidence(ctx context.Context) error {
	b := m.Bootstrap
	if b.Mode != "basic" && b.Mode != "oidc" && b.Mode != "external" && b.Mode != "headless" {
		return errManagementConfig
	}
	known := []string{"CONFIG_DIR", "MEDIA_DIR", "MANAGEMENT_MODE", "MEDIA_PERMISSION_PROFILE", "MEDIA_READER_GID", "PUBLIC_ORIGIN", "LISTEN_ADDR", "AUTH_USER", "AUTH_PASSWORD", "TRUSTED_PROXY_IP", "TRUSTED_PROXY_HOST", "OIDC_ISSUER", "OIDC_CLIENT_ID", "OIDC_ALLOWED_SUBJECT", "OIDC_GROUP_CLAIM", "OIDC_REQUIRED_GROUP", "OIDC_SCOPES", "OIDC_PROVIDER_NAME", "OIDC_AUTO_LOGIN", "REPAIR_BACKUP_DIR", "AUTH_HASH_FILE", "TLS_CERT_FILE", "TLS_KEY_FILE", "OIDC_CLIENT_SECRET_FILE", "DIRECTORY_PODCAST_INDEX_KEY_FILE", "DIRECTORY_PODCAST_INDEX_SECRET_FILE"}
	if len(b.Inputs) > len(known) || !slices.IsSorted(b.Inputs) {
		return errManagementConfig
	}
	for i, name := range b.Inputs {
		if !slices.Contains(known, name) || i > 0 && name == b.Inputs[i-1] {
			return errManagementConfig
		}
	}
	for _, name := range []string{"CONFIG_DIR", "MEDIA_DIR", "MANAGEMENT_MODE", "MEDIA_PERMISSION_PROFILE"} {
		if !slices.Contains(b.Inputs, name) {
			return errManagementConfig
		}
	}
	has := func(name string) bool { return slices.Contains(b.Inputs, name) }
	if b.Mode != "headless" {
		if !has("PUBLIC_ORIGIN") || !has("LISTEN_ADDR") || b.Mode != "oidc" && !has("AUTH_USER") {
			return errManagementConfig
		}
		proxy := has("TRUSTED_PROXY_IP") || has("TRUSTED_PROXY_HOST")
		if has("TRUSTED_PROXY_IP") && has("TRUSTED_PROXY_HOST") || proxy && (has("TLS_CERT_FILE") || has("TLS_KEY_FILE")) || !proxy && (b.Mode == "external" || !has("TLS_CERT_FILE") || !has("TLS_KEY_FILE")) {
			return errManagementConfig
		}
		if b.Mode == "basic" && has("AUTH_PASSWORD") == has("AUTH_HASH_FILE") {
			return errManagementConfig
		}
		if b.Mode == "oidc" && (!has("OIDC_ISSUER") || !has("OIDC_CLIENT_ID") || !has("OIDC_CLIENT_SECRET_FILE") || !has("OIDC_ALLOWED_SUBJECT") && !has("OIDC_REQUIRED_GROUP")) {
			return errManagementConfig
		}
	}
	for _, name := range []string{"AUTH_HASH_FILE", "TLS_CERT_FILE", "TLS_KEY_FILE", "OIDC_CLIENT_SECRET_FILE"} {
		if _, present := b.References[name]; has(name) != present {
			return errManagementConfig
		}
	}
	for name, ref := range b.References {
		if !slices.Contains([]string{"AUTH_HASH_FILE", "TLS_CERT_FILE", "TLS_KEY_FILE", "OIDC_CLIENT_SECRET_FILE", "DIRECTORY_PODCAST_INDEX_KEY_FILE", "DIRECTORY_PODCAST_INDEX_SECRET_FILE"}, name) || !slices.Contains(b.Inputs, name) || !filepath.IsAbs(ref.Path) || filepath.Clean(ref.Path) != ref.Path || len(ref.Path) > 4096 || !validBackupSHA(ref.SHA256) || ref.External == pathWithin(m.ConfigRoot, ref.Path) {
			return errManagementConfig
		}
		if !ref.External {
			if name == "OIDC_CLIENT_SECRET_FILE" || strings.HasPrefix(name, "DIRECTORY_") {
				return errManagementConfig
			}
			rel, err := filepath.Rel(m.ConfigRoot, ref.Path)
			entry, ok, e := m.Trees["config"].entry(ctx, rel)
			if err != nil || rel == "." || e != nil || !ok || entry.Kind != "file" || entry.SHA256 != ref.SHA256 || name != "TLS_CERT_FILE" && entry.Mode&0077 != 0 {
				return errManagementConfig
			}
		}
	}
	return nil
}

// Validate explicitly supplied destination references against the qualified
// source copy where necessary. Never select a credential from source metadata.
func preflightDestinationBootstrap(ctx context.Context, cfg Config, sourceConfig string) error {
	for _, p := range []*string{&cfg.AuthHashFile, &cfg.TLSCertFile, &cfg.TLSKeyFile} {
		if *p == "" {
			continue
		}
		if !filepath.IsAbs(*p) || filepath.Clean(*p) != *p || pathWithin(cfg.MediaDir, *p) {
			return errManagementConfig
		}
		if pathWithin(cfg.ConfigDir, *p) {
			rel, err := filepath.Rel(cfg.ConfigDir, *p)
			if err != nil || rel == "." {
				return errManagementConfig
			}
			*p = filepath.Join(sourceConfig, rel)
		}
	}
	if err := validateExternalBootstrap(cfg); err != nil {
		return err
	}
	if err := validateInitialListener(ctx, cfg); err != nil {
		return err
	}
	_, err := managementTLSConfig(cfg)
	return err
}

func readBackupLocalSettings(ctx context.Context, dir *os.File, id string) (settingsRecord, error) {
	f, e := openRegularAt(dir, settingsName, unix.O_RDONLY, 0)
	if e != nil {
		return settingsRecord{}, errLocalSettings
	}
	version, known := settingsFileVersion(f)
	closeErr := f.Close()
	if closeErr != nil || !known {
		return settingsRecord{}, errLocalSettings
	}
	if version == 1 {
		return readSettingsV1Record(ctx, dir, id)
	}
	s, err := openSettingsStore(ctx, dir, id, true)
	if err != nil {
		return settingsRecord{}, err
	}
	record, err := s.read(ctx)
	return record, errors.Join(err, s.Close())
}

// Initial destination reserve admission occurs before inventory construction.
// A reuse request is explicit and must read a checked source store first.
func destinationRestorePreferences(ctx context.Context, cfg Config, backup *os.File, reuse bool) (Config, error) {
	var saved preferenceValues
	if reuse {
		media, err := openChildDir(backup, "media")
		if err != nil {
			return cfg, err
		}
		defer media.Close()
		private, err := openChildDir(media, archivePrivate)
		if err != nil {
			return cfg, err
		}
		defer private.Close()
		id, err := readArchiveID(private)
		if err != nil {
			return cfg, err
		}
		dir, err := openChildDir(backup, "config")
		if err != nil {
			return cfg, err
		}
		defer dir.Close()
		record, err := readBackupLocalSettings(ctx, dir, id)
		if err != nil {
			return cfg, err
		}
		saved = record.saved
	}
	_, effective, err := resolveLocalPreferences(saved, cfg.preferenceOverrides)
	if err != nil {
		return cfg, err
	}
	if err = sharedDisk.setDeploymentPolicy(effective.reserve); err != nil {
		return cfg, err
	}
	return cfg.withPreferences(effective, ""), nil
}
