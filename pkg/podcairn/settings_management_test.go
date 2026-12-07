package podcairn

import (
	"maps"
	"net/url"
	"strings"
	"testing"
)

func TestSettingsPresetVectors(t *testing.T) {
	p := defaultLocalPreferences()
	known := p.values()
	if len(settingsLabels) != len(known) {
		t.Fatal("wrong settings vocabulary")
	}
	for _, label := range settingsLabels {
		if _, ok := known[label.name]; !ok {
			t.Fatal(label.name)
		}
		delete(known, label.name)
	}
	for _, name := range []string{"standard", "constrained", "performance"} {
		b, ok := resourcePreset(name)
		if !ok {
			t.Fatal(name)
		}
		if _, err := b.checked(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if resourceProfile(b) != name {
			t.Fatal(name)
		}
		record := settingsRecord{saved: preferenceValues{"POLL_INTERVAL": "2h", "DISK_RESERVE_PERCENT": "12"}}
		patch, err := presetPatch(name, record, nil)
		catMust(t, err)
		if len(patch) != 22 {
			t.Fatal("wrong preset scope", len(patch))
		}
		for k, v := range patch {
			if name == "standard" {
				if v != nil {
					t.Fatal("standard does not reset")
				}
				delete(record.saved, k)
			} else {
				record.saved[k] = *v
			}
		}
		_, effective, err := resolveLocalPreferences(record.saved, nil)
		catMust(t, err)
		if effective.budgets != b || effective.reserve.percent != 12 || effective.values()["POLL_INTERVAL"] != "2h0m0s" {
			t.Fatal("preset changed unrelated preferences")
		}
	}
	record := settingsRecord{saved: preferenceValues{}}
	if _, err := presetPatch("constrained", record, preferenceValues{"RSS_MAX_STREAMS": "16"}); err == nil {
		t.Fatal("conflicting override accepted")
	}
	patch, err := presetPatch("constrained", record, preferenceValues{"FEED_MAX_WORKERS": "1"})
	catMust(t, err)
	if _, ok := patch["FEED_MAX_WORKERS"]; ok {
		t.Fatal("matching lock overwritten")
	}
}

func TestLocalSettingsManagement(t *testing.T) {
	app := browserDocumentApp(t)
	roots := app.Roots
	record, err := roots.settings.read(t.Context())
	catMust(t, err)
	overrides := preferenceValues{"LOG_FORMAT": "json", "RSS_MAX_STREAMS": "16"}
	_, active, err := resolveLocalPreferences(record.saved, overrides)
	catMust(t, err)
	roots.configuration = roots.configuration.withPreferences(active, record.revision)
	roots.configuration.preferenceOverrides = overrides
	g := testGate(t, app)
	app.rss = newRSSDelivery(t.Context(), roots, g.origin)
	t.Cleanup(app.rss.stopAndWait)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	r := protectedRequest("GET", "/settings", nil)
	r.Header.Del("Authorization")
	if w := request(h, r); w.Code != 401 {
		t.Fatal("anonymous settings", w.Code)
	}
	for _, path := range []string{"/settings", "/settings/resources", "/settings/storage", "/settings/backups", "/settings/network", "/settings/notifications", "/settings/distribution"} {
		w := request(h, protectedRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `aria-label="Settings sections"`) {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	storage := request(h, protectedRequest("GET", "/settings/storage", nil))
	if body := storage.Body.String(); storage.Code != 200 || !strings.Contains(body, `<a href="/storage">Archive</a>`) || !strings.Contains(body, `<a href="/settings/storage" aria-current="page">Storage</a>`) || !strings.Contains(body, `<h1>Storage reserves settings</h1>`) {
		t.Fatal("storage reserve settings must remain distinct from the archive overview")
	}
	form := func(section string) url.Values {
		v := url.Values{"action": {"patch"}, "archive": {roots.id}, "revision": {record.revision}, "overrides": {settingsOverrideToken(roots.configuration)}}
		for _, label := range settingsLabels {
			if label.group == section {
				if _, locked := overrides[label.name]; !locked {
					v.Set("change."+label.name, "keep")
					v.Set("value."+label.name, active.values()[label.name])
				}
			}
		}
		return v
	}
	post := func(path string, v url.Values, want int) {
		t.Helper()
		w := request(h, postRequest(path, session, v))
		if w.Code != want {
			t.Fatalf("%s: got %d want %d: %s", path, w.Code, want, w.Body.String())
		}
	}
	initial := maps.Clone(record.saved)
	v := form("general")
	v.Set("change.POLL_INTERVAL", "save")
	v.Set("value.POLL_INTERVAL", "2h")
	forged := maps.Clone(v)
	forged.Set("value.LOG_FORMAT", "text")
	post("/settings", forged, 400)
	forged = maps.Clone(v)
	forged.Set("overrides", "different")
	post("/settings", forged, 409)
	forged = maps.Clone(v)
	forged.Set("value.POLL_INTERVAL", "")
	post("/settings", forged, 400)
	forged = maps.Clone(v)
	forged.Add("value.POLL_INTERVAL", "3h")
	post("/settings", forged, 400)
	got, err := roots.settings.read(t.Context())
	catMust(t, err)
	if !maps.Equal(got.saved, initial) || got.revision != record.revision {
		t.Fatal("refusal wrote settings")
	}
	post("/settings", v, 303)
	post("/settings", v, 409)
	got, err = roots.settings.read(t.Context())
	catMust(t, err)
	if got.saved["POLL_INTERVAL"] != "2h0m0s" || roots.configuration.PollInterval != active.poll {
		t.Fatal("pending preference applied live")
	}
	w := request(h, protectedRequest("GET", "/settings", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Restart required") || !strings.Contains(w.Body.String(), "Environment (locked)") || strings.Contains(w.Body.String(), `name="value.LOG_FORMAT"`) {
		t.Fatal("pending or locked display missing")
	}
	record = got
	w = request(h, protectedRequest("GET", "/settings/resources?preset=constrained", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Cannot apply this profile") {
		t.Fatal("preset conflict not previewed")
	}
	preset := url.Values{"action": {"preset"}, "archive": {roots.id}, "revision": {record.revision}, "overrides": {settingsOverrideToken(roots.configuration)}, "preset": {"constrained"}}
	post("/settings/resources", preset, 400)
	preset.Set("preset", "standard")
	post("/settings/resources", preset, 303)
	got, err = roots.settings.read(t.Context())
	catMust(t, err)
	if got.saved["POLL_INTERVAL"] != "2h0m0s" {
		t.Fatal("preset changed general preference")
	}
	record = got
	v = form("general")
	v.Set("change.POLL_INTERVAL", "reset")
	post("/settings", v, 303)
	got, err = roots.settings.read(t.Context())
	catMust(t, err)
	if len(got.saved) != 0 {
		t.Fatal("reset not scoped", got.saved)
	}
	if w = request(h, protectedRequest("GET", "/settings/resources?preset=secret-synthetic&unexpected=x", nil)); w.Code != 400 || strings.Contains(w.Body.String(), "secret-synthetic") {
		t.Fatal("query reflected or accepted")
	}
}
