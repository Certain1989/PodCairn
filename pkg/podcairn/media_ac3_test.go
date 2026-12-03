package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestConfinedDecoderAC3Retention(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		args       []string
		opaque     bool
	}{
		{"audio.ac3", "audio/ac3", []string{"-c:a", "ac3"}, false},
		{"stereo44.ac3", "audio/ac3", []string{"-ar", "44100", "-ac", "2", "-c:a", "ac3"}, false},
		{"surround.ac3", "audio/ac3", []string{"-ac", "6", "-c:a", "ac3"}, false},
		{"audio.eac3", "audio/eac3", []string{"-c:a", "eac3"}, false},
		{"audio.mp4", "audio/mp4", []string{"-c:a", "ac3", "-f", "mp4"}, false},
		{"audio.mka", "audio/x-matroska", []string{"-c:a", "ac3", "-write_crc32", "0"}, false},
		{"opaque.ac3", "audio/ac3", []string{"-c:a", "ac3", "-b:a", "640k"}, true},
		{"opaque.eac3", "audio/eac3", []string{"-c:a", "eac3", "-b:a", "640k"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			input := filepath.Join(t.TempDir(), tc.name)
			source := "sine=sample_rate=48000:duration=2"
			if tc.opaque {
				source = "sine=frequency=1000:sample_rate=48000:duration=2"
			}
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", source}, tc.args...)
			mediaTool(t, "ffmpeg", append(args, input)...)
			pcm := decodedPCM(t, input)
			if len(pcm) == 0 {
				t.Fatal("independent decoder returned no audio")
			}
			raw, e := os.ReadFile(input)
			catMust(t, e)
			if tc.opaque {
				raw = ac3OpaqueFixture(t, input, raw)
			}
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("ac3", "Audio publication", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.name)
			item.Enclosure.Type = tc.mime
			if tc.opaque {
				item.Enclosure.URL += "?token=" + ac3SyntheticMarker
				item.Enclosure.Length = strconv.Itoa(len(raw))
			}
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if !v.protected || filepath.Ext(v.name) != filepath.Ext(tc.name) {
				t.Fatal("AC-3 not retained in its qualified original representation")
			}
			out := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			repairBytes(t, out, raw)
			repairAbsent(t, filepath.Join(media, v.folder, v.name))
			summary, e := summarizeCatalogue(ctx, r.catalogue, testPodcastID, true)
			catMust(t, e)
			if len(summary.rows) != 1 {
				t.Fatal("missing recorded protection")
			}
			reason := summary.rows[0].ProtectedReason
			// An existing opaque Matroska field may cause the earlier,
			// generic qualification refusal before reaching the AC-3 policy.
			if reason != "unqualified-media-metadata" && !(tc.name == "audio.mka" && reason == "unqualified-media") {
				t.Fatal("wrong protected retention reason", reason)
			}
			// Prove full decoding independently of the protected-retention
			// fallback: decoder failure must not make this a passing positive.
			d, e := protectedDirectory(ctx, r, testPodcastID, false)
			catMust(t, e)
			f, e := inspectIntentFile(d, v.name)
			catMust(t, e)
			result, e := validateDecoderFile(ctx, f)
			f.close()
			d.Close()
			if e != nil || result != decoderQualified {
				t.Fatalf("actual decoder did not qualify valid AC-3: %v %v", result, e)
			}
			if !bytes.Equal(pcm, decodedPCM(t, out)) {
				t.Fatal("audio changed")
			}
			catMust(t, beginProtectedPromotion(ctx, r, testPodcastID, j.id, nil))
			repairAbsent(t, filepath.Join(media, v.folder, v.name))
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 0)
			code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code == 200 {
				t.Fatal("protected AC-3 distributed")
			}
			if tc.opaque {
				// Check both credential types, the complete feed, and direct
				// resource admission. A valid range must not disclose even a
				// small piece of the original protected syncframe.
				url := issueURLGrant(t, g, testPodcastID, "")
				feedCode, _, body := fetchURLResource(t, g, rssURLPath(url, testPodcastID, "/feed.xml"), nil)
				if feedCode != 200 || bytes.Contains(body, []byte(ac3SyntheticMarker)) || bytes.Contains(body, []byte("/media/"+j.id)) {
					t.Fatal("protected AC-3 URL feed admitted original")
				}
				for _, target := range []struct {
					path string
					cred rssTestCredential
				}{
					{"/archive/" + testPodcastID + "/media/" + j.id, cred},
					{rssURLPath(url, testPodcastID, "/media/"+j.id), rssTestCredential{}},
				} {
					for _, method := range []string{"GET", "HEAD"} {
						code, h, body := rssProofExchange(t, g, method, target.path, target.cred, http.Header{"Range": {"bytes=0-2559"}})
						if code != 404 || h.Get("Location") != "" || h.Get("Content-Range") != "" || bytes.Contains(body, []byte(ac3SyntheticMarker)) {
							t.Fatalf("protected AC-3 resource admitted: %d", code)
						}
					}
				}
			}
			// Corrupt an actual complete later frame, without changing
			// container extents or header. Also test a truncated body.
			at := bytes.Index(raw, []byte{0x0b, 0x77})
			if at < 0 {
				t.Fatal("missing fixture frame")
			}
			frame, ok := parseAC3Frame(raw[at:])
			if !ok || at+frame.size+7 > len(raw) {
				t.Fatal("unexpected fixture first frame")
			}
			at += frame.size
			// In a containing format the next frame may have a block header.
			pos := bytes.Index(raw[at:], []byte{0x0b, 0x77})
			if pos < 0 {
				t.Fatal("missing fixture second frame")
			}
			at += pos
			frame, ok = parseAC3Frame(raw[at:])
			if !ok || at+frame.size > len(raw) {
				t.Fatal("unexpected fixture second frame")
			}
			bad := bytes.Clone(raw)
			bad[at+frame.size-1] ^= 1
			j.meta.retentionOnly = true
			for i, negative := range [][]byte{bad, raw[:len(raw)-1]} {
				p := filepath.Join(t.TempDir(), "negative")
				catMust(t, os.WriteFile(p, negative, 0600))
				f, e := os.Open(p)
				catMust(t, e)
				_, e = inspectCatalogueMedia(ctx, f, int64(len(negative)), mediaGeneric, j)
				f.Close()
				if !errors.Is(e, errMediaHeld) {
					t.Fatalf("invalid frame control %d accepted: %v", i, e)
				}
			}
			catMust(t, os.Remove(out))
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
		})
	}
}

// This nonsecret synthetic marker demonstrates why successful decoding and
// valid frame checksums alone cannot qualify original AC-3 bytes for delivery.
const ac3SyntheticMarker = "synthetic-private-marker"

func ac3OpaqueFixture(t *testing.T, path string, raw []byte) []byte {
	t.Helper()
	// The independent encoder produces 640 kbit/s at 48 kHz, with 1536
	// samples per frame. Keep the first CRC partition and final auxiliary
	// flags untouched. The test makes no general inference about zero bytes
	// in compressed audio: the independent full PCM comparison below is
	// the evidence that this particular modification is not audio.
	const frameBytes = 2560
	const firstPartition = 1600
	if len(raw) < frameBytes || bytes.Contains(raw, []byte(ac3SyntheticMarker)) || ac3FixtureCRC(raw[2:frameBytes]) != 0 {
		t.Fatal("unexpected independent AC-3 fixture")
	}
	before := mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-err_detect", "explode", "-i", path, "-map", "0:a:0", "-f", "s16le", "-")
	at := bytes.Index(raw[firstPartition:frameBytes-16], make([]byte, len(ac3SyntheticMarker)))
	if at < 0 {
		t.Fatal("independent fixture lacks a sufficiently long zero run")
	}
	at += firstPartition
	changed := bytes.Clone(raw)
	copy(changed[at:], ac3SyntheticMarker)
	binary.BigEndian.PutUint16(changed[frameBytes-2:], ac3FixtureCRC(changed[2:frameBytes-2]))
	if ac3FixtureCRC(changed[2:frameBytes]) != 0 {
		t.Fatal("synthetic frame checksum")
	}
	catMust(t, os.WriteFile(path, changed, 0600))
	after := mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-err_detect", "explode", "-i", path, "-map", "0:a:0", "-f", "s16le", "-")
	if len(before) == 0 || !bytes.Equal(before, after) {
		t.Fatal("synthetic non-audio marker changed decoded PCM")
	}
	return changed
}

// A straightforward bitwise CRC-16 oracle, independent of the production
// table-driven implementation. Polynomial x^16+x^15+x^2+1.
func ac3FixtureCRC(b []byte) uint16 {
	var crc uint16
	for _, v := range b {
		crc ^= uint16(v) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
