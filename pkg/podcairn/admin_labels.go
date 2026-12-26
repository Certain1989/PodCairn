package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const adminLabelLimit = 128
const adminAssignmentLimit = 32

type adminLabel struct{ ID, Name string }
type labelOption struct {
	ID, Name string
	Selected bool
}

func normalizeAdminLabel(name string) (string, string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || len(name) > 256 || utf8.RuneCountInString(name) > 64 || name == "" {
		return "", "", errSettings
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", "", errSettings
		}
	}
	key := strings.ToLower(name)
	if len(key) > 256 {
		return "", "", errSettings
	}
	return name, key, nil
}
func validLabelFilter(id string) bool { return id == "" || id == "unlabelled" || validRootBinding(id) }
func labelsQuery(ctx context.Context, q catalogueQuery, podcast string) ([]adminLabel, error) {
	query := `SELECT l.label_id,l.name FROM admin_labels l`
	var args []any
	if podcast != "" {
		query += ` JOIN admin_label_assignments a ON a.label_id=l.label_id WHERE a.podcast_id=?`
		args = append(args, podcast)
	}
	rows, e := q.QueryContext(ctx, query+` ORDER BY l.name_key,l.label_id`, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []adminLabel
	for rows.Next() {
		var l adminLabel
		if e = rows.Scan(&l.ID, &l.Name); e != nil {
			return nil, e
		}
		out = append(out, l)
		if len(out) > adminLabelLimit {
			return nil, errCatalogue
		}
	}
	return out, rows.Err()
}
func labelOptions(ctx context.Context, s *managementCapture, selected string) (out []labelOption, e error) {

	e = s.read(ctx, func(q *sql.Conn) error {
		ls, e := labelsQuery(ctx, q, "")
		if e != nil {
			return e
		}
		out = append(out, labelOption{"", "All labels", selected == ""}, labelOption{"unlabelled", "Unlabelled", selected == "unlabelled"})
		found := selected == "" || selected == "unlabelled"
		for _, l := range ls {
			out = append(out, labelOption{l.ID, l.Name, l.ID == selected})
			found = found || l.ID == selected
		}
		if !found {
			return errSettings
		}
		return nil
	})
	return
}
func labelMatch(ctx context.Context, s *managementCapture, podcast, label string) (bool, error) {
	if label == "" {
		return true, nil
	}
	var match bool
	e := s.read(ctx, func(q *sql.Conn) error {
		if label == "unlabelled" {
			return q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM admin_label_assignments WHERE podcast_id=?)`, podcast).Scan(&match)
		}
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admin_label_assignments WHERE podcast_id=? AND label_id=?)`, podcast, label).Scan(&match)
	})
	return match, e
}
func mutateAdminLabel(ctx context.Context, c *catalogue, action, id, name string) error {
	if action != "create" && !validRootBinding(id) {
		return errSettings
	}
	var key string
	var e error
	if action == "create" || action == "rename" {
		name, key, e = normalizeAdminLabel(name)
		if e != nil {
			return e
		}
	}
	if action == "create" {
		id, e = randomName("")
		if e != nil {
			return e
		}
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		switch action {
		case "create":
			return exactlyOne(tx.ExecContext(ctx, `INSERT INTO admin_labels(label_id,name,name_key) VALUES(?,?,?)`, id, name, key))
		case "rename":
			return exactlyOne(tx.ExecContext(ctx, `UPDATE admin_labels SET name=?,name_key=? WHERE label_id=?`, name, key, id))
		case "remove":
			return exactlyOne(tx.ExecContext(ctx, `DELETE FROM admin_labels WHERE label_id=?`, id))
		default:
			return errSettings
		}
	})
}

// Replace the explicit set in a short atomic transaction, never change source or generation.
func setAdminLabels(ctx context.Context, c *catalogue, podcast string, old, next []string) error {
	if len(next) > adminAssignmentLimit || len(old) > adminAssignmentLimit {
		return errSettings
	}
	unique := func(v []string) (map[string]bool, error) {
		m := map[string]bool{}
		for _, id := range v {
			if !validRootBinding(id) || m[id] {
				return nil, errSettings
			}
			m[id] = true
		}
		return m, nil
	}
	before, e := unique(old)
	if e != nil {
		return e
	}
	after, e := unique(next)
	if e != nil {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		var exists bool
		if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=?)`, podcast).Scan(&exists); e != nil {
			return e
		}
		if !exists {
			return errSettings
		}
		current, e := labelsQuery(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if len(current) != len(before) {
			return errManagementChanged
		}
		for _, l := range current {
			if !before[l.ID] {
				return errManagementChanged
			}
		}
		for id := range before {
			if !after[id] {
				if e = exactlyOne(tx.ExecContext(ctx, `DELETE FROM admin_label_assignments WHERE podcast_id=? AND label_id=?`, podcast, id)); e != nil {
					return e
				}
			}
		}
		for id := range after {
			if !before[id] {
				if e = exactlyOne(tx.ExecContext(ctx, `INSERT INTO admin_label_assignments(podcast_id,label_id) VALUES(?,?)`, podcast, id)); e != nil {
					return e
				}
			}
		}
		return nil
	})
}

type labelsView struct {
	CSRF, Archive, Title string
	Labels               []adminLabel
	Options              []labelOption
	Assigned             []string
}

func (app *App) handleLabels(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	c := app.Roots.catalogue
	ctx := r.Context()
	var id string
	if r.PathValue("slug") != "" {
		var ok bool
		id, ok = app.resolve(w, r)
		if !ok {
			return
		}
	}
	if r.Method == http.MethodPost {
		for k, v := range r.PostForm {
			allowed := k == "csrf" || k == "action"
			multi := false
			if id != "" {
				multi = k == "old" || k == "label"
				allowed = allowed || multi
			} else {
				allowed = allowed || k == "name" || k == "id"
			}
			if !allowed || (!multi && len(v) != 1) {
				http.Error(w, badRequestText, 400)
				return
			}
		}
		if id != "" && field(r, "action") != "assign" {
			http.Error(w, badRequestText, 400)
			return
		}
		var e error
		if id != "" {
			e = setAdminLabels(ctx, c, id, r.PostForm["old"], r.PostForm["label"])
		} else {
			e = mutateAdminLabel(ctx, c, field(r, "action"), field(r, "id"), field(r, "name"))
		}
		if e != nil {
			http.Error(w, "The labels were not changed. The name may exist already, a limit may be reached, or something changed in the meantime.", 409)
			return
		}
		back := "/labels"
		if id != "" {
			back = "/podcasts/" + publicID(id) + "/labels"
		}
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	v, e := captureStable(ctx, c, func(ctx context.Context, s *managementCapture) (labelsView, error) {
		return readLabels(ctx, s, id)
	})
	if e != nil {
		app.unavailablePage(w, r, "The labels could not be read.")
		return
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "labels.html", v)
}

func readLabels(ctx context.Context, s *managementCapture, id string) (labelsView, error) {
	var v labelsView
	e := s.read(ctx, func(q *sql.Conn) error { var e error; v.Labels, e = labelsQuery(ctx, q, ""); return e })
	if e == nil && id != "" {
		var m PodcastMeta
		scoped, closeMetadata := withMetadataScope(ctx)
		defer closeMetadata()
		m, e = s.metadata(scoped, id)
		if e == nil {
			v.Archive = publicID(id)
			v.Title = publicMeta(m).Title
			e = s.read(ctx, func(q *sql.Conn) error {
				ls, e := labelsQuery(ctx, q, id)
				if e != nil {
					return e
				}
				assigned := map[string]bool{}
				for _, l := range ls {
					assigned[l.ID] = true
					v.Assigned = append(v.Assigned, l.ID)
				}
				for _, l := range v.Labels {
					v.Options = append(v.Options, labelOption{l.ID, l.Name, assigned[l.ID]})
				}
				return nil
			})
		}
	}
	if e != nil {
		return v, e
	}
	return v, s.check(ctx)
}

func labelURL(path, label string) string {
	if label == "" {
		return path
	}
	return path + "?" + url.Values{"label": {label}}.Encode()
}
func parseLabelQuery(r *http.Request) (string, error) {
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		return "", errSettings
	}
	for k, v := range q {
		if k != "label" || len(v) != 1 {
			return "", errSettings
		}
	}
	l := q.Get("label")
	if !validLabelFilter(l) {
		return "", errSettings
	}
	return l, nil
}
func labelIDPage(ctx context.Context, q catalogueQuery, after, label string, limit int) ([]string, error) {
	if label == "" {
		return catalogueIDPage(ctx, q, after, false, limit)
	}
	query := `SELECT p.podcast_id FROM podcasts p WHERE p.podcast_id>? AND NOT EXISTS(SELECT 1 FROM admin_label_assignments a WHERE a.podcast_id=p.podcast_id) ORDER BY p.podcast_id LIMIT ?`
	args := []any{after, limit}
	if label != "unlabelled" {
		query = `SELECT podcast_id FROM admin_label_assignments WHERE label_id=? AND podcast_id>? ORDER BY podcast_id LIMIT ?`
		args = []any{label, after, limit}
	}
	rows, e := q.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Labels are bounded and may be checked at open and logical import. Validate
// Unicode and the comparison key in Go rather than SQLite's ASCII-only lower.
func validateAdminLabels(ctx context.Context, q catalogueQuery) error {
	rows, e := q.QueryContext(ctx, `SELECT label_id,name,name_key FROM admin_labels`)
	if e != nil {
		return e
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, name, key string
		if e = rows.Scan(&id, &name, &key); e != nil {
			return e
		}
		normalized, expected, e := normalizeAdminLabel(name)
		n++
		if e != nil || !validRootBinding(id) || name != normalized || key != expected || n > adminLabelLimit {
			return errCatalogue
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if e = rows.Close(); e != nil {
		return e
	}
	var excessive bool
	if e = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admin_label_assignments GROUP BY podcast_id HAVING count(*)>32)`).Scan(&excessive); e != nil {
		return e
	}
	if excessive {
		return errCatalogue
	}
	return nil
}
