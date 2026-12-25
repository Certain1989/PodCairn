package podcairn

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxMetaJSON              = 128 << 10
	maxJSONCollectionEntries = 100000
	maxFilterCount           = 32
	maxFilterBytes           = 1024
)

// PodcastMeta holds podcast-level metadata and request-scoped privacy evidence.
type PodcastMeta struct {
	FeedURL                   string `json:"feed_url"`
	Title                     string `json:"title"`
	Author                    string `json:"author"`
	Description               string `json:"description"`
	ImageURL                  string `json:"image_url"`
	Paused                    bool   `json:"paused"`
	Retired                   bool   `json:"-"`
	Deleting                  bool   `json:"-"`
	ExtraAudio                bool   `json:"-"` // operator opt-in to other versions of an episode
	OtherVersions             bool   `json:"-"` // the feed names, or named, such versions
	PlainHTTP                 bool   `json:"-"` // operator opt-in to the cleartext retry
	AudioFormat               string `json:"-"` // preferred edition among several enclosures
	OfferedAudioFormats       string `json:"-"` // formats the accepted feed offers a choice of
	FeedLogin                 bool   `json:"-"` // a user name and password are stored for the feed's server
	FeedPages                 int    `json:"-"` // documents that make up the accepted feed
	PollMinutes               int    `json:"-"` // own check interval; 0 follows the general setting
	Generation                uint64 `json:"generation,omitzero"`
	SourceGeneration          uint64 `json:"source_generation,omitzero"`
	MetadataHistoryUnknown    bool   `json:"metadata_history_unknown,omitzero"`
	MetadataContextRestricted bool   `json:"metadata_context_restricted,omitzero"`

	// fetching reports a request whose redirects are not recorded yet;
	// managementView keeps labels readable for the operator meanwhile.
	fetching, managementView bool

	newLogin     *feedLogin // requested replacement, applied when loginChanged
	loginChanged bool

	// LastChangedAt describes the last accepted feed change, not poll liveness.
	LastChangedAt time.Time `json:"last_changed_at,omitzero"`

	// SkipPatterns is a list of regex patterns. Episodes whose title or
	// description matches any pattern are recorded in the catalogue but skipped
	// for download. Useful for filtering rebroadcasts, "best of" reruns, etc.
	SkipPatterns []string `json:"skip_patterns,omitzero"`
	RuleIDs      []string `json:"-"` // opaque identifiers aligned with native acquisition rules

	// DownloadAfter filters episodes by publish date. Episodes published
	// before this date are recorded in the catalogue but not downloaded.
	// Zero value means no date filter (download all).
	DownloadAfter *time.Time `json:"download_after,omitzero"`

	// Slug is the directory name, derived from Title. Not stored in JSON.
	Slug                string              `json:"-"`
	descriptiveMetadata bool                // native default; legacy remains conservative
	privateNoteURLs     map[string]bool     // known source URL host/path; never serialized
	privateMetadata     []string            // small, ephemeral redaction context
	metadataMatcher     *secretMatcher      // finds privateMetadata; nil for a few values
	evidence            *classifiedEvidence // where the context below comes from, if it is kept
	compared            *comparedText       // records what is compared, for a stored result
	metadataIndex       *metadataIndex      // immutable disk-backed context for large native histories
	metadataClassified  bool
	metadataAttempted   bool
	retentionOnly       bool   // structural inspection for protected original storage, never public qualification
	episodeGUID         string // the inspected episode's own publisher GUID; never serialized
	Invalid             bool   `json:"-"`
}

// EpisodeEntry holds an episode observation and its archival evidence.
type EpisodeEntry struct {
	GUID                  string    `json:"guid"`
	IdentityKind          string    `json:"identity_kind,omitzero"` // guid or locator; absent means historical provenance unknown
	Title                 string    `json:"title"`
	PubDate               time.Time `json:"pub_date"`
	EnclosureURL          string    `json:"enclosure_url"`
	EnclosureType         string    `json:"enclosure_type"`
	Description           string    `json:"description"`
	Filename              string    `json:"filename,omitzero"`
	DownloadedAt          time.Time `json:"downloaded_at,omitzero"`
	FileSize              int64     `json:"file_size,omitzero"`
	Skipped               bool      `json:"skipped,omitzero"`
	EnclosureLength       int64     `json:"enclosure_length,omitzero"`
	LocatorHistoryUnknown bool      `json:"locator_history_unknown,omitzero"`
	HeldReason            string    `json:"held_reason,omitzero"`
	// Distinct standard enclosures the same GUID item declares; see
	// corroborateCatalogue. Not part of any persisted record.
	editions []string
}

// EpisodeIndex is the list of all known episodes for a podcast.
type EpisodeIndex struct {
	Episodes []EpisodeEntry `json:"episodes"`
	// Sticky: a feed observation may have been saved without all of its
	// known private locator context. Never clear on refresh or restart.
	MetadataHistoryUnknown bool `json:"metadata_history_unknown,omitzero"`
	// Ordinary published links of a feed being classified before it is
	// retained; never serialized.
	links []string
	// addresses are the subscription's own feed address and its redirects.
	addresses []string
}

// podcastLocks provides per-podcast exclusion.
//
// One holder at a time may change a podcast's owned files, claims or journal.
// Readers of already published material (the private feed, admitted media and
// credential changes) share access with each other. A holder that is only
// receiving or decoding a new recording in private staging lends its access to
// readers meanwhile and reclaims it before touching the podcast again, so a
// long download never blocks delivery or management of the same podcast.
//
// Entries are reference counted so a podcast that is deleted, or simply never
// touched again, does not occupy the map for the life of the process. All
// state is guarded by podcastLocks.mu.
var podcastLocks = struct {
	mu sync.Mutex
	m  map[string]*podcastLock
}{m: make(map[string]*podcastLock)}

type podcastLock struct {
	held, lent bool
	readers    int
	yield      func()        // asks the background reader, one of readers, to end
	users      int           // holders, readers and waiters; the entry goes at zero
	changed    chan struct{} // closed and replaced whenever access is given up
}

func podcastLockEntry(id string) *podcastLock {
	l, ok := podcastLocks.m[id]
	if !ok {
		l = &podcastLock{changed: make(chan struct{})}
		podcastLocks.m[id] = l
	}
	l.users++
	return l
}

func (l *podcastLock) leave(id string) {
	l.users--
	if l.users == 0 && podcastLocks.m[id] == l {
		delete(podcastLocks.m, id)
	}
}

func (l *podcastLock) signal() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// lockPodcast waits for exclusive access and returns the function that ends
// it. The returned function ignores every call after the first, so a repeated
// release cannot end another holder's access.
func lockPodcast(id string) func() {
	unlock, _ := waitPodcast(context.Background(), id, podcastExclusive)
	return unlock
}

// tryLockPodcast takes exclusive access only if nobody uses the podcast.
func tryLockPodcast(id string) (func(), bool) {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	return waitPodcast(done, id, podcastExclusive)
}

// claimPodcast takes exclusive access for an action that somebody confirmed or
// for a feed that is already fetched. It waits a moment for readers, because an
// app that loads the feed must not make it fail, but not for another holder.
func claimPodcast(ctx context.Context, id string) (func(), bool) {
	ctx, cancel := context.WithTimeout(ctx, sharePodcastWait)
	defer cancel()
	return waitPodcast(ctx, id, podcastClaim)
}

// sharePodcastWait bounds how long a request waits for a short exclusive step,
// such as a slow publisher's answer to a request for a file.
const sharePodcastWait = 10 * time.Second

// sharePodcast admits a reader, waiting briefly for an exclusive step to end.
func sharePodcast(ctx context.Context, id string) (func(), bool) {
	ctx, cancel := context.WithTimeout(ctx, sharePodcastWait)
	defer cancel()
	return waitPodcast(ctx, id, podcastShared)
}

// podcastYieldWait is how long exclusive access waits for the background reader
// to end, also where it would not wait for anybody else.
const podcastYieldWait = 3 * time.Second

// sharePodcastInBackground admits the one reader that prepares feeds. Whoever
// needs exclusive access has yield called, and the reader then ends soon.
func sharePodcastInBackground(ctx context.Context, id string, yield func()) (func(), bool) {
	unlock, ok := sharePodcast(ctx, id)
	if !ok {
		return nil, false
	}
	podcastLocks.mu.Lock()
	defer podcastLocks.mu.Unlock()
	l := podcastLocks.m[id]
	l.yield = yield
	return func() {
		podcastLocks.mu.Lock()
		l.yield = nil
		podcastLocks.mu.Unlock()
		unlock()
	}, true
}

type podcastAccess int

const (
	podcastShared podcastAccess = iota
	podcastExclusive
	podcastClaim // exclusive, but refused at once if there is another holder
)

func waitPodcast(ctx context.Context, id string, access podcastAccess) (func(), bool) {
	exclusive := access != podcastShared
	podcastLocks.mu.Lock()
	defer podcastLocks.mu.Unlock()
	l := podcastLockEntry(id)
	var yielded <-chan time.Time
	for l.held && (exclusive || !l.lent) || exclusive && l.readers != 0 {
		done := ctx.Done()
		if exclusive && l.yield != nil {
			l.yield()
		}
		if exclusive && l.yield != nil && l.readers == 1 && !l.held {
			done = nil
			if yielded == nil {
				yielded = time.After(podcastYieldWait)
			}
		} else if ctx.Err() != nil || access == podcastClaim && l.held {
			l.leave(id)
			return nil, false
		}
		changed := l.changed
		podcastLocks.mu.Unlock()
		late := false
		select {
		case <-changed:
		case <-done:
		case <-yielded:
			late = true
		}
		podcastLocks.mu.Lock()
		if late {
			l.leave(id)
			return nil, false
		}
	}
	if exclusive {
		l.held = true
	} else {
		l.readers++
	}
	return sync.OnceFunc(func() {
		podcastLocks.mu.Lock()
		defer podcastLocks.mu.Unlock()
		if exclusive {
			l.held, l.lent = false, false
		} else {
			l.readers--
		}
		l.signal()
		l.leave(id)
	}), true
}

// lendPodcast lets readers in while the current holder works only in private
// staging. The returned function reclaims exclusive access: it admits no new
// reader and waits for the admitted ones. Without a holder it does nothing.
func lendPodcast(id string) (reclaim func()) {
	podcastLocks.mu.Lock()
	defer podcastLocks.mu.Unlock()
	l := podcastLocks.m[id]
	if l == nil || !l.held || l.lent {
		return func() {}
	}
	l.lent = true
	l.signal()
	return sync.OnceFunc(func() {
		podcastLocks.mu.Lock()
		defer podcastLocks.mu.Unlock()
		l.lent = false
		for l.readers != 0 {
			if l.yield != nil {
				l.yield()
			}
			changed := l.changed
			podcastLocks.mu.Unlock()
			<-changed
			podcastLocks.mu.Lock()
		}
	})
}

// podcastLockCount reports how many per-podcast locks are currently tracked.
// Used by tests to assert the map does not grow without bound.
func podcastLockCount() int {
	podcastLocks.mu.Lock()
	defer podcastLocks.mu.Unlock()
	return len(podcastLocks.m)
}

// CompileSkipPatterns compiles the skip patterns from a PodcastMeta.
// Invalid patterns are silently skipped.
func CompileSkipPatterns(patterns []string) []*regexp.Regexp {
	if len(patterns) > maxFilterCount {
		return nil
	}
	var compiled []*regexp.Regexp
	for _, p := range patterns {
		if len(p) > maxFilterBytes {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			continue
		}
		compiled = append(compiled, re)
	}
	return compiled
}

// MatchesSkipPattern returns true if the episode title or description
// matches any of the compiled skip patterns.
func MatchesSkipPattern(patterns []*regexp.Regexp, title, description string) bool {
	for _, re := range patterns {
		if re.MatchString(title) || re.MatchString(description) {
			return true
		}
	}
	return false
}

// excludedByAcquisitionFilters is shared by observation, recovery and preview.
// A cutoff is inclusive; an undated observation is not excluded by date alone.
func excludedByAcquisitionFilters(patterns []*regexp.Regexp, cutoff *time.Time, title, description string, published time.Time) bool {
	return MatchesSkipPattern(patterns, title, description) || beforeAcquisitionCutoff(cutoff, published)
}

func beforeAcquisitionCutoff(cutoff *time.Time, published time.Time) bool {
	return cutoff != nil && !published.IsZero() && published.Before(*cutoff)
}

// IDs are independent of private expressions and are preserved across removals
// and unrelated settings changes. Replacing an expression creates a new rule.
func validCatalogueRules(ids, patterns []string) bool {
	if len(ids) != len(patterns) || !validFilters(patterns) {
		return false
	}
	seen := make(map[string]bool, len(ids))
	for i, id := range ids {
		if !validRootBinding(id) || seen[id] || patterns[i] == "" {
			return false
		}
		seen[id] = true
	}
	return true
}
func (m *PodcastMeta) addRule(pattern string) bool {
	id, e := randomName("")
	if e != nil {
		return false
	}
	m.RuleIDs = append(m.RuleIDs, id)
	m.SkipPatterns = append(m.SkipPatterns, pattern)
	return validCatalogueRules(m.RuleIDs, m.SkipPatterns)
}
func (m *PodcastMeta) removeRule(id string) bool {
	i := slices.Index(m.RuleIDs, id)
	if i < 0 {
		return false
	}
	m.RuleIDs = slices.Delete(m.RuleIDs, i, i+1)
	m.SkipPatterns = slices.Delete(m.SkipPatterns, i, i+1)
	return true
}

func validFilters(patterns []string) bool {
	if len(patterns) > maxFilterCount {
		return false
	}
	for _, p := range patterns {
		if len(p) > maxFilterBytes {
			return false
		}
		if _, err := regexp.Compile(p); err != nil {
			return false
		}
	}
	return true
}

// Reject unknown or duplicate fields in supported configuration and recovery
// documents rather than silently dropping information during a rewrite.
func strictJSONDocument(data []byte, v any) error {
	if err := preflightJSONDocument(data); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errLegacyState
	}
	return nil
}

// Inspect structure before decoding typed values. Bound nesting, object keys,
// and collection cardinality before allocating typed values.
func preflightJSONDocument(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var walk func(json.Token, int) error
	walk = func(tok json.Token, depth int) error {
		if depth > 16 {
			return errLegacyState
		}
		switch tok {
		case json.Delim('{'):
			keys := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok || len(key) > maxXMLField {
					return errLegacyState
				}
				// All supported struct keys are ASCII. Reject Unicode aliases
				// that encoding/json could otherwise fold onto an ASCII field.
				for _, b := range []byte(key) {
					if b >= 128 {
						return errLegacyState
					}
				}
				folded := strings.ToLower(key)
				if keys[folded] || len(keys) >= 128 {
					return errLegacyState
				}
				keys[folded] = true
				value, err := d.Token()
				if err != nil {
					return errLegacyState
				}
				if err := walk(value, depth+1); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil || end != json.Delim('}') {
				return errLegacyState
			}
		case json.Delim('['):
			for n := 0; d.More(); n++ {
				if n >= maxJSONCollectionEntries {
					return errLegacyState
				}
				value, err := d.Token()
				if err != nil {
					return errLegacyState
				}
				if err := walk(value, depth+1); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil || end != json.Delim(']') {
				return errLegacyState
			}
		default:
			if _, ok := tok.(json.Delim); ok {
				return errLegacyState
			}
		}
		return nil
	}
	first, err := d.Token()
	if err != nil || first != json.Delim('{') || walk(first, 0) != nil {
		return errLegacyState
	}
	// Do not decode arbitrary trailing data into an interface value. Only
	// JSON whitespace is allowed after the validated root object.
	for _, b := range data[d.InputOffset():] {
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return errLegacyState
		}
	}
	return nil
}
