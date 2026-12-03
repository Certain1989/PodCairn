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
	const vttHeader = "WEBVTT\n\n"
	const vttRegion = "REGION\nid:main\nwidth:80%\nlines:3\nregionanchor:0%,100%\nviewportanchor:10%,90%\nscroll:up\n\n"
	line := strings.Repeat("Ordinary synthetic caption with Grüße. ", 110)
	for _, v := range []struct {
		typ, format, separator string
		encoded                bool
	}{{"application/x-subrip", "srt", ",", true}, {"text/vtt", "webvtt", ".", false}} {
		t.Run(v.format, func(t *testing.T) {
			var text strings.Builder
			if v.format == "webvtt" {
				text.WriteString(vttHeader + vttRegion)
			}
			stamp := func(i int) string { return fmt.Sprintf("%02d:%02d:%02d%s000", i/3600, i/60%60, i%60, v.separator) }
			for i := range count {
				if v.format == "webvtt" {
					fmt.Fprintf(&text, "%d\n%s --> %s region:main\n<v Narrator><lang en><c.emphasis>%s</c></lang></v>\n\n", i+1, stamp(i), stamp(i+1), line)
				} else {
					fmt.Fprintf(&text, "%d\n%s --> %s\n%s\n\n", i+1, stamp(i), stamp(i+1), line)
				}
			}
			raw := []byte(text.String())
			check := filepath.Join(t.TempDir(), "caption."+v.format)
			// FFmpeg 6.1's WebVTT demuxer stops on a REGION block, before
			// reading any cues. For its independent packet-count check only,
			// omit that known synthetic declaration. Every cue (including its
			// identifier, timestamps, settings and annotated text) is unchanged.
			// The full original, including REGION, must still be archived and
			// returned byte-for-byte; semantic region checks are separate.
			probeBytes := raw
			if v.format == "webvtt" {
				probeBytes = []byte(vttHeader + text.String()[len(vttHeader+vttRegion):])
			}
			catMust(t, os.WriteFile(check, probeBytes, 0600))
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
	text.WriteString(`<span hidden>Hidden marker A<b>Hidden child</b></span><div style="display:none">Hidden marker B</div><x:span xmlns:x="urn:synthetic">Hidden marker C</x:span><script>hidden script</script></body></html>`)
	original := []byte(text.String())
	got, typ := fetchLargeStructuredTranscript(t, "text/html", "text/html; charset=utf-8", original)
	if typ != "text/plain; charset=utf-8" || bytes.ContainsAny(got, "<>") || bytes.Contains(got, []byte("hidden script")) || bytes.Contains(got, []byte("Hidden marker")) || bytes.Contains(got, []byte("Hidden child")) || bytes.Contains(got, []byte("https:")) || bytes.Count(got, []byte(line+"& meaningful label")) != count {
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

func TestSubtitleSemanticQualification(t *testing.T) {
	ctx := context.Background()
	m := &PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"boundary-private-value"}}
	for _, tc := range []struct {
		name, typ, text string
		valid           bool
	}{
		{"vtt-settings", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.001 line:50%,start position:20%,line-left size:90% align:start\n<b>Ordinary</b> &amp; readable.\n\n", true},
		{"vtt-annotation", "text/vtt", "WEBVTT\n\nREGION\nid:main\nwidth:80%\nlines:3\nregionanchor:0%,100%\nviewportanchor:10%,90%\nscroll:up\n\n00:00.000 --> 00:01.000 region:main\n<v Narrator><lang en><c.emphasis>Ordinary<00:00.500> words.</c></lang></v>\n", true},
		{"private-annotation", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\n<v boundary&#45;private&#45;value>Ordinary.</v>\n", false},
		{"timestamp-outside", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\nOrdinary<00:01.500> words.\n", false},
		{"timestamp-reversed", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\nOrdinary<00:00.800> words<00:00.200>.\n", false},
		{"undefined-region", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000 region:missing\nOrdinary.\n", false},
		{"invalid-region", "text/vtt", "WEBVTT\n\nREGION\nid:main\nwidth:101%\n\n00:00.000 --> 00:01.000 region:main\nOrdinary.\n", false},
		{"srt-vtt-annotation", "application/x-subrip", "1\n00:00:00,000 --> 00:00:01,000\n<v Narrator>Ordinary.</v>\n", false},
		{"srt-markup", "application/x-subrip", "1\r\n00:00:00,000 --> 00:00:01,001\r\n<i>Ordinary caption.</i>\r\n\r\n", true},
		{"bad-components", "text/vtt", "WEBVTT\n\n00:60.000 --> 01:01.000\nInvalid.\n", false},
		{"bad-position", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000 position:101%\nInvalid.\n", false},
		{"bad-setting", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000 line:word\nInvalid.\n", false},
		{"bad-final-cue", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\nValid.\n\n00:02.000 --> 00:03.000\n", false},
		{"entity-private", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\nboundary&#45;private&#45;value\n", false},
		{"markup-private", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\nboundary-<b>private</b>-value\n", false},
		{"active-markup", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\n<a href=\"https://example.org\">Unsafe</a>\n", false},
		{"unbalanced", "text/vtt", "WEBVTT\n\n00:00.000 --> 00:01.000\n<b>Invalid.\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			e := projectSubtitle(ctx, m, tc.typ, strings.NewReader(tc.text), &out)
			if (e == nil) != tc.valid {
				t.Fatalf("valid=%v error=%v", tc.valid, e)
			}
			if tc.valid && out.String() != tc.text {
				t.Fatal("qualified cue changed")
			}
		})
	}
}

func TestTranscriptTokenWindowParity(t *testing.T) {
	ctx := context.Background()
	meta := &PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: []string{"boundary-private-value", "secret phrase"}, privateNoteURLs: map[string]bool{"example.invalid/private": true}}
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"percentage", "50% of listeners agree.", true},
		{"public-link", "See https://example.org/articles/ordinary.", true},
		{"benign-escape", "See https://example.org/articles/ordinary%20words.", true},
		{"mixed-escapes", "50% and boundary%2dprivate%2dvalue", false},
		{"double-escape", "50% and boundary%252dprivate%252dvalue", false},
		{"cross-word", "secret phrase", false},
		{"private-url", "https://example.invalid/private", false},
		{"credential-link", "https://example.org/article?token=synthetic", false},
		{"malformed-url", "https://example.org/path%xy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The token begins near the actual 64 KiB proof chunk boundary and
			// arrives in small fragments; no partial URL may authorize delivery.
			prefix := strings.Repeat("ordinary words ", (64<<10)/len("ordinary words ")-1) + "near "
			input := prefix + tc.value + " ordinary words.\n"
			var out bytes.Buffer
			overlap, check, e := largePlainTextPolicy(ctx, meta)
			catMust(t, e)
			w := transcriptWindowWriter{ctx: ctx, overlap: overlap, check: check, dst: &out, tokenAware: true}
			for i := 0; i < len(input) && e == nil; i += 7 {
				_, e = w.Write([]byte(input[i:min(i+7, len(input))]))
			}
			if e == nil {
				e = w.finish()
			}
			if (e == nil) != tc.valid {
				t.Fatalf("valid=%v error=%v", tc.valid, e)
			}
			if tc.valid && out.String() != input {
				t.Fatal("text changed")
			}
		})
	}
}

// Cancellation must be respected even when the small-text parser can take
// its no-markup fast path. For large encoded HTML, cancellation after output
// starts must terminate and join the private projection worker.
func TestHTMLProjectionCancellation(t *testing.T) {
	meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, body := range []string{"ordinary plain text", "<p>ordinary markup</p>"} {
		if out, e := publisherPlainText(ctx, []byte(body), 1024, 1024); out != "" || !errors.Is(e, context.Canceled) {
			t.Fatal("cancelled plaintext projection", e)
		}
		if out, e := publisherNoteHTML(&passthroughMetadata{ctx: ctx, meta: &meta}, []byte(body)); out != "" || !errors.Is(e, context.Canceled) {
			t.Fatal("cancelled rich projection", e)
		}
	}
	body := strings.Repeat("<p>Ordinary synthetic transcript.</p>", 10000)
	for _, encoding := range []string{"utf-8", "utf-16le"} {
		t.Run(encoding, func(t *testing.T) {
			raw := []byte(body)
			if encoding != "utf-8" {
				raw = encodedTranscriptFixture(t, body, "UTF-16LE")
			}
			path := filepath.Join(t.TempDir(), "original")
			catMust(t, os.WriteFile(path, raw, 0600))
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dst := &cancelProjectionWriter{cancel: cancel}
			v := companionFilePresentation{f: &intentFile{file: f, size: int64(len(raw))}, typ: "text/html", encoding: encoding, meta: meta}
			if e = projectLargeHTML(ctx, v, dst); !errors.Is(e, context.Canceled) || dst.written == 0 {
				t.Fatal("large projection did not cancel after writing", e, dst.written)
			}
			repairBytes(t, path, raw)
		})
	}
}

type cancelProjectionWriter struct {
	cancel  context.CancelFunc
	written int
}

func (w *cancelProjectionWriter) Write(b []byte) (int, error) {
	w.written += len(b)
	w.cancel()
	return len(b), nil
}
