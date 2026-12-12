package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func remapConfig(config, media, profile string) Config {
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour, MediaPermissionProfile: profile}
	if profile == "shared" {
		cfg.MediaReaderGID = strconv.Itoa(os.Getegid())
	}
	return cfg
}

func remapFixture(t *testing.T, r *archiveRoots, cfg Config) readerFixture {
	t.Helper()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	protected, e := os.ReadFile("testdata/media/audio.flac")
	catMust(t, e)
	return remapFixtureMedia(t, r, cfg, raw, protected)
}

func remapFixtureMedia(t *testing.T, r *archiveRoots, cfg Config, raw, protected []byte) readerFixture {
	t.Helper()
	ctx := t.Context()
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
	catMust(t, os.WriteFile(filepath.Join(cfg.MediaDir, v.folder, "unknown.mp3"), raw, 0600))
	catMust(t, os.Link(filepath.Join(cfg.MediaDir, v.folder, "unknown.mp3"), filepath.Join(cfg.MediaDir, v.folder, "unknown-alias.mp3")))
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
	f.ProtectedHash = catalogueDigest(protected)
	repairBytes(t, filepath.Join(cfg.MediaDir, f.Protected), protected)
	return f
}

func checkRemappedFixture(t *testing.T, cfg Config, f readerFixture, id string) {
	t.Helper()
	ctx := t.Context()
	r, e := acquireArchiveRoots(ctx, cfg.ConfigDir, cfg.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	if f.ProtectedHash == "" {
		t.Fatal("missing protected-original digest oracle")
	}
	if r.id != id || r.permissions != currentArchivePermissions(cfg.MediaPermissionProfile) {
		t.Fatal("wrong restored binding")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	for _, v := range []struct {
		path, hash string
		mode       uint32
	}{{f.Audio, f.AudioHash, r.permissions.fileMode(false)}, {f.Artwork, f.ArtworkHash, r.permissions.fileMode(false)}, {f.Protected, f.ProtectedHash, privateFileMode}, {filepath.Join(filepath.Dir(f.Audio), "unknown.mp3"), f.AudioHash, privateFileMode}} {
		path := filepath.Join(cfg.MediaDir, v.path)
		st, e := os.Stat(path)
		catMust(t, e)
		b, e := os.ReadFile(path)
		catMust(t, e)
		if st.Mode().Perm() != os.FileMode(v.mode) || v.hash != "" && catalogueDigest(b) != v.hash {
			t.Fatal("remapped file mode or digest changed", v.path, st.Mode())
		}
	}
	unknown, e := os.Stat(filepath.Join(cfg.MediaDir, filepath.Dir(f.Audio), "unknown.mp3"))
	catMust(t, e)
	alias, e := os.Stat(filepath.Join(cfg.MediaDir, filepath.Dir(f.Audio), "unknown-alias.mp3"))
	catMust(t, e)
	if !os.SameFile(unknown, alias) {
		t.Fatal("unknown alias topology lost")
	}
	// No runtime setting or ordinary SQL update can reclassify this archive.
	wrong := "shared"
	if r.permissions.profile == "shared" {
		wrong = "private"
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET permission_profile=?`, wrong); return e }); e == nil {
		t.Fatal("runtime permission mutation admitted")
	}
}

func TestRestoreProfileRemap(t *testing.T) {
	ctx := t.Context()
	for _, source := range []string{"private", "shared"} {
		t.Run(source, func(t *testing.T) {
			r, config, media := syntheticArchiveWithProfile(t, source)
			cfg := remapConfig(config, media, source)
			f := remapFixture(t, r, cfg)
			id := r.id
			var before bytes.Buffer
			catMust(t, exportLogical(ctx, r.catalogue, &before))
			catMust(t, r.Close())
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			manifest, e := os.ReadFile(filepath.Join(backup, backupManifestName))
			catMust(t, e)
			targetProfile := "shared"
			if source == "shared" {
				targetProfile = "private"
			}
			for _, logical := range []bool{false, true} {
				t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
					target := emptyRestoreTargets(t, remapConfig("", "", targetProfile))
					if e := restoreArchiveMode(ctx, target, backup, false, logical); e == nil {
						t.Fatal("ordinary restore remapped permissions")
					}
					assertEmptyRestoreTargets(t, target)
					catMust(t, restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil))
					checkRemappedFixture(t, target, f, id)
					if e := restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil); e == nil {
						t.Fatal("occupied destination overwritten")
					}
				})
			}
			assertUpgradeBytes(t, filepath.Join(backup, backupManifestName), manifest)
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			var after bytes.Buffer
			catMust(t, exportLogical(ctx, r.catalogue, &after))
			if !bytes.Equal(before.Bytes(), after.Bytes()) {
				t.Fatal("source archive changed")
			}
		})
	}
}

func TestRestoreRemapPreservesVerificationProgress(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchiveWithProfile(t, "shared")
	cfg := remapConfig(config, media, "shared")
	coverClaim, companionCursor := "synthetic-cover-claim", strings.Repeat("a", 64)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive SET verification_started=1767225600000,verification_cursor=?,verification_failed=1,verification_pass_complete=0,verification_bytes=12345,verification_objects=7,verification_class=2,verification_wrapped=3,verification_cover_podcast_cursor=?,verification_cover_claim_cursor=?,verification_companion_cursor=? WHERE singleton=1`, testEpisodeID, testPodcastID, coverClaim, companionCursor)
		return err
	}))
	cAtID := r.id
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("logical=%t", logical), func(t *testing.T) {
			target := emptyRestoreTargets(t, remapConfig("", "", "private"))
			catMust(t, restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil))
			restored, err := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
			catMust(t, err)
			defer restored.Close()
			var id string
			var started sql.NullInt64
			var audio, podcast, claim, companion string
			var failed, complete, class, wrapped int
			var bytes, objects int64
			catMust(t, restored.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT archive_id,verification_started,verification_cursor,verification_failed,verification_pass_complete,verification_bytes,verification_objects,verification_class,verification_wrapped,verification_cover_podcast_cursor,verification_cover_claim_cursor,verification_companion_cursor FROM archive WHERE singleton=1`).Scan(&id, &started, &audio, &failed, &complete, &bytes, &objects, &class, &wrapped, &podcast, &claim, &companion)
			}))
			if id != cAtID || !started.Valid || started.Int64 != 1767225600000 || audio != testEpisodeID || failed != 1 || complete != 0 || bytes != 12345 || objects != 7 || class != 2 || wrapped != 3 || podcast != testPodcastID || claim != coverClaim || companion != companionCursor {
				t.Fatalf("remapped verification progress changed: %q %v %q %d/%d/%d/%d/%d/%d %q/%q/%q", id, started, audio, failed, complete, bytes, objects, class, wrapped, podcast, claim, companion)
			}
		})
	}
}

func TestRestoreRemapPreparedAlias(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	id := seedAcquisition(t, r, media)
	data := syntheticPrepared(t, r, id)
	stop := errors.New("synthetic interruption")
	if e := finishAcquisition(ctx, r, id, func(step string) error {
		if step == "after-link" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, remapConfig("", "", "private"))
		catMust(t, restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		catMust(t, recoverAcquisitions(ctx, rest))
		after, e := loadAcquisitionIntent(ctx, rest.catalogue, id)
		catMust(t, e)
		if after.stageID != v.stageID || after.hold != "restored-identity-unverified" {
			t.Fatal("intent evidence changed")
		}
		final := filepath.Join(target.MediaDir, "Example", testFinalName)
		stage := filepath.Join(target.MediaDir, archivePrivate, archiveStaging, v.stage)
		a, e := os.Stat(final)
		catMust(t, e)
		b, e := os.Stat(stage)
		catMust(t, e)
		if !os.SameFile(a, b) || a.Mode().Perm() != privateFileMode {
			t.Fatal("alias topology or privacy lost")
		}
		assertUpgradeBytes(t, final, data)
		catMust(t, rest.Close())
	}
}

func TestRestoreRemapRefusalAndInterruption(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchiveWithProfile(t, "private")
	cfg := remapConfig(config, media, "private")
	f := remapFixture(t, r, cfg)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	manifest, e := os.ReadFile(filepath.Join(backup, backupManifestName))
	catMust(t, e)
	for _, reason := range []string{"missing-profile", "wrong-reader-group", "wrong-root-mode", "tampered-logical", "tampered-media"} {
		t.Run(reason, func(t *testing.T) {
			target := emptyRestoreTargets(t, remapConfig("", "", "shared"))
			switch reason {
			case "missing-profile":
				target.MediaPermissionProfile = ""
			case "wrong-reader-group":
				target.MediaReaderGID = "4294967295"
			case "wrong-root-mode":
				catMust(t, os.Chmod(target.MediaDir, 0700))
			case "tampered-logical", "tampered-media":
				path := filepath.Join(backup, logicalExportName)
				if reason == "tampered-media" {
					path = filepath.Join(backup, "media", f.Audio)
				}
				before, e := os.ReadFile(path)
				catMust(t, e)
				st, e := os.Stat(path)
				catMust(t, e)
				changed := bytes.Clone(before)
				changed[len(changed)-1] ^= 1
				catMust(t, os.WriteFile(path, changed, 0600))
				catMust(t, os.Chtimes(path, st.ModTime(), st.ModTime()))
				defer func() {
					catMust(t, os.WriteFile(path, before, 0600))
					catMust(t, os.Chtimes(path, st.ModTime(), st.ModTime()))
				}()
			}
			if e := restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{remapPermissions: true}, nil); e == nil {
				t.Fatal("unsafe remap preflight admitted")
			}
			assertEmptyRestoreTargets(t, target)
		})
	}
	for _, logical := range []bool{false, true} {
		for _, step := range []string{"restore-marker", "restore-copy-config", "restore-copy-media", "restore-validated"} {
			t.Run(fmt.Sprintf("logical=%t/%s", logical, step), func(t *testing.T) {
				target := emptyRestoreTargets(t, remapConfig("", "", "shared"))
				stop := errors.New("synthetic stop")
				if e := restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, func(s string) error {
					if s == step {
						return stop
					}
					return nil
				}); !errors.Is(e, stop) {
					t.Fatal(e)
				}
				if _, e := os.Stat(filepath.Join(target.ConfigDir, restoreMarker)); e != nil {
					t.Fatal("missing pending marker", e)
				}
				for range 2 {
					if r, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false); e == nil {
						r.Close()
						t.Fatal("interrupted remap started")
					}
					if e := restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil); e == nil {
						t.Fatal("interrupted destination overwritten")
					}
				}
			})
		}
	}
	assertUpgradeBytes(t, filepath.Join(backup, backupManifestName), manifest)
	// Symlink text cannot be reclassified as a publicly visible regular file.
	catMust(t, os.Symlink("synthetic-private-target", filepath.Join(media, filepath.Dir(f.Audio), "unknown-link")))
	other := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, other, false))
	target := emptyRestoreTargets(t, remapConfig("", "", "shared"))
	if e := restoreArchiveWithOptions(ctx, target, other, archiveRestoreOptions{remapPermissions: true}, nil); e == nil {
		t.Fatal("unqualified symlink exposed")
	}
	assertEmptyRestoreTargets(t, target)
}
