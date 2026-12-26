package podcairn

import (
	"fmt"
	"html/template"
	"io/fs"
	"time"
)

// templateFuncs provides helper functions for templates.
var templateFuncs = template.FuncMap{
	"appVersion": Version,
	"formatDate": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.Format("2 Jan 2006")
	},
	"formatTime":            func(t time.Time) template.HTML { return recordedTime(t, "never") },
	"formatObservationTime": func(t time.Time) template.HTML { return recordedTime(t, "not yet") },
	"originalFile":          originalFile,
	"episodeStatus":         episodeStatusLine,
	// Any integer type; the catalogue counts in both int and int64.
	"counted": func(n any, one, many string) string {
		if text := fmt.Sprint(n); text != "1" {
			return text + " " + many
		}
		return "1 " + one
	},
	"words": words, "jobWords": jobWords, "holdReason": requalReason, "deliveryWords": notificationResultWords, "roleWords": roleWords, "repairWords": repairWords,
	"card":    func(page HomeData, podcast PodcastView) podcastCard { return podcastCard{page, podcast} },
	"guard":   func(csrf string, m PodcastMeta) changeGuard { return changeGuard{csrf, m} },
	"leaving": func(csrf, path string, group leavingGroup) leavingCard { return leavingCard{csrf, path, group} },
	"issue":   func(csrf string, podcast problemArchive) problemCard { return problemCard{csrf, podcast} },
	"formatDateValue": func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Format("2006-01-02")
	},
	"truncate": func(s string, max int) string {
		r := []rune(s)
		if len(r) <= max {
			return s
		}
		return string(r[:max]) + "..."
	},
	"formatSize": formatSize,
}

func formatSize(size int64) string {
	switch {
	case size >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(size)/(1<<30))
	case size >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(size)/(1<<10))
	default:
		return fmt.Sprintf("%d B", size)
	}
}

// documentView carries only presentation metadata alongside the existing
// page data. Templates are immutable and shared across all browser themes.
type documentView struct {
	Theme      string
	NeedsOwner int
	Data       any
}

func embeddedPageStyles() template.CSS {
	// Both stylesheets are trusted, compile-time embedded application assets.
	// Render them in every page so styles do not depend on extra authenticated
	// requests through the reverse proxy (or on a browser asset cache).
	oat, err := fs.ReadFile(staticFiles, "static/oat.min.css")
	if err != nil {
		panic(err)
	}
	style, err := fs.ReadFile(staticFiles, "static/style.css")
	if err != nil {
		panic(err)
	}
	return template.CSS(string(oat) + "\n" + string(style))
}

func loadTemplates(oidcMode ...bool) map[string]*template.Template {
	css := embeddedPageStyles()
	oidcEnabled := len(oidcMode) > 0 && oidcMode[0]
	pages := []string{"home.html", "podcast.html", "add.html", "repair.html", "job.html", "accepted.html", "distribution.html", "requalify.html", "filter_preview.html", "episode.html", "explorer.html", "problems.html", "problem_detail.html", "storage.html", "backup.html", "network.html", "activity.html", "labels.html", "leaving.html", "bulk.html", "reconciliation.html", "management_refusal.html", "notifications.html", "settings.html", "backup_policy.html", "podcast_distribution.html"}
	templates := make(map[string]*template.Template)

	for _, page := range pages {
		nav := map[string]string{"home.html": "podcasts", "podcast.html": "podcasts", "repair.html": "podcasts", "requalify.html": "podcasts", "filter_preview.html": "podcasts", "episode.html": "explorer", "explorer.html": "explorer", "problems.html": "problems", "problem_detail.html": "problems", "activity.html": "activity", "storage.html": "storage", "backup.html": "storage", "network.html": "settings", "notifications.html": "settings", "settings.html": "settings", "bulk.html": "podcasts", "reconciliation.html": "podcasts", "labels.html": "podcasts", "leaving.html": "podcasts", "add.html": "podcasts", "distribution.html": "settings", "backup_policy.html": "settings", "podcast_distribution.html": "podcasts"}[page]
		measure := "workspace"
		switch page {
		case "backup_policy.html", "podcast_distribution.html", "add.html", "repair.html", "job.html", "accepted.html", "distribution.html", "requalify.html", "filter_preview.html", "backup.html", "network.html", "labels.html", "management_refusal.html", "notifications.html", "settings.html":
			measure = "reading"
		}
		t := template.New("").Funcs(templateFuncs).Funcs(template.FuncMap{"refusalPage": func() bool { return page == "management_refusal.html" }, "pageStyles": func() template.CSS { return css }, "oidcEnabled": func() bool { return oidcEnabled }, "activeNav": func() string { return nav }, "pageMeasure": func() string { return measure }})
		source := page
		switch page {
		case "backup_policy.html":
			source = "backup.html"
		case "podcast_distribution.html":
			source = "distribution.html"
		}
		t = template.Must(t.ParseFS(templateFiles, "templates/layout.html", "templates/status.html", "templates/integrity.html", "templates/settings_nav.html", "templates/"+source))
		templates[page] = t
	}
	return templates
}
