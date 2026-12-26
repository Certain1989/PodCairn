package podcairn

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &out
}

// Every refusal names its stage for the operator, while neither the log nor the
// page shows a secret, a code, a token or a claim.
func TestOIDCRefusalDiagnostics(t *testing.T) {
	f := newOIDCFixture(t, true)
	for _, tc := range []struct{ mode, stage, reason string }{
		{"provider-error", oidcStageExchange, "no usable token response"},
		{"client-refused", oidcStageExchange, "refused the client"},
		{"code-refused", oidcStageExchange, "refused the authorization code"},
		{"no-id-token", oidcStageParsing, "no usable ID token"},
		{"unreadable-id-token", oidcStageParsing, "not a readable signed token"},
		{"wrong-signature", oidcStageSignature, "no published provider key"},
		{"shared-secret-signature", oidcStageSignature, "no published provider key"},
		{"wrong-access-hash", oidcStageSignature, "does not belong to the ID token"},
		{"wrong-issuer", oidcStageIssuer, "different issuer"},
		{"wrong-audience", oidcStageAudience, "another client"},
		{"wrong-azp", oidcStageAudience, "issued to another client"},
		{"multi-aud", oidcStageAudience, "several audiences"},
		{"wrong-nonce", oidcStageNonce, "does not belong to this sign-in"},
		{"expired", oidcStageTime, "has expired"},
		{"future-issued", oidcStageTime, "issue time"},
		{"wrong-subject", oidcStageAuthorize, "not the allowed subject"},
		{"no-group", oidcStageAuthorize, "no group claim"},
		{"bad-group-type", oidcStageAuthorize, "not a list"},
		{"wrong-group", oidcStageAuthorize, "not in the required group"},
		{"group-case", oidcStageAuthorize, "upper and lower case"},
		{"discovery-issuer", oidcStageDiscovery, "different issuer"},
		{"insecure-endpoint", oidcStageDiscovery, "not supported"},
		{"no-pkce", oidcStageDiscovery, "PKCE"},
		{"oversize", oidcStageDiscovery, "too large"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f.setMode(tc.mode)
			t.Cleanup(func() { f.setMode("") })
			out := captureLog(t)
			g := oidcGate(t, oidcConfig(t, f), f)
			h := g.middleware(http.NotFoundHandler())
			private := []string{syntheticOIDCSecret, "synthetic-sensitive-error", "synthetic-access-token", "synthetic-subject", "other-subject", "archive-admins", "Archive-Admins", "other-client", f.server.URL, strings.TrimPrefix(f.server.URL, "https://")}
			var body string
			if tc.stage == oidcStageDiscovery {
				w := request(h, oidcRequest("GET", oidcLoginPath, nil))
				if w.Code != 503 {
					t.Fatalf("status %d", w.Code)
				}
				body = w.Body.String()
			} else {
				flow, callback := oidcStart(t, h, f)
				u, e := url.Parse(callback)
				catMust(t, e)
				private = append(private, flow.Value, u.Query().Get("code"), u.Query().Get("state"))
				w := request(h, oidcRequest("GET", callback, nil, flow))
				if w.Code != 401 || !strings.Contains(w.Body.String(), "The sign-in was refused or took too long.") {
					t.Fatalf("status %d", w.Code)
				}
				body = w.Body.String()
			}
			log := out.String()
			if strings.Count(log, "sign-in failed") != 1 || !strings.Contains(log, fmt.Sprintf("stage=%q", tc.stage)) && !strings.Contains(log, "stage="+tc.stage+" ") || !strings.Contains(log, tc.reason) || !strings.Contains(log, "action=") {
				t.Fatalf("diagnostic: %s", log)
			}
			for _, v := range private {
				if v != "" && strings.Contains(log, v) {
					t.Fatalf("log discloses a private value: %s", log)
				}
			}
			if strings.Contains(body, tc.reason) {
				t.Fatal("the page discloses the reason")
			}
		})
	}
}

func TestOIDCCallbackDiagnostics(t *testing.T) {
	f := newOIDCFixture(t, false)
	attempt := func(t *testing.T, change func(url.Values), withCookie bool) (int, string) {
		t.Helper()
		out := captureLog(t)
		h := oidcGate(t, oidcConfig(t, f), f).middleware(http.NotFoundHandler())
		flow, callback := oidcStart(t, h, f)
		u, e := url.Parse(callback)
		catMust(t, e)
		q := u.Query()
		change(q)
		u.RawQuery = q.Encode()
		cookies := []*http.Cookie{flow}
		if !withCookie {
			cookies = nil
		}
		code := request(h, oidcRequest("GET", u.RequestURI(), nil, cookies...)).Code
		// The reason is written once a minute, however often it is provoked.
		if code == 401 {
			request(h, oidcRequest("GET", u.RequestURI(), nil, cookies...))
		}
		return code, out.String()
	}
	for _, tc := range []struct {
		name, reason string
		cookie       bool
		change       func(url.Values)
	}{
		{"no-cookie", "no matching sign-in", false, func(url.Values) {}},
		{"other-issuer", "unexpected callback parameters", true, func(q url.Values) { q.Set("iss", "https://synthetic-private.invalid/") }},
		{"provider-denied", "did not authorize", true, func(q url.Values) {
			q.Del("code")
			q.Set("error", "access_denied")
			q.Set("error_description", "synthetic-private")
		}},
		{"provider-failed", "reported an error", true, func(q url.Values) { q.Del("code"); q.Set("error", "synthetic-private") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, log := attempt(t, tc.change, tc.cookie)
			if code != 401 || strings.Count(log, tc.reason) != 1 || strings.Contains(log, "synthetic-private") {
				t.Fatalf("status %d: %s", code, log)
			}
		})
	}
	// A provider may add parameters of its own; the protocol has them ignored.
	code, log := attempt(t, func(q url.Values) { q.Set("vendor_hint", "synthetic-private") }, true)
	if code != 303 || !strings.Contains(log, "signed in through the identity provider") || strings.Contains(log, "synthetic-private") {
		t.Fatalf("additional parameter: %d %s", code, log)
	}
}

func TestOIDCTransportReasons(t *testing.T) {
	for reason, e := range map[string]error{
		"provider name not found":               &net.DNSError{Name: "synthetic-private.invalid"},
		"provider certificate not trusted":      x509.UnknownAuthorityError{},
		"provider certificate for another host": x509.HostnameError{Certificate: &x509.Certificate{}, Host: "synthetic-private.invalid"},
		"provider refused the connection":       &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
		"provider did not answer in time":       context.DeadlineExceeded,
		"provider not reachable":                fmt.Errorf("synthetic-private"),
	} {
		got := oidcTransportReason(fmt.Errorf("dial synthetic-private.invalid: %w", e))
		if got != reason || oidcTransportReasons[got] == "" {
			t.Fatalf("%q, want %q", got, reason)
		}
		v, ok := oidcTransportRefusal(oidcStageExchange, fmt.Errorf("fetching keys: %s", got))
		if !ok || v.reason != reason || v.action == "" {
			t.Fatalf("not recognized as text: %q", reason)
		}
	}
	// A provider that is down is named as such, not as a wrong configuration.
	f := newOIDCFixture(t, false)
	out := captureLog(t)
	g := oidcGate(t, oidcConfig(t, f), f)
	f.server.Close()
	w := request(g.middleware(http.NotFoundHandler()), oidcRequest("GET", oidcLoginPath, nil))
	if w.Code != 503 || !strings.Contains(out.String(), "provider refused the connection") {
		t.Fatalf("status %d: %s", w.Code, out)
	}
}
