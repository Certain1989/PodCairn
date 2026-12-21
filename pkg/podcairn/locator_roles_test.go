package podcairn

import (
	"database/sql"
	"html"
	"net/http"
	"testing"
)

// Schema 32 records the role of every retained address. A link the
// publisher itself showed, with nothing credential-like in it, may appear
// in publisher tags under the owner rule, including opaque-looking public
// identifiers and links through a redirector. Fetchable addresses, links
// with credentials (also nested ones) and identities stay private, a value seen in both
// roles is a locator, and strict subscriptions keep refusing all of them.
func TestLocatorRolesInPublisherTags(t *testing.T) {
	const (
		notes     = "https://publisher.example/notes/episode-one?a=1&b=2"
		website   = "https://publisher.example/?utm_source=feed#listen"
		token     = "https://publisher.example/join?token=synthetic-member"
		opaque    = "https://publisher.example/invite?ref=Ab3dE5fG7hJ9kL1mN3pQ"
		nested    = "https://publisher.example/out?to=https%3A%2F%2Fother.example%2Fx"
		nestedKey = "https://publisher.example/leaving?to=https%3A%2F%2Fother.example%2Fx%3Ftoken%3Dsynthetic-nested"
		person    = "https://publisher.example/leave?member=listener%40private.example"
		dual      = "https://media.example/audio/one.mp3?campaign=spring"
		guidLink  = "https://publisher.example/episodes/one?id=7"
	)
	feed := `<rss xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Role Show</title>` +
		`<link>` + html.EscapeString(website) + `</link>` +
		`<description><![CDATA[<p>Join <a href="` + html.EscapeString(token) + `">here</a> or <a href="` + html.EscapeString(opaque) + `">there</a>.</p>]]></description>` +
		`<item><guid isPermaLink="false">` + html.EscapeString(guidLink) + `</guid><title>One</title>` +
		`<description><![CDATA[Notes: <a href="` + html.EscapeString(notes) + `">notes</a>, <a href="` + html.EscapeString(dual) + `">audio</a>, <a href="` + html.EscapeString(nested) + `">out</a>, <a href="` + html.EscapeString(nestedKey) + `">key</a>, <a href="` + html.EscapeString(person) + `">leave</a>, <a href="` + html.EscapeString(guidLink) + `">page</a>]]></description>` +
		`<enclosure url="` + html.EscapeString(dual) + `" type="audio/mpeg"/></item></channel></rss>`
	roles := map[string]string{notes: locatorRoleLink, website: locatorRoleLink, token: locatorRoleLocator, opaque: locatorRoleLink, nested: locatorRoleLink, nestedKey: locatorRoleLocator, person: locatorRoleLocator, dual: locatorRoleLocator, guidLink: locatorRoleLocator}
	public := map[string]bool{notes: true, website: true, opaque: true, nested: true}

	check := func(t *testing.T, m *PodcastMeta, descriptive bool) {
		t.Helper()
		if !m.metadataClassified {
			t.Fatal("feed not classified")
		}
		for raw := range roles {
			for _, text := range []string{raw, "More at " + raw + " today"} {
				p := passthroughMetadata{ctx: t.Context(), meta: m}
				want := descriptive && public[raw]
				if got := p.ownerOpaque([]byte(text)); got != want {
					t.Errorf("opaque %q: got %t, want %t", text, got, want)
				}
				o := originalID3{metadata: passthroughMetadata{ctx: t.Context(), meta: m}}
				e := o.frame(inspectedID3Frame{id: "TXXX", version: 3, data: append([]byte("\x00Ref\x00"), text...)})
				if (e == nil) != want {
					t.Errorf("TXXX %q: %v, want public %t", text, e, want)
				}
			}
		}
	}

	f, e := parseFeedScoped([]byte(feed), nil, referenceFixtureBase)
	catMust(t, e)
	evidence := collectFeedPrivacy(f, referenceFixtureBase, referenceFixtureBase)
	if evidence.incomplete {
		t.Fatal("incomplete evidence")
	}
	for raw, role := range roles {
		if got := evidence.refs[raw].role(); evidence.refs[raw] == 0 || got != role {
			t.Errorf("evidence role of %q: %q (kind %d), want %q", raw, got, evidence.refs[raw], role)
		}
	}
	for _, descriptive := range []bool{true, false} {
		m := &PodcastMeta{Title: "Role Show", FeedURL: referenceFixtureBase, descriptiveMetadata: descriptive}
		classifyFeedPrivacy(m, evidence)
		t.Run("preview", func(t *testing.T) { check(t, m, descriptive) })
	}

	r, _, _ := syntheticArchive(t)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(feed), "application/rss+xml"), nil
	})
	id, e := createCatalogueSubscription(t.Context(), r, client, referenceFixtureBase)
	catMust(t, e)
	ctx := t.Context()
	for _, strict := range []bool{false, true} {
		if strict {
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(ctx, `UPDATE podcasts SET strict_metadata=1 WHERE podcast_id=?`, id)
				return e
			}))
		}
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			for raw, role := range roles {
				var got string
				if e := q.QueryRowContext(ctx, `SELECT role FROM private_locators WHERE podcast_id=? AND value=?`, id, raw).Scan(&got); e != nil || got != role {
					t.Errorf("stored role of %q: %q %v, want %q", raw, got, e, role)
				}
			}
			m, e := catalogueMeta(ctx, q, id)
			if e != nil {
				return e
			}
			if e = classifyCatalogue(ctx, q, id, &m); e != nil {
				return e
			}
			t.Run("catalogue", func(t *testing.T) { check(t, &m, !strict) })
			return nil
		}))
	}
	// A later locator observation upgrades a stored link; a later link
	// observation never relaxes a locator.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := retainLocatorRole(ctx, tx, id, map[string]bool{notes: true}, locatorRoleLocator); e != nil {
			return e
		}
		return retainLocatorRole(ctx, tx, id, map[string]bool{notes: true, token: true}, locatorRoleLink)
	}))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		for _, raw := range []string{notes, token} {
			var got string
			if e := q.QueryRowContext(ctx, `SELECT role FROM private_locators WHERE podcast_id=? AND value=?`, id, raw).Scan(&got); e != nil || got != locatorRoleLocator {
				t.Errorf("role of %q after upgrade: %q %v", raw, got, e)
			}
		}
		return nil
	}))
}
