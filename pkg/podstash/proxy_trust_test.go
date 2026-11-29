package podstash

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

func namedProxyConfig() Config {
	return Config{ManagementMode: "external", AuthUser: "synthetic", PublicOrigin: "https://podstash.invalid", ListenAddr: "0.0.0.0:8080", TrustedProxyHost: "synthetic-proxy"}
}

func proxyAnswer(ips ...string) func(context.Context, string, string) ([]netip.Addr, error) {
	return func(context.Context, string, string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, ip := range ips {
			out = append(out, netip.MustParseAddr(ip))
		}
		return out, nil
	}
}

func TestProxyHostConfiguration(t *testing.T) {
	for _, name := range []string{"synthetic-proxy", "proxy_alias", "proxy.local.", "PROXY-1"} {
		cfg := namedProxyConfig()
		cfg.TrustedProxyHost = name
		g, err := managementGate(cfg)
		if err != nil || !g.proxied() || g.proxyHost.name != strings.ToLower(strings.TrimSuffix(name, "."))+"." || g.proxyHost.set.Load() != nil {
			t.Fatal("valid name rejected or implicit trust", name, err)
		}
	}
	for _, name := range []string{"127.0.0.1", "::1", "0", "localhost", "name.localhost", "https://proxy", "proxy:8080", "*.local", "proxy..local", " proxy", "proxy\n", "-proxy", strings.Repeat("a", 64), strings.Repeat("a.", 128)} {
		cfg := namedProxyConfig()
		cfg.TrustedProxyHost = name
		if _, err := managementGate(cfg); err == nil {
			t.Fatal("invalid name accepted", name)
		}
	}
	for _, modify := range []func(*Config){
		func(c *Config) { c.TrustedProxyIP = "172.20.0.2" },
		func(c *Config) { c.TrustedProxyHost = "" },
		func(c *Config) { c.ListenAddr = "8.8.8.8:8080" },
		func(c *Config) { c.ListenAddr = ":8080" },
		func(c *Config) { c.TLSCertFile = "/cert" },
		func(c *Config) { c.PublicOrigin = "http://podstash.invalid" },
	} {
		cfg := namedProxyConfig()
		modify(&cfg)
		if _, err := managementGate(cfg); err == nil {
			t.Fatal("invalid proxy configuration accepted")
		}
	}
	for _, addr := range []string{"0.0.0.0:8080", "[::]:8080", "172.20.0.3:8080", "127.0.0.1:8080"} {
		cfg := namedProxyConfig()
		cfg.ListenAddr = addr
		if _, err := managementGate(cfg); err != nil {
			t.Fatal("explicit bind rejected", addr, err)
		}
		cfg.TrustedProxyHost, cfg.TrustedProxyIP = "", "172.20.0.2"
		if _, err := managementGate(cfg); err != nil {
			t.Fatal("static proxy bind rejected", addr, err)
		}
	}
}

func TestProxyHostPeerAndForwardingTrust(t *testing.T) {
	g, err := managementGate(namedProxyConfig())
	catMust(t, err)
	ctx := context.Background()
	h := g.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	check := func(peer string, change func(*http.Request), want int) {
		t.Helper()
		r := httptest.NewRequest("GET", "http://podstash.invalid/healthz", nil)
		r.RemoteAddr = net.JoinHostPort(peer, "1234")
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-For", "192.0.2.1")
		r.Header.Set("X-Podstash-User", "synthetic")
		if change != nil {
			change(r)
		}
		if got := request(h, r).Code; got != want {
			t.Fatalf("peer %s: got %d want %d", peer, got, want)
		}
	}
	check("172.20.0.2", nil, 403)
	g.proxyHost.refresh(ctx, func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if host != "synthetic-proxy." || network != "ip" {
			t.Fatal("unexpected DNS lookup")
		}
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > proxyResolveTimeout {
			t.Fatal("unbounded lookup")
		}
		return []netip.Addr{netip.MustParseAddr("172.20.0.2"), netip.MustParseAddr("fd00::2")}, nil
	})
	check("172.20.0.2", nil, 204)
	check("::ffff:172.20.0.2", nil, 204)
	check("fd00::2", nil, 204)
	check("172.20.0.3", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "172.20.0.2") }, 403)
	check("172.20.0.2", func(r *http.Request) { r.Host = "other.invalid" }, 403)
	check("172.20.0.2", func(r *http.Request) { r.Header.Add("X-Forwarded-For", "192.0.2.2") }, 403)
	check("172.20.0.2", func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "http") }, 403)
	check("172.20.0.2", func(r *http.Request) { r.Header.Del("X-Podstash-User") }, 401)
	check("172.20.0.2", func(r *http.Request) { r.Header.Add("X-Podstash-User", "synthetic") }, 401)
	// Replace, never append. A keepalive request from the old peer must be denied.
	g.proxyHost.refresh(ctx, proxyAnswer("172.20.0.4"))
	check("172.20.0.2", nil, 403)
	check("fd00::2", nil, 403)
	check("172.20.0.4", nil, 204)
	g.proxyHost.refresh(ctx, func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("172.20.0.4")}, errors.New("synthetic DNS failure")
	})
	check("172.20.0.4", nil, 403)
	g.proxyHost.refresh(ctx, proxyAnswer("172.20.0.4"))
	if g.proxyHost.contains(netip.MustParseAddr("172.20.0.4"), time.Now().Add(proxyTrustLifetime)) {
		t.Fatal("expired answer trusted")
	}
}

func TestProxyHostInvalidAnswerAndWorker(t *testing.T) {
	p := &proxyHostTrust{name: "synthetic-proxy."}
	ctx := context.Background()
	ip := netip.MustParseAddr("172.20.0.2")
	for _, answer := range [][]string{nil, {"172.20.0.2", "8.8.8.8"}, {"127.0.0.1"}, {"::1"}, {"169.254.169.254"}, {"0.0.0.0"}, {"224.0.0.1"}, {"fd00::2%eth0"}, {"::ffff:127.0.0.1"}, {"100.64.0.2"}} {
		p.refresh(ctx, proxyAnswer(ip.String()))
		p.refresh(ctx, proxyAnswer(answer...))
		if p.set.Load() != nil {
			t.Fatal("unsafe answer retained trust", answer)
		}
	}
	p.refresh(ctx, func(context.Context, string, string) ([]netip.Addr, error) {
		return make([]netip.Addr, maxProxyAddresses+1), nil
	})
	if p.set.Load() != nil {
		t.Fatal("oversized answer retained trust")
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	calls := make(chan struct{}, 1)
	go func() {
		defer close(done)
		p.runWithResolver(workerCtx, func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
			select {
			case calls <- struct{}{}:
			default:
			}
			return []netip.Addr{ip}, nil
		}, time.Millisecond)
	}()
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("worker not started")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				_ = p.contains(ip, time.Now())
			}
		})
	}
	wg.Wait()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
	if p.set.Load() != nil {
		t.Fatal("stopped worker retained trust")
	}
	// Actual cooperative timeout cannot retain even a partial result.
	p.refresh(ctx, proxyAnswer(ip.String()))
	p.refresh(ctx, func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		<-ctx.Done()
		return []netip.Addr{ip}, nil
	})
	if p.set.Load() != nil {
		t.Fatal("timed-out answer retained trust")
	}
}

func TestProxyHostSavedSettings(t *testing.T) {
	t.Setenv("TRUSTED_PROXY_HOST", "synthetic-proxy")
	t.Setenv("TRUSTED_PROXY_IP", "")
	if LoadConfig().TrustedProxyHost != "synthetic-proxy" {
		t.Fatal("environment not loaded")
	}
	cfg := emptyStartupConfig(t)
	proxy := namedProxyConfig()
	cfg.ManagementMode, cfg.AuthUser, cfg.PublicOrigin = proxy.ManagementMode, proxy.AuthUser, proxy.PublicOrigin
	cfg.TrustedProxyHost, cfg.ListenAddr = proxy.TrustedProxyHost, proxy.ListenAddr
	r, saved, err := openStartupArchive(context.Background(), cfg, false, true)
	catMust(t, err)
	if saved.TrustedProxyHost != cfg.TrustedProxyHost {
		t.Fatal("initial settings lost")
	}
	catMust(t, r.Close())
	cfg.TrustedProxyHost, cfg.TrustedProxyIP = "", "172.20.0.9"
	r, saved, err = openStartupArchive(context.Background(), cfg, false, false)
	catMust(t, err)
	defer r.Close()
	if saved.TrustedProxyHost != proxy.TrustedProxyHost || saved.TrustedProxyIP != "" || saved.ListenAddr != "0.0.0.0:8080" {
		t.Fatal("saved trust overridden by environment")
	}
	// Legacy settings have no hostname field; loading them must clear any
	// hostname provided by the current environment.
	s := settingsFile(cfg, r.id)
	cfg.TrustedProxyHost = "unexpected-host"
	saved, err = checkedSettings(s, cfg, r.id)
	catMust(t, err)
	if saved.TrustedProxyIP != "172.20.0.9" || saved.TrustedProxyHost != "" {
		t.Fatal("old static settings changed")
	}
}
