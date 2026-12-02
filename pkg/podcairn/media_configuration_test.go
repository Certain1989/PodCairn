package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// Change only the selected logical packet bytes, even if a packet spans
// pages. Recompute every page CRC; tests exercise codec checks, not CRC.
func mutateVorbisSetup(t *testing.T, data []byte, change func(int, byte) byte) []byte {
	t.Helper()
	b := bytes.Clone(data)
	packet, offset := 0, 0
	found := false
	for pos := 0; pos < len(b); {
		n := int(b[pos+26])
		payload := pos + 27 + n
		end := payload
		for _, l := range b[pos+27 : payload] {
			if packet == 2 {
				for j := 0; j < int(l); j++ {
					b[end+j] = change(offset+j, b[end+j])
					found = true
				}
			}
			offset += int(l)
			end += int(l)
			if l < 255 {
				packet++
				offset = 0
			}
		}
		clear(b[pos+22 : pos+26])
		binary.LittleEndian.PutUint32(b[pos+22:], oggCRC(b[pos:end]))
		pos = end
	}
	if !found {
		t.Fatal("setup packet missing")
	}
	return b
}
func corruptVorbisGranule(t *testing.T, b []byte) []byte {
	t.Helper()
	b = bytes.Clone(b)
	for pos := 0; pos < len(b); {
		n := int(b[pos+26])
		end := pos + 27 + n
		for _, l := range b[pos+27 : end] {
			end += int(l)
		}
		if b[pos+5]&4 != 0 {
			binary.LittleEndian.PutUint64(b[pos+6:], binary.LittleEndian.Uint64(b[pos+6:])+10000000)
			clear(b[pos+22 : pos+26])
			binary.LittleEndian.PutUint32(b[pos+22:], oggCRC(b[pos:end]))
			return b
		}
		pos = end
	}
	t.Fatal("EOS missing")
	return nil
}
func mutateALACConfig(t *testing.T, b []byte, change func([]byte)) []byte {
	t.Helper()
	b = bytes.Clone(b)
	marker := []byte{0, 0, 0, 36, 'a', 'l', 'a', 'c'}
	at := bytes.Index(b, marker)
	if at < 0 || at+36 > len(b) {
		t.Fatal("ALAC configuration missing")
	}
	change(b[at+8 : at+36])
	return b
}
func mutateAACConfig(t *testing.T, b []byte) []byte {
	t.Helper()
	b = bytes.Clone(b)
	marker := []byte{5, 0x80, 0x80, 0x80, 5, 0x12, 0x08, 0x56, 0xe5, 0}
	at := bytes.Index(b, marker)
	if at < 0 {
		t.Fatal("AAC configuration missing")
	}
	b[at+6] |= 2 // dependsOnCoreCoder, absent from this profile
	return b
}
func mutateChapterTimeline(t *testing.T, b []byte) []byte {
	t.Helper()
	b = bytes.Clone(b)
	// The generated chapter track has two 1500-tick samples at 1000 Hz.
	marker := []byte{0, 0, 0, 24, 's', 't', 't', 's', 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 5, 0xdc}
	at := bytes.Index(b, marker)
	if at < 0 {
		t.Fatal("chapter timing table missing")
	}
	binary.BigEndian.PutUint32(b[at+20:], 3000)
	// Keep the chapter media header internally consistent, so only a cross-
	// timeline test distinguishes this from the playable original.
	marker = []byte{0, 0, 0, 32, 'm', 'd', 'h', 'd', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3, 0xe8, 0, 0, 0x0b, 0xb8}
	at = bytes.Index(b, marker)
	if at < 0 {
		t.Fatal("chapter media header missing")
	}
	binary.BigEndian.PutUint32(b[at+24:], 6000)
	return b
}

func TestCorruptCodecConfigurationNative(t *testing.T) {
	for _, tc := range []struct {
		name, file, mime string
		mutate           func(*testing.T, []byte) []byte
	}{
		{"vorbis-setup", "vorbis.ogg", "audio/ogg", func(t *testing.T, b []byte) []byte {
			return mutateVorbisSetup(t, b, func(i int, v byte) byte {
				if i >= 7 {
					return 0
				}
				return v
			})
		}},
		{"vorbis-granule", "vorbis.ogg", "audio/ogg", corruptVorbisGranule},
		{"alac-frames", "alac.m4a", "audio/mp4", func(t *testing.T, b []byte) []byte {
			return mutateALACConfig(t, b, func(d []byte) { binary.BigEndian.PutUint32(d[4:], ^uint32(0)) })
		}},
		{"alac-duration", "alac.m4a", "audio/mp4", func(t *testing.T, b []byte) []byte {
			return mutateALACConfig(t, b, func(d []byte) { binary.BigEndian.PutUint32(d[4:], 1024) })
		}},
		{"alac-channels", "alac.m4a", "audio/mp4", func(t *testing.T, b []byte) []byte { return mutateALACConfig(t, b, func(d []byte) { d[13] = 2 }) }},
		{"aac-core-dependency", "aac.m4a", "audio/mp4", mutateAACConfig},
		{"chapter-duration", "chapters.m4b", "audio/mp4", mutateChapterTimeline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			good, e := os.ReadFile("testdata/media/" + tc.file)
			catMust(t, e)
			bad := tc.mutate(t, good)
			if len(bad) != len(good) || bytes.Equal(bad, good) {
				t.Fatal("mutation did not preserve size and change bytes")
			}
			fixture := func(t *testing.T) (*archiveRoots, string, catalogueJob) {
				t.Helper()
				r, _, media := syntheticArchive(t)
				seedCatalogue(t, r.catalogue)
				catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
				item := sampleItem("codec-control", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/"+tc.file)
				item.Enclosure.Length = strconv.Itoa(len(good))
				item.Enclosure.Type = tc.mime
				catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
				j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				return r, media, j
			}
			client := func(data []byte) HTTPClient {
				return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": {tc.mime}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
				})
			}
			t.Run("acquisition", func(t *testing.T) {
				r, _, j := fixture(t)
				if e := ingestCatalogueEpisode(ctx, r, client(bad), j); !errors.Is(e, errMediaHeld) {
					t.Fatalf("invalid codec accepted or wrong failure: %v", e)
				}
				var phase string
				catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
					return c.QueryRowContext(ctx, `SELECT phase FROM episodes WHERE episode_id=?`, j.id).Scan(&phase)
				}))
				if phase != "held" {
					t.Fatal(phase)
				}
				catalogueCount(t, r.catalogue, "intents", 0)
				catalogueCount(t, r.catalogue, "path_claims", 0)
			})
			t.Run("repair", func(t *testing.T) {
				r, media, j := fixture(t)
				catMust(t, ingestCatalogueEpisode(ctx, r, client(good), j))
				var name string
				catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
					return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
				}))
				path := filepath.Join(media, j.folder, name)
				repairBytes(t, path, good)
				catMust(t, os.Remove(path))
				if _, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-replacement", "upstream", localRepairAuthority(), client(bad), qualifiedRepairExchange, nil); !errors.Is(e, errMediaHeld) {
					t.Fatalf("invalid replacement not rejected by qualifier: %v", e)
				}
				repairAbsent(t, path)
				catalogueCount(t, r.catalogue, "intents", 0)
				catalogueCount(t, r.catalogue, "repair_history", 0)
			})
		})
	}
}

func FuzzVorbisSetup(f *testing.F) {
	f.Add([]byte{0, 0, 0, 0})
	b, e := os.ReadFile("testdata/media/vorbis.ogg")
	if e == nil {
		var setup []byte
		packet := 0
		for pos := 0; pos < len(b) && packet < 3; {
			n := int(b[pos+26])
			payload := pos + 27 + n
			end := payload
			for _, l := range b[pos+27 : payload] {
				if packet == 2 {
					setup = append(setup, b[end:end+int(l)]...)
				}
				end += int(l)
				if l < 255 {
					packet++
				}
			}
			pos = end
		}
		if len(setup) > 7 {
			f.Add(setup[7:])
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > maxTagBytes {
			return
		}
		s, ok := parseVorbisSetup(context.Background(), b, 1, 256, 2048)
		if ok && (s == nil || len(s.long) == 0 || len(s.long) > 64) {
			t.Fatal("invalid mode table")
		}
	})
}

// Independently generate ordinary encoder variants, rather than only testing
// the particular configuration bytes in the fixed fixture corpus.
func TestMediaEncoderProfiles(t *testing.T) {
	for _, tc := range []struct{ codec, ext, rate, channels, duration string }{
		{"libvorbis", "ogg", "22050", "1", "0.2"},
		{"libvorbis", "ogg", "48000", "2", "7"},
		{"aac", "m4a", "22050", "2", "0.2"},
		{"aac", "m4a", "48000", "2", "2"},
		{"alac", "m4a", "44100", "2", "2"},
	} {
		t.Run(tc.codec+"-"+tc.rate, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "synthetic."+tc.ext)
			mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration="+tc.duration, "-ar", tc.rate, "-ac", tc.channels, "-c:a", tc.codec, path)
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			st, e := f.Stat()
			catMust(t, e)
			meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
			if tc.ext == "ogg" {
				family, e := inspectOgg(context.Background(), f, st.Size(), &meta)
				catMust(t, e)
				if family != mediaVorbis {
					t.Fatal(family)
				}
			} else {
				_, e = inspectMP4(context.Background(), f, st.Size(), &meta)
				catMust(t, e)
			}
			if len(decodedPCM(t, path)) == 0 {
				t.Fatal("empty decoded audio")
			}
		})
	}
}

func TestContainerPacketQualification(t *testing.T) {
	header := []byte{0xff, 0xfb, 0x90, 0xc0} // 128 kbit/s MPEG-1 Layer III mono at 44.1 kHz
	length := mpegFrameLength(header, 3)
	if samples, version, ok := mpegContainerFrame(header, length, 3, 44100, 1); !ok || samples != 1152 || version != 3 {
		t.Fatal("valid MPEG header rejected")
	}
	for _, tc := range []struct{ size, layer, rate, channels int }{{length - 1, 3, 44100, 1}, {length, 3, 48000, 1}, {length, 3, 44100, 2}, {length, 2, 44100, 1}} {
		if _, _, ok := mpegContainerFrame(header, tc.size, tc.layer, tc.rate, tc.channels); ok {
			t.Fatal("contradictory MPEG packet", tc)
		}
	}
	// One uncompressed mono ALAC sample with explicit sample count and
	// the required terminal element. This checks exact raw-packet accounting.
	var packet []byte
	bit := 0
	put := func(v uint32, n int) {
		for i := n - 1; i >= 0; i-- {
			if bit%8 == 0 {
				packet = append(packet, 0)
			}
			if v&(1<<i) != 0 {
				packet[len(packet)-1] |= 1 << uint(7-bit%8)
			}
			bit++
		}
	}
	put(0, 3)
	put(0, 4)
	put(0, 12)
	put(1, 1)
	put(0, 2)
	put(1, 1)
	put(1, 32)
	put(0x1234, 16)
	put(7, 3)
	if !alacContainerPacket(packet, 4096, 0, 16, 1) {
		t.Fatal("valid raw ALAC packet")
	}
	if alacContainerPacket(packet[:len(packet)-1], 4096, 0, 16, 1) || alacContainerPacket(packet, 4096, 0, 16, 2) {
		t.Fatal("truncated or mismatched ALAC packet")
	}
	path := filepath.Join(t.TempDir(), "ima4")
	b := make([]byte, 68)
	b[35] = 88
	catMust(t, os.WriteFile(path, b, 0600))
	f, e := os.Open(path)
	catMust(t, e)
	catMust(t, inspectCAFIMA4(context.Background(), f, 0, 68, 34))
	f.Close()
	b[35] = 89
	catMust(t, os.WriteFile(path, b, 0600))
	f, e = os.Open(path)
	catMust(t, e)
	defer f.Close()
	if e = inspectCAFIMA4(context.Background(), f, 0, 68, 34); !errors.Is(e, errMediaCodec) {
		t.Fatal("invalid second IMA4 header", e)
	}
	if e = inspectCAFIMA4(context.Background(), f, 0, 67, 34); !errors.Is(e, errMediaCodec) {
		t.Fatal("partial IMA4 packet", e)
	}
}
