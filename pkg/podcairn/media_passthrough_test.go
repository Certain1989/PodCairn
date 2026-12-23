package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestInspectPlayablePassthrough(t *testing.T) {
	for _, tc := range []struct {
		name   string
		family mediaFamily
	}{{"audio.flac", mediaFLAC}, {"vorbis.ogg", mediaVorbis}, {"audio.opus", mediaOpus}, {"aac.m4a", mediaMP4}, {"alac.m4a", mediaMP4}, {"audio.m4b", mediaMP4}, {"chapters.m4b", mediaMP4}, {"chapters-cover.m4b", mediaMP4}, {"audio.mp4", mediaMP4}} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := os.Open("testdata/media/" + tc.name)
			catMust(t, e)
			defer f.Close()
			st, e := f.Stat()
			catMust(t, e)
			meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
			if tc.family == mediaFLAC {
				catMust(t, inspectFLAC(t.Context(), f, st.Size(), &meta))
			} else if tc.family == mediaMP4 {
				_, e := inspectMP4(t.Context(), f, st.Size(), &meta)
				catMust(t, e)
			} else {
				family, e := inspectOgg(t.Context(), f, st.Size(), &meta)
				catMust(t, e)
				if family != tc.family {
					t.Fatal(family)
				}
			}
			_ = decodedPCM(t, f.Name())
		})
	}
}

func TestNativePassthrough(t *testing.T) {
	for _, tc := range []struct{ name, mime, format string }{{"audio.flac", "audio/flac", "flac"}, {"vorbis.ogg", "application/ogg", "ogg"}, {"audio.opus", "audio/opus", "opus"}, {"aac.m4a", "audio/mp4", "m4a"}, {"alac.m4a", "audio/x-m4a", "m4a"}, {"audio.m4b", "audio/mp4", "m4b"}, {"chapters.m4b", "audio/mp4", "m4b"}, {"chapters-cover.m4b", "audio/mp4", "m4b"}, {"audio.mp4", "video/mp4", "mp4"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			path := filepath.Join("testdata/media", tc.name)
			raw, e := os.ReadFile(path)
			catMust(t, e)
			item := sampleItem("synthetic-passthrough", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/"+tc.name)
			item.Enclosure.Length = strconv.Itoa(len(raw))
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {tc.mime}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			var name, finalHash, phase, format string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.phase,e.format FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id WHERE e.episode_id=?`, j.id).Scan(&name, &finalHash, &phase, &format)
			}))
			out := filepath.Join(media, j.folder, name)
			final, e := os.ReadFile(out)
			catMust(t, e)
			if phase != "archived" || format != tc.format || filepath.Ext(name) != "."+tc.format || finalHash != catalogueDigest(raw) || !bytes.Equal(raw, final) {
				t.Fatal("invalid passthrough")
			}
			catalogueCount(t, r.catalogue, "intents", 0)
			if !bytes.Equal(decodedPCM(t, path), decodedPCM(t, out)) {
				t.Fatal("PCM mismatch")
			}
			if tc.name == "chapters-cover.m4b" {
				var probe struct {
					Chapters []struct {
						Start string            `json:"start_time"`
						End   string            `json:"end_time"`
						Tags  map[string]string `json:"tags"`
					} `json:"chapters"`
					Streams []struct {
						Codec       string         `json:"codec_name"`
						Width       int            `json:"width"`
						Height      int            `json:"height"`
						Disposition map[string]int `json:"disposition"`
					} `json:"streams"`
				}
				catMust(t, json.Unmarshal(mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-show_streams", "-of", "json", out), &probe))
				if len(probe.Chapters) != 2 || probe.Chapters[0].Start != "0.000000" || probe.Chapters[0].End != "1.500000" || probe.Chapters[1].Start != "1.500000" || probe.Chapters[1].End != "3.000000" || probe.Chapters[0].Tags["title"] != "First chapter" || probe.Chapters[1].Tags["title"] != "Second chapter" {
					t.Fatal("chapter metadata changed")
				}
				found := false
				for _, s := range probe.Streams {
					if s.Codec == "png" && s.Width == 16 && s.Height == 16 && s.Disposition["attached_pic"] == 1 {
						found = true
					}
				}
				if !found {
					t.Fatal("embedded cover lost")
				}
			}
		})
	}
}

func TestPassthroughUpstreamExactRepair(t *testing.T) {
	for _, tc := range []struct{ name, mime string }{{"aac.m4a", "audio/mp4"}, {"audio.flac", "audio/flac"}, {"vorbis.ogg", "audio/ogg"}, {"audio.opus", "audio/opus"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			raw, e := os.ReadFile("testdata/media/" + tc.name)
			catMust(t, e)
			item := sampleItem("synthetic-exact-repair", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/"+tc.name)
			item.Enclosure.Length = strconv.Itoa(len(raw))
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {tc.mime}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			var name string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
			}))
			path := filepath.Join(media, j.folder, name)
			catMust(t, os.Remove(path))
			p, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			if p.Candidate != catalogueDigest(raw) {
				t.Fatal("wrong exact candidate")
			}
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, p.Transaction, p.Token, p.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, path, raw)
			catalogueCount(t, r.catalogue, "intents", 0)
			catalogueCount(t, r.catalogue, "repair_history", 1)
		})
	}
}

func TestAdverseMediaNative(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		mutate     func([]byte) []byte
	}{
		{"plain.mp3", "audio/mpeg", func(b []byte) []byte { return append(b, "SYNTHETIC TRAILING BYTES"...) }},
		{"unsafe-cover.m4b", "audio/mp4", func(b []byte) []byte { return b }},
		{"aac.m4a", "audio/mp4", func(b []byte) []byte { return b[:len(b)-1] }},
		{"audio.flac", "audio/flac", func(b []byte) []byte { b[len(b)-1] ^= 1; return b }},
		{"vorbis.ogg", "audio/ogg", func(b []byte) []byte { b[len(b)-1] ^= 1; return b }},
		{"audio.opus", "audio/opus", func(b []byte) []byte { return b[:len(b)-1] }},
		{"audio.flac", "audio/flac", func(b []byte) []byte { return append(b, []byte("SYNTHETIC TRAILING BYTES")...) }},
		{"vorbis.ogg", "audio/ogg", func(b []byte) []byte { return append(b, []byte("SYNTHETIC TRAILING BYTES")...) }},
		{"audio.opus", "audio/opus", func(b []byte) []byte { return append(b, []byte("SYNTHETIC TRAILING BYTES")...) }},
		{"alac.m4a", "audio/mp4", func(b []byte) []byte { return append(b, []byte("SYNTHETIC TRAILING BYTES")...) }},
		{"aac.m4a", "audio/mp4", func(b []byte) []byte { return append(b, []byte("SYNTHETIC TRAILING BYTES")...) }},
		{"audio.flac", "audio/mpeg", func(b []byte) []byte { return b }},
		{"hybrid.wv.b64", "audio/wavpack", func(b []byte) []byte { b[len(b)-1] ^= 1; return b }},
		{"plain.mp3", "", func(b []byte) []byte { return append([]byte("SYNTHETIC LEADING BYTES"), b...) }},
		{"aac.m4a", "audio/mp4", func(b []byte) []byte { return bytes.Replace(b, []byte("Synthetic tone"), []byte("https://bad.xx"), 1) }},
	} {
		t.Run(tc.name+"/"+tc.mime, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			raw, e := os.ReadFile("testdata/media/" + tc.name)
			catMust(t, e)
			if strings.HasSuffix(tc.name, ".b64") {
				raw, e = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
				catMust(t, e)
			}
			raw = tc.mutate(raw)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {tc.mime}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			e = ingestCatalogueEpisode(ctx, r, client, j)
			// Structurally valid publisher material without a private value of
			// this feed (artwork text, a link title) is the publisher's own
			// disclosure and is delivered under the owner rule; every other
			// case here is invalid media and stays private.
			if tc.name == "unsafe-cover.m4b" || bytes.Contains(raw, []byte("https://bad.xx")) {
				catMust(t, e)
				v, err := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
				catMust(t, err)
				if v.protected {
					t.Fatal("publisher disclosure withheld")
				}
				repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
				return
			}
			// Recognizable audio is kept, but never delivered.
			catMust(t, e)
			requirePrivateOriginal(t, r, j.id)
			catalogueCount(t, r.catalogue, "intents", 0)
		})
	}
}
