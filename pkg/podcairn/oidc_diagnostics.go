package podcairn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// oidcRefusal says at which stage a sign-in failed, why, and what the operator
// can do. Every text is fixed here: provider responses, claims, codes, tokens
// and configured values are never copied into it. The browser only gets a
// generic message.
type oidcRefusal struct{ stage, reason, action string }

const (
	oidcStageDiscovery = "provider discovery"
	oidcStageCallback  = "callback validation"
	oidcStageExchange  = "token exchange"
	oidcStageParsing   = "token parsing"
	oidcStageSignature = "signature verification"
	oidcStageIssuer    = "issuer"
	oidcStageAudience  = "audience"
	oidcStageNonce     = "nonce"
	oidcStageTime      = "timestamps"
	oidcStageAuthorize = "group or subject authorization"
	oidcStageSession   = "session creation"
)

// At most one line per fixed reason and minute, so that unauthenticated
// requests cannot fill the log.
func (g *authGate) noteSignIn(v oidcRefusal) {
	if g.logDue(v.stage+"/"+v.reason, time.Minute) {
		slog.Warn("sign-in failed", "stage", v.stage, "reason", v.reason, "action", v.action)
	}
}

// Fixed descriptions of transport failures. The OIDC library may flatten an
// error to text, so they are recognized by that text.
var oidcTransportReasons = map[string]string{
	"provider name not found":                  "check the host in OIDC_ISSUER and the container's DNS",
	"provider certificate not trusted":         "use a certificate from a CA in the image, or mount your CA and set SSL_CERT_FILE",
	"provider certificate for another host":    "check the host in OIDC_ISSUER against the provider's certificate",
	"provider refused the connection":          "check that the provider is running and reachable from the container",
	"provider did not answer in time":          "check that the provider is running and reachable from the container",
	"provider not reachable":                   "check the container's network route to the provider",
	"provider endpoint is not plain HTTPS":     "configure HTTPS for all endpoints the provider publishes",
	"provider response too large or truncated": "check that OIDC_ISSUER names the provider's application, not another site",
	"too many provider requests at once":       "try again in a moment",
}

func oidcTransportReason(e error) string {
	var dns *net.DNSError
	var host x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var verify *tls.CertificateVerificationError
	var timeout net.Error
	switch {
	case errors.As(e, &dns):
		return "provider name not found"
	case errors.As(e, &host):
		return "provider certificate for another host"
	case errors.As(e, &authority), errors.As(e, &invalid), errors.As(e, &verify):
		return "provider certificate not trusted"
	case errors.Is(e, syscall.ECONNREFUSED):
		return "provider refused the connection"
	case errors.Is(e, context.DeadlineExceeded), errors.As(e, &timeout) && timeout.Timeout():
		return "provider did not answer in time"
	}
	return "provider not reachable"
}

// oidcTransportRefusal reports a failure below the protocol at any stage.
func oidcTransportRefusal(stage string, e error) (oidcRefusal, bool) {
	if e == nil {
		return oidcRefusal{}, false
	}
	text := e.Error()
	for reason, action := range oidcTransportReasons {
		if strings.Contains(text, reason) {
			return oidcRefusal{stage, reason, action}, true
		}
	}
	if errors.Is(e, context.DeadlineExceeded) {
		reason := "provider did not answer in time"
		return oidcRefusal{stage, reason, oidcTransportReasons[reason]}, true
	}
	return oidcRefusal{}, false
}

func oidcDiscoveryRefusal(e error) oidcRefusal {
	if v, ok := oidcTransportRefusal(oidcStageDiscovery, e); ok {
		return v
	}
	if strings.Contains(e.Error(), "did not match the issuer") {
		return oidcRefusal{oidcStageDiscovery, "the provider names a different issuer", "copy the issuer exactly as the provider shows it, including a trailing slash, into OIDC_ISSUER"}
	}
	return oidcRefusal{oidcStageDiscovery, "no usable discovery document at the issuer", "check that the provider is running and that OIDC_ISSUER is right; it must serve /.well-known/openid-configuration below that address"}
}

func oidcExchangeRefusal(e error) oidcRefusal {
	if v, ok := oidcTransportRefusal(oidcStageExchange, e); ok {
		return v
	}
	var answer *oauth2.RetrieveError
	if errors.As(e, &answer) {
		switch answer.ErrorCode {
		case "invalid_client", "unauthorized_client":
			return oidcRefusal{oidcStageExchange, "the provider refused the client", "check OIDC_CLIENT_ID and the client secret file, and that the provider's client type is confidential"}
		case "invalid_grant":
			return oidcRefusal{oidcStageExchange, "the provider refused the authorization code", "sign in again; if it repeats, compare the redirect address registered at the provider with PUBLIC_ORIGIN and /auth/oidc/callback"}
		case "invalid_request", "unsupported_grant_type", "invalid_scope":
			return oidcRefusal{oidcStageExchange, "the provider refused the token request", "check that the provider allows the authorization code flow with PKCE and the scopes in OIDC_SCOPES"}
		}
	}
	return oidcRefusal{oidcStageExchange, "no usable token response", "look at the provider's own log for this sign-in"}
}

func oidcVerifyRefusal(e error) oidcRefusal {
	if v, ok := oidcTransportRefusal(oidcStageSignature, e); ok {
		return v
	}
	var expired *oidc.TokenExpiredError
	text := e.Error()
	switch {
	case errors.As(e, &expired):
		return oidcRefusal{oidcStageTime, "the ID token has expired", "synchronize the clocks of this host and the provider, and check the provider's token lifetime"}
	case strings.Contains(text, "before the nbf"):
		return oidcRefusal{oidcStageTime, "the ID token is not valid yet", "synchronize the clocks of this host and the provider"}
	case strings.Contains(text, "issued by a different provider"):
		return oidcRefusal{oidcStageIssuer, "the ID token names a different issuer", "set OIDC_ISSUER to the issuer the provider puts into its tokens, including a trailing slash"}
	case strings.Contains(text, "expected audience"):
		return oidcRefusal{oidcStageAudience, "the ID token is for another client", "check OIDC_CLIENT_ID"}
	case strings.Contains(text, "verify signature"), strings.Contains(text, "id token signature"), strings.Contains(text, "fetching keys"), strings.Contains(text, "unsupported algorithm"), strings.Contains(text, "signature algorithm"):
		return oidcRefusal{oidcStageSignature, "no published provider key verifies the ID token", "select an RSA or EC signing key for this application at the provider; tokens signed with the client secret are not accepted"}
	case strings.Contains(text, "malformed jwt"), strings.Contains(text, "unmarshal claims"), strings.Contains(text, "not signed"):
		return oidcRefusal{oidcStageParsing, "the ID token is not a readable signed token", "turn off ID token encryption for this application at the provider"}
	}
	return oidcRefusal{oidcStageParsing, "the ID token was not accepted", "check this application's token settings at the provider"}
}

// oidcProviderRefusal names only error codes defined by the protocol.
func oidcProviderRefusal(code string) oidcRefusal {
	if slices.Contains([]string{"access_denied", "login_required", "interaction_required", "consent_required"}, code) {
		return oidcRefusal{oidcStageCallback, "the provider did not authorize this sign-in", "check the application's access policy at the provider"}
	}
	return oidcRefusal{oidcStageCallback, "the provider reported an error instead of a code", "check the client, redirect address and scopes registered at the provider, and its own log"}
}
