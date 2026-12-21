package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMediaDeclaration(t *testing.T) {
	for _, tc := range []struct {
		mime   string
		want   mediaFamily
		reject bool
	}{
		{"", mediaGeneric, false}, {"binary/octet-stream", mediaGeneric, false}, {"application/octet-stream", mediaGeneric, false},
		{"Audio/X-MP3; charset=binary", mediaMP3, false}, {"audio/mpeg3", mediaMP3, false},
		{"video/mp4", mediaMP4, false}, {"audio/x-m4a", mediaMP4, false}, {"audio/flac", mediaFLAC, false}, {"audio/x-flac", mediaFLAC, false},
		{"application/ogg", mediaOgg, false}, {"audio/opus", mediaOpus, false}, {"audio/vorbis", mediaVorbis, false},
		{"audio/x-unknown-synthetic", mediaGeneric, false}, {"text/html", mediaGeneric, true}, {"audio/aac", mediaAAC, false}, {"audio/mpeg, audio/flac", mediaGeneric, true},
	} {
		t.Run(tc.mime, func(t *testing.T) {
			h := http.Header{}
			if tc.mime != "" {
				h.Set("Content-Type", tc.mime)
			}
			got, e := declaredMediaType(h)
			if (e != nil) != tc.reject || got != tc.want {
				t.Fatalf("declaration %q: %v, %v", tc.mime, got, e)
			}
		})
	}
	for _, tc := range []struct {
		h    http.Header
		want error
	}{
		{http.Header{"Content-Type": {"audio/mpeg", "audio/mpeg"}}, errMediaType},
		{http.Header{"Content-Range": {"bytes 0-9/100"}}, errMediaRange},
		{http.Header{"Content-Range": {""}}, errMediaRange},
		{http.Header{"Content-Encoding": {"identity", "gzip"}}, errMediaEncoding},
		{http.Header{"Content-Encoding": {"gzip"}}, errMediaEncoding},
		{http.Header{"Content-Encoding": {"identity, identity"}}, errMediaEncoding},
	} {
		if _, e := mediaResponseDeclaration(&http.Response{StatusCode: 200, Header: tc.h}); !errors.Is(e, tc.want) {
			t.Fatalf("expected %v, got %v", tc.want, e)
		}
	}
}

func TestAmbiguousStandardEnclosures(t *testing.T) {
	prefix := `<rss xmlns:ext="urn:example"><channel><item><guid>synthetic</guid>`
	suffix := `</item></channel></rss>`
	one := `<enclosure url="https://example.invalid/one" length="42" type="audio/mpeg"/>`
	other := `<enclosure url="https://example.invalid/two" length="42" type="audio/mpeg"/>`
	extension := `<ext:enclosure url="https://example.invalid/alternate"/>`
	// Distinct standard enclosures: the first is the publisher's primary,
	// every declaration is retained privately.
	f, e := ParseFeed([]byte(prefix + one + other + suffix))
	catMust(t, e)
	if item := f.Channel.Items[0]; item.Enclosure.URL != "https://example.invalid/one" || !strings.Contains(item.StandardEnclosuresJSON, "/two") {
		t.Fatalf("distinct enclosures: %+v", item)
	}
	if _, e := ParseFeed([]byte(prefix + `<enclosure url="relative/one"/>` + other + suffix)); !errors.Is(e, errAmbiguousEnclosure) {
		t.Fatalf("unusable first enclosure replaced: %v", e)
	}
	for _, input := range []string{one + one, one + extension, extension + one} {
		f, e := ParseFeed([]byte(prefix + input + suffix))
		catMust(t, e)
		if f.Channel.Items[0].Enclosure.URL != "https://example.invalid/one" {
			t.Fatal("wrong standard enclosure")
		}
	}
}

// Actual HTTP transfer framing, through a disposable native archive. The
// loopback transport is test-only; production outbound policy is unchanged.
func TestMediaHTTPAdmissionNative(t *testing.T) {
	raw, e := os.ReadFile("testdata/episode.mp3")
	catMust(t, e)
	for _, tc := range []struct {
		name, mime, contentRange string
		status                   int
		truncate                 bool
		want                     string
	}{
		{name: "alias", mime: "audio/x-mp3", status: 200},
		{name: "generic", mime: "binary/octet-stream", status: 200},
		{name: "contradiction", mime: "audio/flac", status: 200, want: "unsupported-content-type"},
		{name: "range", mime: "audio/mpeg", contentRange: "bytes 0-416/1000", status: 200, want: "unexpected-content-range"},
		{name: "partial", mime: "audio/mpeg", status: 206, want: "http-status"},
		{name: "truncated", mime: "audio/mpeg", status: 200, truncate: true, want: "incomplete-response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", tc.mime)
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
				w.WriteHeader(tc.status)
				data := raw
				if tc.truncate {
					data = data[:100]
				}
				_, _ = w.Write(data)
			}))
			defer server.Close()
			// Use the actual HTTP client via a fixture adapter, without altering the
			// persisted accepted synthetic locator or production SSRF policy.
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return server.Client().Get(server.URL) })
			e = ingestCatalogueEpisode(ctx, r, client, j)
			if tc.want == "" {
				catMust(t, e)
			} else if failureReason(e) != tc.want {
				t.Fatalf("expected %s, got %s (%v)", tc.want, failureReason(e), e)
			}
			var phase, code string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT phase,coalesce(error_code,'') FROM episodes WHERE episode_id=?`, j.id).Scan(&phase, &code)
			}))
			switch tc.want {
			case "":
				if phase != "archived" {
					t.Fatal(phase)
				}
			case "unsupported-content-type", "unexpected-content-range":
				if phase != "held" || code != tc.want {
					t.Fatalf("phase=%s reason=%s", phase, code)
				}
			default:
				if phase != "pending" || code != "" {
					t.Fatalf("transient response became %s/%s", phase, code)
				}
			}
			catalogueCount(t, r.catalogue, "intents", 0)
		})
	}
}

func TestEffectiveRedirectCredentialClassification(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 1)
	const sentinel = "SyntheticRedirectCredential123"
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	j.ep.Title = "Visible " + sentinel
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		effective, _ := http.NewRequest("GET", "https://redirect.example.invalid/audio?token="+sentinel, nil)
		return &http.Response{StatusCode: 200, Request: effective, Header: http.Header{"Content-Type": {"audio/mpeg"}}, ContentLength: int64(len(raw)), Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	var name string
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
	}))
	final, e := os.ReadFile(filepath.Join(media, j.folder, name))
	catMust(t, e)
	if bytes.Contains(bytes.ToLower([]byte(name)), bytes.ToLower([]byte(sentinel))) || bytes.Contains(final, []byte(sentinel)) {
		t.Fatal("redirect credential propagated")
	}
}

func TestUnrecognizedAudioDiagnostic(t *testing.T) {
	p := filepath.Join(t.TempDir(), "synthetic.bin")
	catMust(t, os.WriteFile(p, []byte("unrecognized synthetic representation"), 0600))
	f, e := os.Open(p)
	catMust(t, e)
	defer f.Close()
	st, e := f.Stat()
	catMust(t, e)
	_, e = inspectCatalogueMedia(t.Context(), f, st.Size(), mediaGeneric, catalogueJob{})
	if !errors.Is(e, errMediaHeld) || failureReason(e) != "unrecognized-audio-format" {
		t.Fatalf("unexpected classification: %v", e)
	}
	_, e = inspectCatalogueMedia(t.Context(), f, st.Size(), mediaMP3, catalogueJob{})
	if !errors.Is(e, errMediaHeld) || failureReason(e) != "unqualified-media" {
		t.Fatalf("unexpected declared MP3 classification: %v", e)
	}
}

func TestTruncatedAndUnqualifiedMediaNeverPublished(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		payload    []byte
	}{
		{"invalid-tag", "audio/mpeg", []byte("ID3\x04\x00\x00\x7f\x7f\x7f\x7fnot audio")},
		{"invalid-mp4", "audio/mp4", []byte("not qualified audio")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("invalid", "Invalid", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio")
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, tc.payload, tc.mime), nil
			})
			if e = ingestCatalogueEpisode(ctx, r, client, j); e == nil {
				t.Fatal("invalid media accepted")
			}
			catalogueCount(t, r.catalogue, "intents", 0)
			catalogueCount(t, r.catalogue, "path_claims", 0)
			catalogueCount(t, r.catalogue, "protected_originals", 0)
			for _, path := range []string{filepath.Join(media, "Example"), filepath.Join(media, archivePrivate, archiveStaging)} {
				entries, e := os.ReadDir(path)
				catMust(t, e)
				if len(entries) != 0 {
					t.Fatal("unexpected final/staging bytes")
				}
			}
		})
	}
}
