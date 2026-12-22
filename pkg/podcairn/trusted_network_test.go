package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTrustedNetworkRuleCanonical(t *testing.T) {
	for _, v := range []struct{ raw, want string }{
		{"10.0.0.1", "10.0.0.1/32"}, {"172.16.0.0/12", "172.16.0.0/12"},
		{"192.168.10.0/24", "192.168.10.0/24"}, {"100.64.0.0/10", "100.64.0.0/10"},
		{"FD00:0:0::1", "fd00::1/128"}, {"fc00::/7", "fc00::/7"},
	} {
		t.Run(v.raw, func(t *testing.T) {
			r, e := normalizeTrustedNetworkRule(trustedNetworkRule{CIDR: v.raw, Host: "Media.Example", Ports: "8443, 443,8443", Name: " Synthetic "})
			catMust(t, e)
			if r.CIDR != v.want || r.Host != "media.example" || r.Ports != "443,8443" || r.Name != "Synthetic" {
				t.Fatal("wrong canonical rule")
			}
		})
	}
	for _, raw := range []string{"", "0.0.0.0/0", "10.0.0.0/7", "10.0.0.1/24", "100.64.0.0/9", "172.15.0.0/16", "192.168.0.0/15", "8.8.8.8", "127.0.0.1", "169.254.169.254", "192.0.2.1", "224.0.0.1", "::", "::1", "fe80::1", "fd00::1%eth0", "::ffff:10.0.0.1", "::ffff:10.0.0.0/104", "64:ff9b::a00:1", "fc00::/6", "2001:db8::1"} {
		t.Run("deny-"+raw, func(t *testing.T) {
			if _, e := normalizeTrustedNetworkRule(trustedNetworkRule{CIDR: raw}); !errors.Is(e, errTrustedNetworkRule) {
				t.Fatal("ineligible range admitted", e)
			}
		})
	}
	for _, host := range []string{"*.example", "example", "media.example.", "media.example:443", "127.0.0.1", "https://media.example", "media.example/path", "a..example", "-a.example"} {
		if _, e := normalizeTrustedNetworkRule(trustedNetworkRule{CIDR: "10.0.0.1", Host: host}); !errors.Is(e, errTrustedNetworkRule) {
			t.Fatal("invalid host admitted", host)
		}
	}
	for _, ports := range []string{"0", "65536", "-1", "+443", "0443", "443,", "443-444", "*", strings.Repeat("1,", 16) + "1"} {
		if _, e := normalizeTrustedNetworkRule(trustedNetworkRule{CIDR: "10.0.0.1", Ports: ports}); !errors.Is(e, errTrustedNetworkRule) {
			t.Fatal("invalid port list admitted", ports)
		}
	}
	if r, e := normalizeTrustedNetworkRule(trustedNetworkRule{CIDR: "10.0.0.1"}); e != nil || r.Ports != "443" {
		t.Fatal("default port changed", e)
	}
}

func TestTrustedNetworkPolicyConjunction(t *testing.T) {
	makeRule := func(cidr, host, ports string, enabled bool) trustedNetworkRule {
		t.Helper()
		r, e := normalizeTrustedNetworkRule(trustedNetworkRule{CIDR: cidr, Host: host, Ports: ports, Enabled: enabled})
		catMust(t, e)
		return r
	}
	p := trustedNetworkPolicy{Rules: []trustedNetworkRule{
		makeRule("10.0.0.1", "media.example", "443", true),
		makeRule("10.0.0.2", "other.example", "8443", true),
		makeRule("100.64.0.0/24", "", "8443", true),
		makeRule("fd00::1", "media.example", "443,8443", true),
		makeRule("192.168.0.0/24", "", "443", false),
	}}
	for _, v := range []struct {
		host, port, address string
		allow               bool
	}{
		{"media.example", "443", "8.8.8.8", true}, {"media.example", "8443", "8.8.8.8", false},
		{"MEDIA.EXAMPLE", "443", "10.0.0.1", true}, {"other.example", "443", "10.0.0.1", false},
		{"media.example", "8443", "10.0.0.1", false}, {"media.example", "443", "10.0.0.2", false},
		{"other.example", "8443", "10.0.0.2", true}, {"media.example", "8443", "10.0.0.2", false},
		{"any.example", "8443", "100.64.0.255", true}, {"any.example", "8443", "100.64.1.0", false},
		{"any.example", "443", "100.64.0.1", false}, {"media.example", "8443", "fd00::1", true},
		{"media.example", "443", "fd00::2", false}, {"media.example", "443", "fd00::1%eth0", false},
		{"media.example", "443", "192.168.0.1", false}, {"media.example", "443", "127.0.0.1", false},
		{"media.example", "443", "169.254.169.254", false}, {"media.example", "443", "::ffff:10.0.0.1", true},
	} {
		if p.allows(v.host, v.port, netip.MustParseAddr(v.address)) != v.allow {
			t.Fatal("wrong address/name/port intersection", v)
		}
	}
	for _, q := range []trustedNetworkPolicy{{}, {ReviewRequired: true, Rules: p.Rules}} {
		if q.allows("media.example", "443", netip.MustParseAddr("10.0.0.1")) || !q.allows("media.example", "443", netip.MustParseAddr("8.8.8.8")) {
			t.Fatal("default or review state grants private access or disables public access")
		}
	}
}

func TestTrustedNetworkRulePersistence(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if p.ReviewRequired || len(p.Rules) != 0 {
		t.Fatal("fresh catalogue contains trust")
	}
	add := trustedNetworkRule{CIDR: "10.0.0.1", Host: "Media.Example", Enabled: true}
	old := p.revision()
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, old, "add", add))
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if len(p.Rules) != 1 || p.Rules[0].Host != "media.example" || p.Rules[0].CIDR != "10.0.0.1/32" || !rssID(p.Rules[0].ID) {
		t.Fatal("canonical saved rule missing")
	}
	saved := p.Rules[0]
	if e = changeTrustedNetworkRule(ctx, r.catalogue, old, "remove", saved); !errors.Is(e, errTrustedNetworkChanged) {
		t.Fatal("stale mutation admitted", e)
	}
	// The semantic invariant is checked even for raw checked SQL writes.
	for _, stmt := range []string{"UPDATE trusted_network_rules SET cidr='0.0.0.0/0'", "UPDATE trusted_network_rules SET cidr='10.0.0.1'", "UPDATE trusted_network_rules SET hostname='*.example'", "UPDATE trusted_network_rules SET ports='8443,443'", "UPDATE trusted_network_rules SET ports='0'", "UPDATE trusted_network_rules SET enabled=2"} {
		if e = r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, stmt); return e }); e == nil {
			t.Fatal("invalid SQL state committed", stmt)
		}
	}
	// A failed transaction leaves the precise effective state untouched.
	q, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if q.revision() != p.revision() {
		t.Fatal("failed update changed trust")
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	q, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if q.revision() != p.revision() || !q.allows("media.example", "443", netip.MustParseAddr("10.0.0.1")) {
		t.Fatal("ordinary restart lost validated saved state")
	}
	saved.Enabled = false
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, q.revision(), "edit", saved))
	q, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	if len(q.Rules) != 1 || q.Rules[0] != saved || q.allows("media.example", "443", netip.MustParseAddr("10.0.0.1")) {
		t.Fatal("edit reallocated or failed to disable rule")
	}
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, q.revision(), "remove", saved))
	catalogueCount(t, r.catalogue, "trusted_network_rules", 0)
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

func TestTrustedNetworkRuleBound(t *testing.T) {
	ctx := t.Context()
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := 0; i < maxTrustedNetworkRules; i++ {
			if _, e := tx.ExecContext(ctx, `INSERT INTO trusted_network_rules VALUES(?,'',?,'','443',1)`, fmt.Sprintf("%032x", i), fmt.Sprintf("10.0.0.%d/32", i)); e != nil {
				return e
			}
		}
		return nil
	}))
	if e := r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO trusted_network_rules VALUES(?,'','10.0.1.1/32','','443',1)`, fmt.Sprintf("%032x", maxTrustedNetworkRules))
		return e
	}); e == nil {
		t.Fatal("rule count cap bypassed")
	}
	catalogueCount(t, r.catalogue, "trusted_network_rules", maxTrustedNetworkRules)
	// The maximum legal rule table is also the maximum work of a policy
	// load. Record the real query plan and exercise the full resolver bound
	// with one coherent read per answer set, not one read per address.
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		rows, e := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+trustedNetworkRows)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if e = rows.Scan(&id, &parent, &unused, &detail); e != nil {
				return e
			}
			t.Logf("bounded policy plan: %s", detail)
		}
		return rows.Err()
	}))
	var ips []netip.Addr
	for i := 0; i < maxTrustedNetworkRules; i++ {
		ips = append(ips, netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}))
	}
	loads, dials := 0, 0
	d := checkedPolicyDial(func(context.Context, string, string) ([]netip.Addr, error) {
		return ips, nil
	}, func(_ context.Context, _, address string) (net.Conn, error) {
		dials++
		peer := netip.MustParseAddrPort(address)
		c, other := net.Pipe()
		other.Close()
		return fixturePeer{c, net.TCPAddrFromAddrPort(peer)}, nil
	}, func(ctx context.Context) (trustedNetworkPolicy, error) {
		loads++
		return loadTrustedNetworkPolicy(ctx, r.catalogue)
	})
	const samples = 100
	start := time.Now()
	for range samples {
		conn, e := d(ctx, "tcp", "media.example:443")
		catMust(t, e)
		conn.Close()
	}
	if loads != samples || dials != samples {
		t.Fatal("policy load or checked dial not bounded per answer set", loads, dials)
	}
	// Informational only: qualification must not depend on host timing.
	t.Logf("%d rules, %d answers: %d checked admissions in %s (mean %s)", maxTrustedNetworkRules, len(ips), samples, time.Since(start), time.Since(start)/samples)
}

func TestTrustedNetworkRestoreReview(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{CIDR: "10.0.0.1", Host: "media.example", Enabled: true}))
	p, e = loadTrustedNetworkPolicy(ctx, r.catalogue)
	catMust(t, e)
	ip := netip.MustParseAddr("10.0.0.1")
	check := func(rr *archiveRoots) {
		t.Helper()
		var sealBefore, sealAfter bytes.Buffer
		catMust(t, exportLogical(ctx, rr.catalogue, &sealBefore))
		if _, e := os.Stat(filepath.Join(anchorDir(rr.config), restoreMarker)); !errors.Is(e, os.ErrNotExist) {
			t.Fatalf("successful restore retained pending marker: %v", e)
		}
		app := &App{Roots: rr, Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
		view, e := readProblemOverview(ctx, app, "", "")
		catMust(t, e)
		if !view.RestoreReview.Pending || view.RestoreReview.Uncertain {
			t.Fatalf("canonical restored review missing from Problems: %+v", view)
		}
		response := httptest.NewRecorder()
		app.render(response, httptest.NewRequest(http.MethodGet, "/problems", nil), "problems.html", view)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Check your restored archive before you resume") {
			t.Fatalf("restored checklist not rendered: %d %s", response.Code, response.Body.String())
		}
		catMust(t, exportLogical(ctx, rr.catalogue, &sealAfter))
		if !bytes.Equal(sealBefore.Bytes(), sealAfter.Bytes()) {
			t.Fatal("Problems projection changed restored catalogue seal")
		}
		q, e := loadTrustedNetworkPolicy(ctx, rr.catalogue)
		catMust(t, e)
		if !q.ReviewRequired || !slices.Equal(p.Rules, q.Rules) || q.allows("media.example", "443", ip) || !q.allows("media.example", "443", netip.MustParseAddr("8.8.8.8")) {
			t.Fatal("restored rule changed or granted unreviewed trust")
		}
		if e = reviewTrustedNetworkPolicy(ctx, rr.catalogue, p.revision()); !errors.Is(e, errTrustedNetworkChanged) {
			t.Fatal("pre-restore revision authorized review", e)
		}
		catMust(t, changeTrustedNetworkRule(ctx, rr.catalogue, q.revision(), "edit", q.Rules[0]))
		q, e = loadTrustedNetworkPolicy(ctx, rr.catalogue)
		catMust(t, e)
		if !q.ReviewRequired {
			t.Fatal("ordinary edit cleared review")
		}
		catMust(t, reviewTrustedNetworkPolicy(ctx, rr.catalogue, q.revision()))
		q, e = loadTrustedNetworkPolicy(ctx, rr.catalogue)
		catMust(t, e)
		if q.ReviewRequired || !q.allows("media.example", "443", ip) {
			t.Fatal("explicit review did not restore saved policy")
		}
		catMust(t, rr.catalogue.fullIntegrity(ctx))
	}
	snapshot := snapshotRecoveryCopy(t, r)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprint("logical=", logical), func(t *testing.T) {
			base := t.TempDir()
			dst := cfg
			dst.ConfigDir = privateTestDir(t, filepath.Join(base, "config"))
			dst.MediaDir = testRestoreMediaDir(t, filepath.Join(base, "media"), dst.MediaPermissionProfile)
			catMust(t, restoreArchiveMode(ctx, dst, backup, false, logical))
			rr, e := acquireArchiveRoots(ctx, dst.ConfigDir, dst.MediaDir, false)
			catMust(t, e)
			defer rr.Close()
			check(rr)
			assertVisibleOwnedTree(t, dst.ConfigDir)
			assertVisibleOwnedTree(t, dst.MediaDir)
		})
	}
	t.Run("catalogue-only", func(t *testing.T) {
		rr, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		snapshotRemoveSyntheticDB(t, rr, cfg)
		catMust(t, restoreCatalogueSnapshot(ctx, cfg, snapshot, false, nil))
		rr, e = acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		defer rr.Close()
		check(rr)
		assertVisibleOwnedTree(t, cfg.ConfigDir)
	})
	t.Run("foreign-full-remap", func(t *testing.T) {
		rr, e := acquireArchiveRoots(ctx, config, media, false)
		catMust(t, e)
		foreign := filepath.Join(media, ".foreign")
		catMust(t, os.Mkdir(foreign, privateDirMode))
		catMust(t, os.WriteFile(filepath.Join(foreign, ".original"), []byte("synthetic foreign"), privateFileMode))
		catMust(t, inventoryRootClaims(ctx, rr))
		catMust(t, rr.Close())
		copy := privateTestDir(t, filepath.Join(t.TempDir(), "bundle"))
		catMust(t, backupArchive(ctx, cfg, copy, false))
		for _, logical := range []bool{false, true} {
			target := emptyRestoreTargets(t, remapConfig("", "", "private"))
			catMust(t, restoreArchiveWithOptions(ctx, target, copy, archiveRestoreOptions{logical: logical, remapPermissions: true}, nil))
			restored, e := acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
			catMust(t, e)
			check(restored)
			catMust(t, restored.catalogue.read(ctx, func(q *sql.Conn) error {
				var reason string
				if e := q.QueryRowContext(ctx, `SELECT reason FROM folder_claims WHERE exact_name='.foreign'`).Scan(&reason); e != nil {
					return e
				}
				if reason != "unknown" {
					return fmt.Errorf("foreign evidence reclassified: %s", reason)
				}
				return nil
			}))
			assertUpgradeBytes(t, filepath.Join(target.MediaDir, ".foreign", ".original"), []byte("synthetic foreign"))
			st, e := os.Stat(filepath.Join(target.MediaDir, ".foreign", ".original"))
			catMust(t, e)
			if st.Mode().Perm() != privateFileMode {
				t.Fatal("foreign evidence permissions broadened")
			}
			assertVisibleOwnedTree(t, target.ConfigDir)
			assertVisibleOwnedTree(t, filepath.Join(target.MediaDir, archivePrivate))
			catMust(t, restored.Close())
		}
		assertUpgradeBytes(t, filepath.Join(foreign, ".original"), []byte("synthetic foreign"))
	})
}
