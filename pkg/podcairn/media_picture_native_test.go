package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Independently generated Pillow RGB artwork with EXIF description and
// orientation, an sRGB LittleCMS profile, progressive JPEG and PNG text.
func TestOrdinaryEmbeddedArtworkNative(t *testing.T) {
	for _, kind := range []string{"jpg", "png"} {
		for _, ext := range []string{"mp3", "m4a", "flac", "ogg", "opus"} {
			t.Run(kind+"/"+ext, func(t *testing.T) {
				ctx := context.Background()
				r, _, media := syntheticArchive(t)
				seedCatalogue(t, r.catalogue)
				catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
				dir := t.TempDir()
				b, e := os.ReadFile("testdata/media/ordinary-artwork." + kind + ".b64")
				catMust(t, e)
				image, e := base64.StdEncoding.DecodeString(string(b))
				catMust(t, e)
				pic := filepath.Join(dir, "art."+kind)
				catMust(t, os.WriteFile(pic, image, 0600))
				meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
				p := passthroughMetadata{ctx: ctx, meta: &meta}
				mime := "image/" + kind
				if kind == "jpg" {
					mime = "image/jpeg"
				}
				catMust(t, p.picture(mime, image, 32, 32))
				file := filepath.Join(dir, "episode."+ext)
				codecs := map[string]string{"mp3": "libmp3lame", "m4a": "aac", "flac": "flac", "ogg": "libvorbis", "opus": "libopus"}
				mimes := map[string]string{"mp3": "audio/mpeg", "m4a": "audio/mp4", "flac": "audio/flac", "ogg": "audio/ogg", "opus": "audio/opus"}
				args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2"}
				if ext == "ogg" || ext == "opus" {
					var block []byte
					for _, v := range []uint32{3, uint32(len(mime))} {
						block = binary.BigEndian.AppendUint32(block, v)
					}
					block = append(block, mime...)
					for _, v := range []uint32{0, 32, 32, 24, 0, uint32(len(image))} {
						block = binary.BigEndian.AppendUint32(block, v)
					}
					block = append(block, image...)
					args = append(args, "-c:a", codecs[ext], "-metadata", "METADATA_BLOCK_PICTURE="+base64.StdEncoding.EncodeToString(block))
				} else {
					args = append(args, "-i", pic, "-map", "0:a", "-map", "1:v", "-c:a", codecs[ext], "-c:v", "copy", "-disposition:v", "attached_pic")
				}
				mediaTool(t, "ffmpeg", append(args, file)...)
				raw, e := os.ReadFile(file)
				catMust(t, e)
				if !bytes.Contains(raw, image) && ext != "ogg" && ext != "opus" {
					t.Fatal("embedded image bytes absent")
				}
				item := sampleItem("art", "Ordinary artwork", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/episode."+ext)
				item.Enclosure.Type = mimes[ext]
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
				j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, mimes[ext]), nil })
				catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
				v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
				catMust(t, e)
				if v.protected {
					t.Fatal("ordinary artwork protected")
				}
				out := filepath.Join(media, v.folder, v.name)
				repairBytes(t, out, raw)
				if !bytes.Equal(decodedPCM(t, file), decodedPCM(t, out)) {
					t.Fatal("decoded PCM changed")
				}
				probe := mediaTool(t, "ffprobe", "-v", "error", "-show_streams", "-of", "json", out)
				if !strings.Contains(string(probe), `"attached_pic": 1`) {
					t.Fatal("artwork missing from independent probe")
				}
			})
		}
	}
}
