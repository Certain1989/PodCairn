package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if err != nil || !v.RestoreReview || v.RestoreReviewUncertain {
		t.Fatalf("restore review projection: %+v, %v", v, err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/problems", nil)
	app.render(recorder, request, "problems.html", v)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(body, "Review archive state before resuming") || !strings.Contains(body, "does not certify external mounts") || !strings.Contains(body, `href="/settings/network"`) {
		t.Fatalf("restore checklist was not rendered safely: %d %s", recorder.Code, body)
	}
	if _, err := os.Stat(filepath.Join(config, restoreMarker)); err != nil {
		t.Fatalf("rendering checklist changed restore seal: %v", err)
	}
}
