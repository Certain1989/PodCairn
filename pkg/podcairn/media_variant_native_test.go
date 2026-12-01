package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestOriginalPublicationVariants(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		args       []string
		chain      bool
	}{
		{"ordinary.aiff", "audio/aiff", []string{"-c:a", "pcm_s16be"}, false},
		{"ordinary.caf", "audio/x-caf", []string{"-c:a", "pcm_s16le"}, false},
		{"ordinary-float.caf", "audio/x-caf", []string{"-c:a", "pcm_f32le"}, false},
		{"fragmented.m4a", "audio/mp4", []string{"-c:a", "aac", "-movflags", "frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "500000"}, false},
		{"fragmented-offset.m4a", "audio/mp4", []string{"-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-frag_duration", "500000"}, false},
		{"surround.opus", "audio/opus", []string{"-ac", "6", "-c:a", "libopus", "-mapping_family", "1"}, false},
		{"chained.ogg", "audio/ogg", []string{"-c:a", "libvorbis"}, true},
		{"chained.opus", "audio/opus", []string{"-c:a", "libopus"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			dir := t.TempDir()
			input := filepath.Join(dir, tc.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2"}, tc.args...)
			mediaTool(t, "ffmpeg", append(args, input)...)
			raw, e := os.ReadFile(input)
			catMust(t, e)
			if tc.chain {
				second := filepath.Join(dir, "second-"+tc.name)
				mediaTool(t, "ffmpeg", append(args, second)...)
				b, e := os.ReadFile(second)
				catMust(t, e)
				raw = append(raw, b...)
				catMust(t, os.WriteFile(input, raw, 0600))
			}
			item := sampleItem("variant", "Ordinary variant", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.name)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary variant protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
				t.Fatal("decoded PCM changed")
			}
		})
	}
}

func TestNativeFLACCueSheet(t *testing.T) {
	d := t.TempDir()
	input := filepath.Join(d, "audio.flac")
	cue := filepath.Join(d, "audio.cue")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=4", "-ac", "2", "-c:a", "flac", input)
	catMust(t, os.WriteFile(cue, []byte("FILE \"audio.flac\" WAVE\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 00:02:00\n"), 0600))
	mediaTool(t, "metaflac", "--import-cuesheet-from="+cue, input)
	raw, e := os.ReadFile(input)
	catMust(t, e)
	ctx := context.Background()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("cue", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.flac")
	item.Enclosure.Type = "audio/flac"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/flac"), nil }), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("ordinary cuesheet protected")
	}
	out := filepath.Join(media, v.folder, v.name)
	repairBytes(t, out, raw)
	if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
		t.Fatal("PCM changed")
	}
	a := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", input)
	b := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", out)
	if !bytes.Equal(a, b) || !bytes.Contains(b, []byte("2.000000")) {
		t.Fatal("cuesheet chapters lost")
	}
}

// Generate real SBR/PS packets with an independent test-only encoder. FFmpeg's
// native AAC encoder does not produce independently decodable HE-AAC packets.
func TestNativeHEAACPublication(t *testing.T) {
	if _, e := exec.LookPath("xaacenc"); e != nil {
		if os.Getenv("PODCAIRN_REQUIRE_HEAAC_ENCODER") == "1" {
			t.Fatal("required independent HE-AAC encoder not installed")
		}
		t.Skip("independent HE-AAC encoder not installed")
	}
	for _, tc := range []struct{ name, profile, bitrate string }{{"he-aac", "5", "64000"}, {"he-aac-v2", "29", "32000"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			wav := filepath.Join(dir, "synthetic.wav")
			encoded := filepath.Join(dir, "encoded.aac")
			input := filepath.Join(dir, "publication.m4a")
			mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "aevalsrc=0.1*sin(2*PI*440*t)|0.1*sin(2*PI*660*t):s=48000:d=2", "-ac", "2", "-c:a", "pcm_s16le", wav)
			mediaTool(t, "xaacenc", "-ifile:"+wav, "-ofile:"+encoded, "-aot:"+tc.profile, "-br:"+tc.bitrate, "-adts:1", "-esbr:0", "-drc:0")
			// Remux independently encoded AAC packets in the standard publisher
			// container; no transcoding or modification by the archive itself.
			mediaTool(t, "ffmpeg", "-v", "error", "-i", encoded, "-map", "0:a:0", "-map_metadata", "-1", "-c", "copy", input)
			profile := mediaTool(t, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=profile", "-of", "default=noprint_wrappers=1:nokey=1", input)
			if !bytes.Contains(profile, []byte("HE-AAC")) || tc.profile == "29" && !bytes.Contains(profile, []byte("v2")) {
				t.Fatalf("unexpected independent profile: %s", profile)
			}
			pcm := decodedPCM(t, input)
			if len(pcm) == 0 {
				t.Fatal("empty decoded audio")
			}
			raw, e := os.ReadFile(input)
			catMust(t, e)
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem(tc.name, "Synthetic AAC", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.m4a")
			item.Enclosure.Type = "audio/mp4"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mp4"), nil }), j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary HE-AAC publication protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(pcm, decodedPCM(t, out)) {
				t.Fatal("decoded HE-AAC changed")
			}
		})
	}
}
