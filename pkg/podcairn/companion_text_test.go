package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// GNU iconv produces and independently decodes the synthetic publications;
// it is test tooling only. The runtime keeps the exact source representation.
func encodedTranscriptFixture(t *testing.T, text, encoding string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.txt")
	catMust(t, os.WriteFile(path, []byte(text), 0600))
	return mediaTool(t, "iconv", "-f", "UTF-8", "-t", encoding, path)
}

func TestEncodedCompanionTranscriptsNative(t *testing.T) {
	ctx := t.Context()
	const unicodeText = "Ordinary synthetic transcript. Grüße, κόσμε, 世界. 😀\n"
	const latinText = "Ordinary transcript, Grüße, déjà vu.\n"
	const windowsText = "Ordinary transcript, Grüße, € and “quotes”.\n"
	type fixture struct {
		name, mime, text string
		raw              []byte
	}
	fixtures := []fixture{
		{"bom-le", "text/plain", unicodeText, append([]byte{0xff, 0xfe}, encodedTranscriptFixture(t, unicodeText, "UTF-16LE")...)},
		{"be", "text/plain; charset=utf-16be", unicodeText, encodedTranscriptFixture(t, unicodeText, "UTF-16BE")},
		{"bom-utf8", "text/plain", unicodeText, append([]byte{0xef, 0xbb, 0xbf}, []byte(unicodeText)...)},
		{"latin", "text/plain; charset=iso-8859-1", latinText, encodedTranscriptFixture(t, latinText, "ISO-8859-1")},
		{"windows", "text/plain; charset=windows-1252", windowsText, encodedTranscriptFixture(t, windowsText, "WINDOWS-1252")},
		{"cyrillic", "text/plain; charset=windows-1251", "Обычная запись. Привет, мир.\n", encodedTranscriptFixture(t, "Обычная запись. Привет, мир.\n", "WINDOWS-1251")},
		{"latin9", "text/plain; charset=iso-8859-15", "Grüße, € und œ.\n", encodedTranscriptFixture(t, "Grüße, € und œ.\n", "ISO-8859-15")},
		{"japanese", "text/plain; charset=shift_jis", "普通の記録。世界。\n", encodedTranscriptFixture(t, "普通の記録。世界。\n", "SHIFT_JIS")},
		{"subtitles", "application/x-subrip; charset=utf-16le", "1\n00:00:00,000 --> 00:00:01,000\n" + unicodeText, encodedTranscriptFixture(t, "1\n00:00:00,000 --> 00:00:01,000\n"+unicodeText, "UTF-16LE")},
	}
	var feed strings.Builder
	byPath := map[string]fixture{}
	for _, v := range fixtures {
		path := "/" + v.name
		byPath[path] = v
		fmt.Fprintf(&feed, `<podcast:transcript url="https://example.invalid%s" type="%s" language="en"/>`, path, v.mime)
	}
	r, media := companionPendingFixture(t, feed.String())
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		v, ok := byPath[req.URL.Path]
		if !ok {
			t.Fatalf("unexpected synthetic request %s", req.URL.Path)
		}
		return syntheticResponse(req, v.raw, v.mime), nil
	})
	for range fixtures {
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("companion skipped")
		}
	}
	catalogueCount(t, r.catalogue, "companion_assets", len(fixtures))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	ids := map[string]string{}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, `SELECT asset_id,locator,sha256 FROM companion_assets WHERE state='retained' AND kind='transcript' AND storage_kind='file'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, loc, hash string
			if e = rows.Scan(&id, &loc, &hash); e != nil {
				return e
			}
			body := testCompanionOriginal(t, r, id)
			v, ok := byPath[strings.TrimPrefix(loc, "https://example.invalid")]
			if !ok || !bytes.Equal(v.raw, body) || hash != catalogueDigest(body) {
				t.Fatal("original changed")
			}
			ids[v.name] = id
		}
		return rows.Err()
	}))
	if len(ids) != len(fixtures) {
		t.Fatal(ids)
	}
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatalf("feed %d", code)
	}
	for _, v := range fixtures {
		id := ids[v.name]
		if !bytes.Contains(body, []byte("/asset/"+id+`"`)) {
			t.Fatalf("missing reference for %s", v.name)
		}
		code, hdr, got := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
		want := "text/plain; charset=utf-8"
		if v.name == "subtitles" {
			want = "application/x-subrip"
		}
		if code != 200 || hdr.Get("Content-Type") != want || string(got) != v.text {
			t.Fatalf("%s: %d %q %q", v.name, code, hdr.Get("Content-Type"), got)
		}
	}
}

func TestLargeEncodedCompanionTranscript(t *testing.T) {
	ctx := t.Context()
	const line = "Ordinary synthetic transcript, Grüße, 世界, 😀.\n"
	unit := encodedTranscriptFixture(t, line, "UTF-16LE")
	original := bytes.Repeat(unit, int(maxCompanionBytes)/len(unit)+2)
	if int64(len(original)) <= maxCompanionBytes {
		t.Fatal("bad large fixture")
	}
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		return syntheticResponse(req, original, "text/plain; charset=utf-16le"), nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	catalogueCount(t, r.catalogue, "companion_files", 1)
	catalogueCount(t, r.catalogue, "companion_representation_mimes", 1)
	catalogueCount(t, r.catalogue, "companion_intent_mimes", 0)
	var id, hash string
	var size int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256,f.size FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id`).Scan(&id, &hash, &size)
	}))
	name := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id))
	repairBytes(t, name, original)
	if hash != catalogueDigest(original) || size != int64(len(original)) {
		t.Fatal("wrong digest or size")
	}
	decoded := mediaTool(t, "iconv", "-f", "UTF-16LE", "-t", "UTF-8", name)
	if !bytes.Equal(decoded, bytes.Repeat([]byte(line), int(maxCompanionBytes)/len(unit)+2)) {
		t.Fatal("independent decoder disagrees")
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	route := "/archive/" + testPodcastID + "/asset/" + id
	deadline := time.Now().Add(time.Minute)
	for {
		code, _, body := rssProofExchange(t, g, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil)
		if code == 200 {
			if !bytes.Contains(body, []byte("/asset/"+id+`"`)) {
				t.Fatal("qualified encoded transcript missing")
			}
			break
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatalf("feed %d", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
	req, e := http.NewRequest("GET", g.server.URL+route, nil)
	catMust(t, e)
	req.SetBasicAuth(cred.user, cred.secret)
	res, e := g.server.Client().Do(req)
	catMust(t, e)
	got, e := io.ReadAll(io.LimitReader(res.Body, int64(len(decoded))+1))
	catMust(t, e)
	catMust(t, res.Body.Close())
	tag := `"` + catalogueDigest(decoded) + `"`
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || res.Header.Get("ETag") != tag || !bytes.Equal(got, decoded) {
		t.Fatalf("transformed delivery %d %d", res.StatusCode, len(got))
	}
	code, hdr, got := g.exchange(t, "GET", route, cred, http.Header{"Range": {"bytes=65530-65600"}}, nil)
	if code != 206 || hdr.Get("ETag") != tag || !bytes.Equal(got, decoded[65530:65601]) {
		t.Fatal("transformed byte range", code)
	}
	repairBytes(t, name, original)
	// The derivative is ephemeral and cannot replace the original or create
	// a second persistent archive body.
	entries, e := os.ReadDir(filepath.Dir(name))
	catMust(t, e)
	if len(entries) != 1 || entries[0].Name() != filepath.Base(name) {
		t.Fatal("unexpected derivative file", entries)
	}
	g.action(t, path, "revoke", cred.user, 303)
	code, _, _ = g.exchange(t, "GET", route, cred, nil, nil)
	if code != 401 {
		t.Fatal("revoked grant delivered derivative", code)
	}
}

func TestEncodedTranscriptRejectsMalformed(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		body []byte
		typ  string
	}{
		{[]byte{0xff, 0xfe, 0x00}, "text/plain"},
		{[]byte{0xff, 0xfe, 0x00, 0xd8}, "text/plain"},
		{[]byte{0xff, 0xfe, 0x00, 0xdc}, "text/plain"},
		{[]byte{0xff, 0xfe, 0x00, 0x00}, "text/plain"},
		{[]byte{0xff, 0xfe, 0x41, 0x00}, "text/plain; charset=utf-16be"},
		{[]byte{0x81}, "text/plain; charset=windows-1252"},
		{[]byte{0xff}, "text/plain"},
		{[]byte{0xff}, "text/plain; charset=us-ascii"},
	} {
		if _, e := smallTranscript(ctx, tc.body, tc.typ, false); e == nil {
			t.Fatalf("accepted malformed %x %s", tc.body, tc.typ)
		}
	}
	// Force a UTF-16 surrogate pair across the fixed streaming boundary.
	b := bytes.Repeat([]byte{'a', 0}, (64<<10)/2-1)
	b = append(b, 0x3d, 0xd8, 0x00, 0xde)
	var out bytes.Buffer
	catMust(t, walkEncodedTranscript(ctx, bytes.NewReader(b), "utf-16le", &out))
	if !strings.HasSuffix(out.String(), "😀") {
		t.Fatal("split surrogate lost")
	}
	if e := walkEncodedTranscript(ctx, bytes.NewReader(b[:len(b)-2]), "utf-16le", nil); e == nil {
		t.Fatal("truncated split surrogate accepted")
	}
}

func TestInterruptedCompanionTextProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "text.txt")
	catMust(t, os.WriteFile(path, []byte("Ordinary synthetic transcript.\n"), 0640))
	file, e := os.Open(path)
	catMust(t, e)
	defer file.Close()
	st, e := file.Stat()
	catMust(t, e)
	f := &intentFile{file: file, size: st.Size()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e = scanCompanionText(ctx, f, 64, func(_ []byte) bool { cancel(); return false })
	if !errors.Is(e, context.Canceled) {
		t.Fatalf("interrupted proof became negative evidence: %v", e)
	}
	e = scanCompanionText(t.Context(), f, 64, func(_ []byte) bool { return false })
	if !errors.Is(e, errMediaHeld) {
		t.Fatalf("actual negative proof not held: %v", e)
	}
}

func TestLargeEncodedPresentationWindows(t *testing.T) {
	ctx := t.Context()
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"synthetic-private-marker"}}
	for _, tc := range []struct {
		name, encoding string
		raw, want      []byte
		denied         bool
	}{
		{"utf8-bom", "utf-8", append([]byte{0xef, 0xbb, 0xbf}, bytes.Repeat([]byte("Grüße 世界 😀.\n"), 14000)...), bytes.Repeat([]byte("Grüße 世界 😀.\n"), 14000), false},
		{"latin1", "iso-8859-1", bytes.Repeat([]byte{0xe9, '\n'}, 100000), bytes.Repeat([]byte("é\n"), 100000), false},
		{"windows1252", "windows-1252", bytes.Repeat([]byte{0x80, '\n'}, 100000), bytes.Repeat([]byte("€\n"), 100000), false},
		{"cross-window-secret", "iso-8859-1", append(bytes.Repeat([]byte{'a'}, (64<<10)-8), []byte("synthetic-private-marker")...), nil, true},
		{"cross-window-url", "iso-8859-1", append(bytes.Repeat([]byte{'a'}, (64<<10)-1), []byte("://example.invalid")...), nil, true},
		{"late-unsafe-markup", "utf-16le", append(bytes.Repeat([]byte{'a', 0}, (64<<10)+5), []byte{'<', 0, 'b', 0, '>', 0}...), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "text")
			catMust(t, os.WriteFile(path, tc.raw, 0600))
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			skip := 0
			if tc.name == "utf8-bom" {
				skip = 3
			}
			v := companionFilePresentation{f: &intentFile{file: f, size: int64(len(tc.raw))}, meta: meta, encoding: tc.encoding, skip: skip}
			var out bytes.Buffer
			e = qualifyLargeEncodedPlainText(ctx, v, &out)
			if tc.denied {
				if !errors.Is(e, errMediaHeld) {
					t.Fatal("unsafe text accepted", e)
				}
				return
			}
			catMust(t, e)
			if !bytes.Equal(out.Bytes(), tc.want) {
				t.Fatal("overlapping windows changed output")
			}
		})
	}
}

// A real JSON transcript larger than the SQLite BLOB limit preserves every
// segment, timing and speaker in its consumer representation. Unknown fields
// are retained only in the original; a late invalid record fails the whole
// projection instead of publishing a prefix.
func TestLargeJSONTranscriptNative(t *testing.T) {
	ctx := t.Context()
	const count = 2800
	text := strings.Repeat("Ordinary multilingual synthetic transcript. Grüße. ", 100)
	var raw bytes.Buffer
	raw.WriteString(`{"segments":[`)
	for i := range count {
		if i > 0 {
			raw.WriteByte(',')
		}
		fmt.Fprintf(&raw, `{"startTime":%d,"endTime":%d,"body":%q,"speaker":"Narrator","extension":"private unused field"}`, i, i+1, text)
	}
	raw.WriteString(`],"version":"1.0.0"}`)
	if int64(raw.Len()) <= maxCompanionBytes || !json.Valid(raw.Bytes()) {
		t.Fatal("fixture not a large JSON document")
	}
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.json" type="application/json"/>`)
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		return syntheticResponse(req, raw.Bytes(), "application/json"), nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var id string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&id)
	}))
	name := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id))
	repairBytes(t, name, raw.Bytes())
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	deadline := time.Now().Add(time.Minute)
	for {
		code, _, body := rssProofExchange(t, g, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil)
		if code == 200 {
			if !bytes.Contains(body, []byte("/asset/"+id+`"`)) {
				t.Fatal("JSON transcript missing")
			}
			break
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatal("feed", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
	req, e := http.NewRequest("GET", g.server.URL+"/archive/"+testPodcastID+"/asset/"+id, nil)
	catMust(t, e)
	req.SetBasicAuth(cred.user, cred.secret)
	res, e := g.server.Client().Do(req)
	catMust(t, e)
	got, e := io.ReadAll(io.LimitReader(res.Body, int64(raw.Len())+1<<20))
	catMust(t, e)
	catMust(t, res.Body.Close())
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" || bytes.Contains(got, []byte("private unused field")) {
		t.Fatal("unsafe JSON projection", res.StatusCode)
	}
	var doc podcastTranscript
	catMust(t, json.Unmarshal(got, &doc))
	if doc.Version != "1.0.0" || len(doc.Segments) != count {
		t.Fatal("truncated JSON projection")
	}
	for i, s := range doc.Segments {
		if s.Start == nil || s.End == nil || *s.Start != float64(i) || *s.End != float64(i+1) || s.Speaker != "Narrator" || s.Body != text {
			t.Fatal("changed segment", i)
		}
	}
	repairBytes(t, name, raw.Bytes())
}

func TestLargeStructuredProjectionRejectsIncomplete(t *testing.T) {
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"synthetic-private-marker"}}
	for _, tc := range []struct{ name, kind, raw string }{
		{"trailing", "transcript", `{"version":"1.0.0","segments":[{"startTime":0,"endTime":1,"body":"ok"}]}x`},
		{"duplicate-array", "transcript", `{"version":"1.0.0","segments":[{"startTime":0,"endTime":1,"body":"ok"}],"segments":[{"startTime":1,"endTime":2,"body":"more"}]}`},
		{"late-negative-time", "transcript", `{"version":"1.0.0","segments":[{"startTime":0,"endTime":1,"body":"ok"},{"startTime":-1,"endTime":2,"body":"bad"}]}`},
		{"late-private-version", "chapters", `{"chapters":[{"startTime":0,"title":"ok"}],"version":"synthetic-private-marker"}`},
		{"missing-start", "chapters", `{"chapters":[{"startTime":0,"title":"ok"},{"title":"missing"}],"version":"1.2.0"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "doc")
			catMust(t, os.WriteFile(path, []byte(tc.raw), 0600))
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			v := companionFilePresentation{f: &intentFile{file: f, size: int64(len(tc.raw))}, kind: tc.kind, meta: meta}
			d := &rssDelivery{}
			if e = d.projectLargeJSON(t.Context(), v, io.Discard, d.origin+"/archive/"+v.podcast); !errors.Is(e, errMediaHeld) {
				t.Fatal("incomplete document qualified", e)
			}
		})
	}
}

// A server can be the sole publisher of encoding information. Retain the
// exact original and its interpretation separately from the feed declaration.
func TestHTTPOnlyCompanionEncoding(t *testing.T) {
	ctx := t.Context()
	r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
	config, e := os.Readlink(anchorDir(r.config))
	catMust(t, e)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
	text := "Synthetic transcript. Grüße, déjà vu.\n"
	original := encodedTranscriptFixture(t, text, "ISO-8859-1")
	contentType := "text/plain; charset=ISO-8859-1; synthetic=ignored"
	etag := `"first"`
	status := http.StatusOK
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		resp := syntheticResponse(req, original, contentType)
		resp.StatusCode = status
		resp.Header.Set("ETag", etag)
		if status == 304 {
			resp = syntheticResponse(req, nil, contentType)
			resp.StatusCode = status
			resp.Header.Set("ETag", etag)
		}
		return resp, nil
	})
	acquire := func() {
		t.Helper()
		done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		if done {
			t.Fatal("no work")
		}
	}
	due := func() {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0`)
			return e
		}))
	}
	check := func(r *archiveRoots, encoding string) string {
		t.Helper()
		var id, declared, assetMIME, interpreted, hash string
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT a.asset_id,d.mime,a.mime,m.mime,a.sha256 FROM companion_declarations d JOIN companion_assets a ON a.asset_id=d.current_id JOIN companion_representation_mimes m ON m.asset_id=a.asset_id WHERE a.storage_kind='file'`).Scan(&id, &declared, &assetMIME, &interpreted, &hash)
		}))
		b := testCompanionOriginal(t, r, id)
		if declared != "text/plain" || assetMIME != declared || interpreted != "text/plain; charset="+encoding || hash != catalogueDigest(original) || !bytes.Equal(b, original) {
			t.Fatal("encoding evidence or original changed", declared, assetMIME, interpreted)
		}
		return id
	}
	acquire()
	first := check(r, "iso-8859-1")
	due()
	status = 304
	contentType = ""
	acquire()
	if check(r, "iso-8859-1") != first {
		t.Fatal("304 changed evidence")
	}
	due()
	contentType = "text/plain; charset=windows-1252"
	if _, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media)); !errors.Is(e, errOutboundFetch) {
		t.Fatal("304 accepted changed interpretation", e)
	}
	if check(r, "iso-8859-1") != first {
		t.Fatal("304 rewrote original evidence")
	}
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		var etag string
		if e := q.QueryRowContext(ctx, `SELECT etag FROM companion_declarations`).Scan(&etag); e != nil {
			return e
		}
		if etag != "" {
			t.Fatal("ambiguous validator retained")
		}
		return nil
	}))
	// Different explicit interpretation of identical original bytes is an immutable
	// new version, not a rewrite or silent reuse of the old encoding evidence.
	due()
	status = 200
	contentType = "text/plain; charset=windows-1252"
	etag = `"second"`
	acquire()
	second := check(r, "windows-1252")
	if second == first {
		t.Fatal("new interpretation lost")
	}
	due()
	acquire()
	if check(r, "windows-1252") != second {
		t.Fatal("duplicate original")
	}
	catalogueCount(t, r.catalogue, "companion_assets", 2)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, feed := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || !bytes.Contains(feed, []byte("/asset/"+second+`"`)) || bytes.Contains(feed, []byte("/asset/"+first+`"`)) {
		t.Fatal("current representation not selected", code)
	}
	for _, id := range []string{first, second} {
		code, hdr, got := g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
		if code != 200 || hdr.Get("Content-Type") != "text/plain; charset=utf-8" || string(got) != text {
			t.Fatal("bad interpretation", code, string(got))
		}
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
	g.server.Close()
	g.delivery.stopAndWait()
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		if check(rest, "windows-1252") != second {
			t.Fatal("restored wrong interpretation")
		}
		catalogueCount(t, rest.catalogue, "companion_representation_mimes", 2)
		catMust(t, rest.catalogue.fullIntegrity(ctx))
		catMust(t, rest.Close())
	}
}

func TestHTTPOnlyCompanionEncodingConflicts(t *testing.T) {
	for _, tc := range []struct {
		declared, response string
		bad                bool
		want               string
	}{
		{"text/plain", "text/plain; charset=windows-1252", false, "text/plain; charset=windows-1252"},
		{"text/plain; charset=utf-16", "text/plain; charset=utf-16le", false, "text/plain; charset=utf-16le"},
		{"text/plain; charset=utf-16be", "text/plain; charset=utf-16le", true, ""},
		{"text/plain", "text/plain; charset=unknown", true, ""},
		{"text/plain; charset=cp1252", "text/plain; charset=windows-1252", false, ""},
		{"text/plain", "application/octet-stream; charset=windows-1252", false, ""},
		{"text/plain", "text/plain; charset=windows-1252; arbitrary=ignored", false, "text/plain; charset=windows-1252"},
		// SubRip declared with the podcast namespace's application/srt.
		{"application/srt", "application/x-subrip", false, ""},
		{"application/srt", "text/srt", false, ""},
		{"application/x-subrip", "application/srt; charset=windows-1252", false, "application/x-subrip; charset=windows-1252"},
		{"application/srt", "text/vtt", true, ""},
	} {
		got, e := transcriptResponseMIME(tc.declared, tc.response)
		if (e != nil) != tc.bad || got != tc.want {
			t.Fatal(tc, got, e)
		}
	}
}

func TestHTTPOnlyCompanionFileJournalRecovery(t *testing.T) {
	ctx := t.Context()
	for _, step := range []string{"companion-prepared", "companion-published"} {
		t.Run(step, func(t *testing.T) {
			r, media := companionPendingFixture(t, `<podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/>`)
			config, e := os.Readlink(anchorDir(r.config))
			catMust(t, e)
			cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", PollInterval: time.Hour}
			unit := encodedTranscriptFixture(t, "Synthetic transcript. Grüße, déjà vu.\n", "ISO-8859-1")
			original := bytes.Repeat(unit, int(maxCompanionBytes)/len(unit)+1)
			var a companionAsset
			a.podcast = testPodcastID
			var p feedControl
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var e error
				p, e = loadFeedControl(ctx, q, a.podcast)
				if e != nil {
					return e
				}
				return q.QueryRowContext(ctx, `SELECT declaration_id,coalesce(episode_id,''),kind,locator,mime,language,coalesce(parent_id,''),source_generation,generation FROM companion_declarations`).Scan(&a.id, &a.episode, &a.kind, &a.locator, &a.mime, &a.language, &a.parent, &a.source, &a.generation)
			}))
			a.representation, e = transcriptResponseMIME(a.mime, "text/plain; charset=iso-8859-1")
			catMust(t, e)
			interrupted := errors.New("synthetic interruption")
			e = retainCompanionFile(ctx, r, a, p, a.locator, bytes.NewReader(original), int64(len(original)), nil, FeedValidators{}, func(s string) error {
				if s == step {
					return interrupted
				}
				return nil
			})
			if !errors.Is(e, interrupted) {
				t.Fatal(e)
			}
			v, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			if v.representation != a.representation {
				t.Fatal("journal lost interpretation")
			}
			catMust(t, r.Close())
			for range 2 {
				r, e = acquireArchiveRoots(ctx, config, media, false)
				catMust(t, e)
				catMust(t, recoverAcquisitions(ctx, r))
				catalogueCount(t, r.catalogue, "companion_intent_mimes", 0)
				catalogueCount(t, r.catalogue, "companion_representation_mimes", 1)
				catMust(t, r.catalogue.fullIntegrity(ctx))
				repairBytes(t, filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(v.asset)), original)
				catMust(t, r.Close())
			}
			backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
			catMust(t, backupArchive(ctx, cfg, backup, false))
			for _, logical := range []bool{false, true} {
				target := emptyRestoreTargets(t, cfg)
				catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
				rest, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
				catMust(t, e)
				catMust(t, rest.catalogue.read(ctx, func(q *sql.Conn) error {
					var mime string
					if e := q.QueryRowContext(ctx, `SELECT mime FROM companion_representation_mimes WHERE asset_id=?`, v.asset).Scan(&mime); e != nil {
						return e
					}
					if mime != a.representation {
						t.Fatal("restored wrong interpretation")
					}
					return nil
				}))
				repairBytes(t, filepath.Join(target.MediaDir, archivePrivate, protectedFolder(testPodcastID), companionFilename(v.asset)), original)
				catMust(t, rest.Close())
			}
		})
	}
}

// Podcasting 2.0 feeds commonly declare SubRip captions as application/srt;
// they are qualified and delivered as application/x-subrip like other SRT.
func TestApplicationSRTTranscriptDeclaration(t *testing.T) {
	ctx, closeScope := withMetadataScope(t.Context())
	defer closeScope()
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"synthetic-private-marker"}}
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{"1\n00:00:00,600 --> 00:00:07,219\nOrdinary synthetic caption, episode 280!\n\n2\n00:00:07,219 --> 00:00:09,000\nMore.\n", true},
		{"1\n00:00:00,000 --> 00:00:01,000\nsynthetic-private-marker\n", false},
	} {
		got, typ, e := projectSmallCompanion(ctx, nil, testPodcastID, "id", "", false, companionAsset{kind: "transcript", mime: "application/srt", body: []byte(tc.body)}, meta)
		if (e == nil) != tc.ok || tc.ok && (typ != "application/x-subrip" || string(got) != tc.body) {
			t.Fatalf("%q: %q %v", typ, got, e)
		}
	}
	if validTranscriptRepresentation("application/srt") || !validTranscriptRepresentation("application/x-subrip") {
		t.Fatal("unregistered SubRip type recorded as a representation")
	}
}
