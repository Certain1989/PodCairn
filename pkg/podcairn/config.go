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
	// Runtime-only verifier; never serialized in archive settings or backups.
	authPasswordHash *passwordHash
}

// LoadConfig reads configuration from environment variables.
func LoadConfig() Config {
	cfg := Config{
		ConfigDir: cmp.Or(os.Getenv("CONFIG_DIR"), "/config"), MediaDir: cmp.Or(os.Getenv("MEDIA_DIR"), "/media"),
		Port:             cmp.Or(os.Getenv("PORT"), "8080"),
		PollInterval:     60 * time.Minute,
		LogFormat:        cmp.Or(os.Getenv("LOG_FORMAT"), "text"),
		DownloadWorkers:  2,
		ManagementMode:   cmp.Or(os.Getenv("MANAGEMENT_MODE"), "basic"),
		PublicOrigin:     os.Getenv("PUBLIC_ORIGIN"),
		AuthUser:         os.Getenv("AUTH_USER"),
		AuthHashFile:     os.Getenv("AUTH_HASH_FILE"),
		TrustedProxyIP:   os.Getenv("TRUSTED_PROXY_IP"),
		TrustedProxyHost: os.Getenv("TRUSTED_PROXY_HOST"),
		TLSCertFile:      os.Getenv("TLS_CERT_FILE"),
		TLSKeyFile:       os.Getenv("TLS_KEY_FILE"),
	}

	if password := os.Getenv("AUTH_PASSWORD"); password != "" {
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
