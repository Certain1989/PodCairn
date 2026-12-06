package podcairn

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFeedContentCoding(t *testing.T) {
	raw := []byte(`<rss><channel><title>Series</title></channel></rss>`)
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, e := z.Write(raw)
	catMust(t, e)
	catMust(t, z.Close())
	compressed := b.Bytes()
	bad := bytes.Clone(compressed)
	bad[len(bad)-8] ^= 1
	for _, tc := range []struct {
		name    string
		headers []string
		data    []byte
		decoded bool
		reject  bool
	}{
		{name: "absent", data: raw},
		{name: "identity", headers: []string{"IDENTITY"}, data: raw},
		{name: "gzip", headers: []string{"GzIp"}, data: compressed},
		{name: "optional-whitespace", headers: []string{" \tGZIP\t "}, data: compressed},
		{name: "empty", headers: []string{""}, data: raw, reject: true},
		{name: "prefix", headers: []string{"gzipfoo"}, data: compressed, reject: true},
		{name: "stack", headers: []string{"gzip, identity"}, data: compressed, reject: true},
		{name: "multiple", headers: []string{"gzip", "identity"}, data: compressed, reject: true},
		{name: "repeated", headers: []string{"identity", "identity"}, data: raw, reject: true},
		{name: "unknown", headers: []string{"br"}, data: raw, reject: true},
		{name: "non-ascii", headers: []string{"İdentity"}, data: raw, reject: true},
		{name: "already-decoded", data: raw, decoded: true, reject: true},
		{name: "contradictory-decoded", headers: []string{"gzip"}, data: raw, decoded: true, reject: true},
		{name: "truncated", headers: []string{"GZIP"}, data: compressed[:len(compressed)-1], reject: true},
		{name: "checksum", headers: []string{"gzip"}, data: bad, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
				resp := syntheticResponse(req, tc.data, "application/rss+xml")
				resp.Uncompressed = tc.decoded
				if tc.headers != nil {
					resp.Header["Content-Encoding"] = tc.headers
				}
				return resp, nil
			})
			for _, fetch := range []func() (*RSSFeed, error){
				func() (*RSSFeed, error) { return FetchFeed(client, "https://publisher.example/series.xml") },
				func() (*RSSFeed, error) {
					f, _, _, e := fetchCatalogueSnapshot(client, "https://publisher.example/series.xml")
					return f, e
				},
			} {
				f, e := fetch()
				if tc.reject {
					if !errors.Is(e, errBodyRead) || f != nil {
						t.Fatal("invalid coding admitted", e)
					}
				} else {
					catMust(t, e)
					if f.Channel.Title != "Series" {
						t.Fatal("wrong feed")
					}
				}
			}
		})
	}
}

func TestFeedContentCodingTransportKeepsDeclarations(t *testing.T) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, e := z.Write([]byte(`<rss><channel><title>Series</title></channel></rss>`))
	catMust(t, e)
	catMust(t, z.Close())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Encoding", "gzip")
		w.Header().Add("Content-Encoding", "identity")
		_, _ = w.Write(b.Bytes())
	}))
	defer srv.Close()
	if f, e := FetchFeed(srv.Client(), srv.URL); !errors.Is(e, errBodyRead) || f != nil {
		t.Fatal("transparent decompression hid duplicate coding", e)
	}
}
