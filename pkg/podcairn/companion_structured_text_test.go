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

func fetchLargeStructuredTranscript(t *testing.T, typ, header string, original []byte) ([]byte, string) {
	t.Helper()
	ctx := context.Background()
	if int64(len(original)) <= maxCompanionBytes {
		t.Fatal("fixture too small")
	}
	r, media := companionPendingFixture(t, fmt.Sprintf(`<podcast:transcript url="https://example.invalid/transcript" type="%s"/>`, typ))
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/audio.mp3" {
			return syntheticResponse(req, audio, "audio/mpeg"), nil
		}
		return syntheticResponse(req, original, header), nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var id, hash string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256 FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id`).Scan(&id, &hash)
	}))
	if hash != catalogueDigest(original) {
		t.Fatal("wrong original hash")
	}
	name := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(id))
	repairBytes(t, name, original)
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
				t.Fatal("qualified transcript missing")
			}
			break
		}
		if code != 503 || time.Now().After(deadline) {
			t.Fatal("feed", code)
		}
		time.Sleep(250 * time.Millisecond)
	}
	route := "/archive/" + testPodcastID + "/asset/" + id
	req, e := http.NewRequest("GET", g.server.URL+route, nil)
	catMust(t, e)
	req.SetBasicAuth(cred.user, cred.secret)
	// Projection has a 25-second server proof budget, plus authentication
	// and response transfer. Do not cut it short with the ordinary 15s
	// management test client deadline. Production deadlines are unchanged.
	tlsClient := *g.server.Client()
	tlsClient.Timeout = 40 * time.Second
	res, e := tlsClient.Do(req)
	catMust(t, e)
	got, e := io.ReadAll(io.LimitReader(res.Body, 3*int64(len(original))+1))
	catMust(t, e)
	catMust(t, res.Body.Close())
	if res.StatusCode != 200 || res.Header.Get("ETag") != `"`+catalogueDigest(got)+`"` {
		t.Fatal("invalid projection", res.StatusCode)
	}
	code, hdr, part := g.exchangeWithin(t, "GET", route, cred, http.Header{"Range": {"bytes=65530-65600"}}, nil, 40*time.Second)
	if code != 206 || hdr.Get("ETag") != res.Header.Get("ETag") || !bytes.Equal(part, got[65530:65601]) {
		t.Fatal("projection range", code)
	}
	repairBytes(t, name, original)
	g.action(t, path, "revoke", cred.user, 303)
	code, _, _ = g.exchange(t, "GET", route, cred, nil, nil)
	if code != 401 {
		t.Fatal("revoked grant accepted", code)
	}
	return got, res.Header.Get("Content-Type")
}

func TestLargeSubtitleTranscriptsNative(t *testing.T) {
	const count = 2800
	line := strings.Repeat("Ordinary synthetic caption with Grüße. ", 110)
	for _, v := range []struct {
		typ, format, separator string
		encoded                bool
	}{{"application/x-subrip", "srt", ",", true}, {"text/vtt", "webvtt", ".", false}} {
		t.Run(v.format, func(t *testing.T) {
			var text strings.Builder
			if v.format == "webvtt" {
				text.WriteString("WEBVTT\n\n")
			}
			stamp := func(i int) string { return fmt.Sprintf("%02d:%02d:%02d%s000", i/3600, i/60%60, i%60, v.separator) }
			for i := range count {
				fmt.Fprintf(&text, "%d\n%s --> %s\n%s\n\n", i+1, stamp(i), stamp(i+1), line)
			}
			raw := []byte(text.String())
			check := filepath.Join(t.TempDir(), "caption."+v.format)
			catMust(t, os.WriteFile(check, raw, 0600))
			packets := strings.TrimSpace(string(mediaTool(t, "ffprobe", "-v", "error", "-f", v.format, "-count_packets", "-select_streams", "s:0", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", check)))
			if packets != fmt.Sprint(count) {
				t.Fatal("independent subtitle count", packets)
			}
			original, header := raw, v.typ
			if v.encoded {
				original = encodedTranscriptFixture(t, text.String(), "UTF-16LE")
				header += "; charset=utf-16le"
			}
			got, typ := fetchLargeStructuredTranscript(t, v.typ, header, original)
			if typ != v.typ || !bytes.Equal(got, raw) {
				t.Fatal("subtitle projection changed cues", typ, len(got), len(raw))
			}
		})
	}
}

func TestLargeHTMLTranscriptNative(t *testing.T) {
	const count = 2800
	line := strings.Repeat("Ordinary synthetic transcript with Grüße. ", 110)
	var text strings.Builder
	text.WriteString(`<!doctype html><html><head><title>Hidden title</title></head><body>`)
	for range count {
		fmt.Fprintf(&text, `<p>%s&amp; <a href="https://example.invalid/private">meaningful label</a></p>`, line)
	}
	text.WriteString(`<script>hidden script</script></body></html>`)
	original := []byte(text.String())
	got, typ := fetchLargeStructuredTranscript(t, "text/html", "text/html; charset=utf-8", original)
	if typ != "text/plain; charset=utf-8" || bytes.ContainsAny(got, "<>") || bytes.Contains(got, []byte("hidden script")) || bytes.Contains(got, []byte("https:")) || bytes.Count(got, []byte(line+"& meaningful label")) != count {
		t.Fatal("incomplete or unsafe HTML projection", typ, len(got))
	}
}

func TestLargeEncodedJSONTranscriptNative(t *testing.T) {
	const count = 1500
	text := strings.Repeat("Synthetic multilingual transcript. Grüße. ", 110)
	var raw strings.Builder
	raw.WriteString(`{"segments":[`)
	for i := range count {
		if i != 0 {
			raw.WriteByte(',')
		}
		fmt.Fprintf(&raw, `{"startTime":%d,"endTime":%d,"body":%q,"speaker":"Narrator"}`, i, i+1, text)
	}
	raw.WriteString(`],"version":"1.0.0"}`)
	if !json.Valid([]byte(raw.String())) {
		t.Fatal("invalid fixture")
	}
	original := encodedTranscriptFixture(t, raw.String(), "UTF-16BE")
	got, typ := fetchLargeStructuredTranscript(t, "application/json", "application/json; charset=utf-16be", original)
	var doc podcastTranscript
	catMust(t, json.Unmarshal(got, &doc))
	if typ != "application/json" || doc.Version != "1.0.0" || len(doc.Segments) != count {
		t.Fatal("encoded JSON projection incomplete")
	}
	for i, s := range doc.Segments {
		if s.Start == nil || s.End == nil || *s.Start != float64(i) || *s.End != float64(i+1) || s.Speaker != "Narrator" || s.Body != text {
			t.Fatal("changed segment", i)
		}
	}
}

func TestLargeNonJSONProjectionAdverse(t *testing.T) {
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"synthetic-private-marker"}}
	for _, tc := range []struct{ typ, body string }{{"text/vtt", "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nvisible\n\n<unsafe>"}, {"text/vtt", "WEBVTT\n\nnot --> timing\n"}, {"application/x-subrip", "1\n00:00:00,000 --> 00:00:01,000\nsynthetic-private-marker\n"}, {"text/html", "<p>visible</p><p>synthetic-<b>private</b>-marker</p>"}, {"text/html", "<p>" + strings.Repeat("a", 1<<20) + "</p>"}} {
		t.Run(tc.typ, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "original")
			catMust(t, os.WriteFile(path, []byte(tc.body), 0600))
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			v := companionFilePresentation{f: &intentFile{file: f, size: int64(len(tc.body))}, typ: tc.typ, encoding: "utf-8", meta: meta}
			if subtitleMIME(tc.typ) {
				e = projectLargeSubtitle(context.Background(), v, io.Discard)
			} else {
				e = projectLargeHTML(context.Background(), v, io.Discard)
			}
			if !errors.Is(e, errMediaHeld) {
				t.Fatal("unsafe projection qualified", e)
			}
		})
	}
}
