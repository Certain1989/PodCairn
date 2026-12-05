package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrustedNetworkManagementForms(t *testing.T) {
	ctx := context.Background()
	app, _ := nativeManagementApp(t, nativeManagementFeed)
	app.Client = fixtureHTTP(func(*http.Request) (*http.Response, error) {
		t.Fatal("network settings contacted an upstream destination")
		return nil, nil
	})
	c := app.Roots.catalogue
	g := testGate(t, app)
	h := g.middleware(app.routes())
	s := sessionFor(t, g)
	const path = "/settings/network"
	policy := func() trustedNetworkPolicy {
		t.Helper()
		p, e := loadTrustedNetworkPolicy(ctx, c)
		catMust(t, e)
		return p
	}
	original := policy()
	get := protectedRequest("GET", path, nil)
	get.Header.Del("Authorization")
	if w := request(h, get); w.Code != 401 {
		t.Fatal("anonymous settings admitted", w.Code)
	}
	get = protectedRequest("GET", path, nil)
	w := request(h, get)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "No private destinations are trusted.") || !strings.Contains(w.Body.String(), original.revision()) || strings.Contains(w.Body.String(), "synthetic-secret") {
		t.Fatal("initial protected network document or session invalid")
	}
	add := func() url.Values {
		return url.Values{"action": {"add"}, "revision": {original.revision()}, "name": {"Synthetic rule"}, "cidr": {"10.0.0.0/24"}, "hostname": {""}, "ports": {"8443,443"}, "enabled": {"yes"}, "confirm": {"yes"}, "acknowledge-broad": {"yes"}}
	}
	for _, tc := range []struct {
		name string
		edit func(url.Values, *http.Request)
		want int
	}{
		{"anonymous", func(_ url.Values, r *http.Request) { r.Header.Del("Authorization") }, 401},
		{"wrong origin", func(_ url.Values, r *http.Request) { r.Header.Set("Origin", "https://other.invalid") }, 403},
		{"missing session", func(_ url.Values, r *http.Request) { r.Header.Del("Cookie") }, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := add()
			r := postRequest(path, s, v)
			tc.edit(v, r)
			if w := request(h, r); w.Code != tc.want {
				t.Fatal("wrong admission", w.Code)
			}
		})
	}
	if w := request(h, postRequest(path, testSession{s.cookie, "bad"}, add())); w.Code != 403 {
		t.Fatal("CSRF accepted")
	}
	for _, tc := range []struct {
		name string
		edit func(url.Values)
	}{
		{"confirmation", func(v url.Values) { v.Del("confirm") }},
		{"broad acknowledgement", func(v url.Values) { v.Del("acknowledge-broad") }},
		{"duplicate", func(v url.Values) { v.Add("cidr", "10.0.0.1") }},
		{"unknown field", func(v url.Values) { v.Set("unrecognized", "synthetic-private-diagnostic") }},
		{"invalid range", func(v url.Values) { v.Set("cidr", "127.0.0.1") }},
		{"invalid hostname", func(v url.Values) { v.Set("hostname", "https://synthetic-private-diagnostic.invalid/feed") }},
		{"invalid checkbox", func(v url.Values) { v.Set("enabled", "true") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := add()
			tc.edit(v)
			w := request(h, postRequest(path, s, v))
			if w.Code != 400 || strings.Contains(w.Body.String(), "synthetic-private-diagnostic") || policy().revision() != original.revision() {
				t.Fatal("invalid change accepted or reflected", w.Code)
			}
		})
	}
	if w := request(h, protectedRequest("GET", path+"?action=add", nil)); w.Code != 400 {
		t.Fatal("mutating GET accepted", w.Code)
	}
	if w := request(h, postRequest(path, s, add())); w.Code != 303 || w.Header().Get("Location") != path {
		t.Fatal("confirmed save failed", w.Code, w.Body.String())
	}
	p := policy()
	if len(p.Rules) != 1 || p.Rules[0].Ports != "443,8443" || p.Rules[0].CIDR != "10.0.0.0/24" || !p.Rules[0].Enabled {
		t.Fatal("saved rule incorrect")
	}
	id := p.Rules[0].ID
	if w := request(h, postRequest(path, s, add())); w.Code != 409 {
		t.Fatal("stale submission accepted", w.Code)
	}
	v := add()
	v.Set("revision", p.revision())
	if w := request(h, postRequest(path, s, v)); w.Code != 400 {
		t.Fatal("duplicate effective rule accepted", w.Code)
	}
	// Simulate the seal on a restored catalogue. Edits cannot clear review.
	catMust(t, c.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET network_review_required=1`); return e }))
	p = policy()
	get = protectedRequest("GET", path, nil)
	get.AddCookie(s.cookie)
	w = request(h, get)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Enabled, awaiting review") || !strings.Contains(w.Body.String(), "Confirm restored network trust") {
		t.Fatal("review state not accurately presented")
	}
	review := url.Values{"action": {"review"}, "revision": {p.revision()}, "confirm": {"yes"}}
	if w := request(h, postRequest(path, s, review)); w.Code != 400 || !policy().ReviewRequired {
		t.Fatal("unacknowledged restored range authorized", w.Code)
	}
	review.Set("acknowledge-broad", "yes")
	if w := request(h, postRequest(path, s, review)); w.Code != 303 || policy().ReviewRequired {
		t.Fatal("confirmed review failed", w.Code)
	}
	p = policy()
	v = add()
	v.Set("action", "edit")
	v.Set("rule", id)
	v.Set("revision", p.revision())
	v.Set("cidr", "10.0.0.1")
	v.Set("hostname", "MEDIA.EXAMPLE")
	v.Del("enabled")
	v.Del("acknowledge-broad")
	if w := request(h, postRequest(path, s, v)); w.Code != 303 {
		t.Fatal("disable/edit failed", w.Code)
	}
	p = policy()
	if len(p.Rules) != 1 || p.Rules[0].ID != id || p.Rules[0].Enabled || p.Rules[0].CIDR != "10.0.0.1/32" || p.Rules[0].Host != "media.example" {
		t.Fatal("edit reallocated or misrepresented rule")
	}
	for _, path := range []string{"/", "/activity", "/storage", "/problems"} {
		get := protectedRequest("GET", path, nil)
		get.AddCookie(s.cookie)
		w := request(h, get)
		if w.Code == 200 && (strings.Contains(w.Body.String(), "Synthetic rule") || strings.Contains(w.Body.String(), "10.0.0.1/32") || strings.Contains(w.Body.String(), "media.example")) {
			t.Fatal("private settings disclosed in ordinary view", path)
		}
	}
	remove := url.Values{"action": {"remove"}, "revision": {p.revision()}, "rule": {id}}
	if w := request(h, postRequest(path, s, remove)); w.Code != 400 {
		t.Fatal("unconfirmed removal accepted")
	}
	remove.Set("confirm", "yes")
	if w := request(h, postRequest(path, s, remove)); w.Code != 303 || len(policy().Rules) != 0 {
		t.Fatal("confirmed removal failed", w.Code)
	}
	catalogueCount(t, c, "podcasts", 1)
	catalogueCount(t, c, "episodes", 1)
}

func TestTrustedNetworkHeadlessManagement(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	cfg := remapConfig(config, media, "shared")
	catMust(t, writeArchiveConfig(r, cfg, true))
	// Unowned entries must not be scanned or changed by settings commands.
	foreign := filepath.Join(media, "foreign-synthetic.mp3")
	catMust(t, os.WriteFile(foreign, []byte("foreign"), 0600))
	if _, e := localFixtureCommand(t, cfg, localRequest{Action: "network-list"}); e == nil {
		t.Fatal("running writer bypassed")
	}
	catMust(t, r.Close())
	list := func() (string, trustedNetworkPolicy) {
		t.Helper()
		raw, e := localFixtureCommand(t, cfg, localRequest{Action: "network-list"})
		catMust(t, e)
		var p struct {
			Revision       string               `json:"revision"`
			ReviewRequired bool                 `json:"review_required"`
			Rules          []trustedNetworkRule `json:"rules"`
		}
		catMust(t, json.Unmarshal(raw, &p))
		return p.Revision, trustedNetworkPolicy{p.ReviewRequired, p.Rules}
	}
	rev, p := list()
	if len(p.Rules) != 0 || p.ReviewRequired {
		t.Fatal("fresh network state incorrect")
	}
	rule := trustedNetworkRule{Name: "Synthetic VPN", CIDR: "100.64.0.0/24", Ports: "443", Enabled: true}
	add := localRequest{Action: "network-add", NetworkRevision: rev, NetworkRule: &rule, Confirm: true}
	if raw, e := localFixtureCommand(t, cfg, add); !errors.Is(e, errTrustedNetworkConfirmation) || len(raw) != 0 {
		t.Fatal("headless missing broader confirmation accepted", e)
	}
	add.AcknowledgeBroadTrust = true
	_, e := localFixtureCommand(t, cfg, add)
	catMust(t, e)
	rev, p = list()
	if len(p.Rules) != 1 || p.Rules[0].CIDR != rule.CIDR {
		t.Fatal("headless save absent")
	}
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE archive SET network_review_required=1`); return e }))
	catMust(t, r.Close())
	old := rev
	rev, p = list()
	if !p.ReviewRequired {
		t.Fatal("headless lost pending review")
	}
	review := localRequest{Action: "network-review", NetworkRevision: old, Confirm: true, AcknowledgeBroadTrust: true}
	if _, e := localFixtureCommand(t, cfg, review); !errors.Is(e, errTrustedNetworkChanged) {
		t.Fatal("old headless review admitted", e)
	}
	review.NetworkRevision = rev
	review.AcknowledgeBroadTrust = false
	if _, e := localFixtureCommand(t, cfg, review); !errors.Is(e, errTrustedNetworkConfirmation) {
		t.Fatal("missing acknowledgement admitted", e)
	}
	review.AcknowledgeBroadTrust = true
	_, e = localFixtureCommand(t, cfg, review)
	catMust(t, e)
	rev, p = list()
	if p.ReviewRequired {
		t.Fatal("review not retained")
	}
	saved := p.Rules[0]
	saved.Enabled = false
	_, e = localFixtureCommand(t, cfg, localRequest{Action: "network-edit", NetworkRevision: rev, NetworkRule: &saved, Confirm: true})
	catMust(t, e)
	rev, p = list()
	if p.Rules[0] != saved {
		t.Fatal("edit changed identity")
	}
	_, e = localFixtureCommand(t, cfg, localRequest{Action: "network-remove", NetworkRevision: rev, NetworkRule: &trustedNetworkRule{ID: saved.ID}, Confirm: true})
	catMust(t, e)
	_, p = list()
	if len(p.Rules) != 0 {
		t.Fatal("headless remove failed")
	}
	data, e := os.ReadFile(foreign)
	catMust(t, e)
	if !bytes.Equal(data, []byte("foreign")) {
		t.Fatal("network operation changed foreign bytes")
	}
}
