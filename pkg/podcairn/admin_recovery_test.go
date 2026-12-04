package podcairn

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoppedAdministratorRecoveryPreservesArchive(t *testing.T) {
	ctx := context.Background()
	cfg := emptyStartupConfig(t)
	cfg.ManagementMode = "basic"
	cfg.AuthUser = "test"
	cfg.PublicOrigin = "https://podcairn.invalid"
	cfg.ListenAddr = "127.0.0.1:8443"
	cfg.TLSCertFile, cfg.TLSKeyFile = startupTLSFixture(t)
	cfg.AuthHashFile = filepath.Join(t.TempDir(), "initial.hash")
	catMust(t, SetPasswordFile(cfg.AuthHashFile, strings.NewReader(envPasswordFixture)))
	if e := SetPasswordFile(cfg.AuthHashFile, strings.NewReader(envPasswordReplacement)); e == nil {
		t.Fatal("password setup overwrote existing verifier")
	}
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	archiveID := r.id
	raw := nativeIngestFixture(t, r, cfg.MediaDir, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	target, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	mediaPath := filepath.Join(cfg.MediaDir, target.folder, target.name)
	original, e := os.Stat(mediaPath)
	catMust(t, e)
	gateway := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	basic := gateway.action(t, manage, "create", "", 200)
	urlGrant := issueURLGrant(t, gateway, testPodcastID, "")
	gateway.action(t, "/distribution", "enable", "", 303)
	gateway.action(t, manage, "enable", "", 303)
	gateway.server.Close()
	gateway.delivery.stopAndWait()
	var evidence bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &evidence))
	if other, _, e := openStartupArchive(ctx, cfg, false, false); e == nil {
		other.Close()
		t.Fatal("second writer opened during recovery")
	}
	catMust(t, r.Close())
	savedPath := filepath.Join(cfg.ConfigDir, archiveConfigName)
	savedBytes, e := os.ReadFile(savedPath)
	catMust(t, e)
	// Simulate separately lost deployment material, not damage to the archive.
	catMust(t, os.Remove(cfg.AuthHashFile))
	catMust(t, os.Remove(cfg.TLSCertFile))
	refuse := func(c Config) {
		t.Helper()
		if other, _, e := openStartupArchive(ctx, c, false, false); e == nil {
			other.Close()
			t.Fatal("invalid recovery settings admitted")
		}
		got, e := os.ReadFile(savedPath)
		catMust(t, e)
		if !bytes.Equal(got, savedBytes) {
			t.Fatal("failed recovery rewrote configuration")
		}
	}
	refuse(cfg)
	// Explicit headless operation needs neither management credential nor TLS.
	// It must not manufacture an unauthenticated management gateway.
	headless := cfg
	headless.ManagementMode = "headless"
	headless.deploymentOverrides = map[string]bool{"MANAGEMENT_MODE": true}
	r, effective, e := openStartupArchive(ctx, headless, false, false)
	catMust(t, e)
	gate, e := managementGate(effective)
	catMust(t, e)
	if gate != nil || r.id != archiveID {
		t.Fatal("headless recovery created management access or changed identity")
	}
	catMust(t, r.Close())
	changed := cfg
	changed.AuthHashFile = filepath.Join(t.TempDir(), "replacement.hash")
	catMust(t, SetPasswordFile(changed.AuthHashFile, strings.NewReader(envPasswordReplacement)))
	changed.deploymentOverrides = map[string]bool{"AUTH_HASH_FILE": true, "TLS_CERT_FILE": true, "TLS_KEY_FILE": true}
	refuse(changed) // still missing certificate
	now := time.Now()
	changed.TLSCertFile, changed.TLSKeyFile = startupTLSFixtureAt(t, now.Add(-2*time.Hour), now.Add(-time.Hour))
	refuse(changed)
	changed.TLSCertFile, changed.TLSKeyFile = startupTLSFixtureAt(t, now.Add(time.Hour), now.Add(2*time.Hour))
	refuse(changed)
	changed.TLSCertFile, changed.TLSKeyFile = startupTLSFixture(t)
	// Acquire the existing bound archive without reading broken management
	// settings, as the explicit stopped-writer configure command does.
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	catMust(t, configureLockedArchive(ctx, r, changed))
	catMust(t, r.Close())
	changed.deploymentOverrides = nil
	r, effective, e = openStartupArchive(ctx, changed, false, false)
	catMust(t, e)
	defer r.Close()
	if r.id != archiveID || effective.AuthHashFile != changed.AuthHashFile || effective.TLSCertFile != changed.TLSCertFile {
		t.Fatal("stopped settings change not retained")
	}
	gate, e = managementGate(effective)
	catMust(t, e)
	h := gate.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	for _, tc := range []struct {
		password string
		status   int
	}{{"", 401}, {envPasswordFixture, 401}, {envPasswordReplacement, 200}} {
		req := httptest.NewRequest("GET", "https://podcairn.invalid/healthz", nil)
		if tc.password != "" {
			req.SetBasicAuth("test", tc.password)
		}
		if w := request(h, req); w.Code != tc.status {
			t.Fatal("recovered authentication did not fail closed", w.Code)
		}
	}
	var after bytes.Buffer
	catMust(t, exportLogical(ctx, r.catalogue, &after))
	if !bytes.Equal(evidence.Bytes(), after.Bytes()) {
		t.Fatal("administrator recovery changed logical archive evidence")
	}
	current, e := os.Stat(mediaPath)
	catMust(t, e)
	got, e := os.ReadFile(mediaPath)
	catMust(t, e)
	if !os.SameFile(original, current) || !bytes.Equal(got, raw) {
		t.Fatal("administrator recovery altered original media")
	}
	gateway = newRSSNativeTLS(t, r)
	for _, tc := range []struct {
		path       string
		credential rssTestCredential
	}{{"/archive/" + testPodcastID + "/media/" + j.id, basic}, {rssURLPath(urlGrant, testPodcastID, "/media/"+j.id), rssTestCredential{}}} {
		status, _, b := gateway.exchange(t, "GET", tc.path, tc.credential, nil, nil)
		if status != 200 || !bytes.Equal(b, raw) {
			t.Fatal("existing distribution credential lost authority", status)
		}
	}
	gateway.server.Close()
	gateway.delivery.stopAndWait()
	catMust(t, r.Close())
	savedBytes, e = os.ReadFile(savedPath)
	catMust(t, e)
	// Change only the deployment transport, not the archive or grants.
	proxy := changed
	proxy.TrustedProxyIP = "127.0.0.1"
	proxy.TLSCertFile, proxy.TLSKeyFile = "", ""
	proxy.deploymentOverrides = map[string]bool{"TRUSTED_PROXY_IP": true, "TLS_CERT_FILE": true, "TLS_KEY_FILE": true}
	r, effective, e = openStartupArchive(ctx, proxy, false, false)
	catMust(t, e)
	defer r.Close()
	expectEnvironmentBasic(t, effective, envPasswordReplacement, 200)
	expectEnvironmentBasic(t, effective, envPasswordFixture, 401)
	expectEnvironmentBasic(t, effective, "", 401)
	after.Reset()
	catMust(t, exportLogical(ctx, r.catalogue, &after))
	if !bytes.Equal(evidence.Bytes(), after.Bytes()) {
		t.Fatal("transport change altered archive evidence")
	}
	got, e = os.ReadFile(savedPath)
	catMust(t, e)
	if !bytes.Equal(got, savedBytes) {
		t.Fatal("transport override persisted")
	}
}
