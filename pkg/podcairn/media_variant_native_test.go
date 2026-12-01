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
		{"vorbis.webm", "audio/webm", []string{"-c:a", "libvorbis"}, false},
		{"opus.webm", "audio/webm", []string{"-c:a", "libopus"}, false},
		{"opus.mka", "audio/x-matroska", []string{"-c:a", "libopus"}, false},
		{"aac.mka", "audio/x-matroska", []string{"-c:a", "aac"}, false},
		{"flac.mka", "audio/x-matroska", []string{"-c:a", "flac"}, false},
		{"pcm.mka", "audio/x-matroska", []string{"-c:a", "pcm_s16le"}, false},
		{"pcm-be.mka", "audio/x-matroska", []string{"-c:a", "pcm_s24be"}, false},
		{"float.mka", "audio/x-matroska", []string{"-c:a", "pcm_f32le"}, false},
		{"lossless.wv", "audio/x-wavpack", []string{"-c:a", "wavpack"}, false},
		{"publisher-brand.m4a", "audio/mp4", []string{"-c:a", "aac", "-brand", "zz01"}, false},
		{"aac.3g2", "audio/3gpp2", []string{"-c:a", "aac", "-f", "3g2"}, false},
		{"aac.3gp", "audio/3gpp", []string{"-c:a", "aac", "-f", "3gp"}, false},
		{"narrow.spx", "audio/speex", []string{"-ar", "8000", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"wide.spx", "audio/ogg", []string{"-ar", "16000", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"ultrawide.spx", "audio/ogg", []string{"-ar", "32000", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"stereo.spx", "audio/ogg", []string{"-ar", "16000", "-ac", "2", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"ogg-flac.oga", "audio/ogg", []string{"-c:a", "flac", "-f", "ogg"}, false},
		{"mpeg-layer2.mp2", "audio/mpeg", []string{"-c:a", "mp2"}, false},
		{"companded.au", "audio/basic", []string{"-c:a", "pcm_mulaw", "-ar", "8000"}, false},
		{"ordinary-wma1.wma", "audio/x-ms-wma", []string{"-c:a", "wmav1", "-metadata", "title=Synthetic publication"}, false},
		{"ordinary-wma2.wma", "audio/x-ms-wma", []string{"-c:a", "wmav2", "-metadata", "album=Synthetic archive"}, false},
		{"ordinary-asf.asf", "application/vnd.ms-asf", []string{"-c:a", "wmav2"}, false},
		{"stereo-wma2.wma", "audio/x-ms-wma", []string{"-c:a", "wmav2", "-ac", "2", "-b:a", "320k"}, false},
		{"rf64.wav", "audio/wav", []string{"-c:a", "pcm_s16le", "-rf64", "always"}, false},
		{"bw64.wav", "audio/wav", []string{"-c:a", "pcm_s16le", "-rf64", "always"}, false},
		{"pcm.w64", "audio/x-w64", []string{"-c:a", "pcm_s16le", "-f", "w64"}, false},
		{"float.w64", "audio/x-w64", []string{"-c:a", "pcm_f32le", "-f", "w64"}, false},
		{"pcm24.w64", "audio/x-w64", []string{"-c:a", "pcm_s24le", "-f", "w64"}, false},
		{"lossless.tta", "audio/x-tta", []string{"-c:a", "tta"}, false},
		{"g711-mulaw.wav", "audio/wav", []string{"-c:a", "pcm_mulaw", "-ar", "8000"}, false},
		{"g711-alaw.wav", "audio/wav", []string{"-c:a", "pcm_alaw", "-ar", "8000"}, false},
		{"ima-adpcm.wav", "audio/wav", []string{"-c:a", "adpcm_ima_wav"}, false},
		{"ms-adpcm.wav", "audio/wav", []string{"-c:a", "adpcm_ms"}, false},
		{"indexed-tags.m4a", "audio/mp4", []string{"-c:a", "aac", "-movflags", "use_metadata_tags", "-metadata", "description=Ordinary publisher notes", "-metadata", "show=Synthetic Show"}, false},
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
			// FFmpeg creates the matching RF64 structure. BW64 differs in its
			// container identifier; independently decode the resulting original.
			if tc.name == "bw64.wav" {
				if !bytes.HasPrefix(raw, []byte("RF64")) {
					t.Fatal("not an RF64 fixture")
				}
				copy(raw[:4], "BW64")
				catMust(t, os.WriteFile(input, raw, 0600))
			}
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
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, _, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(raw, delivered) {
				t.Fatalf("RSS publication: %d", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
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
			if e := ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mp4"), nil }), j); e != nil {
				// This input is exclusively the independently generated sine
				// fixture; log only its codec and timing information.
				t.Logf("independent stream: %s", mediaTool(t, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,profile,sample_rate,channels,time_base,duration_ts,extradata", "-show_data", "-of", "json", input))
				for _, kind := range []string{"esds", "stts", "mdhd", "mp4a", "elst"} {
					if at := bytes.Index(raw, []byte(kind)); at >= 4 && at+4 <= len(raw) {
						n := int(mp4U32(raw[at-4:]))
						if n >= 8 && n <= 512 && at-4+n <= len(raw) {
							t.Logf("%s: %x", kind, raw[at-4:at-4+n])
						}
					}
				}
				t.Fatal(e)
			}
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
