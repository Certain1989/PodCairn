package podcairn

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// The supervisor alone uses privileges to assign disposable test identities
// and, on the real filesystem runner, create read-only and masking mounts.
// Every application operation and consumer probe runs as an unprivileged UID.
const (
	readerWriterUID = 12345
	readerWriterGID = 23456
	readerUID       = 34567
	readerGID       = 45678
)

type readerFixture struct {
	Audio, Artwork, Protected             string
	AudioHash, ArtworkHash, ProtectedHash string
}

func TestMediaReaderFixtureHelper(t *testing.T) {
	role := os.Getenv("PODCAIRN_TEST_READER_ROLE")
	if role == "" {
		return
	}
	if os.Geteuid() == 0 {
		t.Fatal("reader fixture must not run as root")
	}
	unix.Umask(077)
	root, profile := os.Getenv("PODCAIRN_TEST_READER_BASE"), os.Getenv("PODCAIRN_TEST_READER_PROFILE")
	media := filepath.Join(root, "media")
	if role == "writer" {
		if os.Geteuid() != readerWriterUID || os.Getegid() != readerWriterGID {
			t.Fatal("wrong service identity")
		}
		ctx := t.Context()
		p := currentArchivePermissions(profile)
		config := filepath.Join(root, "config")
		catMust(t, os.Mkdir(config, privateDirMode))
		catMust(t, os.Mkdir(media, os.FileMode(p.dirMode())))
		catMust(t, os.Chmod(media, os.FileMode(p.dirMode())))
		r, e := initializeEmptyArchive(ctx, config, media, false, p)
		catMust(t, e)
		defer r.Close()
		raw, e := os.ReadFile("plain.mp3")
		catMust(t, e)
		protected, e := os.ReadFile("audio.flac")
		catMust(t, e)
		art, projected := syntheticArtwork(t)
		client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/feed":
				return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
			case "/protected-feed":
				return syntheticResponse(req, bytes.ReplaceAll(nativeTestFeed(1), []byte("audio/mpeg"), []byte("audio/flac")), "application/rss+xml"), nil
			case "/art.png":
				return syntheticResponse(req, art, "image/png"), nil
			default:
				return syntheticResponse(req, raw, "audio/mpeg"), nil
			}
		})
		id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
		catMust(t, e)
		catMust(t, runArtworkBoundary(t, r, id, nil))
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
		v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
		catMust(t, e)
		if v.protected {
			t.Fatal("ordinary audio not eligible")
		}
		f := readerFixture{Audio: filepath.Join(v.folder, v.name), Artwork: filepath.Join(v.folder, coverFilename), AudioHash: catalogueDigest(raw), ArtworkHash: catalogueDigest(projected)}
		id, e = createCatalogueSubscriptionWithPrivacy(ctx, r, client, "https://media.invalid/protected-feed", true)
		catMust(t, e)
		j, e = nextCatalogueJob(ctx, r.catalogue, id)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			return syntheticResponse(req, protected, "audio/flac"), nil
		}), j))
		v, e = loadVerificationTarget(ctx, r.catalogue, id, j.id)
		catMust(t, e)
		if !v.protected {
			t.Fatal("strict original was not protected")
		}
		f.Protected = filepath.Join(archivePrivate, protectedFolder(id), v.name)
		repairBytes(t, filepath.Join(media, f.Protected), protected)
		repairAbsent(t, filepath.Join(media, v.folder, v.name))
		catMust(t, r.Close())
		data, e := json.Marshal(f)
		catMust(t, e)
		manifest := filepath.Join(root, "fixture.json")
		catMust(t, os.WriteFile(manifest, data, 0600))
		catMust(t, os.Chmod(manifest, 0644)) // synthetic paths and hashes only
		return
	}
	if role != "member" && role != "nonmember" && role != "masked-owner" && role != "masked-member" {
		t.Fatal("unknown reader role")
	}
	if role == "masked-owner" {
		if os.Geteuid() != readerWriterUID || os.Getegid() != readerWriterGID {
			t.Fatal("wrong owner identity")
		}
	} else if os.Geteuid() != readerUID || os.Getegid() != readerGID {
		t.Fatal("wrong reader identity")
	}
	groups, e := os.Getgroups()
	catMust(t, e)
	member := false
	for _, g := range groups {
		member = member || g == readerWriterGID
	}
	if member != (role == "member" || role == "masked-member") {
		t.Fatal("wrong supplementary group")
	}
	if role == "masked-member" || role == "masked-owner" {
		media = filepath.Join(root, "consumer")
		var st unix.Statfs_t
		catMust(t, unix.Statfs(media, &st))
		if st.Flags&unix.ST_RDONLY == 0 {
			t.Fatal("consumer mount is not read-only")
		}
	}
	data, e := os.ReadFile(filepath.Join(root, "fixture.json"))
	catMust(t, e)
	var f readerFixture
	catMust(t, json.Unmarshal(data, &f))
	denied := func(e error) {
		t.Helper()
		if !errors.Is(e, os.ErrPermission) {
			t.Fatalf("expected permission refusal, got %v", e)
		}
	}
	allowed := profile == "shared" && (member || role == "masked-owner")
	for _, item := range []struct{ path, hash string }{{f.Audio, f.AudioHash}, {f.Artwork, f.ArtworkHash}} {
		path := filepath.Join(media, item.path)
		got, e := os.ReadFile(path)
		if allowed {
			catMust(t, e)
			if catalogueDigest(got) != item.hash {
				t.Fatal("reader saw incorrect bytes")
			}
			_, e = os.ReadDir(filepath.Dir(path))
			catMust(t, e)
		} else {
			denied(e)
		}
		out, e := os.OpenFile(path, os.O_WRONLY, 0) // never truncate
		if out != nil {
			out.Close()
		}
		if role == "masked-owner" {
			if !errors.Is(e, unix.EROFS) {
				t.Fatal("owner was not refused by read-only mount", e)
			}
		} else if role != "masked-member" || !errors.Is(e, unix.EROFS) {
			denied(e)
		}
	}
	probe := filepath.Join(media, filepath.Dir(f.Audio), "synthetic-reader-write-probe")
	out, e := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if out != nil {
		out.Close()
	}
	if role == "masked-owner" {
		if !errors.Is(e, unix.EROFS) {
			t.Fatal("owner could create a file through consumer mount", e)
		}
	} else if role != "masked-member" || !errors.Is(e, unix.EROFS) {
		denied(e)
	}
	_, e = os.ReadDir(filepath.Join(media, archivePrivate))
	denied(e)
	_, e = os.ReadFile(filepath.Join(media, f.Protected))
	denied(e)
	if role != "masked-owner" {
		_, e = os.ReadDir(filepath.Join(root, "config"))
		denied(e)
	}
}

func TestMediaReaderQualification(t *testing.T) {
	root := os.Getenv("PODCAIRN_READER_TEST_ROOT")
	if root == "" {
		t.Skip("requires disposable distinct-UID reader qualification")
	}
	if os.Geteuid() != 0 || !filepath.IsAbs(root) {
		t.Fatal("requires a privileged test supervisor and absolute disposable root")
	}
	fs := os.Getenv("PODCAIRN_REQUIRE_FILESYSTEM")
	if fs != "" {
		var st unix.Statfs_t
		catMust(t, unix.Statfs(root, &st))
		if fs != "ext4" && fs != "xfs" || fs == "ext4" && int64(st.Type) != unix.EXT4_SUPER_MAGIC || fs == "xfs" && int64(st.Type) != unix.XFS_SUPER_MAGIC {
			t.Fatal("wrong filesystem for reader qualification")
		}
	}
	base, e := os.MkdirTemp(root, "reader-qualification-")
	catMust(t, e)
	catMust(t, os.Chmod(base, 0711))
	clean := true
	defer func() {
		if clean {
			catMust(t, os.RemoveAll(base))
		}
	}()
	// The data mount can be noexec. Executables are in a distinct disposable
	// directory, with no inherited write access for any test child.
	exe, e := os.Executable()
	catMust(t, e)
	execDir, e := os.MkdirTemp("/tmp", "podcairn-reader-exec-")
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
	decoder := copyFixture(os.Getenv("PODCAIRN_TEST_DECODER"), "decoder", 0500)
	catMust(t, os.Chown(decoder, readerWriterUID, readerWriterGID))
	copyFixture("testdata/media/plain.mp3", "plain.mp3", 0444)
	copyFixture("testdata/media/audio.flac", "audio.flac", 0444)
	for _, profile := range []string{"private", "shared"} {
		t.Run(profile, func(t *testing.T) {
			fixture := filepath.Join(base, profile)
			catMust(t, os.Mkdir(fixture, 0711))
			catMust(t, os.Chown(fixture, readerWriterUID, readerWriterGID))
			catMust(t, os.Chmod(fixture, 0711))
			run := func(role string, uid, gid uint32, groups []uint32) {
				t.Helper()
				cmd := exec.Command(binary, "-test.run=^TestMediaReaderFixtureHelper$", "-test.count=1", "-test.timeout=90s")
				cmd.Dir = execDir
				cmd.Env = []string{"PODCAIRN_TEST_READER_ROLE=" + role, "PODCAIRN_TEST_READER_BASE=" + fixture, "PODCAIRN_TEST_READER_PROFILE=" + profile, "PODCAIRN_TEST_DECODER=" + decoder}
				cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: groups}}
				if out, e := cmd.CombinedOutput(); e != nil {
					t.Fatalf("%s child: %v\n%s", role, e, out)
				}
				t.Log(role, "passed")
			}
			run("writer", readerWriterUID, readerWriterGID, nil)
			run("member", readerUID, readerGID, []uint32{readerWriterGID})
			run("nonmember", readerUID, readerGID, nil)
			if fs == "" || profile != "shared" {
				return // local DAC evidence, not actual mount qualification
			}
			consumer, mask := filepath.Join(fixture, "consumer"), filepath.Join(fixture, "mask")
			catMust(t, os.Mkdir(consumer, 0700))
			catMust(t, os.Mkdir(mask, 0700))
			bind := func(src, dst string) {
				t.Helper()
				catMust(t, unix.Mount(src, dst, "", unix.MS_BIND, ""))
				t.Cleanup(func() {
					if e := unix.Unmount(dst, 0); e != nil {
						clean = false
						t.Error("cannot unmount disposable consumer view", e)
					}
				})
				catMust(t, unix.Mount("", dst, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""))
			}
			bind(filepath.Join(fixture, "media"), consumer)
			bind(mask, filepath.Join(consumer, archivePrivate))
			run("masked-member", readerUID, readerGID, []uint32{readerWriterGID})
			run("masked-owner", readerWriterUID, readerWriterGID, nil)
		})
	}
}
