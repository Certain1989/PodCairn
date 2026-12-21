package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPublisherMetadataNative(t *testing.T) {
	for _, tc := range []struct {
		file, mime string
		chapters   bool
	}{
		{"audio.flac", "audio/flac", true}, {"vorbis.ogg", "audio/ogg", true}, {"audio.opus", "audio/opus", true}, {"aac.m4a", "audio/mp4", false},
	} {
		t.Run(tc.file, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			input := filepath.Join(t.TempDir(), tc.file)
			notes := strings.Repeat("Ordinary synthetic discussion and show notes. ", 40) + "\nReferences at https://example.org/article"
			args := []string{"-v", "error", "-i", filepath.Join("testdata/media", tc.file), "-c", "copy", "-metadata", "description=" + notes}
			if tc.chapters {
				args = append(args, "-metadata", "CHAPTER001=00:00:00.000", "-metadata", "CHAPTER001NAME=First chapter", "-metadata", "CHAPTER002=00:00:01.500", "-metadata", "CHAPTER002NAME=Second chapter")
			} else {
				args = append(args, "-metadata", "show=Synthetic show", "-metadata", "episode_id=Episode123", "-metadata", "network=Synthetic network")
			}
			mediaTool(t, "ffmpeg", append(args, input)...)
			raw, e := os.ReadFile(input)
			catMust(t, e)
			item := sampleItem("publisher-metadata", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/"+tc.file)
			item.Enclosure.Length, item.Enclosure.Type = strconv.Itoa(len(raw)), tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			var name string
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
			}))
			out := filepath.Join(media, j.folder, name)
			repairBytes(t, out, raw)
			if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
				t.Fatal("audio changed")
			}
			if tc.chapters {
				var probe struct {
					Chapters []struct {
						Start string            `json:"start_time"`
						Tags  map[string]string `json:"tags"`
					}
				}
				originalProbe := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", input)
				outputProbe := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", out)
				if !bytes.Equal(originalProbe, outputProbe) {
					t.Fatal("chapter probe changed")
				}
				catMust(t, json.Unmarshal(outputProbe, &probe))
				if len(probe.Chapters) != 2 || probe.Chapters[0].Start != "0.000000" || probe.Chapters[1].Start != "1.500000" || probe.Chapters[0].Tags["title"] != "First chapter" || (probe.Chapters[1].Tags["title"] != "Second chapter" && !(tc.file == "audio.flac" && bytes.Contains(raw, []byte("CHAPTER002NAME=Second chapter")))) {
					t.Fatalf("unexpected chapter probe: %+v", probe.Chapters)
				}
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/settings/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, _, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(raw, delivered) {
				t.Fatal("RSS changed publisher bytes", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
		})
	}
}

func TestPublisherMetadataRestrictions(t *testing.T) {
	meta := PodcastMeta{FeedURL: "https://example.invalid/feed?token=SyntheticSecretValue123", descriptiveMetadata: true}
	classifyMetadata(&meta, &EpisodeIndex{})
	p := passthroughMetadata{ctx: t.Context(), meta: &meta}
	if !p.notes("ordinary prose\nhttps://example.org/article") {
		t.Fatal("ordinary notes rejected")
	}
	for _, s := range []string{"SyntheticSecretValue123", "https://example.invalid/feed", "https://example.org/article?token=other", "https://person:password@example.org/article", "https://example.org/token/another", "[link](javascript:alert(1))", "https://example.org/a%zz"} {
		if p.notes(s) {
			t.Fatalf("unsafe notes admitted: %q", s)
		}
	}
	// Owner rule: markup and prose are the publisher's own disclosure inside
	// the delivered original; only known private values and credentialed or
	// active links stay refused.
	for _, s := range []string{"<script>alert(1)</script>", "Data: 2020 survey", "https://example.org/a?x=1;y=2"} {
		if !p.notes(s) {
			t.Fatalf("publisher notes refused: %q", s)
		}
	}
	strict := PodcastMeta{FeedURL: meta.FeedURL}
	classifyMetadata(&strict, &EpisodeIndex{})
	if (&passthroughMetadata{ctx: t.Context(), meta: &strict}).notes("<script>alert(1)</script>") {
		t.Fatal("strict subscription admitted markup")
	}
	catMust(t, p.comment("CHAPTER001", "00:00:00.000", 0))
	catMust(t, p.comment("CHAPTER001NAME", "First", 0))
	if p.comment("chapter001", "00:00:01.000", 0) == nil {
		t.Fatal("duplicate chapter accepted")
	}
	catMust(t, p.comment("CHAPTER002", "00:00:04.000", 0))
	if p.validateChapters(3*48000, 48000) == nil {
		t.Fatal("out of duration accepted")
	}
	p.chapters = nil
	catMust(t, p.comment("CHAPTER001NAME", "Orphan", 0))
	if p.validateChapters(3*48000, 48000) == nil {
		t.Fatal("orphan accepted")
	}
	meta.metadataClassified = false
	if p.notes("ordinary prose") {
		t.Fatal("unknown history admitted")
	}
}
