package podcairn

import (
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// These independently authored fixture helpers construct source bytes; they
// are not a parser or a second media publication implementation.
func id3SyncSize(n int) []byte {
	return []byte{byte(n>>21) & 127, byte(n>>14) & 127, byte(n>>7) & 127, byte(n) & 127}
}
func id3Frame(id string, data []byte) []byte {
	out := make([]byte, 10+len(data))
	copy(out, id)
	copy(out[4:8], id3SyncSize(len(data)))
	copy(out[10:], data)
	return out
}

func chapterTestFrame(version byte, id string, payload []byte) []byte {
	b := id3Frame(id, payload)
	if version == 3 {
		binary.BigEndian.PutUint32(b[4:8], uint32(len(payload)))
	}
	return b
}
func chapterTestTag(version, flags byte, body, audio []byte) []byte {
	if version == 3 && flags&0x80 != 0 {
		var encoded []byte
		for i, v := range body {
			encoded = append(encoded, v)
			if v == 0xff && i+1 < len(body) && (body[i+1] == 0 || body[i+1] >= 0xe0) {
				encoded = append(encoded, 0)
			}
		}
		body = encoded
	}
	b := append([]byte{'I', 'D', '3', version, 0, flags}, id3SyncSize(len(body))...)
	b = append(b, body...)
	return append(b, audio...)
}
func chapterTestPayload(version byte, id string, start, end, first, last uint32, title []byte) []byte {
	p := append([]byte(id), 0)
	for _, v := range []uint32{start, end, first, last} {
		p = binary.BigEndian.AppendUint32(p, v)
	}
	return append(p, chapterTestFrame(version, "TIT2", title)...)
}
func TestID3UnsynchronisedChapterAndOffsets(t *testing.T) {
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	for _, version := range []byte{3, 4} {
		t.Run(string(rune('0'+version)), func(t *testing.T) {
			title := []byte{1, 0xff, 0xfe}
			for _, c := range []byte("Synthetic chapter") {
				title = append(title, c, 0)
			}
			flags := byte(0)
			first, last := uint32(unknownChapterOffset), uint32(unknownChapterOffset)
			frame := chapterTestFrame(version, "CHAP", chapterTestPayload(version, "source-id", 0, 3000, first, last, title))
			if version == 3 {
				flags = 0x80
			} else {
				first = uint32(10 + len(frame))
				last = first + uint32(len(audio))
				frame = chapterTestFrame(version, "CHAP", chapterTestPayload(version, "source-id", 0, 3000, first, last, title))
			}
			raw := chapterTestTag(version, flags, frame, audio)
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
			var name string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
			}))
			path := filepath.Join(media, j.folder, name)
			// Compare to the independently authored complete tag and audio, not
			// to a tag rewritten or interpreted by the retired fixture writer.
			repairBytes(t, path, raw)
		})
	}
}

func TestID3AdverseChapterGraphNative(t *testing.T) {
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	title := []byte("\x03Synthetic chapter")
	chapter := func(id string, end uint32) []byte {
		return id3Frame("CHAP", chapterTestPayload(4, id, 0, end, unknownChapterOffset, unknownChapterOffset, title))
	}
	toc := func(id, child string) []byte {
		return id3Frame("CTOC", append(append(append([]byte(id), 0, 3, 1), []byte(child)...), 0))
	}
	for _, tc := range []struct {
		name string
		tag  []byte
	}{
		{"cycle", append(toc("a", "b"), toc("b", "a")...)}, {"missing-child", append(chapter("one", 3000), toc("root", "missing")...)}, {"duplicate-id", append(chapter("one", 3000), chapter("one", 3000)...)}, {"linked-picture", id3Frame("APIC", []byte("\x00-->\x00\x03\x00https://example.invalid/cover"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			// Recognizable audio is kept, but never delivered.
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(chapterTestTag(4, 0, tc.tag, audio)), j))
			requirePrivateOriginal(t, r, j.id)
			catalogueCount(t, r.catalogue, "intents", 0)
		})
	}
}

// Publishers leave chapters that end after the audio, repeat a title and
// write short numbers. The audio is sound, so the file is delivered as it is.
func TestID3PublisherChapterQuirksNative(t *testing.T) {
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	title := chapterTestFrame(4, "TIT2", []byte("\x03Synthetic title"))
	chapter := func(id string, start, end uint32) []byte {
		p := chapterTestPayload(4, id, start, end, unknownChapterOffset, unknownChapterOffset, []byte("\x03Synthetic chapter"))
		return chapterTestFrame(4, "CHAP", p)
	}
	doubled := chapterTestPayload(4, "one", 0, 1000, unknownChapterOffset, unknownChapterOffset, []byte("\x03Synthetic chapter"))
	doubled = append(doubled, title...)
	for _, tc := range []struct {
		name string
		tag  []byte
	}{
		{"ends-after-audio", append(chapter("one", 0, 1000), chapter("two", 1000, 27000)...)},
		{"starts-after-audio", append(chapter("one", 0, 1000), chapter("two", 3600000, 3610000)...)},
		{"title-twice", append(append(append([]byte{}, title...), title...), chapter("one", 0, 1000)...)},
		{"chapter-title-twice", chapterTestFrame(4, "CHAP", doubled)},
		{"track-digit", append(chapterTestFrame(4, "TRCK", []byte("\x004")), chapter("one", 0, 27000)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			raw := chapterTestTag(4, 0, tc.tag, audio)
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("sound audio kept private for its chapters")
			}
			var name string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT exact_name FROM path_claims WHERE episode_id=?`, j.id).Scan(&name)
			}))
			repairBytes(t, filepath.Join(media, j.folder, name), raw)
		})
	}
}
