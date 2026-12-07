package podcairn

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const remapTargetUID, remapTargetGID = 12347, 23458

type remapIdentityFixture struct {
	ArchiveID string
	Media     readerFixture
}

// Only the supervisor provisions disposable ownership. Both source and
// destination application operations run as their real non-root identities.
func TestRestoreRemapIdentityHelper(t *testing.T) {
	role := os.Getenv("PODCAIRN_TEST_REMAP_ROLE")
	if role == "" {
		return
	}
	base := os.Getenv("PODCAIRN_TEST_REMAP_BASE")
	profile := os.Getenv("PODCAIRN_TEST_REMAP_PROFILE")
	ctx := t.Context()
	unix.Umask(077)
	cfg := remapConfig(filepath.Join(base, "config"), filepath.Join(base, "media"), profile)
	prepare := func() {
		catMust(t, os.Mkdir(cfg.ConfigDir, 0700))
		catMust(t, os.Mkdir(cfg.MediaDir, 0700))
		catMust(t, os.Chmod(cfg.MediaDir, os.FileMode(currentArchivePermissions(profile).dirMode())))
	}
	if role == "source" {
		if os.Geteuid() != readerWriterUID || os.Getegid() != readerWriterGID {
			t.Fatal("wrong source identity")
		}
		prepare()
		r, e := initializeEmptyArchive(ctx, cfg.ConfigDir, cfg.MediaDir, false, currentArchivePermissions(profile))
		catMust(t, e)
		raw, e := os.ReadFile("plain.mp3")
		catMust(t, e)
		protected, e := os.ReadFile("audio.flac")
		catMust(t, e)
		f := remapIdentityFixture{ArchiveID: r.id, Media: remapFixtureMedia(t, r, cfg, raw, protected)}
		if profile == "shared" {
			// An unclaimed alias may have old group access. An explicitly
			// different designated group must not inherit that access.
			catMust(t, os.Chmod(filepath.Join(cfg.MediaDir, filepath.Dir(f.Media.Audio), "unknown.mp3"), 0640))
		}
		var before, after bytes.Buffer
		catMust(t, exportLogical(ctx, r.catalogue, &before))
		catMust(t, r.Close())
		backup := filepath.Join(base, "backup")
		catMust(t, os.Mkdir(backup, 0700))
		catMust(t, backupArchive(ctx, cfg, backup, false))
		r, e = acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
		catMust(t, e)
		catMust(t, exportLogical(ctx, r.catalogue, &after))
		catMust(t, r.Close())
		if !bytes.Equal(before.Bytes(), after.Bytes()) {
			t.Fatal("source backup changed logical state")
		}
		data, e := json.Marshal(f)
		catMust(t, e)
		catMust(t, os.WriteFile(filepath.Join(base, "fixture.json"), data, 0600))
		return
	}
	data, e := os.ReadFile(filepath.Join(base, "fixture.json"))
	catMust(t, e)
	var f remapIdentityFixture
	catMust(t, json.Unmarshal(data, &f))
	if role == "reader" {
		if os.Geteuid() != readerUID || os.Getegid() != readerGID {
			t.Fatal("wrong consumer identity")
		}
		groups, e := os.Getgroups()
		catMust(t, e)
		if len(groups) != 1 || groups[0] != remapTargetGID {
			t.Fatal("wrong designated reader group")
		}
		denied := func(e error) {
			t.Helper()
			if !errors.Is(e, os.ErrPermission) {
				t.Fatal("expected permission refusal", e)
			}
		}
		for _, v := range []struct{ path, hash string }{{f.Media.Audio, f.Media.AudioHash}, {f.Media.Artwork, f.Media.ArtworkHash}} {
			path := filepath.Join(cfg.MediaDir, v.path)
			b, e := os.ReadFile(path)
			if profile == "shared" {
				catMust(t, e)
				if catalogueDigest(b) != v.hash {
					t.Fatal("reader saw changed bytes")
				}
			} else {
				denied(e)
			}
			out, e := os.OpenFile(path, os.O_WRONLY, 0)
			if out != nil {
				out.Close()
			}
			denied(e)
		}
		for _, path := range []string{f.Media.Protected, filepath.Join(filepath.Dir(f.Media.Audio), "unknown.mp3"), filepath.Join(filepath.Dir(f.Media.Audio), "unknown-alias.mp3")} {
			_, e := os.ReadFile(filepath.Join(cfg.MediaDir, path))
			denied(e)
		}
		_, e = os.ReadDir(cfg.ConfigDir)
		denied(e)
		return
	}
	if os.Geteuid() != remapTargetUID || os.Getegid() != remapTargetGID {
		t.Fatal("wrong destination identity")
	}
	prepare()
	backup := filepath.Join(base, "transport")
	logical := os.Getenv("PODCAIRN_TEST_REMAP_LOGICAL") == "1"
	if role == "refuse" {
		if e := restoreArchiveWithOptions(ctx, cfg, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil); e == nil {
			t.Fatal("incorrect transport owner admitted")
		}
		assertEmptyRestoreTargets(t, cfg)
		return
	}
	if role != "target" {
		t.Fatal("unknown remap role")
	}
	if e := restoreArchiveMode(ctx, cfg, backup, false, logical); e == nil {
		t.Fatal("ordinary restore accepted ownership change")
	}
	assertEmptyRestoreTargets(t, cfg)
	catMust(t, restoreArchiveWithOptions(ctx, cfg, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil))
	checkRemappedFixture(t, cfg, f.Media, f.ArchiveID)
	if e := restoreArchiveWithOptions(ctx, cfg, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil); e == nil {
		t.Fatal("occupied destination overwritten")
	}
}

func TestRestoreRemapIdentityQualification(t *testing.T) {
	root := os.Getenv("PODCAIRN_READER_TEST_ROOT")
	if root == "" {
		t.Skip("requires disposable distinct-UID restore qualification")
	}
	if os.Geteuid() != 0 || !filepath.IsAbs(root) {
		t.Fatal("requires privileged test supervisor and absolute disposable root")
	}
	if fs := os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM"); fs != "" {
		var st unix.Statfs_t
		catMust(t, unix.Statfs(root, &st))
		if fs != "ext4" && fs != "xfs" || fs == "ext4" && int64(st.Type) != unix.EXT4_SUPER_MAGIC || fs == "xfs" && int64(st.Type) != unix.XFS_SUPER_MAGIC {
			t.Fatal("wrong filesystem for restore qualification")
		}
	}
	base, e := os.MkdirTemp(root, "restore-qualification-")
	catMust(t, e)
	defer os.RemoveAll(base)
	catMust(t, os.Chmod(base, 0711))
	exe, e := os.Executable()
	catMust(t, e)
	execDir, e := os.MkdirTemp("/tmp", "podcairn-restore-exec-")
	catMust(t, e)
	defer os.RemoveAll(execDir)
	catMust(t, os.Chmod(execDir, 0711))
	copyFixture := func(source, name string, mode os.FileMode) string {
		t.Helper()
		b, e := os.ReadFile(source)
		catMust(t, e)
		p := filepath.Join(execDir, name)
		catMust(t, os.WriteFile(p, b, 0600))
		catMust(t, os.Chmod(p, mode))
		return p
	}
	binary := copyFixture(exe, "test", 0555)
	sourceDecoder := copyFixture(os.Getenv("PODCAIRN_TEST_DECODER"), "source-decoder", 0500)
	catMust(t, os.Chown(sourceDecoder, readerWriterUID, readerWriterGID))
	targetDecoder := copyFixture(os.Getenv("PODCAIRN_TEST_DECODER"), "target-decoder", 0500)
	catMust(t, os.Chown(targetDecoder, remapTargetUID, remapTargetGID))
	copyFixture("testdata/media/plain.mp3", "plain.mp3", 0444)
	copyFixture("testdata/media/audio.flac", "audio.flac", 0444)
	prepare := func(name string, uid, gid int) string {
		t.Helper()
		p := filepath.Join(base, name)
		catMust(t, os.Mkdir(p, 0711))
		catMust(t, os.Chown(p, uid, gid))
		catMust(t, os.Chmod(p, 0711))
		return p
	}
	run := func(role, profile, dir, logical string, uid, gid uint32, groups []uint32, decoder string) {
		t.Helper()
		cmd := exec.Command(binary, "-test.run=^TestRestoreRemapIdentityHelper$", "-test.count=1", "-test.timeout=90s")
		cmd.Dir = execDir
		cmd.Env = []string{"PODCAIRN_TEST_REMAP_ROLE=" + role, "PODCAIRN_TEST_REMAP_BASE=" + dir, "PODCAIRN_TEST_REMAP_PROFILE=" + profile, "PODCAIRN_TEST_REMAP_LOGICAL=" + logical, "PODCAIRN_TEST_DECODER=" + decoder}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: groups}}
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("%s child: %v\n%s", role, e, out)
		}
		t.Log(role, "passed")
	}
	for _, source := range []string{"private", "shared"} {
		src := prepare("source-"+source, readerWriterUID, readerWriterGID)
		run("source", source, src, "0", readerWriterUID, readerWriterGID, nil, sourceDecoder)
		manifest, e := os.ReadFile(filepath.Join(src, "backup", backupManifestName))
		catMust(t, e)
		data, e := os.ReadFile(filepath.Join(src, "fixture.json"))
		catMust(t, e)
		for _, target := range []string{"private", "shared"} {
			for _, logical := range []string{"0", "1"} {
				t.Run(source+"-to-"+target+"-logical-"+logical, func(t *testing.T) {
					dir := prepare("target-"+source+"-"+target+"-"+logical, remapTargetUID, remapTargetGID)
					transport := filepath.Join(dir, "transport")
					// Provision only a separate synthetic copy, never the source.
					if out, e := exec.Command("cp", "-a", "--", filepath.Join(src, "backup"), transport).CombinedOutput(); e != nil {
						t.Fatalf("transport copy: %v: %s", e, out)
					}
					catMust(t, filepath.WalkDir(transport, func(path string, d os.DirEntry, e error) error {
						if e != nil {
							return e
						}
						return os.Lchown(path, remapTargetUID, remapTargetGID)
					}))
					fixture := filepath.Join(dir, "fixture.json")
					catMust(t, os.WriteFile(fixture, data, 0644))
					catMust(t, os.Chmod(fixture, 0644)) // synthetic paths and hashes only
					if source == "shared" && target == "shared" && logical == "0" {
						bad := filepath.Join(transport, "config", catalogueName)
						catMust(t, os.Chown(bad, readerWriterUID, readerWriterGID))
						run("refuse", target, dir, logical, remapTargetUID, remapTargetGID, nil, targetDecoder)
						catMust(t, os.Chown(bad, remapTargetUID, remapTargetGID))
						catMust(t, os.Remove(filepath.Join(dir, "config")))
						catMust(t, os.Remove(filepath.Join(dir, "media")))
					}
					run("target", target, dir, logical, remapTargetUID, remapTargetGID, nil, targetDecoder)
					run("reader", target, dir, logical, readerUID, readerGID, []uint32{remapTargetGID}, targetDecoder)
					assertUpgradeBytes(t, filepath.Join(transport, backupManifestName), manifest)
				})
			}
		}
		assertUpgradeBytes(t, filepath.Join(src, "backup", backupManifestName), manifest)
	}
}
