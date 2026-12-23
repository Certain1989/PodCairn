package podcairn

import (
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const scopedFeedRequest = "https://publisher.example/subscribe"
const scopedFeedEffective = "https://feeds.example/redirect/series.xml"
const scopedMedia = "https://feeds.example/library/audio/recording%2Fpart.mp3?edition=2&key=sample%2bkey"

func scopedFeedFixture(length string) string {
	return `<rss xml:base="../library/" xmlns:p="https://podcastindex.org/namespace/1.0" xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:psc="http://podlove.org/simple-chapters" xmlns:x="urn:example"><channel xml:base="shows/"><title>Series</title>` +
		`<image xml:base="../art/"><url xml:base="covers/">show.png</url><title>Series art</title></image><i:image xml:base="../art/" href="preferred.png"/>` +
		`<item xml:base="../audio/"><guid>episode-one</guid><title>Recording</title><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>` +
		`<enclosure xml:base="./" url="recording%2Fpart.mp3?edition=2&amp;key=sample%2bkey" length="` + length + `" type="audio/mpeg"/>` +
		`<enclosure x:base="https://unrelated.example/" url="./recording%2Fpart.mp3?edition=2&amp;key=sample%2bkey" length="` + length + `" type="audio/mpeg"/>` +
		`<i:image href="../art/episode.png"/><p:transcript xml:base="../text/" url="caption.vtt" type="text/vtt"/><p:chapters url="../text/chapters.json" type="application/json+chapters"/>` +
		`<p:alternateEnclosure xml:base="../alternates/" type="audio/ogg"><p:source xml:base="editions/" uri="recording.ogg"/></p:alternateEnclosure>` +
		`<psc:chapters xml:base="../art/" version="1.2"><psc:chapter xml:base="chapters/" start="00:00:00" title="Opening" image="one.png" href="../../notes/one.html"/></psc:chapters>` +
		`<x:metadata xml:base="https://other.example/secret/" href="document?token=sample-marker"/><description xml:base="../notes/"><![CDATA[<a href="one.html?token=sample-note">Notes</a>]]></description></item>` +
		`<item><guid>absolute</guid><title>Absolute</title><enclosure url="https://media.example/signed/a/../recording.mp3?b=2&amp;a=%2f"/></item>` +
		`<item xml:base="//variants.example/wavpack/"><guid>pair</guid><title>Pair</title><enclosure url="base.wv" type="audio/x-wavpack"/><p:alternateEnclosure type="audio/x-wavpack-correction"><p:source xml:base="correction/" uri="base.wvc"/></p:alternateEnclosure></item>` +
		`</channel></rss>`
}

func TestFeedScopedBaseResolution(t *testing.T) {
	f, e := parseFeedScoped([]byte(scopedFeedFixture("42")), nil, scopedFeedEffective)
	catMust(t, e)
	if f.Channel.Image.URL != "https://feeds.example/library/art/covers/show.png" || f.Channel.ITunesImage != "https://feeds.example/library/art/preferred.png" || len(f.Channel.Items) != 3 {
		t.Fatal("incorrect show scope")
	}
	item := f.Channel.Items[0]
	if item.Enclosure.URL != scopedMedia || item.Enclosure.Length != "42" || item.ITunesImage.Href != "https://feeds.example/library/art/episode.png" {
		t.Fatalf("incorrect episode scope: %+v", item.Enclosure)
	}
	// Lexically distinct declarations resolve to the same exact resource;
	// their raw declarations and inherited base are retained privately.
	var metadata []publisherElement
	catMust(t, json.Unmarshal([]byte(item.PublisherMetadata), &metadata))
	var raws []string
	for _, el := range metadata {
		if el.Name == (xml.Name{Local: "enclosure"}) {
			raws = append(raws, unqualifiedAttribute(el.Attr, "url"))
			if el.ReferenceBase != "https://feeds.example/library/audio/" || len(el.BaseDeclarations) < 3 || el.BaseDeclarations[0] != "../library/" {
				t.Fatal("missing inherited declaration provenance")
			}
		}
	}
	if len(raws) != 2 || raws[0] != "recording%2Fpart.mp3?edition=2&key=sample%2bkey" || raws[1] != "./recording%2Fpart.mp3?edition=2&key=sample%2bkey" {
		t.Fatal("lexical URL lost")
	}
	var ds []companionDeclaration
	catMust(t, json.Unmarshal([]byte(item.CompanionJSON), &ds))
	for _, d := range ds {
		switch d.Kind {
		case "transcript":
			if d.URL != "https://feeds.example/library/text/caption.vtt" {
				t.Fatal("wrong transcript")
			}
		case "chapters":
			if d.Inline == "" {
				if d.URL != "https://feeds.example/library/text/chapters.json" {
					t.Fatal("wrong chapter source")
				}
				continue
			}
			var doc simpleChapterSource
			catMust(t, json.Unmarshal([]byte(d.Inline), &doc))
			if len(doc.Chapters) != 1 || doc.Chapters[0].Image != "https://feeds.example/library/art/chapters/one.png" || doc.Chapters[0].Href != "https://feeds.example/library/notes/one.html" || !strings.Contains(doc.InnerXML, `image="one.png"`) || doc.Chapters[0].ReferenceBase != "https://feeds.example/library/art/chapters/" {
				t.Fatal("inline chapter scope or original lost")
			}
		}
	}
	if len(ds) != 3 {
		t.Fatal("companion roles lost")
	}
	loc, _, e := uniqueAudioAlternate(item, scopedFeedEffective)
	catMust(t, e)
	if loc != "https://feeds.example/library/alternates/editions/recording.ogg" {
		t.Fatal("wrong alternate scope")
	}
	const absolute = "https://media.example/signed/a/../recording.mp3?b=2&a=%2f"
	if f.Channel.Items[1].Enclosure.URL != absolute || companionURL(scopedFeedEffective, absolute) != absolute {
		t.Fatal("absolute URI normalized")
	}
	if f.Channel.Items[2].Enclosure.URL != "https://variants.example/wavpack/base.wv" {
		t.Fatal("scheme-relative scope lost")
	}
	privacy := collectFeedPrivacy(f, scopedFeedRequest, scopedFeedEffective)
	for _, want := range []string{"https://other.example/secret/document?token=sample-marker", "https://feeds.example/library/notes/one.html?token=sample-note", scopedMedia} {
		if _, ok := privacy.refs[want]; !ok {
			t.Fatalf("missing scoped disclosure evidence for synthetic reference %s", want)
		}
	}
}

func TestFeedScopedBaseRejectsAmbiguousAndInvalid(t *testing.T) {
	for _, tc := range []struct {
		name, decl, want string
		err              error
	}{
		{"invalid-relative", `<item xml:base="https://media.example/%zz/"><enclosure url="recording.mp3"/></item>`, "", errXMLBounds},
		{"unsafe-relative", `<item xml:base="http://media.example:8080/"><enclosure url="recording.mp3"/></item>`, "", errXMLBounds},
		{"plain-http-relative", `<item xml:base="http://media.example/"><enclosure url="recording.mp3"/></item>`, "http://media.example/recording.mp3", nil},
		{"userinfo-base", `<item xml:base="https://user@media.example/"><enclosure url="recording.mp3"/></item>`, "", errXMLBounds},
		{"bad-child-no-fallback", `<item xml:base="https://media.example/%zz/"><enclosure xml:base="audio/" url="recording.mp3"/></item>`, "", errXMLBounds},
		{"absolute-independent", `<item xml:base="https://media.example/%zz/"><enclosure url="https://audio.example/original.mp3"/></item>`, "https://audio.example/original.mp3", nil},
		{"absolute-base-recovers", `<item xml:base="https://media.example/%zz/"><enclosure xml:base="https://audio.example/" url="original.mp3"/></item>`, "https://audio.example/original.mp3", nil},
		{"distinct-scope", `<item><enclosure xml:base="https://one.example/" url="original.mp3"/><enclosure xml:base="https://two.example/" url="original.mp3"/></item>`, "https://one.example/original.mp3", nil},
		{"same-resolved", `<item><enclosure xml:base="https://one.example/" url="original.mp3" length="42"/><enclosure url="https://one.example/original.mp3" length="43"/></item>`, "https://one.example/original.mp3", nil},
		{"empty-plus-valid", `<item><enclosure url=""/><enclosure url="original.mp3"/></item>`, "", errAmbiguousEnclosure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := parseFeedScoped([]byte(`<rss><channel>`+tc.decl+`</channel></rss>`), nil, scopedFeedEffective)
			if tc.err != nil {
				if f != nil || !errors.Is(e, tc.err) {
					t.Fatalf("wrong refusal: %v", e)
				}
				return
			}
			catMust(t, e)
			if f.Channel.Items[0].Enclosure.URL != tc.want {
				t.Fatal("wrong acquisition authority")
			}
			if tc.name == "same-resolved" {
				n, ok, e := itemAdvisoryLength(f.Channel.Items[0])
				catMust(t, e)
				if n != 0 || ok {
					t.Fatal("contradictory size became authority")
				}
			}
		})
	}
}

func TestFeedScopedBaseArchiveLifecycle(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	body := scopedFeedFixture(fmt.Sprint(len(raw)))
	final, e := url.Parse(scopedFeedEffective)
	catMust(t, e)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case scopedFeedRequest:
			redirected := req.Clone(req.Context())
			redirected.URL = final
			return syntheticResponse(redirected, []byte(body), "application/rss+xml"), nil
		case scopedMedia:
			return syntheticResponse(req, raw, "audio/mpeg"), nil
		default:
			t.Fatal("unexpected acquisition outside explicit resource")
			return nil, nil
		}
	})
	id, e := createCatalogueSubscription(ctx, r, client, scopedFeedRequest)
	catMust(t, e)
	job, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if job.ep.EnclosureURL != scopedMedia {
		t.Fatal("job does not use scoped authority")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, client, job))
	before, e := loadVerificationTarget(ctx, r.catalogue, id, job.id)
	catMust(t, e)
	check := func(r *archiveRoots) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			for _, loc := range []string{"https://feeds.example/library/art/covers/show.png", "https://feeds.example/library/art/preferred.png", "https://feeds.example/library/art/episode.png", "https://feeds.example/library/text/caption.vtt", "https://feeds.example/library/text/chapters.json", "https://feeds.example/library/art/chapters/one.png", "https://variants.example/wavpack/correction/base.wvc"} {
				var ok bool
				if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_declarations WHERE podcast_id=? AND locator=?)`, id, loc).Scan(&ok); e != nil {
					return e
				}
				if !ok {
					t.Fatalf("missing resolved companion %s", loc)
				}
			}
			var stored []byte
			if e := q.QueryRowContext(ctx, `SELECT raw_item FROM accepted_items WHERE podcast_id=? AND item_ordinal=0`, id).Scan(&stored); e != nil {
				return e
			}
			var item RSSItem
			if e := json.Unmarshal(stored, &item); e != nil {
				return e
			}
			if item.Enclosure.URL != scopedMedia || !strings.Contains(item.PublisherMetadata, "BaseDeclarations") {
				t.Fatal("scoped evidence not durable")
			}
			return nil
		}))
		now, e := loadVerificationTarget(ctx, r.catalogue, id, job.id)
		catMust(t, e)
		if now.hash != before.hash || now.folder != before.folder || now.name != before.name {
			t.Fatal("archived original changed")
		}
		assertUpgradeBytes(t, filepath.Join(media, now.folder, now.name), raw)
	}
	check(r)
	m, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	n, e := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, e)
	if n.Generation != m.Generation {
		t.Fatal("identical scoped snapshot churn")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	check(r)
	// An unusable first declaration is never replaced by the scoped
	// declarations that follow it; the entry is left out.
	body = strings.Replace(scopedFeedFixture(fmt.Sprint(len(raw))), `<enclosure xml:base="./"`, `<enclosure/><enclosure xml:base="./"`, 1)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	catalogueCount(t, r.catalogue, "observations WHERE reason='damaged-entry'", 1)
	if now, e := loadVerificationTarget(ctx, r.catalogue, id, job.id); e != nil || now.hash != before.hash || now.folder != before.folder || now.name != before.name {
		t.Fatal("archived original changed", e)
	}
	body = scopedFeedFixture(fmt.Sprint(len(raw)))
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	repair, _, e := loadUpstreamRepairJob(ctx, r.catalogue, id, job.id)
	catMust(t, e)
	if repair.id != job.id || repair.ep.EnclosureURL != scopedMedia {
		t.Fatal("repair lost scoped authority")
	}
	check(r)
}

func TestFeedScopedBaseAmplificationBound(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<rss xml:base="https://assets.example/` + strings.Repeat("a", 6000) + `/"><channel>`)
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&b, `<item><guid>%d</guid><enclosure url="recording.mp3"/></item>`, i)
	}
	b.WriteString(`</channel></rss>`)
	raw := []byte(b.String())
	for _, limit := range []int{64 << 20, maxSupportedFeedBytes} {
		budget := defaultResourceBudgets()
		budget.FeedBytes = limit
		if f, e := parseFeedScopedWithBudgets(raw, nil, scopedFeedEffective, budget); f != nil || !errors.Is(e, errXMLBounds) || errors.Is(e, errFeedCapacity) {
			t.Fatal("inherited scope amplification escaped structural bounds", limit, e)
		}
	}
}

func TestFeedScopedReferenceAmplificationBound(t *testing.T) {
	// Unknown publisher extensions are private evidence, so the preflight
	// pass must also enforce the actual-document expansion bound even if
	// typed decoding would skip all these elements.
	var b strings.Builder
	b.WriteString(`<rss xmlns:x="urn:synthetic" xml:base="https://assets.example/` + strings.Repeat("a", 6000) + `/"><channel>`)
	for i := 0; i < 8000; i++ {
		fmt.Fprintf(&b, `<x:resource uri="recording-%d.mp3"/>`, i)
	}
	b.WriteString(`</channel></rss>`)
	raw := []byte(b.String())
	budget := defaultResourceBudgets()
	budget.FeedBytes = maxSupportedFeedBytes
	if f, e := parseFeedScopedWithBudgets(raw, nil, scopedFeedEffective, budget); f != nil || !errors.Is(e, errXMLBounds) || errors.Is(e, errFeedCapacity) {
		t.Fatal("preflight reference amplification escaped structural bounds", e)
	}
}

func TestFeedScopedBasePrivacyBeforeAllocation(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	const base = "https://assets.example/token/" + referenceFixtureTitle + "/"
	body := referenceFixture(referenceFixtureTitle, `<item><x:unknown xml:base="`+base+`" href="document.png"/></item>`)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != referenceFixtureBase {
			t.Fatal("base or unknown reference fetched")
		}
		return syntheticResponse(req, []byte(body), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(ctx, r, client, referenceFixtureBase)
	catMust(t, e)
	assertReferencePrivacy(t, r, id, referenceFixtureTitle, base, base+"document.png")
}

func TestFeedScopedBaseScale(t *testing.T) {
	for _, n := range []int{1000, 10000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var b strings.Builder
			b.WriteString(`<rss xml:base="../media/"><channel>`)
			for i := 0; i < n; i++ {
				fmt.Fprintf(&b, `<item><guid>episode-%d</guid><enclosure url="%d.mp3"/></item>`, i, i)
			}
			b.WriteString(`</channel></rss>`)
			f, e := parseFeedScoped([]byte(b.String()), nil, scopedFeedEffective)
			catMust(t, e)
			groups, order, _, e := validatedFeedObservations(f)
			catMust(t, e)
			if len(groups) != n || len(order) != n || f.Channel.Items[n-1].Enclosure.URL != fmt.Sprintf("https://feeds.example/media/%d.mp3", n-1) {
				t.Fatal("wrong bounded scope or item count")
			}
		})
	}
}
