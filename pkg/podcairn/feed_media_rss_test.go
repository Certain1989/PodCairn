package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const mediaRSSPrefix = `<rss xmlns:m="http://search.yahoo.com/mrss/" xmlns:p="https://podcastindex.org/namespace/1.0" xmlns:x="urn:synthetic:wrong">`
const mediaRSSFeedURL = "https://publisher.example/series/feed.xml"
const mediaRSSLocator = "https://publisher.example/audio/recording%2Fpart.mp3?edition=2&key=sample%2bkey"

func mediaRSSItem(declarations string) string {
	return mediaRSSPrefix + `<channel><title>Series</title><item><guid>recording</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>` + declarations + `</item></channel></rss>`
}

func TestMediaRSSAudioAuthority(t *testing.T) {
	const direct = `<m:content url="https://publisher.example/audio/recording%2Fpart.mp3?edition=2&amp;key=sample%2bkey" type="audio/mpeg" fileSize="42"/>`
	const grouped = `<m:group xml:base="../audio/"><m:content xml:base="./" url="recording%2Fpart.mp3?edition=2&amp;key=sample%2bkey" medium="audio" fileSize="42"/></m:group>`
	const other = `<m:content url="https://publisher.example/audio/other.mp3" type="audio/mpeg" isDefault="true"/>`
	const sameAlt = `<p:alternateEnclosure type="audio/mpeg" length="42"><p:source uri="https://publisher.example/audio/recording%2Fpart.mp3?edition=2&amp;key=sample%2bkey"/></p:alternateEnclosure>`
	const otherAlt = `<p:alternateEnclosure type="audio/mpeg"><p:source uri="https://publisher.example/audio/other.mp3"/></p:alternateEnclosure>`
	const video = `<m:content url="https://publisher.example/video.mp4" medium="video" type="video/mp4"/>`
	for _, tc := range []struct {
		name, decl, loc string
		length          int64
		validLength     bool
		refuse          bool
	}{
		{"direct", direct, mediaRSSLocator, 42, true, false},
		{"grouped", grouped, mediaRSSLocator, 42, true, false},
		{"equivalent", direct + grouped, mediaRSSLocator, 42, true, false},
		{"same-alternate", direct + sameAlt, mediaRSSLocator, 42, true, false},
		{"conflicting-advisory", direct + strings.Replace(grouped, `fileSize="42"`, `fileSize="43"`, 1), mediaRSSLocator, 0, false, false},
		{"malformed-advisory", strings.Replace(direct, `fileSize="42"`, `fileSize="broken"`, 1), mediaRSSLocator, 0, false, false},
		{"standard-precedence", `<enclosure url="https://media.example/original.mp3" length="1"/>` + direct + other + video, "https://media.example/original.mp3", 1, true, false},
		{"explicit-empty-standard", `<enclosure/>` + direct, "", 0, true, false},
		{"default-not-authority", direct + other, "", 0, false, true},
		{"reverse-default", other + direct, "", 0, false, true},
		{"contrary-alternate", direct + otherAlt, "", 0, false, true},
		{"contrary-video", direct + video, "", 0, false, true},
		{"mixed-medium", strings.Replace(direct, `type="audio/mpeg"`, `medium="video" type="audio/mpeg"`, 1), "", 0, false, true},
		{"unsafe-relative", `<m:content xml:base="http://publisher.example/" url="audio.mp3" medium="audio"/>`, "", 0, false, true},
		{"invalid-base", `<m:content xml:base="https://publisher.example/%zz/" url="audio.mp3" medium="audio"/>`, "", 0, false, true},
		{"foreign-attribute", `<m:content x:url="https://media.example/audio.mp3" type="audio/mpeg"/>`, "", 0, false, true},
		{"video-only", video, "", 0, true, false},
		{"unknown-type", `<m:content url="https://media.example/audio.mp3"/>`, "", 0, true, false},
		{"wrong-namespace", `<x:content url="https://media.example/audio.mp3" type="audio/mpeg"/>`, "", 0, true, false},
		{"nested-extension", `<x:unknown>` + direct + `</x:unknown>`, "", 0, true, false},
		{"group-thumbnail", `<m:group><m:thumbnail url="https://media.example/art.png"/>` + direct + `</m:group>`, mediaRSSLocator, 42, true, false},
		{"nested-edition", strings.Replace(direct, `/>`, `>`+other+`</m:content>`, 1), "", 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := parseFeedScoped([]byte(mediaRSSItem(tc.decl)), nil, mediaRSSFeedURL)
			if tc.refuse {
				if f != nil || !errors.Is(e, errAmbiguousEnclosure) {
					t.Fatal("competing or ineligible audio authority admitted", e)
				}
				return
			}
			catMust(t, e)
			item := f.Channel.Items[0]
			length, valid, e := itemAdvisoryLength(item)
			catMust(t, e)
			if item.Enclosure.URL != tc.loc || length != tc.length || valid != tc.validLength {
				t.Fatalf("unexpected authority: %+v %d %v", item.Enclosure, length, valid)
			}
			if strings.Contains(tc.decl, "<m:") && !strings.Contains(item.PublisherMetadata, mediaRSSNamespace) {
				t.Fatal("Media RSS evidence lost")
			}
		})
	}
	var excess strings.Builder
	for i := 0; i <= maxStandardEnclosureDeclarations; i++ {
		fmt.Fprintf(&excess, `<m:content url="https://media.example/audio.mp3" type="audio/mpeg" fileSize="%d"/>`, i)
	}
	if f, e := parseFeedScoped([]byte(mediaRSSItem(excess.String())), nil, mediaRSSFeedURL); f != nil || !errors.Is(e, errXMLBounds) {
		t.Fatal("variant cap not enforced", e)
	}
}

func TestMediaRSSArchiveLifecycle(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	const source = mediaRSSFeedURL
	const decl = `<m:group xml:base="../audio/"><m:description>Distinct group description</m:description><m:thumbnail time="00:00:05" url="other.png"/><m:content medium="audio" type="audio/mpeg" url="recording%%2Fpart.mp3?edition=2&amp;key=sample%%2bkey" fileSize="%s"/></m:group>`
	first := fmt.Sprintf(decl, strconv.Itoa(len(raw)))
	body := mediaRSSItem(first + `<description>Canonical notes</description>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case source:
			return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
		case mediaRSSLocator:
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			t.Fatal("unexpected acquisition outside explicit resource")
			return nil, nil
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, e)
	job, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if job.ep.EnclosureURL != mediaRSSLocator || job.ep.EnclosureLength != int64(len(raw)) {
		t.Fatal("Media RSS job authority or size lost")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	before, e := loadVerificationTarget(ctx, r.catalogue, id, job.id)
	catMust(t, e)
	check := func(r *archiveRoots, variant string) {
		t.Helper()
		catalogueCount(t, r.catalogue, "episodes", 1)
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			var n int64
			if e := q.QueryRowContext(ctx, `SELECT advisory_length FROM episodes WHERE episode_id=?`, job.id).Scan(&n); e != nil {
				return e
			}
			if n != int64(len(raw)) {
				t.Fatal("prior positive advisory witness erased")
			}
			var data []byte
			if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal=0`, id).Scan(&data); e != nil {
				return e
			}
			var item RSSItem
			if e := json.Unmarshal(data, &item); e != nil {
				return e
			}
			if item.Enclosure.URL != mediaRSSLocator || !strings.Contains(item.PublisherMetadata, variant) || !strings.Contains(item.PublisherMetadata, "Distinct group description") || !strings.Contains(item.PublisherMetadata, "BaseDeclarations") {
				t.Fatal("accepted raw declaration, role or scope lost")
			}
			return nil
		}))
		now, e := loadVerificationTarget(ctx, r.catalogue, id, job.id)
		catMust(t, e)
		if now.hash != before.hash || now.folder != before.folder || now.name != before.name {
			t.Fatal("original identity changed")
		}
		assertUpgradeBytes(t, filepath.Join(media, now.folder, now.name), raw)
	}
	check(r, strconv.Itoa(len(raw)))
	body = mediaRSSItem(fmt.Sprintf(decl, "broken") + `<description>Canonical notes</description>`)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r, "broken")
	repair, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, job.id)
	catMust(t, e)
	if repair.id != job.id || repair.ep.EnclosureURL != mediaRSSLocator || repair.ep.EnclosureLength != int64(len(raw)) {
		t.Fatal("repair lost scoped authority or prior advisory witness")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check(r, "broken")
	body = mediaRSSItem(first + `<m:content type="audio/mpeg" url="https://media.example/second.mp3" isDefault="true"/>`)
	if e := refreshCatalogue(ctx, r, client, id, nil); !errors.Is(e, errAmbiguousEnclosure) {
		t.Fatal("distinct resource admitted", e)
	}
	check(r, "broken")
	body = mediaRSSItem(first + `<description>Canonical notes</description>`)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	check(r, strconv.Itoa(len(raw)))
	g := newRSSNativeTLS(t, r)
	g.action(t, "/distribution", "enable", "", 303)
	path := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, path, "enable", "", 303)
	cred := g.action(t, path, "create", "", 200)
	code, _, b := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
	if code != 200 {
		t.Fatal("archive feed unavailable", code)
	}
	var doc rssDocument
	catMust(t, xml.Unmarshal(b, &doc))
	if len(doc.Channel.Items) != 1 || doc.Channel.Items[0].Enclosure.Length != int64(len(raw)) || !strings.Contains(string(b), "Canonical notes") || strings.Contains(string(b), "sample%2bkey") || strings.Contains(string(b), "Distinct group description") {
		t.Fatal("archive RSS qualification or private source boundary failed")
	}
	local, e := url.Parse(doc.Channel.Items[0].Enclosure.URL)
	catMust(t, e)
	code, _, b = g.exchange(t, "GET", local.RequestURI(), cred, nil, nil)
	if code != 200 || string(b) != string(raw) {
		t.Fatal("qualified resource not served as original bytes", code)
	}
}
