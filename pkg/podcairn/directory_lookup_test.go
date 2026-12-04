package podcairn

import (
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type directoryTestTransport func(*http.Request) (*http.Response, error)

func (f directoryTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func directoryTestResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Header: make(http.Header), Request: r}
}

func TestDirectoryProviderIsolation(t *testing.T) {
	d := newDirectoryLookup(Config{DirectoryApple: "true"})
	if d == nil {
		t.Fatal("explicitly enabled Apple unavailable")
	}
	p := directoryProvider{name: "Podcast Index", endpoint: directoryIndexEndpoint, key: "synthetic-key", secret: "synthetic-secret"}
	d.providers = append(d.providers, p)
	d.client.Transport = directoryTestTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "itunes.apple.com":
			if r.URL.Path != "/search" || r.URL.Query().Get("term") != "Field Notes" || r.URL.Query().Get("country") != "DE" || r.URL.Query().Get("media") != "podcast" || r.URL.Query().Get("entity") != "podcast" || r.URL.Query().Get("limit") != "25" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Auth-Key") != "" {
				t.Error("unexpected Apple request")
			}
			return directoryTestResponse(r, 200, `{"results":[{"kind":"podcast","trackName":"Field Notes","artistName":"Publisher","feedUrl":"https://publisher.example/rss"},{"kind":"podcast","trackName":"Field Notes","feedUrl":"https://other.example/rss"},{"kind":"podcast","trackName":"Private hunter2","feedUrl":"https://publisher.example/rss?token=hunter2"},{"kind":"podcast","trackName":"No feed"},{"kind":"song","trackName":"Wrong kind"},{"kind":"podcast","trackName":"Loopback","feedUrl":"https://127.0.0.1/rss"}]}`), nil
		case "api.podcastindex.org":
			expected := fmt.Sprintf("%x", sha1.Sum([]byte(p.key+p.secret+r.Header.Get("X-Auth-Date"))))
			if r.URL.Path != "/api/1.0/search/byterm" || r.URL.Query().Get("q") != "Field Notes" || r.URL.Query().Get("max") != "25" || r.Header.Get("X-Auth-Key") != p.key || r.Header.Get("Authorization") != expected {
				t.Error("unexpected Podcast Index request")
			}
			return directoryTestResponse(r, 200, `{"status":"true","feeds":[{"title":"Field Notes","author":"synthetic-secret","url":"https://publisher.example/rss"},{"title":"Dead","url":"https://publisher.example/old","dead":1},{"title":"synthetic-secret","url":"https://publisher.example/%73ynthetic-secret/rss"}]}`), nil
		default:
			t.Error("unexpected outbound target")
			return nil, errDirectory
		}
	})
	report, e := d.search(context.Background(), "Field Notes", "DE", "all")
	catMust(t, e)
	if len(report.Results) != 8 || len(report.Unavailable) != 0 {
		t.Fatalf("unexpected result counts %d/%d", len(report.Results), len(report.Unavailable))
	}
	if report.Results[0].locator == report.Results[1].locator || report.Results[2].locator != "" || report.Results[2].Title != "Podcast" || report.Results[3].locator != "" || report.Results[4].locator != "" || report.Results[5].Author != "" || report.Results[6].locator != "" || report.Results[7].locator != "" || report.Results[7].Title != "Podcast" {
		t.Fatal("unsafe or merged results")
	}
	report, e = d.search(context.Background(), "Field Notes", "DE", "all")
	catMust(t, e)
	if len(report.Unavailable) != 2 || len(report.Results) != 0 {
		t.Fatal("provider rate bound lost")
	}
	for _, q := range []string{"https://publisher.example/rss?token=private", "hello?token=private", "synthetic-key", "synthetic%2dsecret", "", strings.Repeat("x", 201)} {
		if _, e = d.search(context.Background(), q, "DE", "all"); e == nil {
			t.Fatal("unsafe search admitted")
		}
	}
}

func TestDirectoryProviderFailureAndRedirect(t *testing.T) {
	d := newDirectoryLookup(Config{DirectoryApple: "true"})
	p := directoryProvider{name: "Podcast Index", endpoint: directoryIndexEndpoint, key: "key", secret: "secret"}
	d.providers = append(d.providers, p)
	d.client.Transport = directoryTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "itunes.apple.com" {
			return directoryTestResponse(r, 200, `{"results":[]}`), nil
		}
		if r.URL.Host != "api.podcastindex.org" {
			t.Error("redirect followed")
			return nil, errDirectory
		}
		res := directoryTestResponse(r, 302, "")
		res.Header.Set("Location", "https://other.example/collect")
		return res, nil
	})
	report, e := d.search(context.Background(), "Public show", "US", "all")
	catMust(t, e)
	if len(report.Unavailable) != 1 || report.Unavailable[0] != "Podcast Index" {
		t.Fatal("partial failure not isolated")
	}
	d.client.Transport = directoryTestTransport(func(r *http.Request) (*http.Response, error) {
		res := directoryTestResponse(r, 200, strings.Repeat("x", directoryResponseLimit+1))
		res.ContentLength = -1
		return res, nil
	})
	if _, e = d.request(context.Background(), p, "Public show", "US", time.Now()); e == nil {
		t.Fatal("oversized response accepted")
	}
	d.client.Transport = directoryTestTransport(func(r *http.Request) (*http.Response, error) {
		return directoryTestResponse(r, 200, `{"status":true,"feeds":[{"title":"x","url":"https://publisher.example/rss"}]} trailing`), nil
	})
	if _, e = d.request(context.Background(), p, "Public show", "US", time.Now()); e == nil {
		t.Fatal("malformed response accepted")
	}
	d.client.Transport = directoryTestTransport(func(r *http.Request) (*http.Response, error) {
		res := directoryTestResponse(r, 429, "")
		res.Header.Set("Retry-After", "120")
		return res, nil
	})
	if _, e = d.request(context.Background(), p, "Public show", "US", time.Now()); e == nil {
		t.Fatal("rate limit accepted")
	}
	if time.Until(d.next[p.name]) < 110*time.Second {
		t.Fatal("upstream retry deadline ignored")
	}
	if newDirectoryLookup(Config{}) != nil {
		t.Fatal("directory enabled by default")
	}
}
