package podcairn

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func emptyStartupConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	cfg := Config{ConfigDir: filepath.Join(root, "config"), MediaDir: filepath.Join(root, "media"), ManagementMode: "headless", ListenAddr: "127.0.0.1:8080", PollInterval: time.Hour, LogFormat: "json", preferenceOverrides: preferenceValues{"LOG_FORMAT": "json"}, MediaPermissionProfile: "shared", MediaReaderGID: strconv.Itoa(os.Getegid())}
	catMust(t, os.Mkdir(cfg.ConfigDir, 0700))
	catMust(t, os.Mkdir(cfg.MediaDir, 0750))
	catMust(t, os.Chmod(cfg.MediaDir, 0750))
	return cfg
}

func assertEmptyStartupDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	catMust(t, err)
	if len(entries) != 0 {
		t.Fatal("unexpected initialization state")
	}
}

func TestStartupInitializationOptIn(t *testing.T) {
	ctx := t.Context()
	cfg := emptyStartupConfig(t)
	if r, _, err := openStartupArchive(ctx, cfg, false, false); err == nil {
		_ = r.Close()
		t.Fatal("ordinary startup provisioned empty roots")
	}
	assertEmptyStartupDir(t, cfg.ConfigDir)
	assertEmptyStartupDir(t, cfg.MediaDir)
	if r, _, err := openStartupArchive(ctx, cfg, true, true); err == nil {
		_ = r.Close()
		t.Fatal("unqualified directories accepted")
	}
	assertEmptyStartupDir(t, cfg.ConfigDir)
	assertEmptyStartupDir(t, cfg.MediaDir)
	r, saved, err := openStartupArchive(ctx, cfg, false, true)
	catMust(t, err)
	defer r.Close()
	if !validRootBinding(r.id) || saved.ManagementMode != "headless" || saved.LogFormat != "json" {
		t.Fatal("invalid initialized configuration")
	}
	id := r.id
	seedCatalogue(t, r.catalogue)
	if second, _, err := openStartupArchive(ctx, cfg, false, true); err == nil {
		_ = second.Close()
		t.Fatal("second writer accepted")
	}
	catMust(t, r.Close())
	settingsPath := filepath.Join(cfg.ConfigDir, settingsName)
	before, err := os.ReadFile(settingsPath)
	catMust(t, err)
	cfg.preferenceOverrides = preferenceValues{"POLL_INTERVAL": "2h", "LOG_FORMAT": "text"}
	bad := cfg
	bad.ManagementMode = "basic"
	if r, _, e := openStartupArchive(ctx, bad, false, true); e == nil {
		r.Close()
		t.Fatal("missing external credentials admitted")
	}
	for _, optIn := range []bool{true, false, true} {
		r, saved, err := openStartupArchive(ctx, cfg, false, optIn)
		catMust(t, err)
		if r.id != id || saved.PollInterval != 2*time.Hour || saved.LogFormat != "text" || saved.ManagementMode != "headless" {
			_ = r.Close()
			t.Fatal("existing binding or saved settings changed")
		}
		catalogueCount(t, r.catalogue, "episodes", 1)
		catMust(t, r.Close())
	}
	after, err := os.ReadFile(settingsPath)
	catMust(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("saved configuration rewritten")
	}
}

func TestStartupInitializationRefusesUnsafeRoots(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"occupied-config", "occupied-media", "occupied-both", "missing", "alias", "nested", "symlink", "invalid-config"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			originalConfig, originalMedia := cfg.ConfigDir, cfg.MediaDir
			files := map[string][]byte{}
			switch scenario {
			case "occupied-config", "occupied-media", "occupied-both":
				if scenario != "occupied-media" {
					files[filepath.Join(cfg.ConfigDir, "unknown")] = []byte("existing private data")
				}
				if scenario != "occupied-config" {
					files[filepath.Join(cfg.MediaDir, "unknown.mp3")] = []byte("existing media")
				}
			case "missing":
				cfg.MediaDir = filepath.Join(filepath.Dir(cfg.MediaDir), "missing")
			case "alias":
				cfg.MediaDir = cfg.ConfigDir
			case "nested":
				cfg.MediaDir = filepath.Join(cfg.ConfigDir, "nested")
				catMust(t, os.Mkdir(cfg.MediaDir, 0700))
			case "symlink":
				cfg.MediaDir = filepath.Join(filepath.Dir(cfg.MediaDir), "link")
				catMust(t, os.Symlink(originalMedia, cfg.MediaDir))
			case "invalid-config":
				cfg.ManagementMode = "basic"
			}
			for name, data := range files {
				catMust(t, os.WriteFile(name, data, 0600))
			}
			if r, _, err := openStartupArchive(ctx, cfg, false, true); err == nil {
				_ = r.Close()
				t.Fatal("unsafe provisioning accepted")
			}
			for name, want := range files {
				got, err := os.ReadFile(name)
				catMust(t, err)
				if !bytes.Equal(want, got) {
					t.Fatal("existing bytes modified")
				}
			}
			for _, root := range []string{originalConfig, originalMedia} {
				entries, err := os.ReadDir(root)
				catMust(t, err)
				for _, entry := range entries {
					if _, ok := files[filepath.Join(root, entry.Name())]; !ok && !(scenario == "nested" && root == originalConfig && entry.Name() == "nested") {
						t.Fatal("unexpected state created")
					}
				}
			}
		})
	}
}

func TestStartupInitializationRefusesIncompleteArchive(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"missing-config", "missing-catalogue", "missing-sentinel", "wrong-sentinel", "restore-marker", "empty-other-media", "empty-other-config"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			r, _, err := openStartupArchive(ctx, cfg, false, true)
			catMust(t, err)
			catMust(t, r.Close())
			var absent string
			switch scenario {
			case "missing-config":
				absent = filepath.Join(cfg.ConfigDir, settingsName)
			case "missing-catalogue":
				absent = filepath.Join(cfg.ConfigDir, catalogueName)
			case "missing-sentinel":
				absent = filepath.Join(cfg.MediaDir, archivePrivate, archiveSentinel)
			case "wrong-sentinel":
				catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, archivePrivate, archiveSentinel), []byte("11111111111111111111111111111111\n"), 0600))
			case "restore-marker":
				catMust(t, os.WriteFile(filepath.Join(cfg.ConfigDir, restoreMarker), []byte("pending"), 0600))
			case "empty-other-media":
				cfg.MediaDir = t.TempDir()
			case "empty-other-config":
				cfg.ConfigDir = t.TempDir()
			}
			if absent != "" {
				catMust(t, os.Remove(absent))
			}
			for i := 0; i < 2; i++ {
				if r, _, err := openStartupArchive(ctx, cfg, false, true); err == nil {
					_ = r.Close()
					t.Fatal("incomplete archive adopted or recreated")
				}
			}
			if absent != "" {
				if _, err := os.Lstat(absent); !os.IsNotExist(err) {
					t.Fatal("missing state recreated")
				}
			}
			if scenario == "empty-other-media" {
				assertEmptyStartupDir(t, cfg.MediaDir)
			}
			if scenario == "empty-other-config" {
				assertEmptyStartupDir(t, cfg.ConfigDir)
			}
		})
	}
}

func TestStartupInitializationConcurrent(t *testing.T) {
	cfg := emptyStartupConfig(t)
	start := make(chan struct{})
	results := make(chan *archiveRoots, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Go(func() {
			<-start
			r, _, err := openStartupArchive(t.Context(), cfg, false, true)
			if err != nil {
				results <- nil
				return
			}
			results <- r
		})
	}
	close(start)
	wg.Wait()
	close(results)
	count := 0
	for r := range results {
		if r != nil {
			count++
			defer r.Close()
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one initialized writer, got %d", count)
	}
}

// Synthetic keypairs live outside the empty archive roots, like separately
// provisioned native TLS material. Never bind a listener in this unit test.
func startupTLSFixture(t *testing.T) (string, string) {
	t.Helper()
	now := time.Now()
	return startupTLSFixtureAt(t, now.Add(-time.Hour), now.Add(time.Hour))
}
func startupTLSFixtureAt(t *testing.T, before, after time.Time) (string, string) {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	catMust(t, err)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: before, NotAfter: after, DNSNames: []string{"podcairn.invalid"}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	catMust(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	catMust(t, err)
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	catMust(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	catMust(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))
	return certPath, keyPath
}

func TestStartupInvalidInitialManagement(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"proxy-port", "proxy-address", "native-port", "native-missing", "native-malformed", "native-mismatched"} {
		t.Run(scenario, func(t *testing.T) {
			good := environmentBasicConfig(t)
			if scenario != "proxy-port" && scenario != "proxy-address" {
				good.TrustedProxyIP = ""
				good.ListenAddr = "127.0.0.1:8443"
				good.TLSCertFile, good.TLSKeyFile = startupTLSFixture(t)
			}
			bad := good
			switch scenario {
			case "proxy-port", "native-port":
				bad.ListenAddr = "127.0.0.1:65536"
			case "proxy-address":
				bad.ListenAddr = "127.0.0.1"
			case "native-missing":
				bad.TLSCertFile = filepath.Join(t.TempDir(), "absent.pem")
			case "native-malformed":
				bad.TLSCertFile = filepath.Join(t.TempDir(), "invalid.pem")
				catMust(t, os.WriteFile(bad.TLSCertFile, []byte("not a certificate"), 0600))
			case "native-mismatched":
				_, bad.TLSKeyFile = startupTLSFixture(t)
			}
			if r, _, err := openStartupArchive(ctx, bad, false, true); err == nil {
				_ = r.Close()
				t.Fatal("invalid first-start settings provisioned an archive")
			}
			assertEmptyStartupDir(t, good.ConfigDir)
			assertEmptyStartupDir(t, good.MediaDir)
			if _, err := initializeArchiveConfig(ctx, bad, false); err == nil {
				t.Fatal("invalid explicit initialization accepted")
			}
			assertEmptyStartupDir(t, good.ConfigDir)
			assertEmptyStartupDir(t, good.MediaDir)
			r, saved, err := openStartupArchive(ctx, good, false, true)
			catMust(t, err)
			id := r.id
			seedCatalogue(t, r.catalogue)
			catMust(t, r.Close())
			configPath := filepath.Join(good.ConfigDir, settingsName)
			before, err := os.ReadFile(configPath)
			catMust(t, err)
			if r, _, err := openStartupArchive(ctx, bad, false, true); err == nil {
				r.Close()
				t.Fatal("invalid bootstrap admitted")
			}
			r, savedAgain, err := openStartupArchive(ctx, good, false, true)
			catMust(t, err)
			defer r.Close()
			if r.id != id || savedAgain.ListenAddr != saved.ListenAddr {
				t.Fatal("binding changed")
			}
			catalogueCount(t, r.catalogue, "episodes", 1)
			after, err := os.ReadFile(configPath)
			catMust(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("saved configuration rewritten")
			}
		})
	}
}

// Earlier branded archives are not a supported migration source. Even the
// explicit initialization flag must not overwrite or augment occupied roots.
func TestStartupRefusesEarlierBrandedArchive(t *testing.T) {
	cfg := emptyStartupConfig(t)
	oldPrivate := filepath.Join(cfg.MediaDir, ".podstash-private")
	oldDB := filepath.Join(cfg.ConfigDir, "podstash.sqlite")
	catMust(t, os.Mkdir(oldPrivate, 0700))
	oldSentinel := filepath.Join(oldPrivate, "archive-id")
	for _, name := range []string{oldDB, oldSentinel} {
		catMust(t, os.WriteFile(name, []byte("synthetic earlier archive"), 0600))
	}
	for _, init := range []bool{false, true} {
		if r, _, err := openStartupArchive(t.Context(), cfg, false, init); err == nil {
			_ = r.Close()
			t.Fatal("earlier branded archive accepted")
		}
	}
	for _, name := range []string{oldDB, oldSentinel} {
		got, err := os.ReadFile(name)
		catMust(t, err)
		if string(got) != "synthetic earlier archive" {
			t.Fatal("earlier archive modified")
		}
	}
	for _, root := range []string{cfg.ConfigDir, cfg.MediaDir, oldPrivate} {
		entries, err := os.ReadDir(root)
		catMust(t, err)
		if len(entries) != 1 {
			t.Fatal("unexpected state created in earlier archive")
		}
	}
}

// If a new archive is not set up completely, the reason is named, and that its
// folders are not empty any more.
func TestUnfinishedNewArchiveNamesReason(t *testing.T) {
	cfg := emptyStartupConfig(t)
	cfg.ManagementMode = "headless"
	catMust(t, os.Chmod(cfg.MediaDir, 0o700))
	_, e := initializeArchiveConfig(t.Context(), cfg, false)
	if text := OfflineDiagnostic(e); !strings.Contains(text, "not set up completely. Check") || !strings.Contains(text, "new, empty folders") {
		t.Fatal(text)
	}
	e = &newArchiveError{errors.Join(errBudget, errStorageEvidenceUnavailable)}
	for _, text := range []string{OfflineDiagnostic(e), StartupDiagnostic(startupError("opening the archive", e))} {
		if !strings.Contains(text, "not set up completely: not enough free space") {
			t.Error(text)
		}
	}
	for _, uncertain := range []error{errCatalogueUncertain, errSettingsUncertain} {
		e = &newArchiveError{errors.Join(errBudget, uncertain)}
		for _, text := range []string{OfflineDiagnostic(e), StartupDiagnostic(startupError("opening the archive", e))} {
			if !strings.Contains(text, "not certain that the new archive is set up") || !strings.Contains(text, "Check the disk, then start PodCairn") || !strings.Contains(text, "new, empty folders") {
				t.Error(text)
			}
		}
	}
}
