package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// inspectScanned inspects b with an earlier audio result and returns the new one.
func inspectScanned(t *testing.T, b []byte, known string) (string, int64, error) {
	t.Helper()
	f, e := os.CreateTemp(t.TempDir(), "audio")
	catMust(t, e)
	defer f.Close()
	_, e = f.Write(b)
	catMust(t, e)
	ctx, scan := withAudioScan(context.Background(), known)
	_, e = inspectCatalogueMedia(ctx, f, int64(len(b)), mediaGeneric, catalogueJob{meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: true}})
	return scan.recorded, scan.length, e
}

// checkAudioScanReuse: a known frame result spares the audio, never the tags,
// and only applies to the extent and revision it was made for.
func checkAudioScanReuse(t *testing.T, raw []byte) {
	t.Helper()
	scan, length, e := inspectScanned(t, raw, "")
	catMust(t, e)
	if _, end, duration, ok := parseAudioScan(scan); !ok || end != int64(len(raw)) || duration == 0 {
		t.Fatalf("result %q", scan)
	}
	damaged := append([]byte(nil), raw...)
	for i := len(raw) / 2; i < len(raw)/2+600; i++ {
		damaged[i] = 0
	}
	if again, same, e := inspectScanned(t, damaged, scan); e != nil || again != "" || same != length {
		t.Fatal("audio read again", again, same, e)
	}
	for _, other := range []string{"", "2" + strings.TrimPrefix(scan, "1"), scan[:len(scan)-1] + ":x", strings.Replace(scan, "1:", "1:1", 1)} {
		if _, _, e := inspectScanned(t, damaged, other); e == nil {
			t.Errorf("damaged audio accepted with %q", other)
		}
	}
}

func TestAudioScanReuse(t *testing.T) {
	for _, name := range []string{"plain.mp3", "audio.flac", "audio.opus", "vorbis.ogg"} {
		t.Run(name, func(t *testing.T) {
			raw, e := os.ReadFile("testdata/media/" + name)
			catMust(t, e)
			checkAudioScanReuse(t, raw)
		})
	}
}

// Every stream of a chained file brings tags of its own, so such a file is
// always read completely. The result of its first stream does not apply to it.
func TestAudioScanChained(t *testing.T) {
	raw, e := os.ReadFile("testdata/media/audio.opus")
	catMust(t, e)
	first, _, e := inspectScanned(t, raw, "")
	catMust(t, e)
	second := append([]byte(nil), raw...)
	for at := 0; at < len(second); {
		size := 27 + int(second[at+26])
		for _, n := range second[at+27 : at+size] {
			size += int(n)
		}
		page := second[at : at+size]
		page[14] ^= 1 // another serial number
		clear(page[22:26])
		binary.LittleEndian.PutUint32(page[22:26], oggCRC(page))
		at += size
	}
	chained := append(append([]byte(nil), raw...), second...)
	for _, known := range []string{"", first} {
		if scan, length, e := inspectScanned(t, chained, known); e != nil || scan != "" || length != 6000 {
			t.Fatalf("known %q: %q, %d ms, %v", known, scan, length, e)
		}
	}
}

// A recording archived before its format had an audio result is read for a
// delivery once, not after every start.
func TestAudioScanAddedOnDeliveryNative(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "large.opus")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=duration=150:sample_rate=48000", "-ac", "2", "-c:a", "libopus", "-b:a", "510k", "-vbr", "off", path)
	raw, e := os.ReadFile(path)
	catMust(t, e)
	if len(raw) <= rssInlineProofBytes {
		t.Fatal("recording too small", len(raw))
	}
	r, _, _ := syntheticArchive(t)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
		}
		return syntheticResponse(req, raw, "audio/ogg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	stored := func() (scan string) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT coalesce(final_scan,'') FROM episodes WHERE episode_id=?`, j.id).Scan(&scan)
		}))
		return scan
	}
	want := stored()
	if want == "" {
		t.Fatal("no audio result with the download")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.Exec(`UPDATE episodes SET final_scan=NULL WHERE episode_id=?`, j.id))
	}))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	if code, _, b := g.exchange(t, "GET", "/archive/"+id+"/media/"+j.id, cred, nil, nil); code != 200 || !bytes.Equal(b, raw) {
		t.Fatal("recording not delivered", code)
	}
	for deadline := time.Now().Add(patience(5 * time.Second)); stored() != want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("result after a delivery %q, want %q", stored(), want)
		}
	}
}

// Formats whose inspection establishes the playing time record it.
func TestAudioLength(t *testing.T) {
	for name, want := range map[string]int64{"plain.mp3": 3057, "audio.flac": 3000, "aac.m4a": 3000, "audio.opus": 3000, "vorbis.ogg": 3000} {
		if got := inspectedLength(t, name); got != want {
			t.Errorf("%s: %d ms, want %d", name, got, want)
		}
	}
	for ms, want := range map[int64]string{0: "", 1: "0:00:00", 59_600: "0:01:00", 3_725_000: "1:02:05"} {
		if got := playingTime(ms); got != want {
			t.Errorf("%d: %q", ms, got)
		}
	}
}

func inspectedLength(t *testing.T, name string) int64 {
	t.Helper()
	f, e := os.Open("testdata/media/" + name)
	catMust(t, e)
	defer f.Close()
	st, e := f.Stat()
	catMust(t, e)
	ctx, scan := withAudioScan(t.Context(), "")
	_, e = inspectCatalogueMedia(ctx, f, st.Size(), mediaGeneric, catalogueJob{meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: true}})
	catMust(t, e)
	return scan.length
}

// The first archive time and the measured length are kept with the episode;
// the time never changes afterwards.
func TestArchivedTimeAndLength(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/feed" {
			return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
		}
		return syntheticResponse(req, raw, "audio/mpeg"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.invalid/feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	before := time.Now().Add(-time.Second)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	v, e := readEpisodeInspection(ctx, r.catalogue, id, j.id, "")
	catMust(t, e)
	if v.Length != "0:00:03" || v.Archived.Before(before) || v.Archived.After(time.Now()) {
		t.Fatalf("recorded %q at %v", v.Length, v.Archived)
	}
	for _, change := range []string{`archived_at=archived_at+1`, `archived_at=NULL`} {
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE episodes SET `+change+` WHERE episode_id=?`, j.id)
			return e
		}); e == nil {
			t.Fatalf("%s accepted", change)
		}
	}
}
