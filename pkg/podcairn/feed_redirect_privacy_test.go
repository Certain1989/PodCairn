package podcairn

import (
	"context"
	"crypto/tls"
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Real TLS and net/http redirect processing, with only the socket destination
// replaced by a synthetic loopback listener. No external publisher requests.
func redirectFeedFixture(t *testing.T, ctx context.Context, handler http.Handler) *checkedClient {
	t.Helper()
	cert, roots := trustedNetworkTLS(t)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := newCheckedClient(ctx)
	tr := client.http.Transport.(*http.Transport)
	t.Cleanup(tr.CloseIdleConnections)
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "publisher.example:443" && addr != "feeds.example:443" && addr != "deep.feeds.example:443" {
			return nil, errOutboundFetch
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	return client
}

func TestFeedRedirectPrivacyBeforeAllocationAndQuietRefresh(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	const first = "sample-hop-marker-238"
	const later = "sample-hop-marker-659"
	const source = "https://publisher.example/start"
	var changed atomic.Bool
	client := redirectFeedFixture(t, ctx, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("Referer") != "" {
			t.Error("redirect forwarded private headers")
		}
		switch req.URL.Path {
		case "/start":
			marker := first
			if changed.Load() {
				marker = later
			}
			w.Header().Set("Location", "/hop?token="+marker)
			w.WriteHeader(http.StatusFound)
		case "/hop":
			w.Header().Set("Location", "https://feeds.example/final")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/final":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(referenceFixture(first, "")))
		default:
			t.Error("unexpected request")
			w.WriteHeader(404)
		}
	}))
	id, err := createCatalogueSubscription(ctx, r, client, source)
	catMust(t, err)
	assertReferencePrivacy(t, r, id, first, "/hop?token="+first, "https://publisher.example/hop?token="+first)
	before, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	changed.Store(true)
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	assertReferencePrivacy(t, r, id, first, "/hop?token="+later, "https://publisher.example/hop?token="+later)
	after, err := loadCatalogueMeta(ctx, r.catalogue, id)
	catMust(t, err)
	if after.Generation != before.Generation || after.SourceGeneration != before.SourceGeneration || after.FeedURL != source {
		t.Fatal("redirect evidence changed accepted source or feed generation")
	}
	count := func() int {
		var n int
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM private_locators WHERE podcast_id=?`, id).Scan(&n)
		}))
		return n
	}
	n := count()
	catMust(t, refreshCatalogue(ctx, r, client, id, nil))
	if count() != n {
		t.Fatal("identical redirect evidence grew private history")
	}
	catMust(t, r.Close())
	r, err = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, err)
	defer r.Close()
	assertReferencePrivacy(t, r, id, first, "/hop?token="+first, "https://publisher.example/hop?token="+first, "/hop?token="+later, "https://publisher.example/hop?token="+later)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestFeedRedirectPrivacyFailedRefresh(t *testing.T) {
	for _, scenario := range []struct {
		name, location, resolved string
		incomplete               bool
	}{
		{"denied", "http://feeds.example/end?token=sample-refused-hop", "http://feeds.example/end?token=sample-refused-hop", false},
		{"dial-failure", "https://missing.example/end?token=sample-refused-hop", "https://missing.example/end?token=sample-refused-hop", false},
		{"invalid-tls", "https://deep.feeds.example/end?token=sample-refused-hop", "https://deep.feeds.example/end?token=sample-refused-hop", false},
		{"malformed", "/end%zz?token=sample-refused-hop", "", true},
		{"loop", "/start?token=sample-refused-hop", "https://publisher.example/start?token=sample-refused-hop", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, _ := syntheticArchive(t)
			const source = "https://publisher.example/start"
			var redirect atomic.Bool
			client := redirectFeedFixture(t, ctx, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if redirect.Load() {
					w.Header().Set("Location", scenario.location)
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				_, _ = w.Write([]byte(referenceFixture("Ordinary collection", "")))
			}))
			id, err := createCatalogueSubscription(ctx, r, client, source)
			catMust(t, err)
			before, err := loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, err)
			redirect.Store(true)
			err = refreshCatalogue(ctx, r, client, id, nil)
			if err == nil || strings.Contains(err.Error(), "sample-refused-hop") {
				t.Fatal("failed redirect accepted or disclosed")
			}
			after, err := loadCatalogueMeta(ctx, r.catalogue, id)
			catMust(t, err)
			if before.Generation != after.Generation || before.SourceGeneration != after.SourceGeneration || after.FeedURL != source {
				t.Fatal("failed refresh mutated accepted authority")
			}
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				for _, loc := range []string{scenario.location, scenario.resolved} {
					if loc == "" {
						continue
					}
					var found bool
					if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? AND value=?)`, id, loc).Scan(&found); err != nil {
						return err
					}
					if !found {
						t.Fatal("failed redirect evidence lost")
					}
				}
				restricted, err := contextRestricted(ctx, q, id)
				if err == nil && restricted != scenario.incomplete {
					t.Fatal("incorrect incomplete-context restriction")
				}
				return err
			}))
			catMust(t, r.catalogue.fullIntegrity(ctx))
		})
	}
}
