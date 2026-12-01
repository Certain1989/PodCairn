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
	ctx := context.Background()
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
		rows, e := q.QueryContext(ctx, `SELECT asset_id,locator,body,sha256 FROM companion_assets WHERE state='retained' AND kind='transcript'`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, loc, hash string
			var body []byte
			if e = rows.Scan(&id, &loc, &body, &hash); e != nil {
				return e
			}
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
	g.action(t, "/distribution", "enable", "", 303)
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
	ctx := context.Background()
	const line = "Ordinary synthetic transcript, Grüße, 世界, 😀.\n"
	unit := encodedTranscriptFixture(t, line, "UTF-16LE")
	original := append([]byte{0xff, 0xfe}, bytes.Repeat(unit, int(maxCompanionBytes)/len(unit)+2)...)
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
	decoded := mediaTool(t, "iconv", "-f", "UTF-16", "-t", "UTF-8", name)
	if !bytes.Equal(decoded, bytes.Repeat([]byte(line), int(maxCompanionBytes)/len(unit)+2)) {
		t.Fatal("independent decoder disagrees")
	}
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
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
	ctx := context.Background()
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e = scanCompanionText(ctx, f, 64, func(_ []byte) bool { cancel(); return false })
	if !errors.Is(e, context.Canceled) {
		t.Fatalf("interrupted proof became negative evidence: %v", e)
	}
	e = scanCompanionText(context.Background(), f, 64, func(_ []byte) bool { return false })
	if !errors.Is(e, errMediaHeld) {
		t.Fatalf("actual negative proof not held: %v", e)
	}
}

func TestLargeEncodedPresentationWindows(t *testing.T) {
	ctx := context.Background()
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
	ctx := context.Background()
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
	g.action(t, "/distribution", "enable", "", 303)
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
			if e = d.projectLargeJSON(context.Background(), v, io.Discard); !errors.Is(e, errMediaHeld) {
				t.Fatal("incomplete document qualified", e)
			}
		})
	}
}
