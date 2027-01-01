package podcairn

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Archives that released versions really wrote, see testdata/archives/README.md.
// This version must open each of them without losing anything.
var releasedArchives = []struct {
	release string
	schema  int
}{
	{"v2.0.0-beta.6", 39},
	{"v2.0.0-beta.7", 39},
	{"v2.0.0-beta.8", 40},
	{"v2.0.0-beta.9", 40},
	{"v2.0.0-beta.10", 40},
	{"v2.0.0-beta.11", 40},
}

const (
	sampleFeed    = "https://media.invalid/feed"
	samplePrivate = "https://media.invalid/private-feed"
)

// sampleSource is a publisher with something of every kind. newer is what it
// publishes later: one episode more, one less, a changed transcript and image.
func sampleSource(t *testing.T, newer *bool) HTTPClient {
	read := func(name string) []byte {
		b, e := os.ReadFile("testdata/media/" + name)
		catMust(t, e)
		return b
	}
	encoded := func(name string) []byte {
		b, e := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(read(name))), ""))
		catMust(t, e)
		return b
	}
	plain := read("plain.mp3")
	picture, _ := syntheticArtwork(t)
	at := mp3FrameLength(plain[:4])
	files := map[string][]byte{
		"/1.mp3": read("chapters-v4.mp3"), "/2.m4a": read("aac.m4a"), "/3.mp3": read("truncated.mp3"),
		"/4.mp3": bytes.Repeat([]byte("not audio"), 500), "/5.mp3": plain, "/7.mp3": encoded("chapter-pictures-v4.mp3.b64"),
		"/damaged.mp3": bytes.Join([][]byte{bytes.Repeat(plain, 3), []byte("foreign"), plain[at:]}, nil), "/strict.flac": read("audio.flac"),
	}
	item := func(n int, file, typ, extra string) string {
		return fmt.Sprintf(`<item><title>Synthetic episode %d</title><guid isPermaLink="false">synthetic-guid-%d</guid><pubDate>%s</pubDate><description>Notes of episode %d</description><content:encoded><![CDATA[<p>Episode %d, see <a href="https://links.invalid/%d">this page</a>.</p>]]></content:encoded><enclosure url="https://media.invalid/%s?token=SyntheticToken" length="1" type="%s"/>%s</item>`,
			n, n, time.Date(2026, 1, n, 6, 0, 0, 0, time.UTC).Format(time.RFC1123Z), n, n, n, file, typ, extra)
	}
	const head = `<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:podcast="https://podcastindex.org/namespace/1.0" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>Synthetic show</title><link>https://show.invalid/</link><description>A synthetic show</description><language>en</language><itunes:image href="https://media.invalid/show.png"/>`
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch path := req.URL.Path; path {
		case "/feed":
			var b strings.Builder
			b.WriteString(head)
			if *newer {
				b.WriteString(item(7, "7.mp3", "audio/mpeg", ""))
			}
			for n, v := range [][3]string{
				{"1.mp3", "audio/mpeg", `<podcast:transcript url="https://media.invalid/1.vtt" type="text/vtt" language="en"/><podcast:chapters url="https://media.invalid/1.json" type="application/json+chapters"/><itunes:image href="https://media.invalid/1.png"/><podcast:person role="host" img="https://media.invalid/person.png">Synthetic Host</podcast:person>`},
				{"2.m4a", "audio/mp4", `<itunes:season>1</itunes:season><itunes:episode>2</itunes:episode>`},
				{"3.mp3", "audio/mpeg", ""}, {"4.mp3", "audio/mpeg", ""}, {"5.mp3", "audio/mpeg", ""}, {"damaged.mp3", "audio/mpeg", ""},
			} {
				if n == 4 && *newer {
					continue // no longer offered
				}
				b.WriteString(item(n+1, v[0], v[1], v[2]))
			}
			b.WriteString(`</channel></rss>`)
			return syntheticResponse(req, []byte(b.String()), "application/rss+xml"), nil
		case "/private-feed":
			return syntheticResponse(req, []byte(head+item(8, "strict.flac", "audio/flac", "")+`</channel></rss>`), "application/rss+xml"), nil
		case "/1.vtt":
			text := "WEBVTT\n\n00:00.000 --> 00:01.000\nSynthetic words\n"
			if *newer {
				text = strings.ReplaceAll(text, "words", "corrected words")
			}
			return syntheticResponse(req, []byte(text), "text/vtt"), nil
		case "/1.json":
			return syntheticResponse(req, []byte(`{"version":"1.2.0","chapters":[{"startTime":0,"title":"Opening","img":"https://media.invalid/chapter.png"}]}`), "application/json+chapters"), nil
		default:
			if strings.HasSuffix(path, ".png") {
				return syntheticResponse(req, picture, "image/png"), nil
			}
			if req.URL.Host == "media.invalid" {
				res := syntheticResponse(req, nil, "text/plain")
				res.StatusCode = http.StatusFound
				res.Header.Set("Location", "https://cdn.invalid"+path+"?signature=SyntheticSignature")
				return res, nil
			}
			return syntheticResponse(req, files[path], map[string]string{".m4a": "audio/mp4", ".flac": "audio/flac"}[filepath.Ext(path)]), nil
		}
	})
}

func followRedirects(c HTTPClient) HTTPClient {
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		for {
			res, e := c.Do(req)
			if e != nil || res.StatusCode != http.StatusFound {
				return res, e
			}
			u, e := url.Parse(res.Header.Get("Location"))
			if e != nil {
				return nil, e
			}
			req = req.Clone(req.Context())
			req.URL = u
		}
	})
}

// sampleDownload stores every episode and extra that the podcast still misses.
func sampleDownload(t *testing.T, r *archiveRoots, client HTTPClient, id string) {
	t.Helper()
	ctx := t.Context()
	for {
		j, e := nextCatalogueJob(ctx, r.catalogue, id)
		if errors.Is(e, sql.ErrNoRows) {
			break
		}
		catMust(t, e)
		if e = ingestCatalogueEpisode(ctx, r, client, j); e != nil && !errors.Is(e, errMediaHeld) {
			t.Fatal(e)
		}
	}
	for range 40 {
		_, e := acquireCompanion(ctx, r, client, id, newPassBudget())
		catMust(t, e)
	}
}

// TestWriteReleasedArchive makes a sample archive with the version it is built
// from. It only runs for a release, see testdata/archives/README.md.
func TestWriteReleasedArchive(t *testing.T) {
	target := os.Getenv("PODCAIRN_WRITE_SAMPLE_ARCHIVE")
	if target == "" {
		t.Skip("opt-in sample archive of a release")
	}
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	newer := false
	client := followRedirects(sampleSource(t, &newer))
	id, e := createCatalogueSubscription(ctx, r, client, sampleFeed)
	catMust(t, e)
	_, e = acquireCatalogueCover(ctx, r, client, id, newPassBudget())
	catMust(t, e)
	sampleDownload(t, r, client, id)
	copies := promotionSweep{before: time.Now().Add(time.Minute).UnixMilli()}
	for v, ok := copies.next(ctx, r.catalogue, time.Now()); ok; v, ok = copies.next(ctx, r.catalogue, time.Now()) {
		tryProtectedPromotion(ctx, r, v)
	}
	private, e := createCatalogueSubscriptionWithPrivacy(ctx, r, client, samplePrivate, true)
	catMust(t, e)
	sampleDownload(t, r, client, private)
	newer = true
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0`)
		return e
	}))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	for range 40 { // The new episode itself stays to be downloaded.
		_, e = acquireCompanion(ctx, r, client, id, newPassBudget())
		catMust(t, e)
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", http.StatusSeeOther)
	page := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, page, "enable", "", http.StatusSeeOther)
	g.feed(t, id, g.action(t, page, "create", "", http.StatusOK), 5)
	g.delivery.stopAndWait()
	if !r.results.finish(ctx) {
		t.Fatal("the checks of the feed were not stored")
	}
	for _, table := range []string{"delivery_checks", "feed_absences", "media_receipts", "media_assessments", "media_findings", "delivery_copies", "protected_originals", "companion_versions", "rss_grants", "artwork_evidence"} {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var n int
			if e := q.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); e != nil || n == 0 {
				t.Errorf("no rows in %s: %v", table, e)
			}
			return nil
		}))
	}
	catMust(t, r.Close())
	bundle := privateTestDir(t, filepath.Join(filepath.Dir(config), "backup"))
	catMust(t, backupArchive(ctx, remapConfig(config, media, "shared"), bundle, false))
	out, e := os.Create(target)
	catMust(t, e)
	z, _ := gzip.NewWriterLevel(out, gzip.BestCompression)
	w := tar.NewWriter(z)
	root := filepath.Dir(config)
	catMust(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, e error) error {
		if e != nil || path == root {
			return e
		}
		st, e := d.Info()
		if e != nil {
			return e
		}
		name, _ := filepath.Rel(root, path)
		h := &tar.Header{Name: filepath.ToSlash(name), Mode: int64(st.Mode().Perm()), ModTime: st.ModTime(), Format: tar.FormatPAX}
		if d.IsDir() {
			h.Typeflag, h.Name = tar.TypeDir, h.Name+"/"
			return w.WriteHeader(h)
		}
		h.Typeflag, h.Size = tar.TypeReg, st.Size()
		if e = w.WriteHeader(h); e != nil {
			return e
		}
		b, e := os.ReadFile(path)
		if e == nil {
			_, e = w.Write(b)
		}
		return e
	}))
	catMust(t, errors.Join(w.Close(), z.Close(), out.Close()))
}

// unpackReleasedArchive makes the sample the property of the user who runs the
// tests, as its files are.
func unpackReleasedArchive(t *testing.T, release string) (config, media, backup string) {
	t.Helper()
	f, e := os.Open("testdata/archives/" + release + ".tar.gz")
	catMust(t, e)
	defer f.Close()
	z, e := gzip.NewReader(f)
	catMust(t, e)
	root := t.TempDir()
	times := map[string]time.Time{}
	for r := tar.NewReader(z); ; {
		h, e := r.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		catMust(t, e)
		path := filepath.Join(root, filepath.FromSlash(h.Name))
		if !filepath.IsLocal(filepath.FromSlash(h.Name)) {
			t.Fatal(h.Name)
		}
		if h.Typeflag == tar.TypeDir {
			catMust(t, os.Mkdir(path, 0700))
		} else {
			b, e := io.ReadAll(r)
			catMust(t, e)
			catMust(t, os.WriteFile(path, b, 0600))
		}
		catMust(t, os.Chmod(path, os.FileMode(h.Mode)))
		times[path] = h.ModTime
	}
	for path, at := range times { // The backup lists them.
		catMust(t, os.Chtimes(path, at, at))
	}
	config, media, backup = filepath.Join(root, "config"), filepath.Join(root, "media"), filepath.Join(root, "backup")
	db, e := sql.Open("sqlite", filepath.Join(config, catalogueName))
	catMust(t, e)
	var guard string
	catMust(t, db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name='immutable_archive_permissions'`).Scan(&guard))
	_, e = db.Exec(`DROP TRIGGER immutable_archive_permissions; UPDATE archive SET owner_uid=?,owner_gid=?; `+guard, os.Geteuid(), os.Getegid())
	catMust(t, errors.Join(e, db.Close()))
	return config, media, backup
}

func archiveRows(t *testing.T, r *archiveRoots, version int) []byte {
	t.Helper()
	var b bytes.Buffer
	catMust(t, r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		_, e := exportLogicalRows(t.Context(), q, &b, catalogueLogicalTables(version))
		return e
	}))
	return b.Bytes()
}

func archiveFiles(t *testing.T, media string) map[string]string {
	t.Helper()
	files := map[string]string{}
	catMust(t, filepath.WalkDir(media, func(path string, d fs.DirEntry, e error) error {
		if e != nil || d.IsDir() {
			return e
		}
		b, e := os.ReadFile(path)
		files[path] = catalogueDigest(b)
		return e
	}))
	return files
}

func TestUpgradeReleasedArchives(t *testing.T) {
	for _, sample := range releasedArchives {
		t.Run(sample.release, func(t *testing.T) {
			ctx := t.Context()
			config, media, _ := unpackReleasedArchive(t, sample.release)
			cfg := remapConfig(config, media, "shared")
			r, e := acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			before, files := archiveRows(t, r, sample.schema), archiveFiles(t, media)
			if r.catalogue.version != sample.schema {
				t.Fatal("not an archive of that release", r.catalogue.version)
			}
			catMust(t, r.Close())
			for range 2 {
				r, _, e = openStartupArchive(ctx, cfg, false, false)
				catMust(t, e)
				if r.catalogue.version != catalogueVersion || !bytes.Equal(archiveRows(t, r, sample.schema), before) {
					t.Fatal("rows changed by the upgrade")
				}
				catMust(t, r.catalogue.fullIntegrity(ctx))
				catMust(t, r.Close())
			}
			for path, hash := range archiveFiles(t, media) {
				if files[path] != hash {
					t.Fatal("file changed by the upgrade", path)
				}
				delete(files, path)
			}
			if len(files) != 0 {
				t.Fatal("files lost by the upgrade", files)
			}
		})
	}
}

// The upgraded sample is a working archive: apps get its episodes, checks find
// nothing wrong, and later episodes arrive.
func TestReleasedArchivesStayUsableNative(t *testing.T) {
	for _, sample := range releasedArchives {
		for _, restored := range []bool{false, true} {
			t.Run(fmt.Sprint(sample.release, " restored=", restored), func(t *testing.T) {
				ctx := t.Context()
				config, media, backup := unpackReleasedArchive(t, sample.release)
				cfg := remapConfig(config, media, "shared")
				if restored {
					target := emptyRestoreTargets(t, cfg)
					catMust(t, restoreArchiveWithOptions(ctx, target, backup, archiveRestoreOptions{remapPermissions: true}, nil))
					cfg = target
				}
				r, _, e := openStartupArchive(ctx, cfg, false, false)
				catMust(t, e)
				defer r.Close()
				var id, private string
				catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
					return errors.Join(q.QueryRowContext(ctx, `SELECT podcast_id FROM podcasts WHERE source_url=?`, sampleFeed).Scan(&id),
						q.QueryRowContext(ctx, `SELECT podcast_id FROM podcasts WHERE source_url=?`, samplePrivate).Scan(&private))
				}))
				for _, podcast := range []string{id, private} {
					report, e := verifyPodcast(ctx, r, podcast, "")
					catMust(t, e)
					delete(report.AudioOutcomes, "verified")
					if report.CompanionsDamaged != 0 || len(report.AudioOutcomes) != 0 {
						t.Fatalf("damaged after the upgrade: %+v", report)
					}
				}
				g := newRSSNativeTLS(t, r)
				page := "/podcasts/" + publicID(id) + "/distribution"
				if restored { // Access addresses do not come back with a backup.
					g.action(t, "/settings/distribution", "enable", "", http.StatusSeeOther)
					g.action(t, page, "enable", "", http.StatusSeeOther)
				}
				credential := g.action(t, page, "create", "", http.StatusOK)
				g.feed(t, id, credential, 5)
				newer := true
				client := followRedirects(sampleSource(t, &newer))
				catMust(t, refreshCatalogue(ctx, r, client, id, nil))
				sampleDownload(t, r, client, id)
				g.feed(t, id, credential, 6)
			})
		}
	}
}
