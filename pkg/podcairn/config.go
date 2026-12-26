package podcairn

import (
	"cmp"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"
)

// Config holds application configuration from environment variables.
// All configuration is read once at startup via LoadConfig().
type Config struct {
	LogFormat                                                string
	ConfigDir, MediaDir                                      string
	PollInterval, VerifyInterval                             time.Duration
	ManagementMode, ListenAddr, PublicOrigin                 string
	AuthUser, AuthHashFile, TrustedProxyIP, TrustedProxyHost string
	TLSCertFile, TLSKeyFile                                  string
	MediaPermissionProfile, MediaReaderGID                   string
	// OIDC deployment-only settings: never serialized into archive settings.
	OIDCIssuer, OIDCClientID, OIDCClientSecretFile        string
	OIDCAllowedSubject, OIDCGroupClaim, OIDCRequiredGroup string
	OIDCScopes, OIDCProviderName, OIDCAutoLogin           string
	// Directory provider credentials and the repair root are external bootstrap.
	DirectoryApple, DirectoryIndexKeyFile, DirectoryIndexSecretFile string
	RepairBackupDir                                                 string
	// Runtime-only verifier; never serialized in archive settings or backups.
	authPasswordHash *passwordHash
	budgets          resourceBudgets
	// Presence, not zero values, distinguishes deployment overrides from defaults.
	deploymentOverrides map[string]bool
	preferenceOverrides preferenceValues
	activePreferences   localPreferences
	settingsRevision    string
}

// LoadConfig reads configuration from environment variables.
func LoadConfig() Config { return loadConfig(false) }

// LoadStoppedConfig only reads the root/profile and operating preferences.
// An unavailable or malformed HTTP credential must not prevent OS-authorized
// settings inspection or recovery.
func LoadStoppedConfig() Config { return loadConfig(true) }

func loadConfig(stopped bool) Config {
	overrides := localPreferenceOverrides(os.LookupEnv)
	// Individual fields can be parsed before acquiring the bound store. The
	// complete fallback and effective vectors are validated after reading it.
	p := defaultLocalPreferences()
	if err := p.apply(overrides); err != nil {
		fmt.Fprintln(os.Stderr, "a setting is not valid:", err)
		os.Exit(1)
	}
	cfg := Config{
		preferenceOverrides: overrides,
		ConfigDir:           cmp.Or(os.Getenv("CONFIG_DIR"), "/config"), MediaDir: cmp.Or(os.Getenv("MEDIA_DIR"), "/media"),
		ManagementMode:         cmp.Or(os.Getenv("MANAGEMENT_MODE"), "basic"),
		PublicOrigin:           os.Getenv("PUBLIC_ORIGIN"),
		AuthUser:               os.Getenv("AUTH_USER"),
		AuthHashFile:           os.Getenv("AUTH_HASH_FILE"),
		TrustedProxyIP:         os.Getenv("TRUSTED_PROXY_IP"),
		TrustedProxyHost:       os.Getenv("TRUSTED_PROXY_HOST"),
		TLSCertFile:            os.Getenv("TLS_CERT_FILE"),
		TLSKeyFile:             os.Getenv("TLS_KEY_FILE"),
		MediaPermissionProfile: os.Getenv("MEDIA_PERMISSION_PROFILE"),
		MediaReaderGID:         os.Getenv("MEDIA_READER_GID"),
		RepairBackupDir:        os.Getenv("REPAIR_BACKUP_DIR"), DirectoryIndexKeyFile: os.Getenv("DIRECTORY_PODCAST_INDEX_KEY_FILE"), DirectoryIndexSecretFile: os.Getenv("DIRECTORY_PODCAST_INDEX_SECRET_FILE"),
		OIDCIssuer: os.Getenv("OIDC_ISSUER"), OIDCClientID: os.Getenv("OIDC_CLIENT_ID"),
		OIDCClientSecretFile: os.Getenv("OIDC_CLIENT_SECRET_FILE"), OIDCAllowedSubject: os.Getenv("OIDC_ALLOWED_SUBJECT"),
		OIDCGroupClaim: os.Getenv("OIDC_GROUP_CLAIM"), OIDCRequiredGroup: os.Getenv("OIDC_REQUIRED_GROUP"),
		OIDCScopes: os.Getenv("OIDC_SCOPES"), OIDCProviderName: os.Getenv("OIDC_PROVIDER_NAME"), OIDCAutoLogin: os.Getenv("OIDC_AUTO_LOGIN"),
	}

	cfg.deploymentOverrides = make(map[string]bool)
	for _, key := range []string{"MANAGEMENT_MODE", "PUBLIC_ORIGIN", "AUTH_USER", "AUTH_HASH_FILE", "AUTH_PASSWORD", "TRUSTED_PROXY_IP", "TRUSTED_PROXY_HOST", "TLS_CERT_FILE", "TLS_KEY_FILE", "LISTEN_ADDR", "CONFIG_DIR", "MEDIA_DIR", "MEDIA_PERMISSION_PROFILE", "MEDIA_READER_GID"} {
		_, cfg.deploymentOverrides[key] = os.LookupEnv(key)
	}
	required := []string{"CONFIG_DIR", "MEDIA_DIR", "MEDIA_PERMISSION_PROFILE", "MEDIA_READER_GID"}
	if !stopped {
		required = append(required, "MANAGEMENT_MODE", "PUBLIC_ORIGIN", "AUTH_USER", "LISTEN_ADDR")
	}
	for _, key := range required {
		if cfg.deploymentOverrides[key] && os.Getenv(key) == "" {
			fmt.Fprintf(os.Stderr, "%s is set but empty\n", key)
			os.Exit(1)
		}
	}
	if password, present := os.LookupEnv("AUTH_PASSWORD"); present && !stopped {
		if cfg.AuthHashFile != "" {
			fmt.Fprintln(os.Stderr, "set either AUTH_PASSWORD or AUTH_HASH_FILE, not both")
			os.Exit(1)
		}
		secret := []byte(password)
		hash, err := derivePasswordHash(secret)
		clear(secret)
		if err != nil {
			fmt.Fprintln(os.Stderr, "AUTH_PASSWORD can’t be used as a password")
			os.Exit(1)
		}
		cfg.authPasswordHash = &hash
	}

	cfg.ListenAddr = cmp.Or(os.Getenv("LISTEN_ADDR"), "127.0.0.1:8080")
	if _, present := os.LookupEnv("PORT"); present {
		fmt.Fprintln(os.Stderr, "PORT no longer exists; use LISTEN_ADDR")
		os.Exit(1)
	}
	cfg = cfg.withPreferences(p, "")
	if _, present := os.LookupEnv("DOWNLOAD_WORKERS"); present {
		fmt.Fprintln(os.Stderr, "DOWNLOAD_WORKERS no longer exists; remove it, PodCairn plans its downloads itself")
		os.Exit(1)
	}
	if _, present := os.LookupEnv("HTTP_TIMEOUT"); present {
		fmt.Fprintln(os.Stderr, "HTTP_TIMEOUT no longer exists; remove it, PodCairn has fixed time limits")
		os.Exit(1)
	}

	if stopped {
		return stoppedSettingsConfig(cfg)
	}
	return cfg
}

// A bound open applies exactly one validated vector. The runtime keeps it
// unchanged even when pending preferences are saved.
func (cfg Config) withPreferences(p localPreferences, revision string) Config {
	cfg.PollInterval, cfg.VerifyInterval, cfg.LogFormat = p.poll, p.verify, p.logFormat
	cfg.DirectoryApple = strconv.FormatBool(p.directoryApple)
	cfg.budgets = p.budgets
	cfg.activePreferences, cfg.settingsRevision = p, revision
	return cfg
}

// InitLogger sets up slog with the configured format.
func InitLogger(format string) {
	var handler slog.Handler
	switch format {
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, nil)
	default:
		handler = slog.NewTextHandler(os.Stderr, nil)
	}
	slog.SetDefault(slog.New(handler))
}
