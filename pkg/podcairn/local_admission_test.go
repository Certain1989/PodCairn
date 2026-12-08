package podcairn

import (
	"bytes"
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
	for _, tc := range []struct {
		name, input string
		web, opml   bool
		want        error
	}{
		{name: "web-management", web: true, input: `{"action":"list"}`, want: errManagementConfig},
		{name: "invalid-command", input: `{"action":"unknown","archive":"p-` + testPodcastID + `"}`, want: errSettings},
		{name: "missing-target", input: `{"action":"pause","archive":"p-00000000000000000000000000000009"}`, want: errArchiveNotFound},
		{name: "unconfirmed-export", input: `{"action":"export"}`, want: errSettings},
		{name: "invalid-locator", input: `{"action":"add","locator":"not-a-feed"}`, want: errOutboundPolicy},
		{name: "malformed-opml", opml: true, input: `<opml><body>`, want: errSettings},
		{name: "empty-opml", opml: true, input: `<opml><body></body></opml>`, want: errSettings},
		{name: "invalid-opml-locator", opml: true, input: `<opml><body><outline xmlUrl="not-a-feed"/></body></opml>`, want: errSettings},
	} {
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
