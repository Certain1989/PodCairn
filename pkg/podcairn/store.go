package podcairn

import (
	"bytes"
	"encoding/json"
	"golang.org/x/text/unicode/norm"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	maxSlugLen        = 80
	maxMetaJSON       = 128 << 10
	maxLegacyEpisodes = 100000
	maxFilterCount    = 32
	maxFilterBytes    = 1024
)

var multiHyphenRe = regexp.MustCompile(`-{2,}`)

// PodcastMeta holds podcast-level metadata and request-scoped privacy evidence.
type PodcastMeta struct {
	FeedURL                   string    `json:"feed_url"`
	Title                     string    `json:"title"`
	Author                    string    `json:"author"`
	Description               string    `json:"description"`
	ImageURL                  string    `json:"image_url"`
	AddedAt                   time.Time `json:"added_at"`
	Paused                    bool      `json:"paused"`
	Retired                   bool      `json:"-"`
	Deleting                  bool      `json:"-"`
	Generation                uint64    `json:"generation,omitzero"`
	SourceGeneration          uint64    `json:"source_generation,omitzero"`
	MetadataHistoryUnknown    bool      `json:"metadata_history_unknown,omitzero"`
	MetadataContextRestricted bool      `json:"metadata_context_restricted,omitzero"`

	// LastChangedAt is when the feed last returned something new, not when it
	// was last polled. A per-poll timestamp would rewrite this file on every
	// poll even for a dormant feed, which blocks disk spindown (issue #8).
	// The poll time is tracked in memory by PollHeartbeat instead.
	LastChangedAt       time.Time `json:"last_changed_at,omitzero"`
	LegacyLastCheckedAt time.Time `json:"last_checked_at,omitzero"`

	// SkipPatterns is a list of regex patterns. Episodes whose title or
	// description matches any pattern are recorded in the index but skipped
	// for download. Useful for filtering rebroadcasts, "best of" reruns, etc.
	SkipPatterns []string `json:"skip_patterns,omitzero"`
	RuleIDs      []string `json:"-"` // opaque identifiers aligned with native acquisition rules

	// DownloadAfter filters episodes by publish date. Episodes published
	// before this date are recorded in the index but not downloaded.
	// Zero value means no date filter (download all).
	DownloadAfter *time.Time `json:"download_after,omitzero"`

	// Legacy validators are retained for migration, but never reused by the writer.
	ETag         string `json:"etag,omitzero"`
	LastModified string `json:"last_modified,omitzero"`

	// Slug is the directory name, derived from Title. Not stored in JSON.
	Slug                string          `json:"-"`
	descriptiveMetadata bool            // native default; legacy remains conservative
	privateNoteURLs     map[string]bool // known source URL host/path; never serialized
	privateMetadata     []string        // small, ephemeral redaction context
	metadataIndex       *metadataIndex  // immutable disk-backed context for large native histories
	metadataClassified  bool
	metadataAttempted   bool
	retentionOnly       bool // structural inspection for protected original storage, never public qualification
	Invalid             bool `json:"-"`
}

// EpisodeEntry holds an episode observation and its archival evidence.
type EpisodeEntry struct {
	GUID                  string    `json:"guid"`
	IdentityKind          string    `json:"identity_kind,omitzero"`     // guid or locator; absent means historical provenance unknown
	ReservedFilename      string    `json:"reserved_filename,omitzero"` // uncertain publication: never adopted or reassigned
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
	ConfirmedGeneration   *uint64   `json:"confirmed_source_generation,omitzero"`
	HeldReason            string    `json:"held_reason,omitzero"`
}

// EpisodeIndex is the list of all known episodes for a podcast.
type EpisodeIndex struct {
	Episodes []EpisodeEntry `json:"episodes"`
	// Sticky: a feed observation may have been saved without all of its
	// known private locator context. Never clear on refresh or restart.
	MetadataHistoryUnknown bool `json:"metadata_history_unknown,omitzero"`
}

// podcastMutexes provides per-podcast locking to prevent concurrent writes.
//
// Entries are reference counted so a slug that is deleted, or simply never
// touched again, does not occupy the map for the life of the process. Handing
// out a bare *sync.Mutex would make that unsafe: a caller holding the pointer
// while the entry was removed would lock an orphan while the next caller
// created and locked a fresh one, and the two would not exclude each other.
// Locking and unlocking therefore go through lockPodcast, which is the only
// thing that adjusts the count.
var podcastMutexes = struct {
	mu sync.Mutex
	m  map[string]*podcastLock
}{m: make(map[string]*podcastLock)}

type podcastLock struct {
	mu sync.Mutex
	// waiters counts holders plus goroutines blocked on mu, guarded by
	// podcastMutexes.mu. The entry is removed when it reaches zero.
	waiters int
}

// lockPodcast locks the podcast's mutex and returns the function that unlocks
// it, normally used as `defer lockPodcast(slug)()`, which locks now and
// unlocks on return.
//
// The returned function ignores every call after the first. Without that, a
// second call while another goroutine held the same slug would release that
// goroutine's lock, since sync.Mutex tracks no ownership, and drop the
// reference count to zero so a third caller could enter the critical section
// alongside the holder. No current caller can do this, but the failure is
// silent corruption of exactly what the lock protects, so it is cheaper to
// make the API misuse-resistant than to rely on every future caller.
func lockPodcast(slug string) func()            { unlock, _ := takePodcastLock(slug, false); return unlock }
func tryLockPodcast(slug string) (func(), bool) { return takePodcastLock(slug, true) }
func takePodcastLock(slug string, try bool) (func(), bool) {
	podcastMutexes.mu.Lock()
	l, ok := podcastMutexes.m[slug]
	if !ok {
		l = &podcastLock{}
		podcastMutexes.m[slug] = l
	}
	l.waiters++
	podcastMutexes.mu.Unlock()
	releaseRef := func() {
		podcastMutexes.mu.Lock()
		defer podcastMutexes.mu.Unlock()
		l.waiters--
		if l.waiters == 0 && podcastMutexes.m[slug] == l {
			delete(podcastMutexes.m, slug)
		}
	}
	if try {
		if !l.mu.TryLock() {
			releaseRef()
			return nil, false
		}
	} else {
		l.mu.Lock()
	}
	var once sync.Once
	return func() { once.Do(func() { l.mu.Unlock(); releaseRef() }) }, true
}

// podcastLockCount reports how many per-podcast locks are currently tracked.
// Used by tests to assert the map does not grow without bound.
func podcastLockCount() int {
	podcastMutexes.mu.Lock()
	defer podcastMutexes.mu.Unlock()
	return len(podcastMutexes.m)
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

// sanitizeName normalizes a string into a filesystem-safe kebab-case form.
// Used by both Slugify (for directory names) and SanitizeFilename (for episode files).
func sanitizeName(s string, fallback string, maxLen int) string {
	s = norm.NFD.String(s)
	var b strings.Builder
	for _, r := range s {
		if r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_') {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	s = strings.TrimSpace(b.String())
	s = strings.ReplaceAll(s, " ", "-")
	s = multiHyphenRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")

	if s == "" {
		s = fallback
	}
	if len(s) > maxLen {
		s = s[:maxLen]
		s = strings.TrimRight(s, "-")
	}
	return s
}

// Slugify converts a title into a filesystem-safe kebab-case directory name.
func Slugify(title string) string {
	return sanitizeName(title, "podcast", maxSlugLen)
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

// Reject unknown or duplicate legacy fields rather than silently dropping
// information during a rewrite. C can reconcile held legacy documents.
func strictLegacyJSON(data []byte, v any) error {
	_, index := v.(*EpisodeIndex)
	if err := preflightLegacyJSON(data, index); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errLegacyState
	}
	return nil
}

// Inspect structure before decoding typed values. In particular a compact
// array of empty objects must not allocate an EpisodeEntry for every row
// before its cardinality is checked. The root index schema is deliberately
// exact; old files may omit the sticky privacy bit or have null episodes.
func preflightLegacyJSON(data []byte, index bool) error {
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
				if index && depth == 0 {
					switch key {
					case "episodes":
						if value != nil && value != json.Delim('[') {
							return errLegacyState
						}
					case "metadata_history_unknown":
						if _, ok := value.(bool); !ok {
							return errLegacyState
						}
					default:
						return errLegacyState
					}
				}
				if err := walk(value, depth+1); err != nil {
					return err
				}
			}
			if index && depth == 0 && !keys["episodes"] {
				return errLegacyState
			}
			end, err := d.Token()
			if err != nil || end != json.Delim('}') {
				return errLegacyState
			}
		case json.Delim('['):
			for n := 0; d.More(); n++ {
				if n >= maxLegacyEpisodes {
					return errLegacyState
				}
				value, err := d.Token()
				if err != nil || (index && depth == 1 && value != json.Delim('{')) {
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
			if text, ok := tok.(string); index && ok && len(text) > maxXMLField {
				return errLegacyState
			}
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
