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

// Independently constructed ID3v2.3 tags modelled on forms observed from
// hosting and ad-insertion services. Only synthetic text and pixels are used.
func publisherTagFrame(id string, data []byte) []byte {
	b := append([]byte(id), 0, 0, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(b[4:8], uint32(len(data)))
	return append(b, data...)
}

func utf16Text(s string) []byte {
	b := []byte{0xff, 0xfe}
	for _, r := range s {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

func publisherTaggedMP3(t *testing.T, frames ...[]byte) string {
	t.Helper()
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	body := bytes.Join(frames, nil)
	raw := append([]byte{'I', 'D', '3', 3, 0, 0}, id3SyncSize(len(body))...)
	raw = append(append(raw, body...), audio...)
	name := filepath.Join(t.TempDir(), "tagged.mp3")
	catMust(t, os.WriteFile(name, raw, 0600))
	return name
}

type publisherTagMode int

const (
	publisherDescriptive publisherTagMode = iota
	publisherStrict
	publisherProtected
)

func inspectPublisherTag(t *testing.T, name string, mode publisherTagMode, guid string, private ...string) error {
	t.Helper()
	f, e := os.Open(name)
	catMust(t, e)
	defer f.Close()
	st, e := f.Stat()
	catMust(t, e)
	j := catalogueJob{meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: mode != publisherStrict, privateMetadata: private, retentionOnly: mode == publisherProtected}}
	if guid != "" {
		j.ep = EpisodeEntry{GUID: guid, IdentityKind: "guid"}
	}
	q, e := inspectCatalogueMedia(t.Context(), f, st.Size(), mediaMPEG, j)
	if e == nil && q.format != "mp3" {
		t.Fatalf("qualified format %q", q.format)
	}
	return e
}

// The owner rule delivers publisher material that the structural allow-list
// does not interpret unless it carries a known private value; conservative
// redaction keeps the strict allow-list and retention accepts every form.
func TestPublisherID3TagForms(t *testing.T) {
	title := publisherTagFrame("TIT2", append([]byte{1}, utf16Text("3. A Synthetic Collapse")...))
	// Comment-style lyrics frame as written by an ad-insertion service: UTF-16
	// little-endian, upper-case language code.
	lyrics := publisherTagFrame("USLT", append([]byte{1, 'E', 'N', 'G', 0xfe, 0xff, 0, 0}, utf16Text("Summary placeholder 42")...))
	badLanguage := publisherTagFrame("USLT", append([]byte{0, 'E', '1', 'G', 0}, "Synthetic notes"...))
	unspecified := publisherTagFrame("COMM", append([]byte{0, 0, 0, 0, 0}, "Synthetic comment"...))
	blank := publisherTagFrame("COMM", append([]byte{0, ' ', ' ', ' ', 0}, "Synthetic comment"...))
	// Picture whose declared type is incomplete and whose payload is text.
	brokenPicture := publisherTagFrame("APIC", append([]byte{0}, "image/\x00\x00image\x00\xc3\xbf\xc3\x98synthetic"...))
	const ownGUID = "synthetic-episode-guid-7d1e"
	guid := publisherTagFrame("TGID", append([]byte{0}, ownGUID...))
	private := publisherTagFrame("PRIV", append([]byte("com.example.synthetic\x00"), 0, 1, 2, 3, 0xfe, 0x80))
	privateSecret := publisherTagFrame("PRIV", append([]byte("com.example.synthetic\x00"), utf16Text("listener-SYNTHETIC-TOKEN-91")...))
	upperSecret := publisherTagFrame("TXXX", append([]byte{0}, "Ref\x00LISTENER-SYNTHETIC-TOKEN-91"...))
	geob := publisherTagFrame("GEOB", append([]byte{0}, "application/octet-stream\x00\x00\x00\x01\x02\x03"...))
	token := "listener-synthetic-token-91"

	for _, tc := range []struct {
		name       string
		frames     [][]byte
		guid       string
		private    []string
		public     error
		strictHeld bool
	}{
		{"upper-case language", [][]byte{title, lyrics}, "", nil, nil, true},
		{"invalid language", [][]byte{title, badLanguage}, "", nil, nil, true},
		{"unspecified language", [][]byte{title, unspecified}, "", nil, nil, true},
		{"blank language", [][]byte{title, blank}, "", nil, nil, true},
		{"undecodable picture", [][]byte{title, lyrics, brokenPicture}, "", nil, nil, true},
		{"undecodable picture with private value", [][]byte{title, publisherTagFrame("APIC", append([]byte{0}, "image/\x00\x00x\x00"+token...))}, "", []string{token}, errMediaPrivacy, true},
		{"another episode identifier", [][]byte{title, guid}, "other-guid", []string{ownGUID}, errMediaPrivacy, true},
		{"own episode identifier", [][]byte{title, guid}, ownGUID, []string{ownGUID}, nil, true},
		{"public identifier", [][]byte{title, guid}, "", nil, nil, true},
		{"proprietary frame", [][]byte{title, private, geob}, "", []string{token}, nil, true},
		{"proprietary frame with UTF-16 private value", [][]byte{title, privateSecret}, "", []string{token}, errMediaPrivacy, true},
		{"user text with upper-case private value", [][]byte{title, upperSecret}, "", []string{token}, errMediaPrivacy, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := publisherTaggedMP3(t, tc.frames...)
			if e := inspectPublisherTag(t, name, publisherDescriptive, tc.guid, tc.private...); !errors.Is(e, tc.public) || tc.public == nil && e != nil {
				t.Fatalf("descriptive inspection: %v, want %v", e, tc.public)
			}
			if e := inspectPublisherTag(t, name, publisherStrict, tc.guid, tc.private...); tc.strictHeld != errors.Is(e, errMediaHeld) {
				t.Fatalf("conservative inspection: %v", e)
			}
			if e := inspectPublisherTag(t, name, publisherProtected, tc.guid, tc.private...); e != nil {
				t.Fatalf("protected inspection: %v", e)
			}
		})
	}
}

func syntheticExif(order binary.AppendByteOrder, sub []uint16) []byte {
	b := []byte("MM\x00\x2a\x00\x00\x00\x08")
	if order == binary.AppendByteOrder(binary.LittleEndian) {
		b = []byte("II\x2a\x00\x08\x00\x00\x00")
	}
	bo := order.(binary.ByteOrder)
	entry := func(tag, typ uint16, value uint32) []byte {
		e := make([]byte, 12)
		bo.PutUint16(e, tag)
		bo.PutUint16(e[2:], typ)
		bo.PutUint32(e[4:], 1)
		if typ == 3 {
			bo.PutUint16(e[8:], uint16(value))
		} else {
			bo.PutUint32(e[8:], value)
		}
		return e
	}
	ifd := func(entries ...[]byte) []byte {
		out := order.AppendUint16(nil, uint16(len(entries)))
		for _, e := range entries {
			out = append(out, e...)
		}
		return append(out, 0, 0, 0, 0)
	}
	if sub == nil {
		return append(b, ifd(entry(0x0112, 3, 1))...)
	}
	b = append(b, ifd(entry(0x0112, 3, 1), entry(0x8769, 4, 8+30))...)
	var entries [][]byte
	for _, tag := range sub {
		entries = append(entries, entry(tag, 4, 8))
	}
	return append(b, ifd(entries...)...)
}

func TestImageExifTechnicalSubIFD(t *testing.T) {
	p := passthroughMetadata{ctx: t.Context(), meta: &PodcastMeta{metadataClassified: true, descriptiveMetadata: true}}
	for _, order := range []binary.AppendByteOrder{binary.BigEndian, binary.LittleEndian} {
		for _, tc := range []struct {
			name string
			sub  []uint16
			ok   bool
		}{
			{"primary only", nil, true},
			{"pixel dimensions", []uint16{0xa002, 0xa003}, true},
			{"capture time", []uint16{0xa002, 0x9003}, false},
			{"maker note", []uint16{0x927c}, false},
		} {
			if got := p.imageEXIF(syntheticExif(order, tc.sub)); got != tc.ok {
				t.Fatalf("%v %s: qualified %v, want %v", order, tc.name, got, tc.ok)
			}
		}
	}
	// A sub-IFD pointer back into the primary directory overlaps it.
	loop := syntheticExif(binary.BigEndian, []uint16{0xa002})
	binary.BigEndian.PutUint32(loop[8+2+12+8:], 8)
	if p.imageEXIF(loop) {
		t.Fatal("overlapping Exif directory qualified")
	}
	// The complete picture check accepts such a JPEG.
	var encoded bytes.Buffer
	catMust(t, jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, 8, 8)), nil))
	exif := append([]byte("Exif\x00\x00"), syntheticExif(binary.BigEndian, []uint16{0xa002, 0xa003})...)
	segment := append([]byte{0xff, 0xe1, 0, 0}, exif...)
	binary.BigEndian.PutUint16(segment[2:], uint16(len(exif)+2))
	picture := append(append([]byte{0xff, 0xd8}, segment...), encoded.Bytes()[2:]...)
	if e := p.picture("image/jpeg", picture, 0, 0); e != nil {
		t.Fatalf("picture with technical Exif: %v", e)
	}
	// Camera metadata is the publisher's own disclosure under the owner rule,
	// unless it carries a private value; conservative redaction refuses it.
	camera := func(extra string) []byte {
		exif := append(append([]byte("Exif\x00\x00"), syntheticExif(binary.BigEndian, []uint16{0xa002, 0x9003})...), extra...)
		segment := append([]byte{0xff, 0xe1, 0, 0}, exif...)
		binary.BigEndian.PutUint16(segment[2:], uint16(len(exif)+2))
		return append(append([]byte{0xff, 0xd8}, segment...), encoded.Bytes()[2:]...)
	}
	if e := p.picture("image/jpeg", camera(""), 0, 0); e != nil {
		t.Fatalf("picture with camera Exif: %v", e)
	}
	p.meta.privateMetadata = []string{"synthetic-private-path"}
	if e := p.picture("image/jpeg", camera("SYNTHETIC-PRIVATE-PATH"), 0, 0); !errors.Is(e, errMediaPrivacy) {
		t.Fatalf("picture with private value: %v", e)
	}
	strict := passthroughMetadata{ctx: t.Context(), meta: &PodcastMeta{metadataClassified: true}}
	if e := strict.picture("image/jpeg", camera(""), 0, 0); e == nil {
		t.Fatal("conservative redaction delivered camera Exif")
	}
}
