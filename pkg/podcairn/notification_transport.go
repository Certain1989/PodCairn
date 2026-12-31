package podcairn

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const notificationByteLimit = 16 << 10
const notificationTimeout = 10 * time.Second

var errNotificationConfig = errors.New("invalid notification destination")

type notificationDestination struct{ Provider, Endpoint, Token string }

// Require an explicit, canonical destination path, never a secret-bearing URL.
// Restrict path syntax to avoid ambiguous decoding or proxy normalization.
func normalizeNotificationDestination(d notificationDestination) (notificationDestination, error) {
	return normalizeNotificationConfiguration(d, true)
}

func normalizeNotificationConfiguration(d notificationDestination, requireToken bool) (notificationDestination, error) {
	u, e := url.Parse(d.Endpoint)
	if e != nil || len(d.Endpoint) > 2048 || validateAcquisitionLocator(u) != nil || u.ForceQuery || u.RawQuery != "" || strings.ContainsAny(d.Endpoint, "?#%") || u.Path == "" || len(u.Path) > 1024 || path.Clean(u.Path) != u.Path || u.Path == "/" {
		return notificationDestination{}, errNotificationConfig
	}
	for _, c := range u.Path {
		if !notificationPathChar(c) && c != '/' && c != '.' {
			return notificationDestination{}, errNotificationConfig
		}
	}
	if len(d.Token) > 1024 || strings.ContainsFunc(d.Token, func(c rune) bool { return c < 33 || c > 126 }) {
		return notificationDestination{}, errNotificationConfig
	}
	switch d.Provider {
	case "gotify":
		if path.Base(u.Path) != "message" || requireToken && d.Token == "" {
			return notificationDestination{}, errNotificationConfig
		}
	case "ntfy":
		topic := path.Base(u.Path)
		if u.Path != "/"+topic || len(topic) > 64 || strings.ContainsFunc(topic, func(c rune) bool { return !notificationPathChar(c) }) {
			return notificationDestination{}, errNotificationConfig
		}
	case "webhook":
	default:
		return notificationDestination{}, errNotificationConfig
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	u.Host = host
	if port != "" && port != "443" {
		u.Host = net.JoinHostPort(host, port)
	}
	d.Endpoint = u.String()
	return d, nil
}

func notificationPathChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

type notificationEvent struct {
	ID, Category, Transition, Severity string
	Count                              int64
	OccurredAt                         time.Time
	PodcastTitle                       string
	NewAudio, Logins                   int64 // what a decision is about
	PodcastCount                       int64
	Podcasts                           []noticeDetail
}

// The title is the sole publisher-derived field; strip control and format runes.
func notificationTitle(raw string) string {
	var b strings.Builder
	for _, r := range raw[:min(len(raw), 1024)] {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) || r == unicode.ReplacementChar {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > 256 {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func normalizeNotificationEvent(event notificationEvent) (notificationEvent, bool) {
	_, ok := notificationTexts[event.Category]
	if !ok || !rssID(event.ID) || event.Count < 0 || event.OccurredAt.IsZero() || event.OccurredAt.Year() < 1 || event.OccurredAt.Year() > 9999 {
		return notificationEvent{}, false
	}
	switch event.Transition {
	case "opening", "escalation", "recovery":
		if event.Category == "test" {
			return notificationEvent{}, false
		}
	case "test":
		if event.Category != "test" || event.Count != 0 || event.PodcastTitle != "" || len(event.Podcasts) != 0 {
			return notificationEvent{}, false
		}
	default:
		return notificationEvent{}, false
	}
	switch event.Severity {
	case "warning", "critical", "info":
	default:
		return notificationEvent{}, false
	}
	event.OccurredAt = event.OccurredAt.UTC()
	event.PodcastTitle = notificationTitle(event.PodcastTitle)
	if len(event.Podcasts) > noticeDetailLimit || len(event.Podcasts) != 0 && event.Category != summaryRule {
		return notificationEvent{}, false
	}
	return event, true
}

type notificationResult struct {
	Status     string
	RetryAfter time.Duration
	Message    bool // the receiver refused this message, perhaps not others
}

// admission must check the exact saved destination revision and return the
// current trust snapshot. The caller cancels an outstanding request on edits
// or shutdown. An admitted request may already have reached the receiver.
// All transport results are fixed classifications, never receiver diagnostics.
type notificationAdmission func(context.Context, notificationDestination) (trustedNetworkPolicy, error)

func deliverNotification(ctx context.Context, d notificationDestination, event notificationEvent, admit notificationAdmission) notificationResult {
	dial := &net.Dialer{Timeout: notificationTimeout}
	return deliverNotificationWith(ctx, d, event, admit, net.DefaultResolver.LookupNetIP, dial.DialContext, nil)
}

// notificationUndecided is a delivery that did not begin, because whether it is
// allowed could not be read at that moment. It is no result of the receiver or
// of the settings, and only this message waits.
const notificationUndecided = ""

var errNotificationUndecided = errors.New("notification settings could not be read")

func notificationRefusal(e error) error {
	if errors.Is(e, errOutboundPolicy) || errors.Is(e, context.Canceled) {
		return e
	}
	return errors.Join(errNotificationUndecided, e)
}

func deliverNotificationWith(ctx context.Context, d notificationDestination, event notificationEvent, admit notificationAdmission, resolve lookupIP, dial dialIP, roots *x509.CertPool) notificationResult {
	result := func(status string) notificationResult { return notificationResult{Status: status} }
	if normalized, e := normalizeNotificationDestination(d); e != nil || normalized != d || admit == nil {
		return result("invalid-configuration")
	}
	event, valid := normalizeNotificationEvent(event)
	if !valid {
		return result("invalid-event")
	}
	ctx, cancel := context.WithTimeout(ctx, notificationTimeout)
	defer cancel()
	initial, e := admit(ctx, d)
	switch {
	case errors.Is(e, errOutboundPolicy):
		return result("destination-denied")
	case errors.Is(e, context.Canceled):
		return result("cancelled")
	case e != nil:
		return result(notificationUndecided)
	}
	// Check every DNS answer against the same snapshot, including public
	// addresses. Re-read after resolution and before returning the connection.
	// The existing checked dialer pins the address and verifies the actual peer.
	checked := func(_ context.Context, network, address string) (net.Conn, error) {
		u, _ := url.Parse(d.Endpoint)
		port := u.Port()
		if port == "" {
			port = "443"
		}
		if address != net.JoinHostPort(u.Hostname(), port) {
			return nil, errOutboundPolicy
		}
		admitted := initial
		var unread error
		wrappedLookup := func(ctx context.Context, network, name string) ([]netip.Addr, error) {
			ips, e := resolve(ctx, network, name)
			if e != nil || len(ips) == 0 || len(ips) > 64 {
				return nil, errOutboundFetch
			}
			admitted, e = admit(ctx, d)
			if e != nil {
				unread = notificationRefusal(e)
				return nil, unread
			}
			if admitted.revision() != initial.revision() {
				return nil, errOutboundPolicy
			}
			for _, ip := range ips {
				if !admitted.allows(u.Hostname(), port, ip) {
					return nil, errOutboundPolicy
				}
			}
			return ips, nil
		}
		// Preserve the distinction between an admission refusal and lookup failure.
		var denied bool
		lookup := func(ctx context.Context, network, name string) ([]netip.Addr, error) {
			ips, e := wrappedLookup(ctx, network, name)
			denied = errors.Is(e, errOutboundPolicy)
			return ips, e
		}
		conn, e := checkedPolicyDial(lookup, dial, func(context.Context) (trustedNetworkPolicy, error) { return admitted, nil })(ctx, network, address)
		if denied {
			return nil, errOutboundPolicy
		}
		if unread != nil {
			return nil, unread
		}
		if e != nil {
			return nil, e
		}
		secure := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), RootCAs: roots, MinVersion: tls.VersionTLS12})
		if e = secure.HandshakeContext(ctx); e != nil {
			_ = conn.Close()
			return nil, e
		}
		current, e := admit(ctx, d)
		if e != nil {
			_ = conn.Close()
			return nil, notificationRefusal(e)
		}
		if current.revision() != initial.revision() || ctx.Err() != nil {
			_ = conn.Close()
			return nil, errOutboundPolicy
		}
		return secure, nil
	}
	tr := &http.Transport{DialTLSContext: checked, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: notificationByteLimit, MaxConnsPerHost: 1, Protocols: new(http.Protocols)}
	tr.Protocols.SetHTTP1(true)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	title, message := event.words()
	title = "PodCairn: " + title
	body, e := json.Marshal(event.payload())
	if e != nil {
		return result("invalid-event")
	}
	priority := 5
	if event.Severity == "critical" {
		priority = 8
	}
	if d.Provider == "gotify" {
		body, e = json.Marshal(struct {
			Title    string `json:"title"`
			Message  string `json:"message"`
			Priority int    `json:"priority"`
		}{title, message, priority})
	}
	if d.Provider == "ntfy" {
		body = []byte(message)
	}
	if e != nil || len(body) > notificationByteLimit {
		return result("invalid-event")
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, d.Endpoint, bytes.NewReader(body))
	if e != nil {
		return result("invalid-configuration")
	}
	// Do not permit transport-level request replay. Every explicit retry uses
	// the same stable event identifier and is accounted for by the coordinator.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	if d.Provider == "gotify" {
		req.Header.Set("X-Gotify-Key", d.Token)
	} else if d.Token != "" {
		req.Header.Set("Authorization", "Bearer "+d.Token)
	}
	if d.Provider == "ntfy" {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		req.Header.Set("Title", title)
		p := "3"
		if event.Severity == "critical" {
			p = "5"
		}
		req.Header.Set("Priority", p)
	}
	resp, e := client.Do(req)
	if e != nil {
		var cert *tls.CertificateVerificationError
		var op net.Error
		switch {
		case errors.Is(e, errOutboundPolicy):
			return result("destination-denied")
		case errors.Is(e, errNotificationUndecided):
			return result(notificationUndecided)
		case errors.Is(e, context.Canceled):
			return result("cancelled")
		case errors.Is(e, context.DeadlineExceeded), errors.As(e, &op) && op.Timeout():
			return result("timeout")
		case errors.As(e, &cert):
			return result("tls-rejected")
		default:
			return result("connection-failed")
		}
	}
	defer resp.Body.Close()
	n, e := io.Copy(io.Discard, io.LimitReader(resp.Body, notificationByteLimit+1))
	// A refusal is known from its first line, whatever follows it.
	refused := resp.StatusCode >= 300 && resp.StatusCode < 500
	// Closing our side at the deadline can make the receiver end its response
	// cleanly just before the connection is gone. That is still a timeout.
	if !refused && (e != nil || n > notificationByteLimit || ctx.Err() != nil) {
		if errors.Is(ctx.Err(), context.Canceled) {
			return result("cancelled")
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return result("timeout")
		}
		return result("response-incomplete")
	}
	switch {
	case resp.StatusCode == http.StatusOK || d.Provider == "webhook" && resp.StatusCode >= 200 && resp.StatusCode < 300:
		return result("accepted")
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return result("authentication-rejected")
	case resp.StatusCode == 429:
		delay := time.Minute
		if seconds, e := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64); e == nil {
			delay = time.Duration(min(max(seconds, 60), 3600)) * time.Second
		} else if at, e := http.ParseTime(resp.Header.Get("Retry-After")); e == nil {
			delay = min(max(time.Until(at), time.Minute), time.Hour)
		}
		return notificationResult{Status: "rate-limited", RetryAfter: delay}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return result("redirect-rejected")
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooEarly:
		return result("receiver-failed")
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusMethodNotAllowed, resp.StatusCode == http.StatusProxyAuthRequired, resp.StatusCode == http.StatusGone:
		return result("request-rejected") // about the address
	default:
		return notificationResult{Status: "request-rejected", Message: true}
	}
}
