package podcairn

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestResourceBudgetConfiguration(t *testing.T) {
	parse := func(env map[string]string) (resourceBudgets, error) {
		return loadResourceBudgets(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	}
	defaults := defaultResourceBudgets()
	got, err := parse(nil)
	if err != nil || got != defaults {
		t.Fatalf("default budget: %v %v", got, err)
	}
	low := map[string]string{
		"RSS_MAX_REQUESTS": "4", "RSS_MAX_STREAMS": "2", "RSS_MAX_LONG_ASSEMBLIES": "1", "RSS_PROOF_WORKERS": "1",
		"MANAGEMENT_MAX_REQUESTS": "4", "HTTP_MAX_CONNECTIONS": "16", "MANAGEMENT_HASH_WORKERS": "1",
	}
	high := map[string]string{
		"RSS_MAX_REQUESTS": "128", "RSS_MAX_STREAMS": "64", "RSS_MAX_LONG_ASSEMBLIES": "8", "RSS_PROOF_WORKERS": "8",
		"MANAGEMENT_MAX_REQUESTS": "64", "HTTP_MAX_CONNECTIONS": "512", "MANAGEMENT_HASH_WORKERS": "4",
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want resourceBudgets
	}{
		{"low", low, resourceBudgets{FeedBytes: 64 << 20, FeedItems: 100000, FeedWorkers: 1, RSSRequests: 4, RSSStreams: 2, RSSLongAssemblies: 1, RSSProofWorkers: 1, ManagementRequests: 4, HTTPConnections: 16, ManagementHashWorkers: 1}},
		{"high", high, resourceBudgets{FeedBytes: 64 << 20, FeedItems: 100000, FeedWorkers: 1, RSSRequests: 128, RSSStreams: 64, RSSLongAssemblies: 8, RSSProofWorkers: 8, ManagementRequests: 64, HTTPConnections: 512, ManagementHashWorkers: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, e := parse(tc.env)
			if e != nil || b != tc.want {
				t.Fatalf("effective budget: %v %v", b, e)
			}
			cfg := Config{ManagementMode: "external", AuthUser: "synthetic", PublicOrigin: "https://example.invalid", ListenAddr: "127.0.0.1:8080", TrustedProxyIP: "127.0.0.1", PollInterval: time.Hour, LogFormat: "json", budgets: b}
			gate, e := managementGate(cfg)
			catMust(t, e)
			if cap(gate.inflight) != b.ManagementRequests || cap(gate.hashSlots) != b.ManagementHashWorkers {
				t.Fatal("management budget not applied")
			}
			d := newRSSDeliveryWithBudgets(t.Context(), nil, cfg.PublicOrigin, b)
			defer d.stopAndWait()
			if cap(d.requests) != b.RSSRequests || cap(d.streams) != b.RSSStreams || cap(d.longFeeds) != b.RSSLongAssemblies || d.proofWorkerLimit != b.RSSProofWorkers {
				t.Fatal("RSS budget not applied")
			}
			// Portable configuration keeps its version and contains no source-machine capacities.
			id := "00000000000000000000000000000001"
			saved := settingsFile(cfg, id)
			cfg.budgets = defaults
			restored, e := checkedSettings(saved, cfg, id)
			catMust(t, e)
			if restored.budgets != defaults || saved.Version != archiveConfigVersion {
				t.Fatal("saved settings replaced destination capacity")
			}
			before, e := json.Marshal(saved)
			catMust(t, e)
			after, e := json.Marshal(settingsFile(restored, id))
			catMust(t, e)
			if string(before) != string(after) {
				t.Fatal("machine budget altered portable config")
			}
		})
	}
	for _, field := range defaults.fields() {
		for _, raw := range []string{"", "0", "-1", "18446744073709551616", "secret-synthetic-invalid"} {
			_, e := parse(map[string]string{field.name: raw})
			if e == nil || !strings.Contains(e.Error(), field.name) || strings.Contains(e.Error(), "secret-synthetic-invalid") {
				t.Fatalf("unsanitized or accepted invalid %s", field.name)
			}
		}
	}
	for _, env := range []map[string]string{
		{"RSS_MAX_REQUESTS": "18"}, {"HTTP_MAX_CONNECTIONS": "47"}, {"MANAGEMENT_MAX_REQUESTS": "1"},
	} {
		if _, e := parse(env); e == nil {
			t.Fatal("accepted incoherent budget", env)
		}
	}
}

func TestResourceBudgetInvalidStartup(t *testing.T) {
	for _, mode := range []string{"headless", "basic"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{ConfigDir: t.TempDir(), MediaDir: t.TempDir(), ManagementMode: mode, budgets: defaultResourceBudgets()}
			cfg.budgets.RSSStreams = -1
			e := RunWithInitialization(cfg)
			if e == nil || !strings.Contains(StartupDiagnostic(e), "resource budgets") {
				t.Fatal("invalid capacity not refused before startup", e)
			}
			for _, path := range []string{cfg.ConfigDir, cfg.MediaDir} {
				entries, e := os.ReadDir(path)
				catMust(t, e)
				if len(entries) != 0 {
					t.Fatal("invalid capacity mutated archive")
				}
			}
		})
	}
}
