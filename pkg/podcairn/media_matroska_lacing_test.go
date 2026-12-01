package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Independently encoded Opus packets, remuxed into each of the three standard
// lacing modes; FFmpeg must decode the remux to precisely the original PCM.
func TestMatroskaLacingNative(t *testing.T) {
	for _, mode := range []byte{2, 4, 6} {
		t.Run(map[byte]string{2: "xiph", 4: "fixed", 6: "ebml"}[mode], func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			in := filepath.Join(dir, "input.mka")
			laced := filepath.Join(dir, "laced.mka")
			args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "libopus", "-b:a", "64k", "-write_crc32", "0"}
			if mode == 4 {
				args = append(args, "-vbr", "off")
			}
			mediaTool(t, "ffmpeg", append(args, in)...)
			src, e := os.ReadFile(in)
			catMust(t, e)
			raw := laceTestRemux(t, src, mode)
			catMust(t, os.WriteFile(laced, raw, 0600))
			pcm := decodedPCM(t, laced)
			if len(pcm) == 0 || !bytes.Equal(pcm, decodedPCM(t, in)) {
				t.Fatal("independent decoded audio changed in laced fixture")
			}
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("laced", "Laced episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/laced.mka")
			item.Enclosure.Type = "audio/x-matroska"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return syntheticResponse(req, raw, "audio/x-matroska"), nil
			})
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary laced audio protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(body, raw) {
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

// The fixture builder intentionally writes fresh element lengths and drops
// seek indexes, rather than modifying any archived file. FFmpeg verifies the
// resulting packet sequence, including the final discard padding.
func laceTestRemux(t *testing.T, src []byte, mode byte) []byte {
	t.Helper()
	type element struct {
		id        uint64
		data, raw []byte
	}
	split := func(b []byte) []element {
		var out []element
		for len(b) > 0 {
			id, n, ok := ebmlVint(b, true)
			if !ok {
				t.Fatal("fixture ID")
			}
			size, m, ok := ebmlVint(b[n:], false)
			if !ok || size > uint64(len(b)-n-m) {
				t.Fatal("fixture length")
			}
			end := n + m + int(size)
			out = append(out, element{id, b[n+m : end], b[:end]})
			b = b[end:]
		}
		return out
	}
	// Four-byte VINTs are deliberately used for sizes/deltas, independent of
	// the archive's decoder's length choices.
	vint := func(n int64) []byte {
		if n < 0 || n >= 0x0fffffff {
			t.Fatal("fixture size")
		}
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n)|0x10000000)
		return b[:]
	}
	elem := func(id uint64, b []byte) []byte {
		var a [8]byte
		binary.BigEndian.PutUint64(a[:], id)
		x := append([]byte{}, bytes.TrimLeft(a[:], "\x00")...)
		x = append(x, vint(int64(len(b)))...)
		return append(x, b...)
	}
	root := split(src)
	if len(root) != 2 || root[1].id != 0x18538067 {
		t.Fatal("fixture segment")
	}
	var segment []byte
	changed := false
	for _, e := range split(root[1].data) {
		switch e.id {
		case 0x114d9b74, 0x1c53bb6b, 0xec: // stale index or padding
		case 0x1654ae6b:
			var tracks []byte
			for _, tr := range split(e.data) {
				var fields []byte
				for _, f := range split(tr.data) {
					if f.id == 0x9c {
						continue
					}
					fields = append(fields, f.raw...)
				}
				fields = append(fields, elem(0x9c, []byte{1})...)
				tracks = append(tracks, elem(tr.id, fields)...)
			}
			segment = append(segment, elem(e.id, tracks)...)
		case 0x1f43b675:
			var cluster []byte
			cs := split(e.data)
			for i := 0; i < len(cs); i++ {
				if !changed && i+2 < len(cs) && cs[i].id == 0xa3 && cs[i+1].id == 0xa3 && cs[i+2].id == 0xa3 {
					blocks := [][]byte{cs[i].data, cs[i+1].data, cs[i+2].data}
					if len(blocks[0]) < 5 || len(blocks[1]) < 5 || len(blocks[2]) < 5 {
						t.Fatal("short fixture")
					}
					for _, b := range blocks {
						if b[0] != 0x81 || b[3]&6 != 0 {
							t.Fatal("fixture track")
						}
					}
					a, b, c := blocks[0][4:], blocks[1][4:], blocks[2][4:]
					payload := append([]byte{}, blocks[0][:4]...)
					payload[3] |= mode
					payload = append(payload, 2)
					switch mode {
					case 2:
						for _, n := range []int{len(a), len(b)} {
							for n >= 255 {
								payload = append(payload, 255)
								n -= 255
							}
							payload = append(payload, byte(n))
						}
					case 4:
						if len(a) != len(b) || len(b) != len(c) {
							t.Fatal("fixed frame lengths")
						}
					case 6:
						payload = append(payload, vint(int64(len(a)))...)
						payload = append(payload, vint(int64(len(b)-len(a))+0x07ffffff)...)
					}
					payload = append(payload, a...)
					payload = append(payload, b...)
					payload = append(payload, c...)
					cluster = append(cluster, elem(0xa3, payload)...)
					i += 2
					changed = true
				} else {
					cluster = append(cluster, cs[i].raw...)
				}
			}
			segment = append(segment, elem(e.id, cluster)...)
		default:
			segment = append(segment, e.raw...)
		}
	}
	if !changed {
		t.Fatal("no consecutive fixture packets")
	}
	return append(append([]byte{}, root[0].raw...), elem(root[1].id, segment)...)
}

func TestMatroskaLacingInvalid(t *testing.T) {
	for _, tc := range []struct {
		mode byte
		b    []byte
	}{
		{2, []byte{0, 1, 2}}, {2, []byte{1, 255}}, {2, []byte{1, 2, 1, 2}}, {4, []byte{2, 1, 2, 3, 4}}, {4, []byte{1}}, {6, []byte{1, 0}}, {6, []byte{2, 0x81, 0x80, 1, 2}}, {6, []byte{1, 0x85, 1, 2}},
	} {
		if _, ok := ebmlLacedPackets(tc.b, tc.mode); ok {
			t.Fatalf("accepted malformed lacing: %d %x", tc.mode, tc.b)
		}
	}
}

func FuzzMatroskaLacing(f *testing.F) {
	f.Add([]byte{1, 1, 2, 3}, byte(2))
	f.Add([]byte{1, 1, 2}, byte(4))
	f.Add([]byte{1, 0x81, 1, 2}, byte(6))
	f.Fuzz(func(t *testing.T, data []byte, mode byte) {
		if len(data) > 1<<20 {
			return
		}
		packets, ok := ebmlLacedPackets(data, mode&6)
		if !ok {
			return
		}
		if len(packets) == 0 || len(packets) > 256 {
			t.Fatal("invalid packet count")
		}
		total := 0
		for _, packet := range packets {
			if len(packet) == 0 || len(packet) > len(data)-total {
				t.Fatal("invalid packet extent")
			}
			total += len(packet)
		}
		if !bytes.Equal(bytes.Join(packets, nil), data[len(data)-total:]) {
			t.Fatal("packet sequence changed")
		}
	})
}
