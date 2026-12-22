package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRestoredReviewStatePreservesUncertainMarkers(t *testing.T) {
	r, config, _ := syntheticArchive(t)
	if pending, uncertain, err := restoredReviewState(t.Context(), r); err != nil || pending || uncertain {
		t.Fatalf("fresh archive review = %t,%t", pending, uncertain)
	}
	marker := filepath.Join(config, restoreMarker)
	if err := os.WriteFile(marker, []byte(r.id), 0600); err != nil {
		t.Fatal(err)
	}
	if pending, uncertain, err := restoredReviewState(t.Context(), r); err != nil || !pending || uncertain {
		t.Fatalf("valid marker review = %t,%t", pending, uncertain)
	}
	if err := os.WriteFile(marker, []byte("wrong archive identity"), 0600); err != nil {
		t.Fatal(err)
	}
	if pending, uncertain, err := restoredReviewState(t.Context(), r); err != nil || !pending || !uncertain {
		t.Fatalf("mismatched marker review = %t,%t", pending, uncertain)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("review projection removed marker: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, ".restore-pending"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	if pending, uncertain, err := restoredReviewState(t.Context(), r); err != nil || !pending || !uncertain {
		t.Fatalf("legacy marker review = %t,%t", pending, uncertain)
	}
}

func TestRestoredReviewStateUsesCanonicalReviewFlagsAfterMarkerRemoval(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	if err := r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE archive SET network_review_required=1 WHERE singleton=1`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if pending, uncertain, err := restoredReviewState(t.Context(), r); err != nil || !pending || uncertain {
		t.Fatalf("canonical review state = %t,%t,%v", pending, uncertain, err)
	}
}

func TestProblemsRendersRestoredReviewChecklistWithoutChangingSeal(t *testing.T) {
	r, config, _ := syntheticArchive(t)
	if err := os.WriteFile(filepath.Join(config, restoreMarker), []byte(r.id), 0600); err != nil {
		t.Fatal(err)
	}
	app := &App{Roots: r, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	v, err := readProblemOverview(context.Background(), app, "", "")
	if err != nil || !v.RestoreReview.Pending || v.RestoreReview.Uncertain {
		t.Fatalf("restore review projection: %+v, %v", v, err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/problems", nil)
	app.render(recorder, request, "problems.html", v)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(body, "Check your restored archive before you resume") || !strings.Contains(body, "can’t check mounted folders outside it") || !strings.Contains(body, "Restore transaction marker remains") || strings.Contains(body, `href="/settings/network"`+`>Review restored`) {
		t.Fatalf("restore checklist was not rendered safely: %d %s", recorder.Code, body)
	}
	if _, err := os.Stat(filepath.Join(config, restoreMarker)); err != nil {
		t.Fatalf("rendering checklist changed restore seal: %v", err)
	}
}

func restoredReviewState(ctx context.Context, r *archiveRoots) (bool, bool, error) {
	v, e := readRestoreReview(ctx, r)
	return v.Pending, v.Uncertain, e
}

func TestRestoreReviewChoicesAndStoppedProjection(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.Paused = true; return true }))
	schedule := newSnapshotScheduler(ctx, r, "unused", false)
	catMust(t, schedule.configure(ctx, defaultSnapshotPolicy(), time.Now(), currentSnapshotPolicyToken(t, r.catalogue)))
	choices, e := readRestoreReview(ctx, r)
	catMust(t, e)
	if choices.Pending || choices.Uncertain || len(choices.Tasks) != 3 || choices.Tasks[1].State != "operator-choice" || choices.Tasks[2].State != "operator-choice" {
		t.Fatalf("ordinary choices: %+v", choices)
	}
	app := &App{Roots: r, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	overview, e := readProblemOverview(ctx, app, "", "")
	catMust(t, e)
	w := httptest.NewRecorder()
	app.render(w, httptest.NewRequest(http.MethodGet, "/problems", nil), "problems.html", overview)
	if strings.Contains(w.Body.String(), "id=\"restore-review-heading\"") || !strings.Contains(w.Body.String(), "This alone doesn’t mean that a restore still needs review") {
		t.Fatal("ordinary pause advertised as restore hold")
	}
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "media.example", Enabled: true}))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET network_review_required=1`); return e }))
	review, e := readRestoreReview(ctx, r)
	catMust(t, e)
	if !review.Pending || review.Uncertain || len(review.Tasks) != 4 || review.Tasks[1].Key != "network" {
		t.Fatalf("review: %+v", review)
	}
	status := app.operationalStatus(ctx, time.Now())
	if status.RestoreReview == nil || !reflect.DeepEqual(*status.RestoreReview, review) {
		t.Fatal("status projection differs")
	}
	// Explicit trust review clears only that task, not the deliberate pause/schedule.
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, reviewTrustedNetworkPolicy(ctx, r.catalogue, p.revision()))
	reviewed, e := readRestoreReview(ctx, r)
	catMust(t, e)
	if !reflect.DeepEqual(reviewed, choices) {
		t.Fatalf("review changed unrelated choices: %+v", reviewed)
	}
	catMust(t, r.Close())
	before, e := os.ReadFile(filepath.Join(config, catalogueName))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	var out bytes.Buffer
	catMust(t, runLocalWithMount(cfg, false, strings.NewReader(`{"action":"restore-review"}`), &out, false))
	var stopped restoreReviewProjection
	catMust(t, json.Unmarshal(out.Bytes(), &stopped))
	if !reflect.DeepEqual(stopped, reviewed) {
		t.Fatalf("stopped projection differs: %+v", stopped)
	}
	assertUpgradeBytes(t, filepath.Join(config, catalogueName), before)
	marker := filepath.Join(config, restoreMarker)
	catMust(t, os.WriteFile(marker, []byte(r.id), 0600))
	if e := runLocalWithMount(cfg, false, strings.NewReader(`{"action":"restore-review"}`), &out, false); e == nil {
		t.Fatal("incomplete restore admitted")
	}
	assertUpgradeBytes(t, marker, []byte(r.id))
	assertUpgradeBytes(t, filepath.Join(config, catalogueName), before)
}

func hasReviewTask(v restoreReviewProjection, key, state string, count int) bool {
	for _, task := range v.Tasks {
		if task.Key == key && task.State == state && (count < 0 || task.Count == count) {
			return true
		}
	}
	return false
}
