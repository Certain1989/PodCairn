package podstash

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

const (
	proxyResolveInterval = 5 * time.Second
	proxyResolveTimeout  = 2 * time.Second
	proxyTrustLifetime   = proxyResolveInterval + proxyResolveTimeout
	maxProxyAddresses    = 16
)

// Only operator-configured names are resolved, never request data. Use an
// absolute name so a DNS search suffix cannot expand the trust boundary.
// Underscores are permitted for Docker service/container aliases.
func trustedProxyName(name string) (string, bool) {
	name = strings.TrimSuffix(name, ".")
	if len(name) == 0 || len(name) > 253 {
		return "", false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return "", false
	}
	letter := false
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for _, c := range label {
			switch {
			case c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
				letter = true
			case c >= '0' && c <= '9' || c == '-' || c == '_':
			default:
				return "", false
			}
		}
	}
	if !letter || strings.EqualFold(name, "localhost") || strings.HasSuffix(strings.ToLower(name), ".localhost") {
		return "", false
	}
	return strings.ToLower(name) + ".", true
}

type proxyAddressSet struct {
	addresses []netip.Addr
	expires   time.Time
}

type proxyHostTrust struct {
	name string
	set  atomic.Pointer[proxyAddressSet]
}

func (g *authGate) proxied() bool { return g.proxy.IsValid() || g.proxyHost != nil }

func (g *authGate) trustedProxy(peer netip.Addr) bool {
	if g.proxyHost == nil {
		return g.proxy.IsValid() && peer == g.proxy
	}
	return g.proxyHost.contains(peer, time.Now())
}

func (p *proxyHostTrust) contains(peer netip.Addr, now time.Time) bool {
	set := p.set.Load()
	if set == nil || !now.Before(set.expires) {
		return false
	}
	for _, ip := range set.addresses {
		if ip == peer {
			return true
		}
	}
	return false
}

// One serial worker owns replacement of the whole immutable address set.
// Empty, mixed-invalid, oversized and failed answers revoke trust rather than
// retaining a stale address indefinitely. DNS is never on the HTTP path.
func (p *proxyHostTrust) refresh(ctx context.Context, lookup func(context.Context, string, string) ([]netip.Addr, error)) {
	start := time.Now()
	query, cancel := context.WithTimeout(ctx, proxyResolveTimeout)
	defer cancel()
	addresses, err := lookup(query, "ip", p.name)
	if err != nil || query.Err() != nil || len(addresses) == 0 || len(addresses) > maxProxyAddresses {
		p.set.Store(nil)
		return
	}
	resolved := make([]netip.Addr, 0, len(addresses))
	for _, ip := range addresses {
		ip = ip.Unmap()
		// A Docker proxy belongs to the explicitly trusted private network.
		// Do not allow public, loopback, link-local or mixed unsafe answers.
		if ip.Zone() != "" || !ip.IsPrivate() {
			p.set.Store(nil)
			return
		}
		resolved = append(resolved, ip)
	}
	p.set.Store(&proxyAddressSet{addresses: resolved, expires: start.Add(proxyTrustLifetime)})
}

func (p *proxyHostTrust) run(ctx context.Context) {
	// The platform resolver (including Docker's embedded DNS) is a trusted
	// deployment dependency. StrictErrors avoids accepting a partial answer
	// after a temporary resolution error on one address family.
	resolver := &net.Resolver{PreferGo: true, StrictErrors: true}
	p.runWithResolver(ctx, resolver.LookupNetIP, proxyResolveInterval)
}

func (p *proxyHostTrust) runWithResolver(ctx context.Context, lookup func(context.Context, string, string) ([]netip.Addr, error), interval time.Duration) {
	defer p.set.Store(nil)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		p.refresh(ctx, lookup)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
