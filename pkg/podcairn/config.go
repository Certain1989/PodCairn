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
	Port, LogFormat                                          string
	ConfigDir, MediaDir                                      string
	PollInterval, VerifyInterval                             time.Duration
	DownloadWorkers                                          int
	ManagementMode, ListenAddr, PublicOrigin                 string
	AuthUser, AuthHashFile, TrustedProxyIP, TrustedProxyHost string
	TLSCertFile, TLSKeyFile                                  string
	MediaPermissionProfile, MediaReaderGID                   string
	// OIDC deployment-only settings: never serialized into archive settings.
	OIDCIssuer, OIDCClientID, OIDCClientSecretFile        string
	OIDCAllowedSubject, OIDCGroupClaim, OIDCRequiredGroup string
	OIDCScopes, OIDCProviderName, OIDCAutoLogin           string
	// Optional directory providers: deployment-only, never archived.
	DirectoryApple, DirectoryIndexKeyFile, DirectoryIndexSecretFile string
	// Runtime-only verifier; never serialized in archive settings or backups.
	authPasswordHash *passwordHash
	// Presence, not zero values, distinguishes deployment overrides from defaults.
	deploymentOverrides map[string]bool
}

// LoadConfig reads configuration from environment variables.
func LoadConfig() Config {
	// These deployment-only settings govern every reservation, including
	// stopped-writer commands. Neither startup nor restore saves them.
	absolute, present := os.LookupEnv("DISK_RESERVE_BYTES")
	if !present {
		absolute = strconv.FormatInt(maxEpisodeBytes, 10)
	}
	percent, present := os.LookupEnv("DISK_RESERVE_PERCENT")
	if !present {
		percent = "5"
	}
	policy, err := parseDiskReserve(absolute, percent)
	if err != nil || sharedDisk.setDeploymentPolicy(policy) != nil {
		fmt.Fprintln(os.Stderr, "invalid disk reserve: DISK_RESERVE_BYTES must be at least 2147483648; DISK_RESERVE_PERCENT must be 0..99")
		os.Exit(1)
	}
	cfg := Config{
		ConfigDir: cmp.Or(os.Getenv("CONFIG_DIR"), "/config"), MediaDir: cmp.Or(os.Getenv("MEDIA_DIR"), "/media"),
		Port:                   cmp.Or(os.Getenv("PORT"), "8080"),
		PollInterval:           60 * time.Minute,
		LogFormat:              cmp.Or(os.Getenv("LOG_FORMAT"), "text"),
		DownloadWorkers:        2,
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
		DirectoryApple:         os.Getenv("DIRECTORY_APPLE"), DirectoryIndexKeyFile: os.Getenv("DIRECTORY_PODCAST_INDEX_KEY_FILE"), DirectoryIndexSecretFile: os.Getenv("DIRECTORY_PODCAST_INDEX_SECRET_FILE"),
		OIDCIssuer: os.Getenv("OIDC_ISSUER"), OIDCClientID: os.Getenv("OIDC_CLIENT_ID"),
		OIDCClientSecretFile: os.Getenv("OIDC_CLIENT_SECRET_FILE"), OIDCAllowedSubject: os.Getenv("OIDC_ALLOWED_SUBJECT"),
		OIDCGroupClaim: os.Getenv("OIDC_GROUP_CLAIM"), OIDCRequiredGroup: os.Getenv("OIDC_REQUIRED_GROUP"),
		OIDCScopes: os.Getenv("OIDC_SCOPES"), OIDCProviderName: os.Getenv("OIDC_PROVIDER_NAME"), OIDCAutoLogin: os.Getenv("OIDC_AUTO_LOGIN"),
	}

	cfg.deploymentOverrides = make(map[string]bool)
	for _, key := range []string{"MANAGEMENT_MODE", "PUBLIC_ORIGIN", "AUTH_USER", "AUTH_HASH_FILE", "AUTH_PASSWORD", "TRUSTED_PROXY_IP", "TRUSTED_PROXY_HOST", "TLS_CERT_FILE", "TLS_KEY_FILE", "LISTEN_ADDR", "PORT", "POLL_INTERVAL", "VERIFY_INTERVAL", "DOWNLOAD_WORKERS", "LOG_FORMAT", "MEDIA_PERMISSION_PROFILE", "MEDIA_READER_GID"} {
		_, cfg.deploymentOverrides[key] = os.LookupEnv(key)
	}
	for _, key := range []string{"MANAGEMENT_MODE", "PUBLIC_ORIGIN", "AUTH_USER", "LISTEN_ADDR", "PORT", "POLL_INTERVAL", "VERIFY_INTERVAL", "DOWNLOAD_WORKERS", "LOG_FORMAT", "MEDIA_PERMISSION_PROFILE", "MEDIA_READER_GID"} {
		if cfg.deploymentOverrides[key] && os.Getenv(key) == "" {
			fmt.Fprintf(os.Stderr, "empty %s\n", key)
			os.Exit(1)
		}
	}
	if password, present := os.LookupEnv("AUTH_PASSWORD"); present {
		if cfg.AuthHashFile != "" {
			fmt.Fprintln(os.Stderr, "configure only one Basic Auth credential source")
			os.Exit(1)
		}
		secret := []byte(password)
		hash, err := derivePasswordHash(secret)
		clear(secret)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid Basic Auth password")
			os.Exit(1)
		}
		cfg.authPasswordHash = &hash
	}

	cfg.ListenAddr = cmp.Or(os.Getenv("LISTEN_ADDR"), "127.0.0.1:"+cfg.Port)
	if s := os.Getenv("POLL_INTERVAL"); s != "" {
		cfg.PollInterval = parseDuration("POLL_INTERVAL", s)
	}
	if s := os.Getenv("VERIFY_INTERVAL"); s != "" && s != "off" {
		cfg.VerifyInterval = parseDuration("VERIFY_INTERVAL", s)
		if cfg.VerifyInterval < 24*time.Hour {
			fmt.Fprintln(os.Stderr, "VERIFY_INTERVAL must be at least 24h or off")
			os.Exit(1)
		}
	}
	if s := os.Getenv("DOWNLOAD_WORKERS"); s != "" {
		cfg.DownloadWorkers = parseInt("DOWNLOAD_WORKERS", s)
	}
	if os.Getenv("HTTP_TIMEOUT") != "" {
		fmt.Fprintln(os.Stderr, "HTTP_TIMEOUT is retired; use fixed purpose-specific deadlines")
		os.Exit(1)
	}

	return cfg
}

func parseDuration(name, s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		fmt.Fprintf(os.Stderr, "invalid %s\n", name)
		os.Exit(1)
	}
	return d
}

func parseInt(name, s string) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid %s\n", name)
		os.Exit(1)
	}
	if v < 1 {
		fmt.Fprintf(os.Stderr, "invalid %s\n", name)
		os.Exit(1)
	}
	return v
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
