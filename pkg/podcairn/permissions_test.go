package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Linux POSIX ACL xattr format: v2 header followed by tag, permissions and
// identifier. A named user masked to zero leaves the mode at 0600/0700.
func maskedPrivateACL(ownerPerm uint16) []byte {
	const undefined = ^uint32(0)
	entries := []struct {
		tag, perm uint16
		id        uint32
	}{{1, ownerPerm, undefined}, {2, 4, uint32(os.Geteuid()) + 1}, {4, 0, undefined}, {16, 0, undefined}, {32, 0, undefined}}
	b := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(b, 2)
	for i, v := range entries {
		p := b[4+i*8:]
		binary.LittleEndian.PutUint16(p, v.tag)
		binary.LittleEndian.PutUint16(p[2:], v.perm)
		binary.LittleEndian.PutUint32(p[4:], v.id)
	}
	return b
}

func TestPrivatePermissionAdmission(t *testing.T) {
	d, e := openAbsoluteDir(privateTestDir(t, filepath.Join(t.TempDir(), "private")))
	catMust(t, e)
	defer d.Close()
	if !ownedPrivateDir(d) {
		t.Fatal("valid private directory rejected")
	}
	f, e := openRegularAt(d, "object", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, privateFileMode)
	catMust(t, e)
	defer f.Close()
	if !privateRegular(f) {
		t.Fatal("valid private file rejected")
	}
	for _, tc := range []struct {
		f       *os.File
		mode    uint32
		valid   func(*os.File) bool
		correct uint32
	}{{f, 0640, privateRegular, privateFileMode}, {f, 04600, privateRegular, privateFileMode}, {d, 0750, ownedPrivateDir, privateDirMode}, {d, 02700, ownedPrivateDir, privateDirMode}} {
		catMust(t, unix.Fchmod(int(tc.f.Fd()), tc.mode))
		if tc.valid(tc.f) {
			t.Fatal("unsafe mode accepted", tc.mode)
		}
		catMust(t, unix.Fchmod(int(tc.f.Fd()), tc.correct))
		if !tc.valid(tc.f) {
			t.Fatal("restored mode refused")
		}
	}
	// With a secondary group, exercise a real ownership mismatch while
	// retaining otherwise valid private mode bits.
	groups, e := os.Getgroups()
	catMust(t, e)
	for _, group := range groups {
		if group == os.Getegid() {
			continue
		}
		catMust(t, unix.Fchown(int(f.Fd()), -1, group))
		if privateRegular(f) {
			t.Fatal("foreign private file group accepted")
		}
		catMust(t, unix.Fchown(int(f.Fd()), -1, os.Getegid()))
		if !privateRegular(f) {
			t.Fatal("correct private group refused")
		}
		t.Log("actual secondary-group mismatch rejected")
		break
	}
	catMust(t, unix.Fsetxattr(int(f.Fd()), "system.posix_acl_access", maskedPrivateACL(6), 0))
	st, e := f.Stat()
	catMust(t, e)
	if st.Mode().Perm() != privateFileMode || privateRegular(f) {
		t.Fatal("masked extended ACL accepted")
	}
	catMust(t, unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access"))
	if !privateRegular(f) {
		t.Fatal("private file not readmitted after explicit correction")
	}
	catMust(t, unix.Fsetxattr(int(d.Fd()), "system.posix_acl_default", maskedPrivateACL(7), 0))
	if ownedPrivateDir(d) {
		t.Fatal("inheritable ACL accepted")
	}
	if child, e := mkdirOwned(d, "child"); e == nil {
		child.Close()
		t.Fatal("created directory with inherited ACL accepted")
	}
	if child, e := openRegularAt(d, "inherited", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, privateFileMode); e == nil {
		child.Close()
		t.Fatal("created file with inherited ACL accepted")
	}
	catMust(t, unix.Fremovexattr(int(d.Fd()), "system.posix_acl_default"))
	if !ownedPrivateDir(d) {
		t.Fatal("private directory not readmitted after explicit correction")
	}
}

func TestPrivatePermissionArchiveAdmission(t *testing.T) {
	ctx := context.Background()
	cfg := emptyStartupConfig(t)
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	id := r.id
	seedCatalogue(t, r.catalogue)
	catMust(t, r.Close())
	path := filepath.Join(cfg.ConfigDir, catalogueName)
	f, e := os.Open(path)
	catMust(t, e)
	catMust(t, unix.Fsetxattr(int(f.Fd()), "system.posix_acl_access", maskedPrivateACL(6), 0))
	catMust(t, f.Close())
	if r, _, e = openStartupArchive(ctx, cfg, false, true); e == nil {
		r.Close()
		t.Fatal("archive with extended catalogue ACL admitted")
	}
	f, e = os.Open(path)
	catMust(t, e)
	catMust(t, unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access"))
	catMust(t, f.Close())
	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	if r.id != id {
		t.Fatal("archive identity changed")
	}
	catalogueCount(t, r.catalogue, "episodes", 1)
}

// Actual retained companion bytes stay private through backup and repair. An
// externally introduced ACL is not silently discarded by the backup format.
func TestPrivateCompanionPermissionLifecycle(t *testing.T) {
	ctx := context.Background()
	cfg, backup, asset, original := companionRepairFixtureBody(t, []byte("Small synthetic transcript."))
	name := companionRepairPath(cfg, asset)
	f, e := os.Open(name)
	catMust(t, e)
	defer f.Close()
	if !privateRegular(f) {
		t.Fatal("companion was not published privately")
	}
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	status := func(want string) {
		t.Helper()
		got, _, e := verifyCompanion(ctx, r, testPodcastID, asset, verificationPassBytes)
		catMust(t, e)
		if got != want {
			t.Fatal(got, want)
		}
	}
	status("verified")
	catMust(t, unix.Fchmod(int(f.Fd()), 0640))
	status("unreadable")
	catMust(t, unix.Fchmod(int(f.Fd()), privateFileMode))
	status("verified")
	catMust(t, unix.Fsetxattr(int(f.Fd()), "system.posix_acl_access", maskedPrivateACL(6), 0))
	status("unreadable")
	catMust(t, r.Close())
	invalidBackup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	if e = backupArchive(ctx, cfg, invalidBackup, false); e == nil {
		t.Fatal("backup silently discarded a retained ACL")
	}
	catMust(t, unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access"))
	repairBytes(t, name, original)
	r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	status("verified")
	catMust(t, r.Close())
	backupName := filepath.Join(backup, "media", archivePrivate, protectedFolder(testPodcastID), companionFilename(asset))
	b, e := os.Open(backupName)
	catMust(t, e)
	defer b.Close()
	if !privateRegular(b) {
		t.Fatal("backup companion lost private permissions")
	}
	catMust(t, unix.Fsetxattr(int(b.Fd()), "system.posix_acl_access", maskedPrivateACL(6), 0))
	target := emptyRestoreTargets(t, cfg)
	if e = restoreArchiveMode(ctx, target, backup, false, false); e == nil {
		t.Fatal("restore silently discarded a backup ACL")
	}
	for _, path := range []string{target.ConfigDir, target.MediaDir} {
		entries, e := os.ReadDir(path)
		catMust(t, e)
		if len(entries) != 0 {
			t.Fatal("unsafe backup wrote restore destination")
		}
	}
	catMust(t, unix.Fremovexattr(int(b.Fd()), "system.posix_acl_access"))
	catMust(t, restoreArchiveMode(ctx, target, backup, false, false))
	restored, e := os.Open(companionRepairPath(target, asset))
	catMust(t, e)
	defer restored.Close()
	if !privateRegular(restored) {
		t.Fatal("restore lost private permissions")
	}
	repairBytes(t, companionRepairPath(target, asset), original)
}

func TestMediaDirectoryAdmission(t *testing.T) {
	ctx := context.Background()
	cfg := emptyStartupConfig(t)
	for _, mode := range []os.FileMode{0550, 0755, 0770, 0750 | os.ModeSetgid} {
		catMust(t, os.Chmod(cfg.MediaDir, mode))
		if r, _, e := openStartupArchive(ctx, cfg, false, true); e == nil {
			r.Close()
			t.Fatal("unsafe media root accepted", mode)
		}
		assertEmptyStartupDir(t, cfg.ConfigDir)
		assertEmptyStartupDir(t, cfg.MediaDir)
	}
	catMust(t, os.Chmod(cfg.MediaDir, sharedDirMode))
	r, _, e := openStartupArchive(ctx, cfg, false, true)
	catMust(t, e)
	defer r.Close()
	catMust(t, r.createMediaDirectory("Synthetic"))
	d, e := r.openMediaDirectory("Synthetic")
	catMust(t, e)
	defer d.Close()
	var st unix.Stat_t
	catMust(t, unix.Fstat(int(d.Fd()), &st))
	if st.Mode&07777 != sharedDirMode || !serviceOwned(st) {
		t.Fatal("unexpected media folder permissions")
	}
	if e = r.createMediaDirectory("Synthetic"); e == nil {
		t.Fatal("adopted existing media directory")
	}
	for _, mode := range []uint32{0755, 0770, 02750, 01750} {
		catMust(t, unix.Fchmod(int(d.Fd()), mode))
		if other, e := r.openMediaDirectory("Synthetic"); e == nil {
			other.Close()
			t.Fatal("unsafe folder accepted", mode)
		}
	}
	catMust(t, unix.Fchmod(int(d.Fd()), sharedDirMode))
	catMust(t, unix.Fsetxattr(int(d.Fd()), "system.posix_acl_default", maskedPrivateACL(7), 0))
	if other, e := r.openMediaDirectory("Synthetic"); e == nil {
		other.Close()
		t.Fatal("default ACL accepted")
	}
	catMust(t, unix.Fremovexattr(int(d.Fd()), "system.posix_acl_default"))
	other, e := r.openMediaDirectory("Synthetic")
	catMust(t, e)
	other.Close()
}

func TestMediaPermissionLifecycle(t *testing.T) {
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	original, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(original), j))
	var name string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, "SELECT exact_name FROM path_claims WHERE episode_id=?", j.id).Scan(&name)
	}))
	path := filepath.Join(media, j.folder, name)
	f, e := os.Open(path)
	catMust(t, e)
	defer f.Close()
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	grantPath := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, grantPath, "enable", "", 303)
	cred := g.action(t, grantPath, "create", "", 200)
	route := "/archive/" + testPodcastID + "/media/" + j.id
	assertServed := func(want bool) {
		t.Helper()
		code, _, got := g.exchange(t, "GET", route, cred, nil, nil)
		if want {
			if code != 200 || !bytes.Equal(got, original) {
				t.Fatal("qualified audio unavailable", code)
			}
		} else if code != 404 {
			t.Fatal("unsafe audio available", code)
		}
	}
	check := func(want string) {
		t.Helper()
		status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, j.id, verificationPassBytes)
		catMust(t, e)
		if status != want {
			t.Fatal(status, want)
		}
	}
	assertServed(true)
	check("verified")
	catMust(t, unix.Fchmod(int(f.Fd()), 0664))
	assertServed(false)
	check("unreadable")
	catMust(t, unix.Fchmod(int(f.Fd()), sharedFileMode))
	check("verified")
	assertServed(true)
	// Preserve group mode 0640 while adding a named ACL authority.
	acl := maskedPrivateACL(6)
	binary.LittleEndian.PutUint16(acl[4+2*8+2:], 4)
	binary.LittleEndian.PutUint16(acl[4+3*8+2:], 4)
	catMust(t, unix.Fsetxattr(int(f.Fd()), "system.posix_acl_access", acl, 0))
	st, e := f.Stat()
	catMust(t, e)
	if st.Mode().Perm() != sharedFileMode {
		t.Fatal("ACL changed ordinary mode")
	}
	assertServed(false)
	check("unreadable")
	catMust(t, unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access"))
	check("verified")
	assertServed(true)
	catMust(t, os.Chmod(filepath.Dir(path), 0770))
	assertServed(false)
	check("unreadable")
	catMust(t, os.Chmod(filepath.Dir(path), sharedDirMode))
	check("verified")
	assertServed(true)
	actual, e := os.ReadFile(path)
	catMust(t, e)
	if !bytes.Equal(actual, original) {
		t.Fatal("permissions checks changed bytes")
	}
}

func TestBoundMediaProfiles(t *testing.T) {
	ctx := context.Background()
	for _, profile := range []string{"private", "shared"} {
		t.Run(profile, func(t *testing.T) {
			cfg := emptyStartupConfig(t)
			policy := currentArchivePermissions(profile)
			cfg = policy.effectiveConfig(cfg)
			if profile == "private" {
				cfg.MediaPermissionProfile = ""
			}
			catMust(t, os.Chmod(cfg.MediaDir, os.FileMode(policy.dirMode())))
			bad := cfg
			bad.MediaPermissionProfile = "shared"
			bad.MediaReaderGID = ""
			if r, _, e := openStartupArchive(ctx, bad, false, true); e == nil {
				r.Close()
				t.Fatal("shared without explicit group accepted")
			}
			assertEmptyStartupDir(t, cfg.ConfigDir)
			assertEmptyStartupDir(t, cfg.MediaDir)
			r, effective, e := openStartupArchive(ctx, cfg, false, true)
			catMust(t, e)
			defer r.Close()
			if r.permissions != policy || effective.MediaPermissionProfile != profile {
				t.Fatal("incorrect physical binding")
			}
			if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.Exec(`UPDATE archive SET permission_profile=CASE permission_profile WHEN 'private' THEN 'shared' ELSE 'private' END`)
				return e
			}); e == nil {
				t.Fatal("physical profile changed in place")
			}
			nativeIngestFixture(t, r, cfg.MediaDir, 1)
			original, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(original), j))
			var name string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, "SELECT exact_name FROM path_claims WHERE episode_id=?", j.id).Scan(&name)
			}))
			path := filepath.Join(cfg.MediaDir, j.folder, name)
			check := func(path string) {
				t.Helper()
				st, e := os.Stat(path)
				catMust(t, e)
				if st.Mode().Perm() != os.FileMode(policy.fileMode(false)) {
					t.Fatal("wrong mode", st.Mode())
				}
				repairBytes(t, path, original)
			}
			check(path)
			st, e := os.Stat(filepath.Dir(path))
			catMust(t, e)
			if st.Mode().Perm() != os.FileMode(policy.dirMode()) {
				t.Fatal("wrong folder mode", st.Mode())
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			grantPath := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, grantPath, "enable", "", 303)
			cred := g.action(t, grantPath, "create", "", 200)
			route := "/archive/" + testPodcastID + "/media/" + j.id
			code, _, got := g.exchange(t, "GET", route, cred, nil, nil)
			if code != 200 || !bytes.Equal(got, original) {
				t.Fatal("qualified audio unavailable", code)
			}
			otherMode := os.FileMode(privateFileMode)
			if profile == "private" {
				otherMode = sharedFileMode
			}
			catMust(t, os.Chmod(path, otherMode))
			code, _, _ = g.exchange(t, "GET", route, cred, nil, nil)
			if code != 404 {
				t.Fatal("wrong profile bytes served", code)
			}
			catMust(t, os.Chmod(path, os.FileMode(policy.fileMode(false))))
			status, _, e := verifyCatalogueEpisode(ctx, r, testPodcastID, j.id, verificationPassBytes)
			catMust(t, e)
			if status != "verified" {
				t.Fatal(status)
			}
			conflict := effective
			conflict.MediaPermissionProfile = "private"
			conflict.MediaReaderGID = ""
			if profile == "private" {
				conflict = currentArchivePermissions("shared").effectiveConfig(conflict)
			}
			if e = configureLockedArchive(ctx, r, conflict); e == nil {
				t.Fatal("configure changed bound profile")
			}
			id := r.id
			catMust(t, r.Close())
			if other, _, e := openStartupArchive(ctx, conflict, false, false); e == nil {
				other.Close()
				t.Fatal("restart changed bound profile")
			}
			wrongRoot := os.FileMode(privateDirMode)
			if profile == "private" {
				wrongRoot = sharedDirMode
			}
			catMust(t, os.Chmod(cfg.MediaDir, wrongRoot))
			if other, _, e := openStartupArchive(ctx, effective, false, false); e == nil {
				other.Close()
				t.Fatal("wrong root mode admitted")
			}
			catMust(t, os.Chmod(cfg.MediaDir, os.FileMode(policy.dirMode())))
			omitted := effective
			omitted.MediaPermissionProfile = ""
			omitted.MediaReaderGID = ""
			r, saved, e := openStartupArchive(ctx, omitted, false, false)
			catMust(t, e)
			if r.id != id || saved.MediaPermissionProfile != profile {
				t.Fatal("binding lost on restart")
			}
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, effective, backup, false))
			wrong := emptyRestoreTargets(t, effective)
			catMust(t, os.Chmod(wrong.MediaDir, wrongRoot))
			if e = restoreArchiveMode(ctx, wrong, backup, false, false); e == nil {
				t.Fatal("wrong target mode accepted")
			}
			assertEmptyRestoreTargets(t, wrong)
			for _, logical := range []bool{false, true} {
				dest := emptyRestoreTargets(t, effective)
				catMust(t, restoreArchiveMode(ctx, dest, backup, false, logical))
				check(filepath.Join(dest.MediaDir, j.folder, name))
				rr, _, e := openStartupArchive(ctx, dest, false, false)
				catMust(t, e)
				if rr.id != id || rr.permissions != policy {
					t.Fatal("restore lost binding")
				}
				catMust(t, rr.Close())
			}
		})
	}
}
