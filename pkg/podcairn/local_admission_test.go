package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Snapshot the small disposable roots, including private recovery files,
// without asking the application to inventory or recover them.
func stoppedAdmissionInventory(t *testing.T, cfg Config) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, root := range []string{cfg.ConfigDir, cfg.MediaDir} {
		catMust(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			value := info.Mode().String()
			if !d.IsDir() {
				if !info.Mode().IsRegular() {
					t.Fatal("unexpected nonregular fixture entry")
				}
				value += string(mustReadForward(t, path))
			}
			out[path] = value
			return nil
		}))
	}
	return out
}

func TestStoppedLocalRecoveryAdmission(t *testing.T) {
	type refusal struct {
		name, input string
		web, opml   bool
		want        error
	}
	cases := []refusal{
		{name: "web-management", web: true, input: `{"action":"list"}`, want: errManagementConfig},
		{name: "invalid-command", input: `{"action":"unknown","archive":"p-` + testPodcastID + `"}`, want: errSettings},
		{name: "missing-target", input: `{"action":"pause","archive":"p-00000000000000000000000000000009"}`, want: errArchiveNotFound},
		{name: "unconfirmed-export", input: `{"action":"export"}`, want: errSettings},
		{name: "invalid-locator", input: `{"action":"add","locator":"not-a-feed"}`, want: errOutboundPolicy},
		{name: "malformed-opml", opml: true, input: `<opml><body>`, want: errSettings},
		{name: "empty-opml", opml: true, input: `<opml><body></body></opml>`, want: errSettings},
		{name: "invalid-opml-locator", opml: true, input: `<opml><body><outline xmlUrl="not-a-feed"/></body></opml>`, want: errSettings},
	}
	// Use valid opaque selections unless that selection is itself the
	// invalid field. Keep all examples ordinary and entirely synthetic.
	archive, episode := publicID(testPodcastID), testEpisodeID
	digest := strings.Repeat("a", 64)
	txn := strings.Repeat("b", 32)
	for _, tc := range []struct {
		name string
		req  localRequest
		want error
	}{
		{"invalid-date", localRequest{Action: "date", Date: "2026-02-30"}, errSettings},
		{"unconfirmed-companion-reconciliation", localRequest{Action: "reconcile-companions"}, errSettings},
		{"empty-filter", localRequest{Action: "filter-add"}, errSettings},
		{"invalid-filter", localRequest{Action: "filter-add", Pattern: "["}, errSettings},
		{"oversized-filter", localRequest{Action: "filter-add", Pattern: strings.Repeat("a", maxFilterBytes+1)}, errSettings},
		{"missing-filter-id", localRequest{Action: "filter-remove"}, errSettings},
		{"invalid-filter-id", localRequest{Action: "filter-remove", Rule: "invalid"}, errSettings},
		{"unconfirmed-new", localRequest{Action: "new", Locator: "https://example.invalid/other"}, errSettings},
		{"invalid-new-locator", localRequest{Action: "new", Confirm: true, Locator: "not-a-feed"}, errSettings},
		{"same-new-locator", localRequest{Action: "new", Confirm: true, Locator: "https://example.invalid/feed"}, errSettings},
		{"invalid-show-cursor", localRequest{Action: "show", After: "invalid"}, errSettings},
		{"invalid-preview-locator", localRequest{Action: "reconcile-preview", Locator: "not-a-feed"}, errSettings},
		{"invalid-preview-cursor", localRequest{Action: "reconcile-preview", After: "invalid"}, errSettings},
		{"unconfirmed-reconciliation", localRequest{Action: "reconcile-confirm", Token: digest}, errSettings},
		{"missing-rotation-token", localRequest{Action: "rotate", Confirm: true}, errSettings},
		{"invalid-reconciliation-token", localRequest{Action: "reconcile-confirm", Confirm: true, Token: "invalid"}, errStaleReconciliation},
		{"invalid-reconciliation-mode", localRequest{Action: "reconcile-confirm", Confirm: true, Token: digest, ReconciliationMode: "unknown"}, errSettings},
		{"missing-distinct-selection", localRequest{Action: "reconcile-confirm", Confirm: true, Token: digest, ReconciliationMode: "distinct"}, errSettings},
		{"invalid-rotation-locator", localRequest{Action: "rotate", Confirm: true, Token: digest, Locator: "not-a-feed"}, errSettings},
		{"missing-requalification-episode", localRequest{Action: "requalify-plan"}, sql.ErrNoRows},
		{"unconfirmed-requalification", localRequest{Action: "requalify", Episode: episode}, errSettings},
		{"invalid-companion-cursor", localRequest{Action: "companion-list", After: "invalid"}, errSettings},
		{"invalid-clone-mode", localRequest{Action: "companion-clone-plan", RepairMode: "unknown"}, errSettings},
		{"missing-clone-repair-transaction", localRequest{Action: "companion-clone-plan", RepairMode: "repair", Companion: digest}, errSettings},
		{"missing-clone-acquisition-subject", localRequest{Action: "companion-clone-confirm", RepairMode: "acquisition", Confirm: true, Token: digest}, errRepairHeld},
		{"unconfirmed-clone", localRequest{Action: "companion-clone-confirm", RepairMode: "repair", Transaction: txn, Companion: digest, Token: digest}, errRepairHeld},
		{"missing-companion", localRequest{Action: "companion-repair-preview"}, errSettings},
		{"invalid-companion-source", localRequest{Action: "companion-repair-preview", Companion: digest, RepairSource: "upstream"}, errSettings},
		{"invalid-companion-mode", localRequest{Action: "companion-repair-preview", Companion: digest, RepairMode: "missing-replacement"}, errSettings},
		{"invalid-catalogue-companion-mode", localRequest{Action: "companion-repair-preview", Companion: digest, RepairMode: "missing-exact"}, errSettings},
		{"missing-companion-repair-transaction", localRequest{Action: "companion-repair-cancel", Companion: digest}, errSettings},
		{"unconfirmed-companion-repair", localRequest{Action: "companion-repair-confirm", Companion: digest, Transaction: txn, Token: txn}, errSettings},
		{"missing-companion-repair-token", localRequest{Action: "companion-repair-confirm", Companion: digest, Transaction: txn, Confirm: true}, errSettings},
		{"missing-repair-episode", localRequest{Action: "repair-preview"}, errSettings},
		{"invalid-repair-source", localRequest{Action: "repair-preview", Episode: episode, RepairSource: "unknown"}, errSettings},
		{"invalid-repair-mode", localRequest{Action: "repair-preview", Episode: episode, RepairMode: "unknown"}, errSettings},
		{"backup-replacement", localRequest{Action: "repair-preview", Episode: episode, RepairMode: "missing-replacement"}, errSettings},
		{"unconfirmed-repair", localRequest{Action: "repair-confirm", Episode: episode, Transaction: txn, Token: txn}, errSettings},
		{"missing-repair-token", localRequest{Action: "repair-confirm", Episode: episode, Transaction: txn, Confirm: true}, errSettings},
		{"missing-repair-transaction", localRequest{Action: "repair-cancel", Episode: episode}, sql.ErrNoRows},
	} {
		tc.req.Archive = archive
		raw, err := json.Marshal(tc.req)
		catMust(t, err)
		cases = append(cases, refusal{name: tc.name, input: string(raw), want: tc.want})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			if tc.web {
				cfg = environmentBasicConfig(t)
			}
			r, _, err := openStartupArchive(t.Context(), cfg, false, true)
			catMust(t, err)
			id := r.id
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(cfg.MediaDir, "Example"), 0750))
			before, err := r.settings.read(t.Context())
			catMust(t, err)
			catMust(t, r.Close())
			journal := filepath.Join(cfg.ConfigDir, settingsName+"-journal")
			catMust(t, os.WriteFile(journal, nil, 0600))
			original := stoppedAdmissionInventory(t, cfg)
			var output bytes.Buffer
			err = runLocalWithMount(cfg, tc.opml, strings.NewReader(tc.input), &output, false)
			if !errors.Is(err, tc.want) || output.Len() != 0 {
				t.Fatalf("unexpected command outcome: %v", err)
			}
			if !maps.Equal(original, stoppedAdmissionInventory(t, cfg)) {
				t.Error("refused command changed root bytes or inventory")
			}
			if !tc.web {
				// A legitimate local command must still admit native recovery.
				catMust(t, runLocalWithMount(cfg, false, strings.NewReader(`{"action":"list"}`), &output, false))
				if !strings.Contains(output.String(), publicID(testPodcastID)) {
					t.Fatal("valid local command lost the subscription")
				}
			}
			r, _, err = openRuntimeArchive(t.Context(), cfg, false)
			catMust(t, err)
			defer r.Close()
			after, err := r.settings.read(t.Context())
			catMust(t, err)
			if r.id != id || after.revision != before.revision || !maps.Equal(after.saved, before.saved) || pathExistsAt(r.config, settingsName+"-journal") {
				t.Fatal("valid retry did not retain the recovered settings")
			}
		})
	}
}

// Representation-specific admission must distinguish actual retained file and
// inline companions without consuming recovery evidence on an invalid request.
func TestStoppedCompanionRecoveryAdmission(t *testing.T) {
	for _, file := range []bool{false, true} {
		name := "inline"
		if file {
			name = "file"
		}
		t.Run(name, func(t *testing.T) {
			var cfg Config
			var asset string
			if file {
				var backup string
				cfg, backup, asset, _ = companionRepairFixtureBody(t, []byte("Synthetic transcript."))
				cfg.RepairBackupDir = backup
			} else {
				r, media := companionPendingFixture(t, `<description>Synthetic publisher note</description>`)
				config, err := os.Readlink(anchorDir(r.config))
				catMust(t, err)
				cfg = Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless"}
				catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
					return q.QueryRowContext(t.Context(), `SELECT asset_id FROM companion_assets WHERE kind='notes'`).Scan(&asset)
				}))
				catMust(t, r.Close())
			}
			r, _, err := openRuntimeArchive(t.Context(), cfg, false)
			catMust(t, err)
			before, err := r.settings.read(t.Context())
			catMust(t, err)
			catMust(t, r.Close())
			journal := filepath.Join(cfg.ConfigDir, settingsName+"-journal")
			catMust(t, os.WriteFile(journal, nil, 0600))
			original := stoppedAdmissionInventory(t, cfg)
			req := localRequest{Action: "companion-repair-confirm", Archive: publicID(testPodcastID), Companion: asset, RepairMode: "damaged-exact", Transaction: strings.Repeat("a", 32), Token: strings.Repeat("b", 32)}
			want := errSettings
			if file {
				want = errRepairHeld
			}
			for _, bad := range []localRequest{req, func() localRequest { v := req; v.Confirm = true; v.Token = ""; return v }()} {
				out, err := localFixtureCommand(t, cfg, bad)
				if !errors.Is(err, want) || len(out) != 0 || !maps.Equal(original, stoppedAdmissionInventory(t, cfg)) {
					t.Fatalf("refusal did not preserve the retained representation and recovery evidence: %v", err)
				}
			}
			if !file {
				req.Action, req.RepairMode = "companion-repair-preview", "missing-exact"
				out, err := localFixtureCommand(t, cfg, req)
				if !errors.Is(err, errSettings) || len(out) != 0 || !maps.Equal(original, stoppedAdmissionInventory(t, cfg)) {
					t.Fatalf("inline repair mode refusal changed evidence: %v", err)
				}
			}
			r, _, err = openRuntimeArchive(t.Context(), cfg, false)
			catMust(t, err)
			defer r.Close()
			after, err := r.settings.read(t.Context())
			catMust(t, err)
			if after.revision != before.revision || !maps.Equal(after.saved, before.saved) || pathExistsAt(r.config, settingsName+"-journal") {
				t.Fatal("legitimate recovery failed")
			}
		})
	}
}
