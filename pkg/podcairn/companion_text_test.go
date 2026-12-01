package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/feed.xml", cred, nil, nil)
	if code != 200 || bytes.Contains(body, []byte("/asset/"+id+`"`)) {
		t.Fatal("untransformed large encoded body advertised", code)
	}
	code, _, _ = g.exchange(t, "GET", "/archive/"+testPodcastID+"/asset/"+id, cred, nil, nil)
	if code != 404 {
		t.Fatal("unqualified original exposed", code)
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
