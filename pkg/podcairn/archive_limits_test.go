package podcairn

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const limitItem = `<item><guid>one</guid><title>Episode</title><enclosure url="https://example.invalid/one.mp3" type="audio/mpeg"/>%</item>`

// Unusual but harmless feeds are read; nothing a publisher writes at length is
// a reason to refuse every episode.
func TestUnusualFeedsAreRead(t *testing.T) {
	big := strings.Repeat("synthetic words ", 1<<13) // 128 KiB
	embedded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("synthetic"), 1<<18))
	for name, tc := range map[string][2]string{
		"comment":           {"<!--" + big + "-->", ""},
		"element text":      {"", "<x:other>" + strings.Repeat(big, 12) + "</x:other>"},
		"attribute":         {"", `<x:other value="` + big + `"/>`},
		"link":              {"", `<link>https://example.invalid/` + strings.Repeat("a", 9<<10) + `</link>`},
		"link attribute":    {"", `<x:other href="https://example.invalid/` + strings.Repeat("a", 9<<10) + `"/>`},
		"embedded picture":  {"", `<description>&lt;img src="data:image/png;base64,` + embedded + `"&gt;</description>`},
		"embedded in a tag": {"", `<x:other src="data:image/png;base64,` + embedded + `"/>`},
		"character names":   {"", `<description>one&nbsp;two&ndash;three&eacute;</description>`},
		"old document type": {`<!DOCTYPE rss PUBLIC "-//Netscape Communications//DTD RSS 0.91//EN" "http://my.netscape.com/publish/formats/rss-0.91.dtd">`, ""},
		"many attributes":   {"", `<x:other ` + strings.Repeat(`x:a="1" `, 1) + manyAttributes(200) + `/>`},
	} {
		raw := tc[0] + `<rss xmlns:x="urn:synthetic"><channel><title>Example</title>` + strings.Replace(limitItem, "%", tc[1], 1) + `</channel></rss>`
		f, e := ParseFeed([]byte(raw))
		if e != nil || len(f.Channel.Items) != 1 || f.Channel.Items[0].GUID != "one" {
			t.Errorf("%s: %v", name, e)
		} else if name == "character names" && f.Channel.Items[0].Description != "one\u00a0two–threeé" {
			t.Errorf("%s: %q", name, f.Channel.Items[0].Description)
		}
	}
}

func manyAttributes(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("a" + strings.Repeat("b", i) + `="1" `)
	}
	return b.String()
}

// Documents that try to make the reader fetch, expand or recurse are refused.
func TestHostileFeedsAreRefused(t *testing.T) {
	item := strings.Replace(limitItem, "%", "", 1)
	for name, raw := range map[string]string{
		"declared entity":  `<!DOCTYPE rss [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;">]><rss><channel><title>&b;</title>` + item + `</channel></rss>`,
		"external entity":  `<!DOCTYPE rss [<!ENTITY a SYSTEM "file:///etc/passwd">]><rss><channel><title>&a;</title>` + item + `</channel></rss>`,
		"document type in": `<rss><!DOCTYPE rss><channel>` + item + `</channel></rss>`,
		"nesting":          `<rss><channel>` + strings.Repeat("<a>", 5000) + strings.Repeat("</a>", 5000) + item + `</channel></rss>`,
		"attributes":       `<rss><channel><a ` + manyAttributes(maxXMLAttributes+1) + `/>` + item + `</channel></rss>`,
	} {
		if _, e := ParseFeed([]byte(raw)); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Whatever a tag carries, the recording is kept.
func TestLargeTagsAreArchived(t *testing.T) {
	audio, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	text := strings.Repeat("Synthetic lyrics. ", 7<<10) // 126 KiB
	var picture bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 1400, 1400))
	x := uint32(7)
	for i := range im.Pix {
		x = x*1664525 + 1013904223
		im.Pix[i] = byte(x >> 24)
	}
	catMust(t, png.Encode(&picture, im))
	if picture.Len() <= 6<<20 {
		t.Fatal("picture fixture too small")
	}
	var chapters []byte
	for i := range 1500 {
		p := append([]byte{'c', byte('0' + i/1000), byte('0' + i/100%10), byte('0' + i/10%10), byte('0' + i%10), 0}, make([]byte, 16)...)
		binary.BigEndian.PutUint32(p[6:], uint32(i))
		binary.BigEndian.PutUint32(p[10:], uint32(i+1))
		copy(p[14:], "\xff\xff\xff\xff\xff\xff\xff\xff")
		chapters = append(chapters, id3Frame("CHAP", append(p, id3Frame("TIT2", []byte("\x03Synthetic chapter"))...))...)
	}
	for name, body := range map[string][]byte{
		"lyrics":   id3Frame("USLT", []byte("\x03eng\x00"+text)),
		"comment":  id3Frame("COMM", []byte("\x03eng\x00"+text)),
		"picture":  id3Frame("APIC", append([]byte("\x00image/png\x00\x03\x00"), picture.Bytes()...)),
		"chapters": chapters,
	} {
		path := filepath.Join(t.TempDir(), "tagged.mp3")
		catMust(t, os.WriteFile(path, chapterTestTag(4, 0, body, audio), 0600))
		meta := PodcastMeta{FeedURL: "https://example.invalid/feed", descriptiveMetadata: true}
		classifyMetadata(&meta, &EpisodeIndex{})
		meta.retentionOnly = true
		f, e := os.Open(path)
		catMust(t, e)
		st, e := f.Stat()
		catMust(t, e)
		q, e := inspectCatalogueMedia(t.Context(), f, st.Size(), mediaMPEG, catalogueJob{meta: meta, ep: EpisodeEntry{GUID: "synthetic", IdentityKind: "guid"}})
		f.Close()
		if e != nil || q.format != "mp3" {
			t.Errorf("%s: %q %v", name, q.format, e)
		}
	}
}

// Fifty hours of AAC need more table entries than a day-long recording.
func TestLongRecordingTables(t *testing.T) {
	const samples = 50 * 3600 * 44100 / 1024
	b := make([]byte, 8+4*samples)
	binary.BigEndian.PutUint32(b[4:], samples)
	if n, _, e := mp4Table(b, 4); e != nil || n != samples || len(b) > maxTagBytes {
		t.Fatal(n, e)
	}
}

func TestLargeCoversAreKeptAndReduced(t *testing.T) {
	encode := func(w, h int) []byte {
		var b bytes.Buffer
		catMust(t, png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))))
		return b.Bytes()
	}
	b, e := safeCoverBounded(t.Context(), encode(5000, 2500), maxArtworkInputBytes)
	catMust(t, e)
	if im, e := jpeg.DecodeConfig(bytes.NewReader(b)); e != nil || im.Width != 3000 || im.Height != 1500 {
		t.Fatal(im, e)
	}
	path := filepath.Join(t.TempDir(), "cover")
	catMust(t, os.WriteFile(path, encode(20000, 20), 0600))
	f, e := os.Open(path)
	catMust(t, e)
	defer f.Close()
	st, e := f.Stat()
	catMust(t, e)
	kept := &intentFile{file: f, size: st.Size()}
	if _, e = largeArtwork(t.Context(), kept, false); e != nil {
		t.Fatal("original refused: ", e)
	}
	if _, e = largeArtwork(t.Context(), kept, true); e == nil {
		t.Fatal("oversized picture decoded")
	}
}

func TestOversizedFeedIsExplained(t *testing.T) {
	h := NewPollHeartbeat()
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(strings.Repeat(" ", 2<<20)), "application/rss+xml"), nil
	})
	budget := defaultResourceBudgets()
	budget.FeedBytes = 1 << 20
	_, e := fetchFeedPage(client, budget, "https://example.invalid/feed", FeedValidators{}, nil)
	if e == nil {
		t.Fatal("oversized feed read")
	}
	h.Fail("p", failureReason(e))
	if !h.Failed("p") || !strings.Contains(h.FeedProblem("p", budget), "Allowed are 1 MiB (“Largest publisher feed”) and 100,000 episodes") {
		t.Fatal(failureReason(e), h.FeedProblem("p", budget))
	}
	_, e = ParseFeed([]byte("<html>moved</html>"))
	h.Fail("p", failureReason(e))
	if !strings.Contains(h.FeedProblem("p", budget), "did not return a podcast feed") {
		t.Fatal(failureReason(e))
	}
	h.Fail("p", "http-status")
	if !h.Failed("p") || h.FeedProblem("p", budget) != "" {
		t.Fatal("passing fault explained as the feed's own")
	}
}
