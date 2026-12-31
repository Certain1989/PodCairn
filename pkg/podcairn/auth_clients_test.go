package podcairn

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

func countingGate() *authGate { return &authGate{clients: make(map[netip.Addr]*clientLimit)} }

func TestClientsAreCountedByThemselves(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	g := countingGate()
	for range 100 {
		g.admit(a, true)
	}
	if !g.admit(b, true) {
		t.Fatal("one client used up what others need to sign in")
	}
	// Many together reach the shared limit, which slows down guessing.
	g = countingGate()
	admitted := 0
	for i := range 200 {
		if g.admit(netip.MustParseAddr(fmt.Sprintf("198.51.100.%d", i)), true) {
			admitted++
		}
	}
	if admitted < 12 || admitted > 14 {
		t.Fatal("the shared limit does not hold", admitted)
	}
	if g.admit(b, true) {
		t.Fatal("a new client got around the shared limit")
	}
	g.signedIn(a)
	if !g.admit(a, true) || !g.admit(a, false) {
		t.Fatal("a client that signed in before has no share")
	}
	// It is still held to its own limit.
	admitted = 0
	for range 100 {
		if g.admit(a, true) {
			admitted++
		}
	}
	if admitted > 6 {
		t.Fatal("no limit after signing in", admitted)
	}
}

func TestClientTableHasRoom(t *testing.T) {
	g := countingGate()
	owner, idle := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	g.signedIn(owner)
	g.admit(idle, false)
	g.clients[owner].last = time.Now().Add(-2 * time.Hour)
	g.clients[idle].last = time.Now().Add(-time.Hour)
	network := func(i int) netip.Addr { return netip.MustParseAddr(fmt.Sprintf("2001:db8:0:%x::1", i)) }
	for i := range maxAuthClients - 1 {
		g.admit(network(i), false)
	}
	if len(g.clients) != maxAuthClients || g.clients[idle] != nil || g.clients[owner] == nil || g.clients[clientOf(network(0))] == nil {
		t.Fatal("the wrong client was dropped", len(g.clients))
	}
	g.others = allowance{}
	if !g.admit(netip.MustParseAddr("192.0.2.3"), false) {
		t.Fatal("a new client was refused")
	}
	// The addresses of one network are one client.
	g = countingGate()
	for i := range 1000 {
		g.admit(netip.MustParseAddr(fmt.Sprintf("2001:db8::%x", i+1)), false)
	}
	if len(g.clients) != 1 {
		t.Fatal("addresses of one network counted separately", len(g.clients))
	}
	// Even if all have signed in, there is room for a new one.
	g = countingGate()
	for i := range maxAuthClients + 5 {
		g.signedIn(network(i))
	}
	if len(g.clients) != maxAuthClients || !g.hasSignedIn(network(maxAuthClients+4)) {
		t.Fatal("no room for a client", len(g.clients))
	}
}

func TestAccessIsRemembered(t *testing.T) {
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	g := testGate(t, app)
	h := g.middleware(app.routes())
	ip := netip.MustParseAddr("192.0.2.1")
	r := protectedRequest("GET", "/healthz", nil)
	r.SetBasicAuth("test", "synthetic-wrong")
	if w := request(h, r); w.Code != 401 || g.hasSignedIn(ip) {
		t.Fatal("a refused client counts as signed in", w.Code)
	}
	if w := request(h, protectedRequest("GET", "/healthz", nil)); w.Code != 200 || !g.hasSignedIn(ip) {
		t.Fatal("access is not remembered", w.Code)
	}
}

func TestOIDCRoomForSignIns(t *testing.T) {
	f := newOIDCFixture(t, false)
	g := oidcGate(t, oidcConfig(t, f), f)
	h := g.middleware(http.NotFoundHandler())
	ip := netip.MustParseAddr("192.0.2.1")
	fill := func(n int, client netip.Addr) {
		g.oidc.mu.Lock()
		defer g.oidc.mu.Unlock()
		g.oidc.flows = map[[32]byte]oidcFlow{}
		for i := range n {
			g.oidc.flows[sha256.Sum256([]byte{byte(i)})] = oidcFlow{client: client, deadline: time.Now().Add(time.Minute)}
		}
	}
	login := func() int { return request(h, oidcRequest("GET", oidcLoginPath, nil)).Code }
	fill(oidcClientFlowLimit, ip)
	if code := login(); code != 429 {
		t.Fatal("one client can open any number", code)
	}
	fill(oidcFlowLimit, netip.Addr{})
	if code := login(); code != 429 {
		t.Fatal("no limit for all together", code)
	}
	g.signedIn(ip)
	if code := login(); code != 303 {
		t.Fatal("no room for a client that signed in before", code)
	}
	fill(oidcFlowLimit+oidcClientFlowLimit, netip.Addr{})
	if code := login(); code != 429 {
		t.Fatal("no limit after signing in", code)
	}
}

// A full list of log categories forgets the oldest, not all of them.
func TestLogCategoriesAtLimit(t *testing.T) {
	g := &authGate{}
	for i := range maxLogCategories {
		if !g.logDue(fmt.Sprint(i), time.Hour) {
			t.Fatal(i)
		}
	}
	last := fmt.Sprint(maxLogCategories - 1)
	if g.logDue(last, time.Hour) || !g.logDue("another", time.Hour) || g.logDue(last, time.Hour) || g.logDue("another", time.Hour) || len(g.lastDenial) != maxLogCategories {
		t.Fatal("a category was forgotten", len(g.lastDenial))
	}
}
