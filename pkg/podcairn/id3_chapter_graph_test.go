package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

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
			ctx := context.Background()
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
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			st, e := f.Stat()
			catMust(t, e)
			start, end, frames, e := inspectMP3Tag(f, st.Size())
			catMust(t, e)
			p := id3Preserver{ctx: ctx, meta: &PodcastMeta{metadataClassified: true, descriptiveMetadata: true}}
			n := 0
			for _, v := range frames {
				if v.id != "CHAP" {
					continue
				}
				n++
				c, e := p.chapter(v)
				catMust(t, e)
				if c.times != [2]uint32{0, 3000} || !bytes.Contains(c.nested, []byte("Synthetic chapter")) {
					t.Fatal("chapter title or time changed")
				}
				want := [2]uint32{unknownChapterOffset, unknownChapterOffset}
				if version == 4 {
					want = [2]uint32{uint32(start), uint32(end)}
				}
				if c.offsets != want {
					t.Fatal("offset translation", c.offsets, want)
				}
			}
			if n != 1 {
				t.Fatal("chapter missing")
			}
			final, e := os.ReadFile(path)
			catMust(t, e)
			if !bytes.HasSuffix(final, audio) {
				t.Fatal("MPEG bytes changed")
			}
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
		{"cycle", append(toc("a", "b"), toc("b", "a")...)}, {"missing-child", append(chapter("one", 3000), toc("root", "missing")...)}, {"duplicate-id", append(chapter("one", 3000), chapter("one", 3000)...)}, {"outside-duration", chapter("one", 10000000)}, {"linked-picture", id3Frame("APIC", []byte("\x00-->\x00\x03\x00https://example.invalid/cover"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			if e = ingestCatalogueEpisode(ctx, r, nativeFixtureClient(chapterTestTag(4, 0, tc.tag, audio)), j); e == nil {
				t.Fatal("adverse ID3 admitted")
			}
			var phase string
			catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
				return c.QueryRowContext(ctx, `SELECT phase FROM episodes WHERE episode_id=?`, j.id).Scan(&phase)
			}))
			if phase != "held" {
				t.Fatal("not held", phase)
			}
			catalogueCount(t, r.catalogue, "intents", 0)
		})
	}
}
