package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Independent decoder/probe is test tooling, never part of the runtime.
func mediaTool(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		if os.Getenv("PODCAIRN_REQUIRE_MEDIA_TOOLS") == "1" {
			t.Fatalf("required independent %s not installed", name)
		}
		t.Skipf("independent %s not installed", name)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s failed: %v: %s", name, err, stderr.String())
	}
	return b
}
func decodedPCM(t *testing.T, path string) []byte {
	t.Helper()
	return mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-map", "0:a:0", "-f", "s16le", "-acodec", "pcm_s16le", "-")
}
func TestPlayableMP3Native(t *testing.T) {
	for _, tc := range []struct {
		name          string
		chapters, art bool
	}{
		{"plain.mp3", false, false}, {"chapters-v3.mp3", true, true}, {"chapters-v4.mp3", true, true}, {"extended-v3.mp3", false, false}, {"footer-v4.mp3", false, false}, {"picture-v2.mp3", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			path := filepath.Join("testdata/media", tc.name)
			raw, e := os.ReadFile(path)
			catMust(t, e)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
			var name, finalHash, phase string
			var protected bool
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT p.exact_name,e.final_sha256,e.phase,EXISTS(SELECT 1 FROM protected_originals pr WHERE pr.episode_id=e.episode_id) FROM episodes e JOIN path_claims p ON p.episode_id=e.episode_id WHERE e.episode_id=?`, j.id).Scan(&name, &finalHash, &phase, &protected)
			}))
			out := filepath.Join(media, j.folder, name)
			if protected {
				out = filepath.Join(media, archivePrivate, protectedFolder(j.podcast), name)
			}
			final, e := os.ReadFile(out)
			catMust(t, e)
			if phase != "archived" || finalHash != catalogueDigest(raw) || finalHash != catalogueDigest(final) || !bytes.Equal(final, raw) || protected {
				// The artwork text chunk is the publisher's own disclosure and
				// holds no private value of this feed, so the owner rule
				// delivers the original.
				t.Fatal("publication, MPEG payload or privacy mismatch")
			}
			catalogueCount(t, r.catalogue, "intents", 0)
			if !bytes.Equal(decodedPCM(t, path), decodedPCM(t, out)) {
				t.Fatal("decoded audio changed")
			}
			var probe struct {
				Chapters []struct {
					StartTime string            `json:"start_time"`
					EndTime   string            `json:"end_time"`
					Tags      map[string]string `json:"tags"`
				} `json:"chapters"`
				Streams []struct {
					CodecName   string         `json:"codec_name"`
					Disposition map[string]int `json:"disposition"`
				} `json:"streams"`
			}
			catMust(t, json.Unmarshal(mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-show_streams", "-of", "json", out), &probe))
			if tc.chapters {
				if len(probe.Chapters) != 2 || probe.Chapters[0].StartTime != "0.000000" || probe.Chapters[0].EndTime != "1.500000" || probe.Chapters[1].StartTime != "1.500000" || probe.Chapters[1].EndTime != "3.000000" || probe.Chapters[0].Tags["title"] == "" || probe.Chapters[1].Tags["title"] == "" {
					t.Fatalf("chapters: %+v", probe.Chapters)
				}
			} else if len(probe.Chapters) != 0 {
				t.Fatal("unexpected chapters")
			}
			art := false
			for _, s := range probe.Streams {
				if s.CodecName == "png" && s.Disposition["attached_pic"] == 1 {
					art = true
				}
			}
			if art != tc.art {
				t.Fatal("artwork preservation mismatch")
			}
		})
	}
}
