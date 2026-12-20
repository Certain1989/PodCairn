package podcairn

import (
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestParseSizeSetting(t *testing.T) {
	for _, tc := range []struct {
		in   string
		base sizeBase
		want string
	}{
		{"1073741824", sizeBytes, "1073741824"},
		{"1 GiB", sizeBytes, "1073741824"},
		{"1gib", sizeBytes, "1073741824"},
		{"1.5 GiB", sizeBytes, "1610612736"},
		{"64 MiB", sizeBytes, "67108864"},
		{"2 GB", sizeBytes, "2000000000"},
		{"2.5 kB", sizeBytes, "2500"},
		{"512 bytes", sizeBytes, "512"},
		{"1,073,741,825 bytes", sizeBytes, ""},
		{"1073741825 bytes", sizeBytes, "1073741825"},
		{"2 GiB", sizeMiB, "2048"},
		{"0.5 GiB", sizeMiB, "512"},
		{"5 MiB", sizeKiB, "5120"},
		{"2048", sizeMiB, "2048"},
		{"1.3 KiB", sizeBytes, ""},
		{"1.5 MiB", sizeMiB, ""},
		{"1 MB", sizeMiB, ""},
		{"5 G", sizeBytes, ""},
		{"5 K", sizeBytes, ""},
		{"1.5", sizeBytes, ""},
		{"GiB", sizeBytes, ""},
		{"1. GiB", sizeBytes, ""},
		{".5 GiB", sizeBytes, ""},
		{"1.2.3 GiB", sizeBytes, ""},
		{"-1 GiB", sizeBytes, ""},
		{"1e3 MiB", sizeBytes, ""},
		{"8388608 TiB", sizeBytes, ""},
		{"9000000 TiB", sizeMiB, "9437184000000"},
		{"", sizeBytes, ""},
	} {
		got, err := parseSizeSetting(tc.in, tc.base)
		if tc.want == "" && err == nil || tc.want != "" && (err != nil || got != tc.want) {
			t.Fatalf("%q base %d: got %q, %v", tc.in, tc.base, got, err)
		}
	}
}

func TestSizeTextRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		value string
		base  sizeBase
		want  string
	}{
		{"1073741824", sizeBytes, "1 GiB"},
		{"1610612736", sizeBytes, "1.5 GiB"},
		{"1073741825", sizeBytes, "1,073,741,825 bytes"},
		{"68719476736", sizeBytes, "64 GiB"},
		{"10485760", sizeBytes, "10 MiB"},
		{"1000", sizeBytes, "1,000 bytes"},
		{"2048", sizeMiB, "2 GiB"},
		{"5120", sizeKiB, "5 MiB"},
		{"1", sizeKiB, "1 KiB"},
		{"0", sizeBytes, "0 bytes"},
		{"9223372036854775807", sizeBytes, "9,223,372,036,854,775,807 bytes"},
	} {
		got, ok := sizeText(tc.value, tc.base)
		if !ok || got != tc.want {
			t.Fatalf("%s: got %q", tc.value, got)
		}
		back, err := parseSizeSetting(strings.ReplaceAll(got, ",", ""), tc.base)
		if err != nil || back != tc.value {
			t.Fatalf("%s did not round-trip through %q: %q %v", tc.value, got, back, err)
		}
	}
	for value, want := range map[string]string{"1610612736": "1.5 GiB (1,610,612,736 bytes)", "1073741825": "≈ 1.00 GiB (1,073,741,825 bytes)", "1000": "1,000 bytes"} {
		if got := sizeDetail(value, sizeBytes); got != want {
			t.Fatalf("%s: %q", value, got)
		}
	}
}

// Every byte-valued management setting is shown in readable units, keeps its
// exact stored value on an unchanged save and accepts unit entry with the
// canonical bounds.
func TestSizeSettingsManagementRoundTrip(t *testing.T) {
	app := browserDocumentApp(t)
	roots := app.Roots
	g := testGate(t, app)
	app.rss = newRSSDelivery(t.Context(), roots, g.origin)
	t.Cleanup(app.rss.stopAndWait)
	h := g.middleware(app.routes())
	session := sessionFor(t, g)
	sections := map[string]string{"general": "/settings", "storage": "/settings/storage", "resources": "/settings/resources"}
	covered := map[string]bool{}
	page := func(path string) string {
		w := request(h, protectedRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return html.UnescapeString(w.Body.String())
	}
	saveAll := func(section string, edit func(url.Values)) int {
		body := page(sections[section])
		v := url.Values{"action": {"patch"}, "archive": {roots.id}, "revision": {managementHidden(t, body, "revision")}, "overrides": {managementHidden(t, body, "overrides")}}
		for _, label := range settingsLabels {
			if label.group == section {
				v.Set("change."+label.name, "save")
				v.Set("value."+label.name, settingsInput(t, body, label.name))
			}
		}
		edit(v)
		return request(h, postRequest(sections[section], session, v)).Code
	}
	// Seed an arbitrary exact value that no unit can show briefly.
	record, err := roots.settings.read(t.Context())
	catMust(t, err)
	odd := "1073741825"
	_, err = roots.settings.save(t.Context(), record.revision, map[string]*string{"VERIFY_BYTES": &odd}, nil)
	catMust(t, err)
	for section, path := range sections {
		before, err := roots.settings.read(t.Context())
		catMust(t, err)
		_, fallbackBefore, err := resolveLocalPreferences(before.saved, nil)
		catMust(t, err)
		body := page(path)
		for name := range sizeSettingBase {
			if !strings.Contains(body, `name="value.`+name+`"`) {
				continue
			}
			covered[name] = true
			input := settingsInput(t, body, name)
			if _, err := parseSizeSetting(input, sizeSettingBase[name]); err != nil || !strings.ContainsAny(input, "BbiI") {
				t.Fatalf("%s input %q is not a readable size", name, input)
			}
		}
		if code := saveAll(section, func(url.Values) {}); code != 303 {
			t.Fatalf("%s unchanged save: %d", section, code)
		}
		after, err := roots.settings.read(t.Context())
		catMust(t, err)
		_, fallbackAfter, err := resolveLocalPreferences(after.saved, nil)
		catMust(t, err)
		for name, value := range fallbackBefore.values() {
			if fallbackAfter.values()[name] != value {
				t.Fatalf("%s changed on an unchanged save: %s -> %s", name, value, fallbackAfter.values()[name])
			}
		}
	}
	if len(covered) != len(sizeSettingBase) {
		t.Fatalf("size settings not all presented: %v", covered)
	}
	body := page("/settings")
	if !strings.Contains(body, "≈ 1.00 GiB (1,073,741,825 bytes)") || !strings.Contains(body, "64 MiB – 64 GiB") || !strings.Contains(page("/settings/storage"), "2 GiB or more") {
		t.Fatal("exact odd value or readable range missing")
	}
	for _, tc := range []struct {
		value string
		code  int
		saved string
	}{
		{"1.5 GiB", 303, "1610612736"},
		{"40 GB", 303, "40000000000"},
		{"32 MiB", 400, ""},
		{"65 GiB", 400, ""},
		{"1.3 KiB", 400, ""},
		{"2 G", 400, ""},
		{"lots", 400, ""},
	} {
		code := saveAll("general", func(v url.Values) { v.Set("value.VERIFY_BYTES", tc.value) })
		got, err := roots.settings.read(t.Context())
		catMust(t, err)
		if code != tc.code || tc.saved != "" && got.saved["VERIFY_BYTES"] != tc.saved {
			t.Fatalf("%q: status %d saved %q", tc.value, code, got.saved["VERIFY_BYTES"])
		}
	}
	if !strings.Contains(page("/settings"), "≈ 37.25 GiB (40,000,000,000 bytes)") {
		t.Fatal("decimal entry not shown exactly")
	}
	if code := saveAll("resources", func(v url.Values) { v.Set("value.ACQUISITION_MAX_EPISODE_MIB", "1.5 GiB") }); code != 303 {
		t.Fatal("binary unit entry for a MiB setting refused")
	}
	if code := saveAll("general", func(v url.Values) { v.Set("change.VERIFY_BYTES", "reset") }); code != 303 {
		t.Fatal("reset refused")
	}
	got, err := roots.settings.read(t.Context())
	catMust(t, err)
	if _, saved := got.saved["VERIFY_BYTES"]; saved || got.saved["ACQUISITION_MAX_EPISODE_MIB"] != "1536" {
		t.Fatalf("reset or MiB entry not exact: %v", got.saved)
	}
}

func settingsInput(t *testing.T, body, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="value\.` + regexp.QuoteMeta(name) + `" maxlength="128" value="([^"]*)"`).FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("missing settings input %s", name)
	}
	return m[1]
}
