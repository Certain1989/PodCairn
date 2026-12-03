package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func init() {
	// Explicit test fixture binary only. This environment variable is not
	// read in production builds; no unconfined fallback is permitted.
	if path := os.Getenv("PODCAIRN_TEST_DECODER"); filepath.IsAbs(path) {
		decoderExecutable = path
		decoderOwner = uint32(os.Geteuid())
	}
}

func TestConfinedDecoderNativeAAC(t *testing.T) {
	for _, tc := range []struct{ name, mime string }{{"audio.m4a", "audio/mp4"}, {"audio.aac", "audio/aac"}} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), tc.name)
			mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "aac", p)
			positive, err := os.ReadFile(p)
			catMust(t, err)
			negative := bytes.Clone(positive)
			if tc.name == "audio.m4a" {
				found := false
				for i := 0; i+8 <= len(negative); {
					n := int(binary.BigEndian.Uint32(negative[i:]))
					if n < 8 || i+n > len(negative) {
						t.Fatal("invalid fixture")
					}
					if string(negative[i+4:i+8]) == "mdat" {
						clear(negative[i+8 : i+n])
						found = true
					}
					i += n
				}
				if !found {
					t.Fatal("missing fixture mdat")
				}
			} else {
				for i := 0; i < len(negative); {
					if i+7 > len(negative) || negative[i+1]&1 == 0 {
						t.Fatal("unexpected fixture")
					}
					n := int(negative[i+3]&3)<<11 | int(negative[i+4])<<3 | int(negative[i+5]>>5)
					if n <= 7 || i+n > len(negative) {
						t.Fatal("invalid fixture frame")
					}
					clear(negative[i+7 : i+n])
					i += n
				}
			}
			broken := filepath.Join(t.TempDir(), tc.name)
			catMust(t, os.WriteFile(broken, negative, 0600))
			if exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", broken, "-f", "null", "-").Run() == nil {
				t.Fatal("negative control decoded")
			}
			checkDecoderNative(t, tc.name, tc.mime, positive, negative)
		})
	}
}

// Exercise the real acquisition, protected retention, publication and repair
// boundary, not a second implementation of a compressed packet decoder.
func checkDecoderNative(t *testing.T, name, mime string, positive, negative []byte) {
	t.Helper()
	for _, fixture := range []struct {
		name      string
		raw       []byte
		protected bool
	}{{"positive", positive, false}, {"negative", negative, true}} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("synthetic-decoder", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+name)
			item.Enclosure.Type = mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			job, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, fixture.raw, mime), nil
			})
			catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, job.id)
			catMust(t, e)
			if v.protected != fixture.protected {
				t.Fatalf("protected=%t, want %t", v.protected, fixture.protected)
			}
			retained := filepath.Join(media, v.folder, v.name)
			if v.protected {
				repairAbsent(t, retained)
				retained = filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			}
			repairBytes(t, retained, fixture.raw)
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, manage, "enable", "", 303)
			cred := g.action(t, manage, "create", "", 200)
			count := 1
			if v.protected {
				count = 0
			}
			g.feed(t, testPodcastID, cred, count)
			code, _, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+job.id, cred, nil, nil)
			if v.protected {
				if code == 200 || bytes.Equal(delivered, fixture.raw) {
					t.Fatal("undecodable content syndicated")
				}
				catMust(t, beginProtectedPromotion(ctx, r, testPodcastID, job.id, nil))
				repairBytes(t, retained, fixture.raw)
			} else {
				if code != 200 || !bytes.Equal(delivered, fixture.raw) {
					t.Fatal("valid original not delivered", code)
				}
				catMust(t, os.Remove(retained))
				badClient := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, negative, mime), nil })
				if _, e := previewRepair(ctx, r, testPodcastID, job.id, "", "missing-replacement", "upstream", localRepairAuthority(), badClient, qualifiedRepairExchange, nil); !errors.Is(e, errMediaHeld) {
					t.Fatalf("undecodable repair candidate: %v", e)
				}
				repairAbsent(t, retained)
				preview, e := previewRepair(ctx, r, testPodcastID, job.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
				catMust(t, e)
				catMust(t, confirmExactRepair(ctx, r, testPodcastID, job.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
				repairBytes(t, retained, fixture.raw)
			}
		})
	}
}

func TestConfinedDecoderPacketNative(t *testing.T) {
	for _, tc := range []struct{ name, mime, codec string }{
		{"audio.mka", "audio/x-matroska", "alac"},
		{"audio.caf", "audio/x-caf", "adpcm_ima_qt"},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), tc.name)
			args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1", "-c:a", tc.codec}
			if tc.codec == "alac" {
				args = append(args, "-write_crc32", "0")
			}
			mediaTool(t, "ffmpeg", append(args, p)...)
			if len(decodedPCM(t, p)) == 0 {
				t.Fatal("empty positive control")
			}
			positive, err := os.ReadFile(p)
			catMust(t, err)
			negative := bytes.Clone(positive)
			if tc.codec == "alac" {
				// FFprobe supplies the packet's block position. The synthetic track
				// uses track 1, an un-laced simple block and a four-byte block header.
				var info struct{ Packets []struct{ Pos, Size string } }
				catMust(t, json.Unmarshal(mediaTool(t, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pos,size", "-of", "json", p), &info))
				if len(info.Packets) < 2 {
					t.Fatal("missing ALAC packets")
				}
				i, err := strconv.Atoi(info.Packets[1].Pos)
				catMust(t, err)
				n, err := strconv.Atoi(info.Packets[1].Size)
				catMust(t, err)
				if i < 0 || n < 4 || i+4+n > len(negative) || negative[i] != 0x81 || negative[i+3]&6 != 0 || negative[i+5]&0x80 != 0 {
					t.Fatal("unexpected ALAC block")
				}
				// A reserved ALAC element header bit: packet and container extents
				// stay intact. The strict decoder must reject even a later packet.
				negative[i+5] |= 0x80
			} else {
				// Keep every CAF chunk extent intact. Damage the last IMA4 header
				// rather than the first, proving complete decoding is required.
				found := false
				for i := 8; i+12 <= len(negative); {
					n := binary.BigEndian.Uint64(negative[i+4:])
					i += 12
					if n > uint64(len(negative)-i) {
						t.Fatal("invalid CAF chunk")
					}
					if string(negative[i-12:i-8]) == "data" {
						if n < 72 || (n-4)%34 != 0 {
							t.Fatal("unexpected IMA4 data")
						}
						j := i + int(n) - 33
						negative[j] = negative[j]&0x80 | 89
						found = true
					}
					i += int(n)
				}
				if !found {
					t.Fatal("missing CAF data")
				}
			}
			checkDecoderNative(t, tc.name, tc.mime, positive, negative)
		})
	}
}

// A raw ALAC access unit still needs a complete element, correct channel
// layout and terminal marker. These replace the old Go packet-unit controls
// with actual decoder outcomes. Mutations never change archived bytes.
func TestConfinedDecoderRawALAC(t *testing.T) {
	p := filepath.Join(t.TempDir(), "raw.mka")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1", "-c:a", "alac", "-compression_level", "0", "-write_crc32", "0", p)
	if len(decodedPCM(t, p)) == 0 {
		t.Fatal("empty raw ALAC control")
	}
	raw, e := os.ReadFile(p)
	catMust(t, e)
	var info struct{ Packets []struct{ Pos, Size string } }
	catMust(t, json.Unmarshal(mediaTool(t, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pos,size", "-of", "json", p), &info))
	if len(info.Packets) == 0 {
		t.Fatal("missing packet")
	}
	i, e := strconv.Atoi(info.Packets[0].Pos)
	catMust(t, e)
	n, e := strconv.Atoi(info.Packets[0].Size)
	catMust(t, e)
	if i < 0 || n < 4 || i+4+n > len(raw) || raw[i] != 0x81 || raw[i+3]&6 != 0 || raw[i+4]&0xe0 != 0 || raw[i+6]&2 == 0 {
		t.Fatal("unexpected raw mono block")
	}
	i += 4
	for _, tc := range []struct {
		name   string
		change func([]byte)
		want   decoderOutcome
	}{
		{"raw-positive", func([]byte) {}, decoderQualified},
		{"channel-mismatch", func(b []byte) { b[i] |= 0x20 }, decoderIndeterminate},
		{"incomplete-terminal", func(b []byte) { b[i+n-1] = 0 }, decoderIndeterminate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bytes.Clone(raw)
			tc.change(b)
			dir, e := os.Open(t.TempDir())
			catMust(t, e)
			defer dir.Close()
			catMust(t, os.WriteFile(filepath.Join(dir.Name(), "audio.mka"), b, 0600))
			f, e := inspectIntentFile(dir, "audio.mka")
			catMust(t, e)
			if f == nil {
				t.Fatal("missing fixture")
			}
			defer f.close()
			got, e := validateDecoderFile(context.Background(), f)
			catMust(t, e)
			if got != tc.want {
				t.Fatalf("decode outcome %s, expected %s", got, tc.want)
			}
		})
	}
}

// Oversubscribe the first dense, unordered Vorbis codebook without
// changing any packet length or CRC. The demuxer's structural mode walk
// remains bounded; the actual decoder must reject the impossible codebook.
func TestConfinedVorbisCodebookNative(t *testing.T) {
	positive, err := os.ReadFile("testdata/media/vorbis.ogg")
	catMust(t, err)
	negative := mutateVorbisSetup(t, positive, func(i int, v byte) byte {
		// The checked fixture starts with a 64-entry dense unordered codebook.
		// Zero its codeword lengths (encoded length minus one): 64 one-bit codes.
		for bit := 0; bit < 8; bit++ {
			p := i*8 + bit
			if p >= 7*8+74 && p < 7*8+74+64*5 {
				v &^= 1 << uint(bit)
			}
		}
		return v
	})
	checkDecoderNative(t, "audio.ogg", "audio/ogg", positive, negative)
}

func TestDecoderAdmissionAndMissingExecutable(t *testing.T) {
	p := t.TempDir()
	data, e := os.ReadFile("testdata/media/aac.m4a")
	catMust(t, e)
	catMust(t, os.WriteFile(filepath.Join(p, "audio.m4a"), data, 0600))
	dir, e := os.Open(p)
	catMust(t, e)
	defer dir.Close()
	input, e := inspectIntentFile(dir, "audio.m4a")
	catMust(t, e)
	if input == nil {
		t.Fatal("missing fixture")
	}
	defer input.close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, e := validateDecoderFile(ctx, input); result != decoderInterrupted || !errors.Is(e, context.Canceled) {
		t.Fatalf("cancelled decoder admission: %v %v", result, e)
	}
	original := decoderExecutable
	decoderExecutable = filepath.Join(p, "missing")
	defer func() { decoderExecutable = original }()
	if result, e := validateDecoderFile(context.Background(), input); result != decoderUnavailable || e != nil {
		t.Fatalf("missing decoder: %v %v", result, e)
	}
	decoderExecutable = original
	if result, e := validateDecoderFile(context.Background(), input); result != decoderQualified || e != nil {
		t.Fatalf("decoder did not recover: %v %v", result, e)
	}
}

// Both independent audio tracks must be structurally complete and decoded.
// A valid first track cannot hide a corrupt second one. Retain the latter
// original privately and never deliver it as an ordinary enclosure.
func TestConfinedDecoderMultipleAudioTracks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "two-audio.m4a")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2", "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=1", "-map", "0:a:0", "-map", "1:a:0", "-map_metadata", "-1", "-c:a", "aac", p)
	pcm := func(path, track string) []byte {
		return mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-map", track, "-f", "s16le", "-")
	}
	first, second := pcm(p, "0:a:0"), pcm(p, "0:a:1")
	if len(first) == 0 || len(second) == 0 || bytes.Equal(first, second) {
		t.Fatal("independent audio tracks missing")
	}
	raw, e := os.ReadFile(p)
	catMust(t, e)
	var info struct{ Packets []struct{ Pos, Size string } }
	catMust(t, json.Unmarshal(mediaTool(t, "ffprobe", "-v", "error", "-select_streams", "a:1", "-show_entries", "packet=pos,size", "-of", "json", p), &info))
	if len(info.Packets) < 2 {
		t.Fatal("second audio packets absent")
	}
	bad := bytes.Clone(raw)
	for _, packet := range info.Packets {
		pos, e := strconv.Atoi(packet.Pos)
		catMust(t, e)
		n, e := strconv.Atoi(packet.Size)
		catMust(t, e)
		if pos < 0 || n <= 0 || pos > len(bad) || n > len(bad)-pos {
			t.Fatal("invalid independent packet extent")
		}
		clear(bad[pos : pos+n])
	}
	broken := filepath.Join(t.TempDir(), "broken.m4a")
	catMust(t, os.WriteFile(broken, bad, 0600))
	if !bytes.Equal(first, pcm(broken, "0:a:0")) {
		t.Fatal("negative control changed first audio")
	}
	if exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", broken, "-map", "0:a", "-f", "null", "-").Run() == nil {
		t.Fatal("second audio negative control decoded")
	}
	checkDecoderNative(t, "two-audio.m4a", "audio/mp4", raw, bad)
	// Independent muxing may put the longer presentation second. Verify
	// the bounded structure and decoder without assuming track order.
	reordered := filepath.Join(t.TempDir(), "reordered.m4a")
	mediaTool(t, "ffmpeg", "-v", "error", "-i", p, "-map", "0:a:1", "-map", "0:a:0", "-c", "copy", reordered)
	if !bytes.Equal(second, pcm(reordered, "0:a:0")) || !bytes.Equal(first, pcm(reordered, "0:a:1")) {
		t.Fatal("reordered audio changed")
	}
	inspect := func(path string) error {
		f, e := os.Open(path)
		catMust(t, e)
		defer f.Close()
		st, e := f.Stat()
		catMust(t, e)
		_, e = inspectMP4(context.Background(), f, st.Size(), &PodcastMeta{retentionOnly: true})
		return e
	}
	catMust(t, inspect(reordered))
	dir, e := os.Open(filepath.Dir(reordered))
	catMust(t, e)
	defer dir.Close()
	input, e := inspectIntentFile(dir, filepath.Base(reordered))
	catMust(t, e)
	if input == nil {
		t.Fatal("reordered fixture missing")
	}
	defer input.close()
	if got, e := validateDecoderFile(context.Background(), input); got != decoderQualified || e != nil {
		t.Fatal("reordered decode", got, e)
	}
	// Ordinary dual-track support must not admit duplicate track identity
	// or sample data aliased across tracks, even in protected retention.
	for _, tc := range []struct {
		kind   string
		offset int
	}{{"tkhd", 16}, {"stco", 12}} {
		t.Run(tc.kind, func(t *testing.T) {
			key := []byte(tc.kind)
			if bytes.Count(raw, key) != 2 {
				t.Fatal("unexpected synthetic box inventory")
			}
			x, y := bytes.Index(raw, key), bytes.LastIndex(raw, key)
			for _, at := range []int{x, y} {
				if at < 4 || at+tc.offset+4 > len(raw) || int(binary.BigEndian.Uint32(raw[at-4:at])) < tc.offset+8 || raw[at+4] != 0 {
					t.Fatal("unexpected synthetic box")
				}
			}
			changed := bytes.Clone(raw)
			copy(changed[y+tc.offset:y+tc.offset+4], raw[x+tc.offset:x+tc.offset+4])
			path := filepath.Join(t.TempDir(), "structural.m4a")
			catMust(t, os.WriteFile(path, changed, 0600))
			if e := inspect(path); !errors.Is(e, errMediaHeld) {
				t.Fatal("aliased structure admitted", e)
			}
		})
	}
}
