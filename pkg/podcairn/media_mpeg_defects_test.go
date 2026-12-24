package podcairn

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Encoders may leave a zero padding slot between frames that no header
// announces. The bytes are delivered unchanged when the full decode passes.
func TestStrayZeroPadding(t *testing.T) {
	audio := syntheticMPEG(100)
	at := 417 * 40
	insert := func(raw string) []byte {
		return bytes.Join([][]byte{audio[:at], []byte(raw), audio[at:]}, nil)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		ok   bool
	}{
		{"one", insert("\x00"), true},
		{"slot", insert("\x00\x00\x00\x00"), true},
		{"longer", insert("\x00\x00\x00\x00\x00"), false},
		{"other byte", insert("A"), false},
		{"zero then other", insert("\x00A"), false},
		{"leading", append([]byte{0}, audio...), false},
		{"trailing", append(bytes.Clone(audio), 0), false},
		{"trailing slot", append(bytes.Clone(audio), 0, 0, 0, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := os.Create(filepath.Join(t.TempDir(), "raw"))
			catMust(t, e)
			defer f.Close()
			_, e = f.Write(tc.raw)
			catMust(t, e)
			offsets := map[uint32]bool{uint32(at): false}
			ms, e := scanMPEGAudio(t.Context(), f, 0, int64(len(tc.raw)), offsets, 3)
			if !tc.ok {
				if !errors.Is(e, errMediaFrames) {
					t.Fatal("not refused", e)
				}
				return
			}
			catMust(t, e)
			if want := uint64((100*1152*1000 + 44099) / 44100); ms != want || !offsets[uint32(at)] {
				t.Fatal("wrong duration or chapter position", ms, want, offsets)
			}
		})
	}
}

func TestStrayZeroPaddingNative(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	plain, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	at := mp3FrameLength(plain[:4])
	raw := bytes.Join([][]byte{plain[:at], {0}, plain[at:]}, nil)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("decodable original not delivered")
	}
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
}

// Publishers cut recordings without regard to frames. Such a file is delivered
// only when the transfer proved that nothing is missing from the response.
func TestCutLastFrameNative(t *testing.T) {
	ctx := t.Context()
	raw, e := os.ReadFile("testdata/media/truncated.mp3")
	catMust(t, e)
	path := filepath.Join(t.TempDir(), "cut.mp2")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1", "-c:a", "mp2", path)
	layer2, e := os.ReadFile(path)
	catMust(t, e)
	layer2 = layer2[:len(layer2)-1]
	for _, tc := range []struct {
		name    string
		raw     []byte
		length  int64
		framing []string
		ok      bool
	}{
		{"sized", raw, int64(len(raw)), nil, true},
		{"chunked", raw, -1, []string{"chunked"}, true},
		{"unproven", raw, -1, nil, false},
		{"layer 2", layer2, int64(len(layer2)), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			j.ep.EnclosureLength = 0
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Request: req, ContentLength: tc.length, TransferEncoding: tc.framing, Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(tc.raw))}, nil
			})
			e = ingestCatalogueEpisode(ctx, r, client, j)
			if !tc.ok {
				if !errors.Is(e, errMediaLength) {
					t.Fatal("possibly broken-off transfer accepted", e)
				}
				catalogueCount(t, r.catalogue, "protected_originals", 0)
				return
			}
			catMust(t, e)
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("complete response not delivered")
			}
			repairBytes(t, filepath.Join(media, v.folder, v.name), tc.raw)
		})
	}
}
