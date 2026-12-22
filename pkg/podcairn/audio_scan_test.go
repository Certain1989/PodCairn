package podcairn

import (
	"context"
	"os"
	"strings"
	"testing"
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
