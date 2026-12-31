package podcairn

import (
	"context"
	"crypto/sha1" // Podcast Index's documented wire protocol, not local credential storage.
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	directoryResultLimit   = 25
	directoryResponseLimit = 512 << 10
	directoryTimeout       = 7 * time.Second
	directoryRateInterval  = 6 * time.Second
	directoryAppleEndpoint = "https://itunes.apple.com/search"
	directoryIndexEndpoint = "https://api.podcastindex.org/api/1.0/search/byterm"
)

var errDirectory = errors.New("directory unavailable or response denied")

type directoryProvider struct {
	name, endpoint, key, secret string
}

type directoryLookup struct {
	providers []directoryProvider
	client    *http.Client
	slots     chan struct{}
	mu        sync.Mutex
	next      map[string]time.Time
}

type directoryResult struct {
	Provider, Title, Author string
	locator                 string // Never rendered or persisted as directory state.
}

type directoryReport struct {
	Results     []directoryResult
	Unavailable []string
}

// External credentials are deliberately deployment-only. An invalid optional
// directory configuration never prevents access to the existing archive.
func directoryCredential(cfg Config, p string) (string, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p ||
		cfg.ConfigDir != "" && pathWithin(cfg.ConfigDir, p) ||
		cfg.MediaDir != "" && pathWithin(cfg.MediaDir, p) || pathWithin(catalogueSnapshotRoot, p) {
		return "", errDirectory
	}
	d, e := openAbsoluteDir(filepath.Dir(p))
	if e != nil {
		return "", errDirectory
	}
	defer d.Close()
	f, e := openRegularAt(d, filepath.Base(p), unix.O_RDONLY, 0)
	if e != nil {
		return "", errDirectory
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || st.Mode().Perm()&0077 != 0 {
		return "", errDirectory
	}
	raw, e := readBounded(f, 4097)
	if e != nil {
		return "", errDirectory
	}
	defer clear(raw)
	v := strings.TrimSuffix(string(raw), "\n")
	if len(v) == 0 || len(v) > 4096 || strings.IndexFunc(v, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		return "", errDirectory
	}
	return v, nil
}

func newDirectoryLookup(cfg Config) *directoryLookup {
	d := &directoryLookup{slots: make(chan struct{}, 1), next: make(map[string]time.Time)}
	if cfg.DirectoryApple == "true" {
		d.providers = append(d.providers, directoryProvider{name: "Apple Podcasts", endpoint: directoryAppleEndpoint})
	} else if cfg.DirectoryApple != "" && cfg.DirectoryApple != "false" {
		slog.Warn("podcast directory not usable", "provider", "Apple Podcasts", "reason", "invalid configuration")
	}
	if cfg.DirectoryIndexKeyFile != "" || cfg.DirectoryIndexSecretFile != "" {
		k, e1 := directoryCredential(cfg, cfg.DirectoryIndexKeyFile)
		s, e2 := directoryCredential(cfg, cfg.DirectoryIndexSecretFile)
		if e1 == nil && e2 == nil {
			d.providers = append(d.providers, directoryProvider{name: "Podcast Index", endpoint: directoryIndexEndpoint, key: k, secret: s})
		} else {
			slog.Warn("podcast directory not usable", "provider", "Podcast Index", "reason", "invalid configuration")
		}
	}
	if len(d.providers) == 0 {
		return nil
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	tr := &http.Transport{DialContext: checkedDial(net.DefaultResolver.LookupNetIP, dialer.DialContext), TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 4 * time.Second, MaxResponseHeaderBytes: 32 << 10, MaxIdleConns: 2, MaxIdleConnsPerHost: 1, MaxConnsPerHost: 1, IdleConnTimeout: 30 * time.Second, DisableCompression: true}
	d.client = &http.Client{Transport: tr, Timeout: directoryTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return d
}

func directoryQuery(query, country string) bool {
	if len(query) == 0 || len(query) > 200 || strings.TrimSpace(query) != query {
		return false
	}
	if _, ok := publicLabelForms(query); !ok {
		return false
	}
	// Do not accept pasted subscription locators, query strings or credentials.
	if strings.ContainsAny(query, "/?=\\") {
		return false
	}
	return len(country) == 2 && country[0] >= 'A' && country[0] <= 'Z' && country[1] >= 'A' && country[1] <= 'Z'
}

func (d *directoryLookup) names() []string {
	if d == nil {
		return nil
	}
	names := make([]string, 0, len(d.providers))
	for _, p := range d.providers {
		names = append(names, p.name)
	}
	return names
}

func (d *directoryLookup) enter() bool {
	if d == nil {
		return false
	}
	select {
	case d.slots <- struct{}{}:
		return true
	default:
		return false
	}
}
func (d *directoryLookup) leave() { <-d.slots }
func (d *directoryLookup) admit(p directoryProvider, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if now.Before(d.next[p.name]) {
		return false
	}
	d.next[p.name] = now.Add(directoryRateInterval)
	return true
}

// Reject known provider credentials even if reflected in an otherwise public
// locator or pasted into a search. These values must not become feed requests.
func directoryContainsSecret(value string, secrets ...string) bool {
	forms := decodedForms(value)
	for _, secret := range secrets {
		if !visitMetadataSecretForms(secret, func(v string) bool {
			for _, form := range forms {
				if strings.Contains(strings.ToLower(form), v) {
					return false
				}
			}
			return true
		}) {
			return true
		}
	}
	return false
}

func (d *directoryLookup) providerSecrets() []string {
	if d == nil {
		return nil
	}
	var secrets []string
	for _, p := range d.providers {
		secrets = append(secrets, p.key, p.secret)
	}
	return secrets
}

func (d *directoryLookup) search(ctx context.Context, query, country, choice string) (directoryReport, error) {
	if !directoryQuery(query, country) || d == nil || directoryContainsSecret(query, d.providerSecrets()...) {
		return directoryReport{}, errDirectory
	}
	var selected []directoryProvider
	for _, p := range d.providers {
		if choice == "all" || choice == p.name {
			selected = append(selected, p)
		}
	}
	if len(selected) == 0 || !d.enter() {
		return directoryReport{}, errDirectory
	}
	defer d.leave()
	ctx, cancel := context.WithTimeout(ctx, directoryTimeout)
	defer cancel()
	type outcome struct {
		results []directoryResult
		err     error
	}
	answers := make([]outcome, len(selected))
	var wg sync.WaitGroup
	for i, p := range selected {
		if !d.admit(p, time.Now()) {
			answers[i].err = errDirectory
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer contained("podcast search", errDirectory, &answers[i].err)
			checking("podcast search")
			answers[i].results, answers[i].err = d.request(ctx, p, query, country, time.Now())
		}()
	}
	wg.Wait()
	var report directoryReport
	for i, a := range answers {
		if a.err != nil {
			report.Unavailable = append(report.Unavailable, selected[i].name)
		} else {
			report.Results = append(report.Results, a.results...)
		}
	}
	return report, nil
}

func (d *directoryLookup) request(ctx context.Context, p directoryProvider, query, country string, now time.Time) ([]directoryResult, error) {
	// The endpoint is not a request parameter. Use only these two exact HTTPS
	// origins and paths; never let a directory response supply a request target.
	var values url.Values
	switch p.endpoint {
	case directoryAppleEndpoint:
		values = url.Values{"term": {query}, "country": {country}, "media": {"podcast"}, "entity": {"podcast"}, "limit": {strconv.Itoa(directoryResultLimit)}}
	case directoryIndexEndpoint:
		if p.key == "" || p.secret == "" {
			return nil, errDirectory
		}
		values = url.Values{"q": {query}, "max": {strconv.Itoa(directoryResultLimit)}}
	default:
		return nil, errDirectory
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint+"?"+values.Encode(), nil)
	if e != nil {
		return nil, errDirectory
	}
	req.Header.Set("User-Agent", "PodCairn/"+Version())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	var authorization string
	if p.endpoint == directoryIndexEndpoint {
		stamp := strconv.FormatInt(now.Unix(), 10)
		sum := sha1.Sum([]byte(p.key + p.secret + stamp))
		authorization = hex.EncodeToString(sum[:])
		req.Header.Set("X-Auth-Key", p.key)
		req.Header.Set("X-Auth-Date", stamp)
		req.Header.Set("Authorization", authorization)
	}
	resp, e := d.client.Do(req)
	if e != nil {
		return nil, errDirectory
	}
	defer resp.Body.Close()
	if retry := retryAfter(resp, time.Now()); !retry.IsZero() {
		d.mu.Lock()
		if retry.After(d.next[p.name]) {
			d.next[p.name] = retry
		}
		d.mu.Unlock()
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > directoryResponseLimit || resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return nil, errDirectory
	}
	raw, e := readBounded(resp.Body, directoryResponseLimit)
	if e != nil || ctx.Err() != nil {
		return nil, errDirectory
	}
	if e = resp.Body.Close(); e != nil {
		return nil, errDirectory
	}
	var results []directoryResult
	secrets := append(d.providerSecrets(), p.key, p.secret, authorization)
	add := func(title, author, locator string, available bool) {
		if len(results) >= directoryResultLimit {
			return
		}
		// Private or credential-bearing URLs are not directory subscription
		// candidates. The direct subscription path still accepts private feeds.
		m := PodcastMeta{FeedURL: locator, descriptiveMetadata: true}
		classifyMetadata(&m, &EpisodeIndex{})
		if !available || !validPublicLocator(locator) || directoryPrivateLocator(locator) || directoryContainsSecret(locator, secrets...) {
			locator = ""
		}
		for _, secret := range secrets {
			if secret != "" {
				visitMetadataSecretForms(secret, func(v string) bool { m.privateMetadata = append(m.privateMetadata, v); return true })
			}
		}
		clean := func(v, fallback string) string {
			if label := publicText(&m, v, fallback); label != "" {
				return label
			}
			return fallback
		}
		results = append(results, directoryResult{Provider: p.name, Title: clean(title, "Podcast"), Author: clean(author, ""), locator: locator})
	}
	switch p.endpoint {
	case directoryAppleEndpoint:
		var body struct {
			Results []struct{ Kind, TrackName, CollectionName, ArtistName, FeedURL string }
		}
		if json.Unmarshal(raw, &body) != nil || body.Results == nil {
			return nil, errDirectory
		}
		for _, v := range body.Results {
			if v.Kind != "podcast" {
				continue
			}
			title := v.TrackName
			if title == "" {
				title = v.CollectionName
			}
			add(title, v.ArtistName, v.FeedURL, true)
			if len(results) == directoryResultLimit {
				break
			}
		}
	case directoryIndexEndpoint:
		var body struct {
			Status json.RawMessage
			Feeds  []struct {
				Title, Author, URL string
				Dead               int
			}
		}
		if json.Unmarshal(raw, &body) != nil || body.Feeds == nil || (string(body.Status) != "true" && string(body.Status) != "\"true\"") {
			return nil, errDirectory
		}
		for _, v := range body.Feeds {
			add(v.Title, v.Author, v.URL, v.Dead == 0)
			if len(results) == directoryResultLimit {
				break
			}
		}
	}
	return results, nil
}

// No raw locators go to a browser. Public directory results should not import
// signed/private credentials. The ordinary checked subscription policy still
// decides whether a selected public locator is reachable and valid RSS.
func directoryPrivateLocator(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil {
		return true
	}
	switch strings.ToLower(u.Hostname()) {
	case "itunes.apple.com", "podcasts.apple.com", "api.podcastindex.org", "podcastindex.org", "www.podcastindex.org":
		return true
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil {
		return true
	}
	for key := range q {
		if credentialKey(key) {
			return true
		}
	}
	for _, path := range decodedForms(u.EscapedPath()) {
		for _, segment := range strings.Split(path, "/") {
			key, _, _ := strings.Cut(segment, "=")
			if credentialKey(key) {
				return true
			}
		}
	}
	return false
}
