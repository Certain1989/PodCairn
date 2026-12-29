package podcairn

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Labels and scope are presentation metadata; all limits come from the typed
// preference definition, not the browser or a second validation table.
type settingsLabel struct{ name, title, unit, group string }

var settingsLabels = []settingsLabel{
	{"POLL_INTERVAL", "Look for new episodes every", "Duration (e.g. 1h)", "general"},
	{"VERIFY_INTERVAL", "Check archived files every", "Duration (1h to 8760h) or off", "general"},
	{"VERIFY_BYTES", "Data read in one check", "Size per scheduled check", "general"},
	{"VERIFY_OBJECTS", "Files read in one check", "Files per scheduled check", "general"},
	{"VERIFY_DURATION", "Longest time for one check", "Duration per scheduled check", "general"},
	{"VERIFY_RSS_HINTS", "Mark damaged episodes in private RSS", "true or false; requires verification and enabled notifications", "general"},
	{"LOG_FORMAT", "Log format", "text or json", "general"},
	{"DIRECTORY_APPLE", "Search podcasts by name (Apple Podcasts)", "true or false", "general"},
	{"DISK_RESERVE_BYTES", "Always keep free", "Size", "storage"},
	{"DISK_RESERVE_PERCENT", "Always keep free, as a share", "% of the disk", "storage"},
	{"OPML_MAX_BYTES", "Largest OPML file", "Size", "resources"},
	{"OPML_MAX_FEEDS", "Most podcasts in one OPML file", "Podcasts", "resources"},
	{"FEED_MAX_BYTES", "Largest publisher feed", "Size", "resources"},
	{"FEED_MAX_ITEMS", "Most episodes in one feed", "Episodes per feed", "resources"},
	{"FEED_MAX_WORKERS", "Feeds read at the same time", "Feeds", "resources"},
	{"ACQUISITION_MAX_EPISODE_MIB", "Largest episode", "Size (stored in MiB)", "resources"},
	{"ACQUISITION_MAX_ARTWORK_KIB", "Largest cover or picture", "Size (stored in KiB)", "resources"},
	{"ACQUISITION_MAX_COMPANION_MIB", "Largest extra", "Size (stored in MiB)", "resources"},
	{"ACQUISITION_PASS_MIB", "Data downloaded in one round", "Size (stored in MiB)", "resources"},
	{"ACQUISITION_PASS_ATTEMPTS", "Downloads tried in one round", "Tries per round", "resources"},
	{"POLL_PASS_FEEDS", "Podcasts looked at in one round", "Podcasts", "resources"},
	{"MANAGEMENT_QUEUE_JOBS", "Actions that can wait", "Actions", "resources"},
	{"RSS_CACHE_ENTRIES", "RSS feeds kept ready", "Entries", "resources"},
	{"RSS_PARTIAL_CACHE_ENTRIES", "Unfinished RSS feeds kept ready", "Entries", "resources"},
	{"RSS_REQUESTS_PER_SECOND", "RSS requests per second", "Requests per second", "resources"},
	{"RSS_MAX_REQUESTS", "RSS requests at the same time", "Requests", "resources"},
	{"RSS_MAX_STREAMS", "Episodes played at the same time", "Streams", "resources"},
	{"RSS_MAX_LONG_ASSEMBLIES", "Large RSS feeds built at the same time", "Feeds", "resources"},
	{"RSS_PROOF_WORKERS", "RSS file checks at the same time", "Checks", "resources"},
	{"MANAGEMENT_MAX_REQUESTS", "Page requests at the same time", "Requests", "resources"},
	{"HTTP_MAX_CONNECTIONS", "Connections at the same time", "Connections", "resources"},
	{"MANAGEMENT_HASH_WORKERS", "Sign-in checks at the same time", "Checks", "resources"},
}

func resourcePreset(name string) (resourceBudgets, bool) {
	b := defaultResourceBudgets()
	switch name {
	case "standard":
	case "constrained":
		b.FeedBytes, b.FeedItems, b.FeedWorkers = 10<<20, 10000, 1
		b.EpisodeMiB, b.ArtworkKiB, b.CompanionMiB = 512, 16384, 64
		b.PassMiB, b.PassAttempts, b.PollFeeds, b.QueueJobs = 1024, 100, 10, 100
		b.OPMLBytes, b.OPMLFeeds = 2<<20, 100
		b.RSSRequests, b.RSSStreams, b.RSSLongAssemblies, b.RSSProofWorkers = 8, 4, 1, 1
		b.RSSCacheEntries, b.RSSPartialEntries, b.RSSRequestsPerSecond = 16384, 8, 8
		b.ManagementRequests, b.ManagementHashWorkers, b.HTTPConnections = 4, 1, 32
	case "performance":
		b.FeedBytes, b.FeedItems, b.FeedWorkers = 64<<20, 100000, 2
		b.EpisodeMiB, b.ArtworkKiB, b.CompanionMiB = 2048, 65536, 256
		b.PassMiB, b.PassAttempts, b.PollFeeds, b.QueueJobs = 8192, 200, 50, 400
		b.OPMLBytes, b.OPMLFeeds = 4<<20, 400
		b.RSSRequests, b.RSSStreams, b.RSSLongAssemblies, b.RSSProofWorkers = 64, 32, 4, 4
		b.RSSCacheEntries, b.RSSPartialEntries, b.RSSRequestsPerSecond = 262144, 32, 16
		b.ManagementRequests, b.ManagementHashWorkers, b.HTTPConnections = 32, 4, 256
	default:
		return resourceBudgets{}, false
	}
	return b, true
}

func resourceProfile(b resourceBudgets) string {
	for _, name := range []string{"standard", "constrained", "performance"} {
		if p, _ := resourcePreset(name); b == p {
			return name
		}
	}
	return "custom"
}

func presetPatch(name string, record settingsRecord, overrides preferenceValues) (map[string]*string, error) {
	b, ok := resourcePreset(name)
	if !ok {
		return nil, errors.New("This profile doesn’t exist")
	}
	patch := make(map[string]*string)
	_, effective, err := resolveLocalPreferences(record.saved, overrides)
	if err != nil {
		return nil, err
	}
	active := effective.values()
	for _, f := range b.fields() {
		value := strconv.Itoa(*f.value)
		if _, locked := overrides[f.name]; locked {
			if active[f.name] != value {
				return nil, fmt.Errorf("%s is set to %s by an environment variable, but this profile needs %s", settingTitle(f.name), settingText(f.name, active[f.name]), settingText(f.name, value))
			}
			continue
		}
		if name == "standard" {
			patch[f.name] = nil
		} else {
			patch[f.name] = &value
		}
	}
	// Presets are all-or-nothing, including fallback under matching overrides.
	saved := maps.Clone(record.saved)
	for name, value := range patch {
		if value == nil {
			delete(saved, name)
		} else {
			saved[name] = *value
		}
	}
	_, _, err = resolveLocalPreferences(saved, overrides)
	return patch, err
}

type settingsFieldView struct {
	Name, Title, Unit, Range, Active, Effective, Fallback, Default, Source, Preview, Input string
	Locked, Size                                                                           bool
}
type settingsPage struct {
	CSRF, Archive, Revision, ActiveRevision, OverrideToken, Section, Path, Title, Profile, ActiveProfile, Preset, PresetError string
	Pending                                                                                                                   bool
	Versions                                                                                                                  int
	Fields                                                                                                                    []settingsFieldView
}

// This token binds the form to the actual restart-applied nonsecret override
// vector. No bootstrap values or credential digests enter the document.
func settingsOverrideToken(cfg Config) string {
	raw, _ := json.Marshal(cfg.preferenceOverrides)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func settingsSection(path string) (string, string) {
	switch path {
	case "/settings":
		return "general", "General"
	case "/settings/resources":
		return "resources", "Resources"
	case "/settings/storage":
		return "storage", "Free space"
	}
	return "", ""
}

func settingsView(cfg Config, id string, record settingsRecord, path, preset string) (settingsPage, error) {
	section, title := settingsSection(path)
	fallback, effective, err := resolveLocalPreferences(record.saved, cfg.preferenceOverrides)
	if err != nil {
		return settingsPage{}, err
	}
	active := cfg.activePreferences
	av, ev, fv, dv := active.values(), effective.values(), fallback.values(), defaultLocalPreferences().values()
	v := settingsPage{Archive: id, Revision: record.revision, ActiveRevision: cfg.settingsRevision, Section: section, Path: path, Title: title, Profile: resourceProfile(effective.budgets), ActiveProfile: resourceProfile(active.budgets), Pending: !maps.Equal(av, ev), Preset: preset, OverrideToken: settingsOverrideToken(cfg)}
	var preview map[string]*string
	if preset != "" {
		preview, err = presetPatch(preset, record, cfg.preferenceOverrides)
		if err != nil {
			v.PresetError = err.Error()
		}
	}
	fields := make(map[string]preferenceField)
	for _, f := range fallback.fields() {
		fields[f.name] = f
	}
	for _, label := range settingsLabels {
		if label.group != section {
			continue
		}
		f := fields[label.name]
		row := settingsFieldView{Name: label.name, Title: label.title, Unit: label.unit, Active: av[label.name], Effective: ev[label.name], Fallback: fv[label.name], Default: dv[label.name], Source: "Default"}
		if _, saved := record.saved[label.name]; saved {
			row.Source = "Saved"
		}
		if _, locked := cfg.preferenceOverrides[label.name]; locked {
			row.Locked = true
			row.Source = "Environment (locked)"
		}
		if f.budget != nil || f.wide != nil {
			row.Range = fmt.Sprintf("%d–%d", f.minimum, f.maximum)
		}
		if val, ok := preview[label.name]; ok {
			if val == nil {
				row.Preview = row.Default
			} else {
				row.Preview = *val
			}
		} else if preset != "" && v.PresetError == "" {
			row.Preview = row.Effective
		}
		row.Input = row.Fallback
		if base, ok := sizeSettingBase[label.name]; ok {
			sizeRow(&row, f, base)
		}
		v.Fields = append(v.Fields, row)
	}
	return v, nil
}

// sizeRow presents every value of a size setting in readable binary units
// with the exact byte count, and prefills an input that parses back to the
// identical stored value.
func sizeRow(row *settingsFieldView, f preferenceField, base sizeBase) {
	row.Size = true
	// Digit grouping is presentation only; the input stays directly parseable.
	input, _ := sizeText(row.Fallback, base)
	row.Input = strings.ReplaceAll(input, ",", "")
	for _, p := range []*string{&row.Active, &row.Effective, &row.Fallback, &row.Default, &row.Preview} {
		if *p != "" {
			*p = sizeDetail(*p, base)
		}
	}
	if row.Range != "" {
		lo, _ := sizeText(strconv.FormatInt(f.minimum, 10), base)
		hi, _ := sizeText(strconv.FormatInt(f.maximum, 10), base)
		row.Range = lo + " – " + hi
		if f.maximum == math.MaxInt64 {
			row.Range = lo + " or more"
		}
	}
}

func settingsPatch(form url.Values, section string, record settingsRecord, overrides preferenceValues) (map[string]*string, error) {
	allowed := map[string]bool{"csrf": true, "archive": true, "revision": true, "action": true, "overrides": true}
	action := form.Get("action")
	if action == "preset" && section == "resources" {
		allowed["preset"] = true
	}
	for _, label := range settingsLabels {
		if label.group == section && action == "patch" {
			allowed["change."+label.name] = true
			allowed["value."+label.name] = true
		}
	}
	for name, values := range form {
		if !allowed[name] || len(values) != 1 {
			return nil, errors.New(badRequestText)
		}
	}
	switch action {
	case "preset":
		if section != "resources" {
			return nil, errLocalSettings
		}
		return presetPatch(form.Get("preset"), record, overrides)
	case "patch":
		patch := make(map[string]*string)
		for _, label := range settingsLabels {
			if label.group != section {
				continue
			}
			change, present := form["change."+label.name]
			value, supplied := form["value."+label.name]
			if _, locked := overrides[label.name]; locked {
				if present || supplied {
					return nil, lockedSetting(label.name)
				}
				continue
			}
			if !present || !supplied || len(value[0]) > 128 {
				return nil, errors.New("The form was incomplete or too large")
			}
			switch change[0] {
			case "keep":
			case "save":
				v := value[0]
				if base, ok := sizeSettingBase[label.name]; ok {
					exact, err := parseSizeSetting(v, base)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", settingTitle(label.name), err)
					}
					v = exact
				}
				patch[label.name] = &v
			case "reset":
				patch[label.name] = nil
			default:
				return nil, errors.New(badRequestText)
			}
		}
		return patch, nil
	default:
		return nil, errors.New(badRequestText)
	}
}

// saveVersionLimit takes effect at once: it belongs to the archive, not to the
// preferences that are read at the start.
func (app *App) saveVersionLimit(w http.ResponseWriter, r *http.Request, path string) {
	allowed := map[string]bool{"csrf": true, "archive": true, "revision": true, "action": true, "overrides": true, "keep": true, "newest": true}
	for name, values := range r.PostForm {
		if !allowed[name] || len(values) != 1 {
			app.managementRefusal(w, r, badRequestText, 400, path)
			return
		}
	}
	newest := 0
	switch r.PostForm.Get("keep") {
	case "all":
	case "newest":
		n, e := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("newest")))
		if e != nil || n < 1 || n > maxCompanionVersions {
			app.managementRefusal(w, r, fmt.Sprintf("“Newest versions to keep” must be a whole number from 1 to %d.", maxCompanionVersions), 400, path)
			return
		}
		newest = n
	default:
		app.managementRefusal(w, r, "Choose which versions to keep.", 400, path)
		return
	}
	if e := saveCompanionVersionPolicy(r.Context(), app.Roots.catalogue, newest); e != nil {
		app.managementRefusal(w, r, "It is not certain that this was saved. Reload the page and look before you try again.", 503, path)
		return
	}
	http.Redirect(w, r, path, 303)
}

func (app *App) handleLocalSettings(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	section, _ := settingsSection(path)
	if !app.requireBoundCatalogue(w) {
		return
	}
	if app.Roots.settings == nil {
		app.managementRefusal(w, r, "The settings could not be read. Try again shortly.", 503, path)
		return
	}
	cfg := app.Roots.configuration
	record, err := app.Roots.settings.read(r.Context())
	if err != nil {
		app.managementRefusal(w, r, "The settings could not be read. Try again shortly.", 503, path)
		return
	}
	preset := ""
	if r.URL.RawQuery != "" {
		q, e := url.ParseQuery(r.URL.RawQuery)
		if e != nil || section != "resources" || len(q) != 1 || len(q["preset"]) != 1 || len(q.Get("preset")) > 16 {
			app.managementRefusal(w, r, badRequestText, 400, path)
			return
		}
		preset = q.Get("preset")
		if _, ok := resourcePreset(preset); !ok {
			app.managementRefusal(w, r, "This profile doesn’t exist.", 400, path)
			return
		}
	}
	if r.Method == http.MethodPost {
		if r.PostForm.Get("archive") != app.Roots.id || r.PostForm.Get("revision") != record.revision || r.PostForm.Get("overrides") != settingsOverrideToken(cfg) {
			app.managementRefusal(w, r, "The settings changed in the meantime. Reload the page before saving.", 409, path)
			return
		}
		if section == "storage" && r.PostForm.Get("action") == "versions" {
			app.saveVersionLimit(w, r, path)
			return
		}
		patch, e := settingsPatch(r.PostForm, section, record, cfg.preferenceOverrides)
		if e == nil {
			_, e = app.Roots.settings.save(r.Context(), record.revision, patch, cfg.preferenceOverrides)
		}
		if e != nil {
			status := 400
			msg := e.Error()
			if errors.Is(e, errSettingsConflict) {
				status = 409
			} else if errors.Is(e, errSettingsUncertain) || errors.Is(e, errLocalSettings) || errors.Is(e, errBudget) {
				status = 503
				msg = "It is not certain that the settings were saved. Reload the page and look before you try again."
				if errors.Is(e, errSettingsUncertain) {
					app.Roots.catalogue.requireRecovery() // reads the settings again after a new start
				}
			}
			// Only the canonical parser's fixed error vocabulary is safe to show.
			if strings.ContainsAny(msg, "\r\n") || len(msg) > 4096 {
				msg = "The settings were not saved."
			}
			app.managementRefusal(w, r, strings.TrimSuffix(capitalized(msg), ".")+".", status, path)
			return
		}
		http.Redirect(w, r, path, 303)
		return
	}
	v, err := settingsView(cfg, app.Roots.id, record, path, preset)
	if err != nil {
		app.managementRefusal(w, r, "The settings could not be read. Try again shortly.", 503, path)
		return
	}
	if section == "storage" {
		if err = app.Roots.catalogue.read(r.Context(), func(q *sql.Conn) (e error) {
			v.Versions, e = readCompanionVersionPolicy(r.Context(), q)
			return e
		}); err != nil {
			app.managementRefusal(w, r, "The settings could not be shown. Try again shortly.", 503, path)
			return
		}
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "settings.html", v)
}
