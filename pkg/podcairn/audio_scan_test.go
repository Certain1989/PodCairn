package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// A known frame result spares the audio, never the tags, and only applies to
// the extent and revision it was made for.
func TestAudioScanReuse(t *testing.T) {
	for _, name := range []string{"plain.mp3", "audio.flac"} {
		t.Run(name, func(t *testing.T) {
			raw, e := os.ReadFile("testdata/media/" + name)
			catMust(t, e)
			inspect := func(b []byte, known string, secrets ...string) (string, error) {
				t.Helper()
				f, e := os.CreateTemp(t.TempDir(), "audio")
				catMust(t, e)
				defer f.Close()
				_, e = f.Write(b)
				catMust(t, e)
				ctx, scan := withAudioScan(context.Background(), known)
				_, e = inspectCatalogueMedia(ctx, f, int64(len(b)), mediaGeneric, catalogueJob{meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: secrets}})
				return scan.recorded, e
			}
			scan, e := inspect(raw, "")
			catMust(t, e)
			if _, end, duration, ok := parseAudioScan(scan); !ok || end != int64(len(raw)) || duration == 0 {
				t.Fatalf("result %q", scan)
			}
			damaged := append([]byte(nil), raw...)
			for i := len(raw) / 2; i < len(raw)/2+600; i++ {
				damaged[i] = 0
			}
			if again, e := inspect(damaged, scan); e != nil || again != "" {
				t.Fatal("audio read again", again, e)
			}
			for _, other := range []string{"", "2" + strings.TrimPrefix(scan, "1"), scan[:len(scan)-1] + ":x", strings.Replace(scan, "1:", "1:1", 1)} {
				if _, e := inspect(damaged, other); e == nil {
					t.Errorf("damaged audio accepted with %q", other)
				}
			}
		})
	}
}

// Formats whose inspection establishes the playing time record it.
func TestAudioLength(t *testing.T) {
	for name, want := range map[string]int64{"plain.mp3": 3057, "audio.flac": 3000, "aac.m4a": 3000, "audio.opus": 3000, "vorbis.ogg": 3000} {
		if got := inspectedLength(t, name); got != want {
			t.Errorf("%s: %d ms, want %d", name, got, want)
		}
	}
	for ms, want := range map[int64]string{0: "", 1: "0:00:00", 59_600: "0:01:00", 3_725_000: "1:02:05"} {
		if got := playingTime(ms); got != want {
			t.Errorf("%d: %q", ms, got)
		}
	}
}

func inspectedLength(t *testing.T, name string) int64 {
	t.Helper()
	f, e := os.Open("testdata/media/" + name)
	catMust(t, e)
	defer f.Close()
	st, e := f.Stat()
	catMust(t, e)
	ctx, scan := withAudioScan(t.Context(), "")
	_, e = inspectCatalogueMedia(ctx, f, st.Size(), mediaGeneric, catalogueJob{meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: true}})
	catMust(t, e)
	return scan.length
}

// The first archive time and the measured length are kept with the episode;
// the time never changes afterwards.
func TestArchivedTimeAndLength(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
		}
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	before := time.Now().Add(-time.Second)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := readEpisodeInspection(ctx, r.catalogue, id, j.id, "")
	catMust(t, e)
	if v.Length != "0:00:03" || v.Archived.Before(before) || v.Archived.After(time.Now()) {
		t.Fatalf("recorded %q at %v", v.Length, v.Archived)
	}
	for _, change := range []string{`archived_at=archived_at+1`, `archived_at=NULL`} {
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE episodes SET `+change+` WHERE episode_id=?`, j.id)
			return e
		}); e == nil {
			t.Fatalf("%s accepted", change)
		}
	}
}
