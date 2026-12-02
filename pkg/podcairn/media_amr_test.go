package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Synthetic independent libopencore-amrnb 0.1.6 and libvo-amrwbenc 0.1.3
// encodings of one second of 440 Hz mono signed PCM, 8/16 kHz, cycling every
// ordinary speech mode on successive 20 ms frames, DTX disabled. The fixture
// is not a hand-built valid header around arbitrary payload.
func TestAMRNative(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		wide       bool
		size       int
	}{{"speech.amr", "audio/amr", false, 16000}, {"speech.awb", "audio/amr-wb", true, 32000}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			encoded, e := os.ReadFile("testdata/media/" + tc.name + ".b64")
			catMust(t, e)
			raw, e := base64.StdEncoding.DecodeString(string(encoded))
			catMust(t, e)
			input := filepath.Join(t.TempDir(), tc.name)
			catMust(t, os.WriteFile(input, raw, 0600))
			pcm := decodedPCM(t, input)
			if len(pcm) != tc.size {
				t.Fatal("wrong decoded duration", len(pcm))
			}
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("amr", "Speech", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.name)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return restrictMediaContext(ctx, tx, testPodcastID, "interrupted-context") }))
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("metadata-free AMR unnecessarily protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(pcm, decodedPCM(t, out)) {
				t.Fatal("decoded speech changed")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, h, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || h.Get("Content-Type") != tc.mime || !bytes.Equal(b, raw) {
				t.Fatal("original delivery", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
			corrupt := bytes.Clone(raw)
			n := 6
			if tc.wide {
				n = 9
			}
			corrupt[n] = 0x7c // no data cannot consume speech bytes
			for _, b := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), 0x80), corrupt, append(bytes.Clone(raw[:n]), 0x7c)} {
				catMust(t, os.WriteFile(input, b, 0600))
				f, e := os.Open(input)
				catMust(t, e)
				e = inspectAMR(ctx, f, int64(len(b)), tc.wide)
				catMust(t, f.Close())
				if e == nil {
					t.Fatal("invalid AMR stream qualified")
				}
			}
		})
	}
}

func TestAMR3GPNative(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wide     bool
		fragment string
	}{{"speech.amr", false, ""}, {"speech.awb", true, ""}, {"speech.amr", false, "+empty_moov+default_base_moof+frag_keyframe"}, {"speech.awb", true, "+empty_moov+default_base_moof+frag_keyframe"}, {"speech.amr", false, "+empty_moov+frag_keyframe"}, {"speech.awb", true, "+empty_moov+frag_keyframe"}} {
		t.Run(tc.name+tc.fragment, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			encoded, e := os.ReadFile("testdata/media/" + tc.name + ".b64")
			catMust(t, e)
			original, e := base64.StdEncoding.DecodeString(string(encoded))
			catMust(t, e)
			input := filepath.Join(dir, tc.name)
			catMust(t, os.WriteFile(input, original, 0600))
			muxed := filepath.Join(dir, "speech.3gp")
			args := []string{"-v", "error", "-i", input, "-c", "copy"}
			if tc.fragment != "" {
				args = append(args, "-movflags", tc.fragment, "-frag_duration", "400000")
			}
			mediaTool(t, "ffmpeg", append(args, "-f", "3gp", muxed)...)
			raw, e := os.ReadFile(muxed)
			catMust(t, e)
			pcm := decodedPCM(t, input)
			if !bytes.Equal(pcm, decodedPCM(t, muxed)) {
				t.Fatal("independent container remux changed audio")
			}
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("amr-3gp", "Speech", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/speech.3gp")
			item.Enclosure.Type = "audio/3gpp"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/3gpp"), nil })
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected || filepath.Ext(v.name) != ".3gp" {
				t.Fatal("3GP not qualified with original format")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(pcm, decodedPCM(t, out)) {
				t.Fatal("archived speech changed")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, h, b := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || h.Get("Content-Type") != "audio/3gpp" || !bytes.Equal(b, raw) {
				t.Fatal("3GP delivery", code)
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
			// The independently muxed fixture starts its first AMR sample at mdat.
			// Change the header without changing any box or sample length.
			at := bytes.Index(raw, []byte("mdat"))
			if at < 0 || at+4 >= len(raw) {
				t.Fatal("missing fixture mdat")
			}
			damaged := bytes.Clone(raw)
			damaged[at+4] = 0x80
			catMust(t, os.WriteFile(muxed, damaged, 0600))
			f, e := os.Open(muxed)
			catMust(t, e)
			defer f.Close()
			for _, retention := range []bool{false, true} {
				if _, e = inspectMP4(ctx, f, int64(len(damaged)), &PodcastMeta{retentionOnly: retention, metadataClassified: true, descriptiveMetadata: true}); e == nil {
					t.Fatal("damaged AMR sample qualified")
				}
			}
		})
	}
}

// A 3GP compatibility brand is not authority to acquire a video archive.
func Test3GPVideoRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "video.3gp")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=176x144:rate=5", "-f", "lavfi", "-i", "sine=sample_rate=8000", "-t", "1", "-c:v", "h263", "-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "3gp", path)
	f, e := os.Open(path)
	catMust(t, e)
	defer f.Close()
	st, e := f.Stat()
	catMust(t, e)
	for _, retention := range []bool{false, true} {
		if _, e = inspectMP4(context.Background(), f, st.Size(), &PodcastMeta{retentionOnly: retention, metadataClassified: true, descriptiveMetadata: true}); e == nil {
			t.Fatal("video qualified as an audio original")
		}
	}
}
