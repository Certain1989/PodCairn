package podcairn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

func mp4TestBox(kind string, parts ...[]byte) []byte {
	payload := bytes.Join(parts, nil)
	b := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
	return append(append(b, kind...), payload...)
}

func mp4TestU32(v ...uint32) []byte {
	var b []byte
	for _, x := range v {
		b = binary.BigEndian.AppendUint32(b, x)
	}
	return b
}

type mp4TestTop struct {
	kind       string
	start, end int
}

func mp4TestChildren(t *testing.T, b []byte) []mp4TestTop {
	t.Helper()
	var out []mp4TestTop
	for pos := 0; pos < len(b); {
		n := int(binary.BigEndian.Uint32(b[pos:]))
		if n < 8 || pos+n > len(b) {
			t.Fatal("fixture box layout")
		}
		out = append(out, mp4TestTop{string(b[pos+4 : pos+8]), pos, pos + n})
		pos += n
	}
	return out
}

type timedTextFixture struct {
	pictureRef, pictureTrack bool
	pictures                 int
	staleFree                []byte
}

// Podcast production tools write MPEG-4 timed-text chapters (tx3g, null media
// header) plus a JPEG chapter-picture track referenced as the second chapter
// track, pad the compatible-brand list with zeros and leave stale bytes in
// free boxes. The fixture rebuilds the synthetic AAC fixture in that shape:
// the original audio mdat keeps its offsets; chapter samples follow in a
// second mdat before the rebuilt movie box.
func timedTextM4A(t *testing.T, c timedTextFixture) string {
	t.Helper()
	src, e := os.ReadFile("testdata/media/aac.m4a")
	catMust(t, e)
	top := mp4TestChildren(t, src)
	if top[0].kind != "ftyp" || top[len(top)-1].kind != "moov" || top[0].end-top[0].start < 20 {
		t.Fatal("fixture layout changed")
	}
	out := append([]byte(nil), src[:top[len(top)-1].start]...)
	copy(out[top[0].end-4:top[0].end], "\x00\x00\x00\x00") // zero compatible brand
	moov := src[top[len(top)-1].start+8 : top[len(top)-1].end]

	var movieScale, presentation uint32
	var mvhd, audio, udta []byte
	for _, b := range mp4TestChildren(t, moov) {
		body := moov[b.start+8 : b.end]
		switch b.kind {
		case "mvhd":
			mvhd = append([]byte(nil), body...)
			movieScale = binary.BigEndian.Uint32(body[12:])
			binary.BigEndian.PutUint32(mvhd[len(mvhd)-4:], 4)
		case "trak":
			var parts [][]byte
			for _, a := range mp4TestChildren(t, body) {
				if a.kind == "tkhd" {
					presentation = binary.BigEndian.Uint32(body[a.start+8+20:])
				}
				parts = append(parts, body[a.start:a.end])
				if a.kind == "edts" {
					refs := mp4TestU32(2)
					if c.pictureRef {
						refs = mp4TestU32(2, 3)
					}
					parts = append(parts, mp4TestBox("tref", mp4TestBox("chap", refs)))
				}
			}
			audio = mp4TestBox("trak", parts...)
		case "udta":
			udta = moov[b.start:b.end]
		}
	}
	if movieScale == 0 || presentation < 2 || audio == nil {
		t.Fatal("fixture timing")
	}

	var picture bytes.Buffer
	catMust(t, jpeg.Encode(&picture, image.NewGray(image.Rect(0, 0, 8, 8)), nil))
	texts := [][]byte{{0, 0}, append([]byte{0, 5}, "Intro"...)}
	data := bytes.Join(texts, nil)
	pictureAt := len(out) + 8 + len(data)
	for range c.pictures {
		data = append(data, picture.Bytes()...)
	}
	out = append(out, mp4TestBox("mdat", data)...)
	if c.staleFree != nil {
		out = append(out, mp4TestBox("free", c.staleFree)...)
	}

	identity := mp4TestU32(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)
	tkhd := func(id, flags, w, h uint32) []byte {
		return mp4TestBox("tkhd", mp4TestU32(flags, 0, 0, id, 0, presentation, 0, 0, 0, 0), identity, mp4TestU32(w<<16, h<<16))
	}
	mdhd := mp4TestBox("mdhd", mp4TestU32(0, 0, 0, movieScale, presentation, 0x55c40000))
	hdlr := func(kind string) []byte {
		return mp4TestBox("hdlr", mp4TestU32(0, 0), []byte(kind), make([]byte, 13))
	}
	dinf := mp4TestBox("dinf", mp4TestBox("dref", mp4TestU32(0, 1), mp4TestBox("url ", mp4TestU32(1))))
	table := func(entry []byte, deltas []uint32, sizes []uint32, offset int) []byte {
		stts := mp4TestU32(0, uint32(len(deltas)))
		for _, d := range deltas {
			stts = append(stts, mp4TestU32(1, d)...)
		}
		stsz := mp4TestU32(0, 0, uint32(len(sizes)))
		stsz = append(stsz, mp4TestU32(sizes...)...)
		return mp4TestBox("stbl",
			mp4TestBox("stsd", mp4TestU32(0, 1), entry),
			mp4TestBox("stts", stts),
			mp4TestBox("stsc", mp4TestU32(0, 1, 1, uint32(len(sizes)), 1)),
			mp4TestBox("stsz", stsz),
			mp4TestBox("stco", mp4TestU32(0, 1, uint32(offset))))
	}
	style := append(mp4TestU32(0), 1, 0xff, 0, 0, 0, 0)
	style = append(style, make([]byte, 8)...)
	style = append(style, 0, 0, 0, 0, 0, 1, 0, 0x12, 0xff, 0xff, 0xff, 0xff)
	ftab := mp4TestBox("ftab", []byte{0, 1, 0, 1, 10}, []byte("Sans-Serif"))
	tx3g := mp4TestBox("tx3g", []byte{0, 0, 0, 0, 0, 0, 0, 1}, style, ftab)
	half := presentation / 2
	text := mp4TestBox("trak", tkhd(2, 0, 0, 0), mp4TestBox("mdia", mdhd, hdlr("text"),
		mp4TestBox("minf", mp4TestBox("nmhd", mp4TestU32(0)), dinf,
			table(tx3g, []uint32{half, presentation - half}, []uint32{2, 7}, top[len(top)-1].start+8))))
	tracks := [][]byte{mvhd, audio, text}
	if c.pictureTrack {
		name := make([]byte, 32)
		name[0] = 4
		copy(name[1:], "JPEG")
		entry := mp4TestBox("jpeg", []byte{0, 0, 0, 0, 0, 0, 0, 1}, mp4TestU32(0, 0, 0, 0), []byte{0, 8, 0, 8}, mp4TestU32(0x480000, 0x480000, 0), []byte{0, 1}, name, []byte{0, 24, 0xff, 0xff}, mp4TestBox("btrt", mp4TestU32(0, 0, 0)))
		deltas, sizes := []uint32{presentation}, []uint32{uint32(picture.Len())}
		if c.pictures == 2 {
			deltas, sizes = []uint32{half, presentation - half}, []uint32{uint32(picture.Len()), uint32(picture.Len())}
		}
		vide := mp4TestBox("trak", tkhd(3, 1, 8, 8), mp4TestBox("mdia", mdhd, hdlr("vide"),
			mp4TestBox("minf", mp4TestBox("vmhd", mp4TestU32(1, 0, 0)), dinf, table(entry, deltas, sizes, pictureAt))))
		tracks = append(tracks, vide)
	}
	tracks[0] = mp4TestBox("mvhd", mvhd)
	if udta != nil {
		tracks = append(tracks, udta)
	}
	out = append(out, mp4TestBox("moov", tracks...)...)
	p := filepath.Join(t.TempDir(), "timed-text.m4a")
	catMust(t, os.WriteFile(p, out, 0o600))
	return p
}

func TestMP4TimedTextChaptersWithPictures(t *testing.T) {
	inspect := func(path string, meta PodcastMeta) (string, error) {
		f, e := os.Open(path)
		catMust(t, e)
		defer f.Close()
		st, e := f.Stat()
		catMust(t, e)
		return inspectMP4(t.Context(), f, st.Size(), &meta)
	}
	owner := PodcastMeta{metadataClassified: true, descriptiveMetadata: true}
	retention := PodcastMeta{retentionOnly: true}
	stale := []byte("stale moov copy left by the muxer")

	for name, c := range map[string]timedTextFixture{
		"one-picture-stale-free": {pictureRef: true, pictureTrack: true, pictures: 1, staleFree: stale},
		"picture-per-chapter":    {pictureRef: true, pictureTrack: true, pictures: 2},
		"text-only":              {},
	} {
		path := timedTextM4A(t, c)
		for mode, meta := range map[string]PodcastMeta{"owner": owner, "retention": retention} {
			if ext, e := inspect(path, meta); e != nil || ext != ".m4a" {
				t.Fatalf("%s %s: %q %v", name, mode, ext, e)
			}
		}
	}
	// Opaque free-space bytes are delivered only without a private value of
	// the subscription; they never stop private retention of the original.
	private := owner
	private.privateMetadata = []string{"synthetic-private-token"}
	leaky := timedTextM4A(t, timedTextFixture{staleFree: []byte("x?token=synthetic-private-token")})
	if _, e := inspect(leaky, private); !errors.Is(e, errMediaMetadata) {
		t.Fatalf("private value in free box: %v", e)
	}
	if _, e := inspect(leaky, retention); e != nil {
		t.Fatalf("retention with private free box: %v", e)
	}
	// Free space follows the same owner rule as other opaque metadata: an
	// unseen credentialed link or an active scheme is refused as well.
	for _, v := range []string{"https://other.example/a?token=unseen-value", "javascript:void(0)"} {
		if _, e := inspect(timedTextM4A(t, timedTextFixture{staleFree: []byte(v)}), owner); !errors.Is(e, errMediaMetadata) {
			t.Fatalf("free box %q: %v", v, e)
		}
	}
	for name, c := range map[string]timedTextFixture{
		"unreferenced-pictures": {pictureTrack: true, pictures: 1},
		"missing-picture-track": {pictureRef: true},
	} {
		if _, e := inspect(timedTextM4A(t, c), retention); !errors.Is(e, errMediaHeld) {
			t.Fatalf("%s: %v", name, e)
		}
	}
}

// Podcast production tools commonly write FLAC/Vorbis-comment picture blocks
// with width, height and colour depth left zero. They are advisory; the
// decoded image is still checked, and a declared size must match it.
func TestFLACPictureAdvisoryFieldsZero(t *testing.T) {
	var img bytes.Buffer
	catMust(t, jpeg.Encode(&img, image.NewGray(image.Rect(0, 0, 8, 8)), nil))
	block := func(w, h, depth uint32) []byte {
		var b []byte
		for _, v := range []uint32{3, 10} {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		b = append(b, "image/jpeg"...)
		for _, v := range []uint32{0, w, h, depth, 0, uint32(img.Len())} {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		return append(b, img.Bytes()...)
	}
	for _, c := range []struct {
		name        string
		w, h, depth uint32
		strict, ok  bool
	}{
		{"all-unknown", 0, 0, 0, false, true},
		{"all-unknown-strict", 0, 0, 0, true, true},
		{"declared-strict", 8, 8, 24, true, true},
		{"wrong-size-strict", 9, 8, 24, true, false},
		{"depth-bound", 8, 8, 65, false, false},
	} {
		meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: !c.strict}
		p := passthroughMetadata{ctx: t.Context(), meta: &meta}
		if e := p.flacPicture(block(c.w, c.h, c.depth)); (e == nil) != c.ok || !c.ok && !errors.Is(e, errMediaPicture) {
			t.Fatalf("%s: %v", c.name, e)
		}
	}
}
