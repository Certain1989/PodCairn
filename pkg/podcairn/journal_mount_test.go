package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// onNewMount gives every journal the numbers of an earlier container: the
// same files, but another mount and, as after a restart with Btrfs or NFS,
// another device number.
func onNewMount(t *testing.T, config, media string) {
	t.Helper()
	ctx := t.Context()
	r, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	var changed int64
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for _, j := range journalIdentities {
			result, e := tx.ExecContext(ctx, `UPDATE `+j.table+` SET `+j.prefix+`_mount='7',`+j.prefix+`_device='7' WHERE `+j.prefix+`_inode IS NOT NULL`)
			if e != nil {
				return e
			}
			n, _ := result.RowsAffected()
			changed += n
		}
		return nil
	}))
	catMust(t, r.Close())
	if changed == 0 {
		t.Fatal("no unfinished work")
	}
}

func TestJournalIdentitiesComplete(t *testing.T) {
	r, _, _ := syntheticArchive(t)
	known := map[string]bool{}
	for _, j := range journalIdentities {
		known[j.table+"."+j.prefix+"_mount"] = true
	}
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		rows, e := q.QueryContext(t.Context(), `SELECT s.name||'.'||c.name FROM sqlite_schema s JOIN pragma_table_info(s.name) c WHERE s.type='table' AND c.name LIKE '%\_mount' ESCAPE '\'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if e = rows.Scan(&name); e != nil {
				return e
			}
			if !known[name] {
				t.Errorf("%s is not carried over to a new mount", name)
			}
			delete(known, name)
		}
		return rows.Err()
	}))
	if len(known) != 0 {
		t.Error("unknown columns", known)
	}
}

// partialDownload leaves the state of a power cut in the middle of a download.
func partialDownload(t *testing.T) (config, media, episode, stage string) {
	t.Helper()
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(sampleItem("mount", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3"))))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	id, e := beginAcquisition(ctx, r.catalogue, j.id, j.source, j.generation)
	catMust(t, e)
	f, e := createAcquisitionStage(ctx, r, id)
	catMust(t, e)
	_, e = f.Write(make([]byte, 5000))
	catMust(t, e)
	catMust(t, f.Close())
	catMust(t, r.Close())
	return config, media, j.id, filepath.Join(media, archivePrivate, archiveStaging, id+".mp3")
}

func episodeState(t *testing.T, r *archiveRoots, id string) string {
	t.Helper()
	var s string
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT phase||':'||coalesce(error_code,'') FROM episodes WHERE episode_id=?`, id).Scan(&s)
	}))
	return s
}

func TestPartialDownloadOnNewMount(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		t.Run(map[bool]string{false: "first start", true: "held by an earlier release"}[stuck], func(t *testing.T) {
			ctx := t.Context()
			config, media, episode, stage := partialDownload(t)
			onNewMount(t, config, media)
			r, e := acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			if stuck {
				var id string
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, `SELECT txn_id FROM intents`).Scan(&id) }))
				if e = finishAcquisition(ctx, r, id, nil); !errors.Is(e, errAcquisitionHeld) {
					t.Fatal(e)
				}
				if s := episodeState(t, r, episode); s != "held:unknown-partial" {
					t.Fatal(s)
				}
			}
			catMust(t, recoverAcquisitions(ctx, r))
			if s := episodeState(t, r, episode); s != "pending:" {
				t.Fatal("episode not offered again", s)
			}
			catalogueCount(t, r.catalogue, "intents", 0)
			if _, e = os.Stat(stage); !os.IsNotExist(e) {
				t.Fatal("partial file remains", e)
			}
		})
	}
}

// The inode still decides: a file that is not the recorded one is not touched.
func TestForeignPartialOnNewMount(t *testing.T) {
	ctx := t.Context()
	config, media, episode, stage := partialDownload(t)
	onNewMount(t, config, media)
	catMust(t, os.Rename(stage, stage+".kept"))
	catMust(t, os.WriteFile(stage, []byte("another file"), 0600))
	r, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	if s := episodeState(t, r, episode); s != "held:unknown-partial" {
		t.Fatal(s)
	}
	repairBytes(t, stage, []byte("another file"))
}

// A restored copy names files of another archive, whatever their numbers are.
func TestRestoredJournalKeepsMount(t *testing.T) {
	ctx := t.Context()
	config, media, _, stage := partialDownload(t)
	onNewMount(t, config, media)
	r, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, sealRestoredCatalogue(ctx, r.catalogue, true))
	catMust(t, recoverAcquisitions(ctx, r))
	var mount string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, `SELECT stage_mount FROM intents`).Scan(&mount) }))
	if _, e = os.Stat(stage); e != nil || mount != "7" {
		t.Fatal("restored identity bound again", mount, e)
	}
}

// One unfinished transcript, chapter file or picture blocks all later ones of
// its podcast.
func TestCompanionOnNewMount(t *testing.T) {
	for step, kept := range map[string]int{"companion-identified": 0, "companion-prepared": 1} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			r, config, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			feed, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>E</title><guid>g</guid><enclosure url="https://example.invalid/a.mp3"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/></item></channel></rss>`))
			catMust(t, e)
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
			stop := errors.New("synthetic interruption")
			if e = runCompanionBoundaryBody(t, r, []byte("Small synthetic transcript."), func(s string) error {
				if s == step {
					return stop
				}
				return nil
			}); !errors.Is(e, stop) {
				t.Fatal(e)
			}
			catMust(t, r.Close())
			onNewMount(t, config, media)
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			catMust(t, recoverAcquisitions(ctx, r))
			catalogueCount(t, r.catalogue, "companion_file_intents", 0)
			catalogueCount(t, r.catalogue, "companion_files", kept)
			catMust(t, runCompanionBoundaryBody(t, r, []byte("Another synthetic transcript."), nil))
		})
	}
}

func TestPromotionOnNewMount(t *testing.T) {
	ctx := t.Context()
	r, config, media, v, raw := promotionFixture(t)
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { m.descriptiveMetadata = true; m.Paused = true; return true }))
	stop := errors.New("synthetic interruption")
	if e := beginProtectedPromotion(ctx, r, testPodcastID, v.episode, func(s string) error {
		if s == "promotion-renamed" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	onNewMount(t, config, media)
	r, e := acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	catalogueCount(t, r.catalogue, "protected_promotions", 0)
	catalogueCount(t, r.catalogue, "protected_originals", 0)
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
}

func TestDeletionOnNewMount(t *testing.T) {
	ctx := t.Context()
	r, config, media, id, gen := deletionFixture(t)
	folder, e := catalogueFolder(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, beginDeletion(ctx, r, id, gen, 2))
	stop := errors.New("synthetic interruption")
	if _, e = processDeletion(ctx, r, id, func(s string) error {
		if s == "deletion-unlinked" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	onNewMount(t, config, media)
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	done, e := processDeletion(ctx, r, id, nil)
	if e != nil || !done {
		t.Fatal(done, e)
	}
	if _, e = os.Lstat(filepath.Join(media, folder)); !os.IsNotExist(e) {
		t.Fatal(e)
	}
}

// What the server said is stored with the original, and only with that.
func TestMediaReceipt(t *testing.T) {
	ctx := t.Context()
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(sampleItem("receipt", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3"))))
	const address = "https://media.invalid/final.mp3?token=synthetic"
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, raw, "audio/mpeg")
		resp.Header.Set("Last-Modified", "Mon, 01 Jan 2024 00:00:01 GMT")
		resp.Header.Set("ETag", "\"broken \xff\"")
		final, e := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		resp.Request = final
		return resp, e
	})
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	stop := errors.New("synthetic interruption")
	var id string
	if e = ingestCatalogueEpisodeWithFault(ctx, r, client, j, func(s string) error {
		if s == "after-prepared-commit" {
			return stop
		}
		return nil
	}); !errors.Is(e, stop) {
		t.Fatal(e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catalogueCount(t, r.catalogue, "media_receipts", 1)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error { return q.QueryRowContext(ctx, `SELECT txn_id FROM intents`).Scan(&id) }))
	v, e := loadAcquisitionIntent(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, os.Remove(filepath.Join(anchorDir(r.staging), v.stage)))
	catMust(t, recoverAcquisitions(ctx, r))
	catalogueCount(t, r.catalogue, "media_receipts", 0)

	j, e = nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	var got, kind, modified string
	var tag sql.NullString
	var size, private int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT m.final_address,m.content_type,m.last_modified,m.etag,m.announced_size,(SELECT count(*) FROM private_locators WHERE value=m.final_address) FROM media_receipts m JOIN episodes e ON e.episode_id=m.episode_id WHERE m.sha256=e.final_sha256 AND m.received_at>0`).Scan(&got, &kind, &modified, &tag, &size, &private)
	}))
	if got != address || kind != "audio/mpeg" || modified != "Mon, 01 Jan 2024 00:00:01 GMT" || tag.Valid || size != int64(len(raw)) || private != 1 {
		t.Fatal(got, kind, modified, tag, size, private)
	}
	// The page shows what was understood, and only for the file it describes.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE media_receipts SET content_type='Audio/MPEG; name="private.example"'`)
		return e
	}))
	shown, e := readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
	catMust(t, e)
	if shown.ServerType != "audio/mpeg" || shown.ServerDate.Unix() != 1704067201 || shown.Received.IsZero() {
		t.Fatal(shown.ServerType, shown.ServerDate, shown.Received)
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE media_receipts SET sha256='` + strings.Repeat("0", 64) + `'`)
		return e
	}))
	shown, e = readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
	catMust(t, e)
	if shown.ServerType != "" || !shown.ServerDate.IsZero() || !shown.Received.IsZero() {
		t.Fatal("receipt of another file shown")
	}
	if kind, modified := shownReceipt("audio/mpeg; x", "yesterday"); kind != "" || !modified.IsZero() {
		t.Fatal(kind, modified)
	}
}

type stoppingBody struct {
	io.Reader
	stop func()
}

func (b stoppingBody) Read(p []byte) (int, error) {
	n, e := b.Reader.Read(p[:min(len(p), 512)])
	b.stop()
	return n, e
}
func (stoppingBody) Close() error { return nil }

// An orderly stop during a download removes the unfinished file at once.
func TestCompanionStopLeavesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	feed, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>E</title><guid>g</guid><enclosure url="https://example.invalid/a.mp3"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/></item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	started := false
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		resp := syntheticResponse(req, []byte(strings.Repeat("Synthetic words. ", 90000)), "text/plain")
		resp.Body = stoppingBody{resp.Body, func() { started = true; cancel() }}
		return resp, nil
	})
	if _, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media)); !started || e == nil {
		t.Fatal("not stopped", started, e)
	}
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	left, e := os.ReadDir(filepath.Join(media, archivePrivate, archiveStaging))
	if e != nil || len(left) != 0 {
		t.Fatal(left, e)
	}
}
