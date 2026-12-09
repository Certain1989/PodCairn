package podcairn

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A publisher-declared alternative or correction is a separate acquisition,
// not an extension of the authority granted for its feed or primary media.
func TestTrustedNetworkAlternateAndCorrection(t *testing.T) {
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	audio := readSemanticFixture(t, "media/plain.mp3")
	base, correction := readHybridPair(t)
	const alternateFeed = `<rss xmlns:p="https://podcastindex.org/namespace/1.0"><channel><title>Alternate</title><item><guid>alternate-one</guid><title>Recording</title><enclosure url="https://media.example:8443/primary.mp3" type="audio/mpeg"/><p:alternateEnclosure type="audio/mpeg"><p:source uri="https://alternate.example:8443/alternate.mp3"/></p:alternateEnclosure></item></channel></rss>`
	const hybridFeed = `<rss xmlns:p="https://podcastindex.org/namespace/1.0"><channel><title>Hybrid</title><item><guid>hybrid-one</guid><title>Recording</title><enclosure url="https://media.example:8443/hybrid.wv" type="audio/x-wavpack"/><p:alternateEnclosure type="audio/x-wavpack-correction"><p:source uri="https://correction.example:8443/declared-correction.bin"/></p:alternateEnclosure></item></channel></rss>`
	var primaryRequests, alternateRequests, correctionRequests atomic.Int32
	cert, roots := trustedNetworkTLS(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var typ string
		var body []byte
		switch req.Host + req.URL.Path {
		case "media.example:8443/alternate-feed":
			typ, body = "application/rss+xml", []byte(alternateFeed)
		case "media.example:8443/hybrid-feed":
			typ, body = "application/rss+xml", []byte(hybridFeed)
		case "media.example:8443/primary.mp3":
			primaryRequests.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		case "alternate.example:8443/alternate.mp3":
			alternateRequests.Add(1)
			typ, body = "audio/mpeg", audio
		case "media.example:8443/hybrid.wv":
			typ, body = "audio/x-wavpack", base
		case "correction.example:8443/declared-correction.bin":
			correctionRequests.Add(1)
			typ, body = wavPackCorrectionMIME, correction
		default:
			t.Error("unexpected synthetic resource")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", typ)
		w.Write(body)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	client := newCatalogueCheckedClient(ctx, r.catalogue)
	tr := client.http.Transport.(*http.Transport)
	tr.TLSClientConfig.RootCAs = roots
	tr.DialContext = checkedPolicyDial(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "media.example.":
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		case "alternate.example.", "correction.example.":
			return []netip.Addr{netip.MustParseAddr("10.0.0.2")}, nil
		default:
			return nil, errOutboundPolicy
		}
	}, func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "10.0.0.1:8443" && address != "10.0.0.2:8443" {
			t.Error("unexpected checked peer")
			return nil, errOutboundPolicy
		}
		c, e := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if e != nil {
			return nil, e
		}
		return fixturePeer{c, net.TCPAddrFromAddrPort(netip.MustParseAddrPort(address))}, nil
	}, func(ctx context.Context) (trustedNetworkPolicy, error) {
		return loadTrustedNetworkPolicy(ctx, r.catalogue)
	})
	setRule := func(host, cidr string, enabled bool) {
		t.Helper()
		p, e := loadTrustedNetworkPolicy(ctx, r.catalogue)
		catMust(t, e)
		for _, rule := range p.Rules {
			if rule.Host == host {
				rule.Enabled = enabled
				catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "edit", rule))
				return
			}
		}
		catMust(t, changeTrustedNetworkRule(ctx, r.catalogue, p.revision(), "add", trustedNetworkRule{Host: host, CIDR: cidr, Ports: "8443", Enabled: enabled}))
	}
	setRule("media.example", "10.0.0.1", true)
	id, e := createCatalogueSubscription(ctx, r, client, "https://media.example:8443/alternate-feed")
	catMust(t, e)
	j, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if e = ingestCatalogueEpisode(ctx, r, client, j); !errors.Is(e, errOutboundPolicy) || primaryRequests.Load() != 1 || alternateRequests.Load() != 0 {
		t.Fatal("unauthorized alternate admitted", e)
	}
	catalogueCount(t, r.catalogue, "intents", 0)
	setRule("alternate.example", "10.0.0.2", true)
	setRule("media.example", "10.0.0.1", false)
	next, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	if next.id != j.id {
		t.Fatal("alternate policy refusal changed identity")
	}
	if e = ingestCatalogueEpisode(ctx, r, client, next); !errors.Is(e, errOutboundPolicy) || primaryRequests.Load() != 1 || alternateRequests.Load() != 0 {
		t.Fatal("alternate bypassed primary policy refusal", e)
	}
	setRule("media.example", "10.0.0.1", true)
	next, e = nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, next))
	v, e := loadVerificationTarget(ctx, r.catalogue, id, j.id)
	catMust(t, e)
	path := filepath.Join(media, v.folder, v.name)
	assertUpgradeBytes(t, path, audio)
	if primaryRequests.Load() != 2 || alternateRequests.Load() != 1 {
		t.Fatal("authorized fallback not exercised")
	}
	// Repair must use the recorded actual alternative, with current authority.
	catMust(t, os.Remove(path)) // isolated synthetic archive only
	setRule("alternate.example", "10.0.0.2", false)
	if _, e = previewRepair(ctx, r, id, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil); !errors.Is(e, errOutboundPolicy) || alternateRequests.Load() != 1 {
		t.Fatal("alternate repair ignored current policy", e)
	}
	setRule("alternate.example", "10.0.0.2", true)
	preview, e := previewRepair(ctx, r, id, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
	catMust(t, e)
	catMust(t, confirmExactRepair(ctx, r, id, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
	assertUpgradeBytes(t, path, audio)
	if primaryRequests.Load() != 2 || alternateRequests.Load() != 2 {
		t.Fatal("alternate repair fetched wrong source")
	}

	// Even the same IP and port do not extend an exact hostname rule to the
	// separately declared WavPack correction. It remains a private original.
	id, e = createCatalogueSubscription(ctx, r, client, "https://media.example:8443/hybrid-feed")
	catMust(t, e)
	if _, e = acquireCompanion(ctx, r, client, id, newPassBudget(media)); !errors.Is(e, errOutboundPolicy) || correctionRequests.Load() != 0 {
		t.Fatal("correction inherited unrelated host authority", e)
	}
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, `UPDATE companion_assets SET retry_at=0 WHERE podcast_id=? AND kind='wavpack-correction' AND state='pending' AND retry_at>?`, id, time.Now().UnixMilli()))
	}))
	setRule("correction.example", "10.0.0.2", true)
	_, e = acquireCompanion(ctx, r, client, id, newPassBudget(media))
	catMust(t, e)
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_assets WHERE podcast_id=? AND kind='wavpack-correction' AND state='retained' AND storage_kind='file'`, id).Scan(&asset)
	}))
	original, e := os.ReadFile(filepath.Join(anchorDir(r.private), protectedFolder(id), companionFilename(asset)))
	catMust(t, e)
	if correctionRequests.Load() != 1 || !bytes.Equal(original, correction) {
		t.Fatal("authorized correction not retained unchanged")
	}
	hybrid, e := nextCatalogueJob(ctx, r.catalogue, id)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, hybrid))
	retained, e := loadVerificationTarget(ctx, r.catalogue, id, hybrid.id)
	catMust(t, e)
	assertUpgradeBytes(t, filepath.Join(media, retained.folder, retained.name), base)
	g := newRSSNativeTLS(t, r)
	defer func() { g.server.Close(); g.delivery.stopAndWait() }()
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(id) + "/distribution"
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	status, _, body := g.exchange(t, "GET", "/archive/"+id+"/feed.xml", cred, nil, nil)
	if status != 200 || bytes.Contains(body, []byte(asset)) || bytes.Contains(body, []byte("declared-correction")) {
		t.Fatal("correction exposed in local feed", status)
	}
	if presentation, e := g.delivery.openCompanionFilePresentation(ctx, r, id, asset, nil); e == nil {
		defer presentation.f.close()
		if _, _, e = g.delivery.qualifyCompanionFile(ctx, presentation, nil, g.server.URL+"/archive/"+id); e == nil {
			t.Fatal("correction exposed to consumer")
		}
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
