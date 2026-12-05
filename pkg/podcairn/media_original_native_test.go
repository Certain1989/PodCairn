package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOriginalPublicationAndProtectedRetention(t *testing.T) {
	for _, tc := range []struct {
		name, mime, codec   string
		restricted, private bool
	}{
		{"chapter.mp3", "audio/mpeg", "libmp3lame", false, false},
		{"pcm.wav", "audio/wav", "pcm_s16le", false, false},
		{"raw.aac", "audio/aac", "aac", false, false},
		{"audio.flac", "audio/flac", "flac", true, true},
		{"chapter.mp3", "audio/mpeg", "libmp3lame", true, true},
		{"aac.m4a", "audio/mp4", "aac", true, true},
		{"audio.opus", "audio/opus", "libopus", true, true},
		{"vorbis.ogg", "audio/ogg", "libvorbis", true, true},
	} {
		t.Run(tc.name+map[bool]string{true: "-restricted"}[tc.restricted], func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			d := t.TempDir()
			input := filepath.Join(d, tc.name)
			args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3"}
			if tc.codec == "libmp3lame" {
				notes := filepath.Join(d, "notes.txt")
				catMust(t, os.WriteFile(notes, []byte(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=1500\ntitle=First chapter\ncomment=Chapter discussion and notes\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=1500\nEND=3000\ntitle=Second chapter\ncomment=Second discussion\n"), 0600))
				args = append(args, "-f", "ffmetadata", "-i", notes, "-map_metadata", "1", "-map_chapters", "1", "-id3v2_version", "3")
			}
			args = append(args, "-c:a", tc.codec, "-metadata", "title=Ordinary publisher title", input)
			mediaTool(t, "ffmpeg", args...)
			raw, e := os.ReadFile(input)
			catMust(t, e)
			item := sampleItem("original", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/"+tc.name)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			if tc.restricted {
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
			}
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected != tc.private {
				t.Fatalf("protected=%t, want %t", v.protected, tc.private)
			}
			out := filepath.Join(media, v.folder, v.name)
			if v.protected {
				if _, e = os.Stat(out); !os.IsNotExist(e) {
					t.Fatal("protected original visible in public namespace")
				}
				out = filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			}
			repairBytes(t, out, raw)
			if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
				t.Fatal("audio changed")
			}
			if tc.codec == "libmp3lame" {
				a := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", input)
				b := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", out)
				if !bytes.Equal(a, b) || !bytes.Contains(b, []byte("Chapter discussion and notes")) {
					t.Fatal("chapter notes lost")
				}
			}
			status, _, e := observeOwnedVerification(ctx, r, v, maxEpisodeBytes)
			catMust(t, e)
			if status != "verified" {
				t.Fatal(status)
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			count := 1
			if v.protected {
				count = 0
			}
			g.feed(t, testPodcastID, cred, count)
			code, _, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if v.protected {
				if code == 200 || bytes.Equal(raw, b) {
					t.Fatal("protected delivery")
				}
			} else if code != 200 || !bytes.Equal(raw, b) {
				t.Fatal("public original not delivered", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
			assertVisibleOwnedTree(t, media)
		})
	}
}

// Both physical and logical backups must preserve the same ownership and
// original bytes, including material outside the consumer namespace.
func TestProtectedOriginalAndCompanionBackupDeletion(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	first := sampleItem("plain", "First", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/plain.mp3")
	first.Description = "Synthetic publisher notes"
	second := sampleItem("tagged", "Second", "Tue, 06 Jan 2026 00:00:00 GMT", "https://example.invalid/tagged.mp3")
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(first, second)))
	plain, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	tagged, e := os.ReadFile("testdata/media/chapters-v3.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if filepath.Base(req.URL.Path) == "plain.mp3" {
			return syntheticResponse(req, plain, "audio/mpeg"), nil
		}
		return syntheticResponse(req, tagged, "audio/mpeg"), nil
	})
	var ids []string
	for i := range 2 {
		if i == 1 {
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
		}
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
		v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
		catMust(t, e)
		if v.protected != (i == 1) {
			t.Fatalf("unexpected retention scope %v", v.protected)
		}
		ids = append(ids, j.id)
	}
	assertVisibleOwnedTree(t, config)
	assertVisibleOwnedTree(t, media)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	assertVisibleOwnedTree(t, backup)
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		assertVisibleOwnedTree(t, target.ConfigDir)
		assertVisibleOwnedTree(t, target.MediaDir)
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		func() {
			defer rest.Close()
			var paths []string
			for i, id := range ids {
				v, e := loadVerificationTarget(ctx, rest.catalogue, testPodcastID, id)
				catMust(t, e)
				if v.protected != (i == 1) {
					t.Fatal("scope changed")
				}
				p := filepath.Join(target.MediaDir, v.folder, v.name)
				raw := plain
				if v.protected {
					p = filepath.Join(target.MediaDir, archivePrivate, protectedFolder(testPodcastID), v.name)
					raw = tagged
				}
				repairBytes(t, p, raw)
				paths = append(paths, p)
				status, _, e := observeOwnedVerification(ctx, rest, v, maxEpisodeBytes)
				catMust(t, e)
				if status != "verified" {
					t.Fatal(status)
				}
			}
			var body []byte
			catMust(t, rest.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT body FROM companion_assets WHERE kind='notes' AND episode_id=?`, ids[0]).Scan(&body)
			}))
			if string(body) != first.Description {
				t.Fatal("companion lost on restore")
			}
			catMust(t, editCatalogueMeta(ctx, rest, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
			meta, e := loadCatalogueMeta(ctx, rest.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, beginDeletion(ctx, rest, testPodcastID, meta.Generation, 2))
			unknown := filepath.Join(filepath.Dir(paths[1]), "unowned.txt")
			catMust(t, os.WriteFile(unknown, []byte("preserve"), 0600))
			done, e := processDeletion(ctx, rest, testPodcastID, nil)
			if e == nil && done {
				t.Fatal("unknown private entry accepted")
			}
			repairBytes(t, paths[0], plain)
			repairBytes(t, paths[1], tagged)
			repairBytes(t, unknown, []byte("preserve"))
			catMust(t, os.Remove(unknown))
			done, e = processDeletion(ctx, rest, testPodcastID, nil)
			catMust(t, e)
			if !done {
				t.Fatal("deletion incomplete")
			}
			for _, p := range paths {
				if _, e = os.Stat(p); !os.IsNotExist(e) {
					t.Fatal("approved original remains", e)
				}
			}
			catalogueCount(t, rest.catalogue, "companion_assets", 0)
			assertVisibleOwnedTree(t, target.ConfigDir)
			assertVisibleOwnedTree(t, target.MediaDir)
		}()
	}
}

// Independently encoded synthetic audio, with ID3v2.3/v2.4 chapter-local
// pictures written and read back by Mutagen 1.47.0. Pillow 12.3.0 created the
// two 32x32 images (PNG text and JPEG EXIF); each CHAP also has a title and
// comment, and a CTOC references the two chapters. No upstream code or
// non-synthetic media is embedded in the fixture. The exact-byte check
// proves preservation even for nested metadata a given FFmpeg build omits.
func TestChapterLocalArtworkNative(t *testing.T) {
	for _, name := range []string{"chapter-pictures-v3.mp3", "chapter-pictures-v4.mp3"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			encoded, e := os.ReadFile("testdata/media/" + name + ".b64")
			catMust(t, e)
			raw, e := base64.StdEncoding.DecodeString(string(encoded))
			catMust(t, e)
			input := filepath.Join(t.TempDir(), name)
			catMust(t, os.WriteFile(input, raw, 0600))
			pcm := decodedPCM(t, input)
			before := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", input)
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("chapter-pictures", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+name)
			item.Enclosure.Type = "audio/mpeg"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := nativeFixtureClient(raw)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary chapter artwork unnecessarily protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(pcm, decodedPCM(t, out)) || !bytes.Equal(before, mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", out)) {
				t.Fatal("audio or chapter metadata changed")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(body, raw) {
				t.Fatal("original not delivered", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
		})
	}
}
