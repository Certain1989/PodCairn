package podcairn

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"
)

// Restrict real TCP buffering to reliably exercise blocked network writes,
// rather than simulating the deadline method on a ResponseRecorder.
type rssSmallBufferListener struct{ net.Listener }

func (l rssSmallBufferListener) Accept() (net.Conn, error) {
	c, e := l.Listener.Accept()
	if e != nil {
		return nil, e
	}
	if tcp, ok := c.(*net.TCPConn); ok {
		if e = tcp.SetWriteBuffer(4096); e != nil {
			c.Close()
			return nil, e
		}
	}
	return c, nil
}

func TestRSSSlowTLSStreamDeadlineAndDisconnect(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	// A deliberately long structural MPEG fixture for socket transport only.
	// Playback compatibility is covered separately by independently decoded files.
	tone, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	raw := bytes.Repeat(tone, 1024)
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	var size int64
	catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT final_size FROM episodes WHERE episode_id=?`, j.id).Scan(&size)
	}))
	if size < 10<<20 {
		t.Fatal("network fixture too small")
	}
	path := "/archive/" + testPodcastID + "/media/" + j.id
	finished := make(chan struct{}, 2)
	var app *App
	g := newRSSNativeTLSConfigured(t, r, func(s *httptest.Server, a *App) {
		app = a
		s.Listener = rssSmallBufferListener{s.Listener}
		s.Config.WriteTimeout = 10 * time.Second
		h := s.Config.Handler
		s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.URL.Path == path && q.Header.Get("Range") == "" {
				defer func() { finished <- struct{}{} }()
			}
			h.ServeHTTP(w, q)
		})
	})
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	// Establish proof before exercising only the actual slow stream.
	waitRSSComplete(t, g, testPodcastID, cred, 1)
	u, e := url.Parse(g.server.URL)
	catMust(t, e)
	connect := func() *tls.Conn {
		t.Helper()
		addr, e := net.ResolveTCPAddr("tcp", u.Host)
		catMust(t, e)
		c, e := net.DialTCP("tcp", nil, addr)
		catMust(t, e)
		catMust(t, c.SetReadBuffer(4096))
		catMust(t, c.SetDeadline(time.Now().Add(25*time.Second)))
		cfg := g.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		cfg.ServerName = u.Hostname()
		conn := tls.Client(c, cfg)
		catMust(t, conn.Handshake())
		req, e := http.NewRequest("GET", g.server.URL+path, nil)
		catMust(t, e)
		req.SetBasicAuth(cred.user, cred.secret)
		req.Close = true
		catMust(t, req.Write(conn))
		res, e := http.ReadResponse(bufio.NewReader(conn), req)
		catMust(t, e)
		if res.StatusCode != 200 || res.Header.Get("Content-Length") != strconv.FormatInt(size, 10) {
			conn.Close()
			t.Fatal("slow request not admitted", res.StatusCode)
		}
		// Do not drain Body or close it: this is the actual stalled TCP peer.
		return conn
	}
	c := connect()
	defer c.Close()
	start := time.Now()
	select {
	case <-finished:
		t.Fatal("large response unexpectedly completed")
	default:
	}
	code, _, _ := g.exchange(t, "GET", "/", rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
	if code != 200 {
		t.Fatal("management unavailable during slow stream", code)
	}
	select {
	case <-finished:
	case <-time.After(16 * time.Second):
		t.Fatal("write-idle deadline did not release stream")
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatal("stream was not actually stalled")
	}
	c.Close()
	if len(app.rss.streams) != 0 {
		t.Fatal("slow stream leaked admission")
	}
	c2 := connect()
	c2.Close()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect did not release stream")
	}
	if len(app.rss.streams) != 0 {
		t.Fatal("disconnected stream leaked admission")
	}
	code, _, body := g.exchange(t, "GET", path, cred, http.Header{"Range": {"bytes=0-31"}}, nil)
	if code != 206 || len(body) != 32 {
		t.Fatal("subsequent range failed", code)
	}
}

// Real warm media streams must use the configured admission capacity, not
// merely report a larger channel size. Retain several blocked TLS peers at
// once; after cancellation the exact original is again available by range.
func TestRSSConfiguredStreamAdmission(t *testing.T) {
	for _, streams := range []int{2, 4, 16, 32} {
		t.Run(strconv.Itoa(streams), func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			tone, e := os.ReadFile("testdata/media/plain.mp3")
			catMust(t, e)
			raw := bytes.Repeat(tone, 1024)
			catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
			budgets := defaultResourceBudgets()
			budgets.RSSStreams = streams
			budgets.RSSRequests = streams + 2
			budgets.RSSLongAssemblies = 1
			switch streams {
			case 4:
				budgets, _ = resourcePreset("constrained")
			case 16:
				budgets, _ = resourcePreset("standard")
			case 32:
				budgets, _ = resourcePreset("performance")
			}
			g := newRSSNativeTLSWithBudgets(t, r, budgets, func(s *httptest.Server, _ *App) {
				s.Listener = rssSmallBufferListener{s.Listener}
				s.Config.WriteTimeout = 10 * time.Second
			})
			manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, "/settings/distribution", "enable", "", 303)
			g.action(t, manage, "enable", "", 303)
			cred := g.action(t, manage, "create", "", 200)
			waitRSSComplete(t, g, testPodcastID, cred, 1)
			path := "/archive/" + testPodcastID + "/media/" + j.id
			u, e := url.Parse(g.server.URL)
			catMust(t, e)
			addr, e := net.ResolveTCPAddr("tcp", u.Host)
			catMust(t, e)
			var peers []*tls.Conn
			started := time.Now()
			defer func() {
				for _, peer := range peers {
					_ = peer.Close()
				}
			}()
			for i := 0; i < streams; i++ {
				c, e := net.DialTCP("tcp", nil, addr)
				catMust(t, e)
				catMust(t, c.SetReadBuffer(4096))
				catMust(t, c.SetDeadline(time.Now().Add(25*time.Second)))
				cfg := g.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				cfg.ServerName = u.Hostname()
				peer := tls.Client(c, cfg)
				peers = append(peers, peer)
				catMust(t, peer.Handshake())
				req, e := http.NewRequest("GET", g.server.URL+path, nil)
				catMust(t, e)
				req.SetBasicAuth(cred.user, cred.secret)
				req.Close = true
				catMust(t, req.Write(peer))
				res, e := http.ReadResponse(bufio.NewReader(peer), req)
				catMust(t, e)
				if res.StatusCode != 200 || res.ContentLength != int64(len(raw)) {
					t.Fatalf("stream %d refused: %d", i+1, res.StatusCode)
				}
			}
			t.Logf("admitted %d stalled TLS peers in %s", streams, time.Since(started))
			if len(g.delivery.streams) != streams {
				t.Fatal("streams not simultaneously admitted")
			}
			code, headers, _ := g.exchange(t, "GET", path, cred, http.Header{"Range": {"bytes=0-31"}}, nil)
			if code != 429 || headers.Get("Retry-After") != "1" {
				t.Fatalf("saturation not retryable: %d", code)
			}
			code, _, _ = g.exchange(t, "GET", "/", rssTestCredential{"test", "synthetic-password-long"}, nil, nil)
			if code != 200 {
				t.Fatalf("management blocked: %d", code)
			}
			for _, peer := range peers {
				_ = peer.Close()
			}
			deadline := time.Now().Add(5 * time.Second)
			for len(g.delivery.streams) != 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if len(g.delivery.streams) != 0 {
				t.Fatal("disconnect leaked streams")
			}
			code, _, body := g.exchange(t, "GET", path, cred, http.Header{"Range": {"bytes=0-31"}}, nil)
			if code != 206 || !bytes.Equal(body, raw[:32]) {
				t.Fatal("range after saturation changed original", code)
			}
		})
	}
}
