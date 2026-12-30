package podcairn

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestInventoryReportHashesExpectedFilesOnly(t *testing.T) {
	ctx := context.Background()
	rootPath := t.TempDir()
	catMust(t, os.Chmod(rootPath, privateDirMode))
	root, err := openAbsoluteDir(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	want := []byte("owned synthetic bytes")
	if err = os.WriteFile(filepath.Join(rootPath, "owned.bin"), want, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(rootPath, "unknown.bin"), []byte("foreign private bytes"), 0000); err != nil {
		t.Fatal(err)
	}
	expected, err := newScratchIndex(ctx, expectedMediaIndexDDL)
	if err != nil {
		t.Fatal(err)
	}
	defer expected.Close()
	if _, err = expected.ExecContext(ctx, `INSERT INTO expected VALUES('owned.bin','file','audio','00000000000000000000000000000001',?,?,?)`, uint32(0600), len(want), catalogueDigest(want)); err != nil {
		t.Fatal(err)
	}
	inv, err := inventoryTreeWithExpected(ctx, root, expected)
	if err != nil {
		t.Fatal(err)
	}
	defer inv.close()
	owned, ok, err := inv.entry(ctx, "owned.bin")
	if err != nil || !ok || owned.SHA256 != catalogueDigest(want) {
		t.Fatalf("expected file evidence: %+v, found=%t, err=%v", owned, ok, err)
	}
	unknown, ok, err := inv.entry(ctx, "unknown.bin")
	if err != nil || !ok || unknown.SHA256 != "" {
		t.Fatalf("unknown file was hashed or omitted: %+v, found=%t, err=%v", unknown, ok, err)
	}
	var reportRows []inventoryReportRow
	counts, err := compareSnapshotInventory(ctx, expected, inv, currentArchivePermissions("private"), func(row inventoryReportRow) error {
		reportRows = append(reportRows, row)
		return nil
	})
	if err != nil || counts.Matched != 1 || counts.Unmatched != 1 || len(reportRows) != 2 {
		t.Fatalf("report comparison counts=%+v rows=%+v err=%v", counts, reportRows, err)
	}
}

func TestInventoryReportSeparatesMissingMismatchUnsafeAndUnmatched(t *testing.T) {
	ctx := t.Context()
	rootPath := t.TempDir()
	catMust(t, os.Chmod(rootPath, privateDirMode))
	root, err := openAbsoluteDir(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := currentArchivePermissions("private")
	mode := os.FileMode(p.fileMode(false))
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(rootPath, name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("matched.bin", []byte("match"))
	write("mismatch.bin", []byte("changed"))
	write("link-target.bin", []byte("do not follow"))
	if err := os.Symlink("link-target.bin", filepath.Join(rootPath, "unsafe-link.bin")); err != nil {
		t.Fatal(err)
	}
	write("foreign.bin", []byte("do not hash"))
	expected, err := newScratchIndex(ctx, expectedMediaIndexDDL)
	if err != nil {
		t.Fatal(err)
	}
	defer expected.Close()
	rows := []struct {
		path string
		data []byte
	}{
		{"matched.bin", []byte("match")},
		{"mismatch.bin", []byte("baseline")},
		{"missing.bin", []byte("absent")},
		{"unsafe-link.bin", []byte("link")},
	}
	for i, row := range rows {
		if _, err := expected.ExecContext(ctx, `INSERT INTO expected VALUES(?,?,?,?,?,?,?)`, row.path, "file", "audio", strings.Repeat("a", 31)+string(rune('0'+i)), uint32(mode.Perm()), len(row.data), catalogueDigest(row.data)); err != nil {
			t.Fatal(err)
		}
	}
	observed, err := inventoryTreeWithExpected(ctx, root, expected)
	if err != nil {
		t.Fatal(err)
	}
	defer observed.close()
	var got []inventoryReportRow
	counts, err := compareSnapshotInventory(ctx, expected, observed, p, func(row inventoryReportRow) error {
		got = append(got, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if counts.Matched != 1 || counts.Mismatch != 1 || counts.Missing != 1 || counts.Unknown != 1 || counts.Unmatched != 2 {
		t.Fatalf("report classes: %+v rows=%+v", counts, got)
	}
	for _, row := range got {
		if (row.Path == "foreign.bin" || row.Path == "link-target.bin") && row.ObservedSHA != "" {
			t.Fatalf("unknown file was hashed: %+v", row)
		}
	}
}

func TestSnapshotExpectedMediaIndexUsesCanonicalOwnedClaims(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	episode, name := testEpisodeID, "episode.mp3"
	original := []byte("synthetic accepted audio bytes")
	digest := catalogueDigest(original)
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM episodes WHERE episode_id=?`, episode); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO episodes(episode_id,podcast_id,first_seen,identity_kind,guid,first_title,title,published,phase,ordinal,format,final_size,final_sha256,hash_origin,verification_status) VALUES(?,?,1767225600000,'guid',?,'Synthetic episode','Synthetic episode',1767225600000,'archived',1,'mp3',?,?,'acquired_final','verified')`, episode, testPodcastID, "synthetic-guid", len(original), digest); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO path_claims VALUES(?,?,?,?,?,'owned')`, testPodcastID, name, foldName(name), claimStem(name), episode)
		return err
	}))
	expected, err := snapshotExpectedMediaIndex(t.Context(), r.catalogue, r.permissions)
	if err != nil {
		t.Fatal(err)
	}
	defer expected.Close()
	var gotPath, class, id, expectedDigest string
	var kind string
	var mode uint32
	var size int64
	err = expected.QueryRowContext(t.Context(), `SELECT path,kind,class,object_id,mode,size,sha256 FROM expected`).Scan(&gotPath, &kind, &class, &id, &mode, &size, &expectedDigest)
	wantPath := filepath.Join("Example", name)
	if err != nil || gotPath != wantPath || kind != "file" || class != "audio" || id != episode || mode != r.permissions.fileMode(false) || size != int64(len(original)) || expectedDigest != catalogueDigest(original) {
		t.Fatalf("canonical expected record: path=%q kind=%q class=%q id=%q mode=%o size=%d digest=%s err=%v", gotPath, kind, class, id, mode, size, expectedDigest, err)
	}
}

func TestSnapshotExpectedMediaIndexAcceptsCompanionAssetIDs(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	asset := strings.Repeat("a", 64)
	data := []byte("synthetic companion")
	digest := catalogueDigest(data)
	catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,sha256) VALUES(?,?,'transcript','https://synthetic.invalid/item','text/plain','en',1,1,'retained','file',?)`, asset, testPodcastID, digest); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO companion_files(asset_id,size) VALUES(?,?)`, asset, len(data))
		return err
	}))
	expected, err := snapshotExpectedMediaIndex(t.Context(), r.catalogue, r.permissions)
	if err != nil {
		t.Fatal(err)
	}
	defer expected.Close()
	var path, class, id string
	if err = expected.QueryRowContext(t.Context(), `SELECT path,class,object_id FROM expected WHERE class='companion_file'`).Scan(&path, &class, &id); err != nil {
		t.Fatal(err)
	}
	if class != "companion_file" || id != asset || !strings.Contains(path, companionFilename(asset)) {
		t.Fatalf("companion expected row: path=%q class=%q id=%q", path, class, id)
	}
}

func TestInventoryReportRequiresReadOnlyMount(t *testing.T) {
	dir, err := openAbsoluteDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if inventoryMountReadOnly(dir) {
		t.Fatal("writable temporary filesystem was accepted as read-only")
	}
}

func TestInventoryReportRemovesIncompletePartialOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	root, err := openAbsoluteDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	expected, err := newScratchIndex(t.Context(), expectedMediaIndexDDL)
	if err != nil {
		t.Fatal(err)
	}
	defer expected.Close()
	observed, err := inventoryTree(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer observed.close()
	if err = publishInventoryReport(ctx, root, "report.jsonl", inventoryReportHeader{Type: "header", Version: 1}, expected, observed, currentArchivePermissions("private"), nil); err == nil {
		t.Fatal("cancelled report was published successfully")
	}
	for _, name := range []string{"report.jsonl", "report.jsonl.partial"} {
		if pathExistsAt(root, name) {
			t.Fatalf("incomplete report artifact was left behind: %s", name)
		}
	}
}

func TestInventoryReportDirectoryCustodyAndUnreadableFile(t *testing.T) {
	ctx := t.Context()
	p := currentArchivePermissions("private")
	rootPath := t.TempDir()
	catMust(t, os.Chmod(rootPath, privateDirMode))
	root, err := openAbsoluteDir(rootPath)
	catMust(t, err)
	defer root.Close()
	catMust(t, os.Mkdir(filepath.Join(rootPath, "wrong"), 0750))
	catMust(t, os.Chmod(filepath.Join(rootPath, "wrong"), 0750))
	body := []byte("synthetic retained bytes")
	for _, path := range []string{"wrong/exact.bin", "readable.bin", "unreadable.bin"} {
		catMust(t, os.WriteFile(filepath.Join(rootPath, path), body, 0600))
	}
	catMust(t, os.Chmod(filepath.Join(rootPath, "unreadable.bin"), 0))
	expected, err := newScratchIndex(ctx, expectedMediaIndexDDL)
	catMust(t, err)
	defer expected.Close()
	_, err = expected.ExecContext(ctx, `INSERT INTO expected_directory VALUES('wrong',448,1),('missing',448,1),('lazy',448,0)`)
	catMust(t, err)
	for _, path := range []string{"wrong/exact.bin", "readable.bin", "unreadable.bin", "missing/absent.bin"} {
		_, err = expected.ExecContext(ctx, `INSERT INTO expected VALUES(?,'file','audio',?,384,?,?)`, path, testEpisodeID, len(body), catalogueDigest(body))
		catMust(t, err)
	}
	observed, err := inventoryTreeWithExpected(ctx, root, expected)
	catMust(t, err)
	defer observed.close()
	got := map[string]inventoryReportRow{}
	counts, err := compareSnapshotInventory(ctx, expected, observed, p, func(row inventoryReportRow) error {
		got[row.Path] = row
		return nil
	})
	catMust(t, err)
	if counts.MissingDirectories != 1 || counts.UnqualifiedDirectories != 1 || counts.Matched != 1 || counts.Missing != 1 || counts.Unknown != 2 || counts.Unmatched != 0 {
		t.Fatal(counts, got)
	}
	if v := got["wrong/exact.bin"]; v.Status != "unknown" || v.ByteStatus != "matched" || v.Ownership != "uncertain" || v.ObservedSHA != catalogueDigest(body) {
		t.Fatal("byte evidence was conflated with directory custody", v)
	}
	if v := got["missing/absent.bin"]; v.Status != "missing" || v.Ownership != "uncertain" {
		t.Fatal(v)
	}
	if _, present := got["lazy"]; present {
		t.Fatal("missing lazy directory treated as required")
	}
	if os.Geteuid() != 0 {
		if v := got["unreadable.bin"]; v.Status != "unknown" || v.Reason != "expected-file-unreadable" || v.ObservedSHA != "" || v.ByteStatus != "unknown" {
			t.Fatal("unreadable evidence invented or lost", v)
		}
		if strict, e := inventoryTree(ctx, root); e == nil {
			strict.close()
			t.Fatal("strict inventory accepted unreadable file")
		}
	}
	// Out-of-tree hardlinks remain global uncertainty even for an unreadable
	// file; the report must not turn them into a local observation failure.
	catMust(t, os.Link(filepath.Join(rootPath, "unreadable.bin"), filepath.Join(t.TempDir(), "outside")))
	if inv, e := inventoryTreeWithExpected(ctx, root, expected); e == nil {
		inv.close()
		t.Fatal("unresolved alias custody admitted")
	}
}

// On a drive without unnamed files the report has another name until it is
// complete, and a leftover of an earlier try is named as the reason.
func TestInventoryReportWithoutUnnamedFiles(t *testing.T) {
	openUnnamed = func(int, string, int, uint32) (int, error) { return -1, unix.EOPNOTSUPP }
	defer func() { openUnnamed = unix.Openat }()
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	path := privateTestDir(t, filepath.Join(t.TempDir(), "report"))
	dir, e := openAbsoluteDir(path)
	catMust(t, e)
	defer dir.Close()
	expected, e := newScratchIndex(ctx, expectedMediaIndexDDL)
	catMust(t, e)
	defer expected.Close()
	observed, e := inventoryTreeWithExpected(ctx, dir, expected)
	catMust(t, e)
	defer observed.close()
	publish := func() error {
		return publishInventoryReport(ctx, dir, "report", inventoryReportHeader{Type: "header", Version: 1}, expected, observed, currentArchivePermissions("private"), r.catalogue)
	}
	partial := filepath.Join(path, "report.partial")
	catMust(t, os.WriteFile(partial, nil, 0o600))
	if e = publish(); e == nil || !strings.Contains(InventoryReportDiagnostic(e), "report.partial is in the way") || pathExistsAt(dir, "report") {
		t.Fatal(e)
	}
	catMust(t, os.Remove(partial))
	catMust(t, publish())
	if b, e := os.ReadFile(filepath.Join(path, "report")); e != nil || !strings.HasSuffix(string(b), "\n") || pathExistsAt(dir, "report.partial") {
		t.Fatal(string(b), e)
	}
	// Another one can come while this one is written.
	defer func() { renameExclusively = unix.Renameat2 }()
	report := filepath.Join(path, "report")
	for _, unnamed := range []bool{false, true} {
		catMust(t, os.Remove(report))
		arrive := func() {
			if !pathExistsAt(dir, "report") {
				catMust(t, os.WriteFile(report, []byte("foreign"), 0o600))
			}
		}
		renameExclusively = func(a int, from string, b int, to string, flags uint) error {
			arrive()
			return unix.Renameat2(a, from, b, to, flags)
		}
		if unnamed {
			openUnnamed = func(at int, name string, flags int, mode uint32) (int, error) {
				arrive()
				return unix.Openat(at, name, flags, mode)
			}
		}
		if text := InventoryReportDiagnostic(publish()); text != reportExists("report").Error() {
			t.Error(unnamed, text)
		}
		assertUpgradeBytes(t, report, []byte("foreign"))
	}
	// Both reasons are named if both are there.
	catMust(t, os.Remove(report))
	openUnnamed = func(int, string, int, uint32) (int, error) { return -1, unix.EOPNOTSUPP }
	renameExclusively = func(int, string, int, string, uint) error {
		catMust(t, os.WriteFile(report, []byte("foreign"), 0o600))
		return unix.EINVAL
	}
	if text := InventoryReportDiagnostic(publish()); !strings.HasPrefix(text, "report exists already") || !strings.Contains(text, "NFS") || !strings.Contains(text, "report.check stays") {
		t.Error(text)
	}
}
