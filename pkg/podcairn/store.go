package podcairn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	metaFilename      = ".podcairn.meta.json"
	indexFilename     = ".podcairn.index.json"
	podcastsDir       = "podcasts"
	maxSlugLen        = 80
	maxMetaJSON       = 128 << 10
	maxLegacyEpisodes = 100000
	maxFilterCount    = 32
	maxFilterBytes    = 1024
)

var multiHyphenRe = regexp.MustCompile(`-{2,}`)

// PodcastMeta holds podcast-level metadata, stored in .podcairn.meta.json.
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

// EpisodeEntry represents a single episode in the index.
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

// PodcastDir returns the full path to a podcast's directory.
func PodcastDir(dataDir, slug string) string {
	return filepath.Join(dataDir, podcastsDir, slug)
}

// LoadMeta reads the .podcairn.meta.json file from the given podcast directory.
func LoadMeta(dir string) (*PodcastMeta, error) {
	data, err := readArchiveFile(filepath.Join(dir, metaFilename), maxMetaJSON)
	if err != nil {
		return nil, fmt.Errorf("load meta: %w", err)
	}
	var meta PodcastMeta
	if err := strictLegacyJSON(data, &meta); err != nil {
		return nil, fmt.Errorf("parse meta: %w", err)
	}

	// Meta written before LastChangedAt existed carries last_checked_at, which
	// was set on every poll. It is the closest thing to a change time those
	// files have, so adopt it rather than showing the zero time. The adopted
	// value is rewritten under the current key whenever something next saves
	// meta, which for a quiet feed may not be soon: quiet polls no longer
	// write.
	if meta.LastChangedAt.IsZero() {
		meta.LastChangedAt = meta.LegacyLastCheckedAt
	}
	if meta.FeedURL == "" || len(meta.FeedURL) > maxLocatorBytes || len(meta.ImageURL) > maxLocatorBytes || !validFilters(meta.SkipPatterns) {
		return nil, errLegacyState
	}

	meta.Slug = filepath.Base(dir)
	return &meta, nil
}

// SaveMeta atomically writes the .podcairn.meta.json file.
func SaveMeta(dir string, meta *PodcastMeta) error {
	if !validFilters(meta.SkipPatterns) || len(meta.FeedURL) > maxLocatorBytes || len(meta.ImageURL) > maxLocatorBytes || len(meta.Title)+len(meta.Author)+len(meta.Description)+len(meta.ETag)+len(meta.LastModified) > maxMetaJSON {
		return errLegacyState
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil || len(data)+1 > maxMetaJSON {
		return errLegacyState
	}
	return writeLegacyJSON(filepath.Join(dir, metaFilename), append(data, '\n'))
}

// LoadIndex reads the .podcairn.index.json file from the given podcast directory.
func LoadIndex(dir string) (*EpisodeIndex, error) {
	path := filepath.Join(dir, indexFilename)
	data, err := readArchiveFile(path, maxLegacyJSON)
	if err != nil {
		return nil, fmt.Errorf("load index: %w", err)
	}
	var idx EpisodeIndex
	if err := strictLegacyJSON(data, &idx); err != nil {
		return nil, fmt.Errorf("parse index: %w", err)
	}
	if len(idx.Episodes) > maxLegacyEpisodes {
		return nil, errLegacyState
	}
	for _, e := range idx.Episodes {
		if !validLegacyEpisode(e) {
			return nil, errLegacyState
		}
	}
	return &idx, nil
}

// SaveIndex atomically writes the .podcairn.index.json file.
func validLegacyEpisode(e EpisodeEntry) bool {
	return len(e.EnclosureURL) <= maxLocatorBytes && len(e.GUID) <= maxXMLField && len(e.Title) <= maxXMLField && len(e.Description) <= maxXMLField && len(e.EnclosureType) <= maxXMLField && len(e.HeldReason) <= 128 && (e.IdentityKind == "" || e.IdentityKind == "guid" || e.IdentityKind == "locator" && e.GUID == e.EnclosureURL) && e.EnclosureLength >= 0 && e.FileSize >= 0 && (e.Filename == "" || safeComponent(e.Filename)) && (e.ReservedFilename == "" || (safeComponent(e.ReservedFilename) && e.Filename == "" && e.HeldReason != ""))
}

// Bound output as it is constructed, before allocating an unbounded marshal
// of a merged index. Never truncate legacy observations or silently evict.
func encodeLegacyIndex(idx *EpisodeIndex) ([]byte, error) {
	if idx == nil || len(idx.Episodes) > maxLegacyEpisodes {
		return nil, errLegacyState
	}
	var buf bytes.Buffer
	buf.WriteString("{\n")
	if idx.MetadataHistoryUnknown {
		buf.WriteString("  \"metadata_history_unknown\": true,\n")
	}
	if idx.Episodes == nil {
		buf.WriteString("  \"episodes\": null\n}\n")
		return buf.Bytes(), nil
	}
	buf.WriteString("  \"episodes\": [")
	for i, e := range idx.Episodes {
		if !validLegacyEpisode(e) {
			return nil, errLegacyState
		}
		row, err := json.MarshalIndent(e, "    ", "  ")
		if err != nil || buf.Len()+len(row)+16 > maxLegacyJSON {
			return nil, errLegacyState
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString("\n    ")
		buf.Write(row)
	}
	if len(idx.Episodes) > 0 {
		buf.WriteString("\n  ")
	}
	buf.WriteString("]\n}\n")
	return buf.Bytes(), nil
}
func SaveIndex(dir string, idx *EpisodeIndex) error {
	data, err := encodeLegacyIndex(idx)
	if err != nil {
		return err
	}
	return writeLegacyJSON(filepath.Join(dir, indexFilename), data)
}

type archiveName struct {
	slug      string
	ambiguous bool
}

// Scan a bounded registry once, including non-directory occupants in alias
// detection. Route resolution does not repeatedly decode all metadata.
func archiveNames(dataDir string) ([]archiveName, error) {
	d, err := openArchiveDir(filepath.Join(dataDir, podcastsDir))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(maxSubscriptions + 1)
	if (err != nil && !errors.Is(err, io.EOF)) || len(entries) > maxSubscriptions {
		return nil, errLegacyState
	}
	aliases := make(map[string]int, len(entries))
	for _, e := range entries {
		aliases[foldName(e.Name())]++
	}
	names := make([]archiveName, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && ValidSlug(e.Name()) {
			names = append(names, archiveName{e.Name(), aliases[foldName(e.Name())] > 1})
		}
	}
	return names, nil
}

// ListPodcasts scans the data directory and loads bounded metadata summaries.
func ListPodcasts(dataDir string) ([]PodcastMeta, error) {
	names, err := archiveNames(dataDir)
	if err != nil {
		return nil, err
	}
	var podcasts []PodcastMeta
	for _, n := range names {
		if n.ambiguous {
			podcasts = append(podcasts, PodcastMeta{Slug: n.slug, Title: "Held archive", Invalid: true, Paused: true})
			continue
		}
		meta, err := LoadMeta(PodcastDir(dataDir, n.slug))
		if err != nil {
			podcasts = append(podcasts, PodcastMeta{Slug: n.slug, Title: "Held archive", Invalid: true, Paused: true})
			continue
		}
		meta.Description = ""
		meta.SkipPatterns = make([]string, len(meta.SkipPatterns))
		meta.ETag = ""
		meta.LastModified = ""
		podcasts = append(podcasts, *meta)
	}
	return podcasts, nil
}

// HasGUID checks whether an episode with the given GUID exists in the index.
func (idx *EpisodeIndex) HasGUID(guid string) bool {
	for _, ep := range idx.Episodes {
		if ep.GUID == guid {
			return true
		}
	}
	return false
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

// ValidSlug returns true if slug is safe to use as a path component.
func ValidSlug(slug string) bool {
	if slug == "" || slug == "." || slug == ".." {
		return false
	}
	return safeComponent(slug)
}

// CheckDataDirWritable verifies the data directory accepts writes, by creating
// and removing a probe file. Called once at startup: a data directory that is
// missing or read-only is a misconfigured mount, and failing immediately beats
// surfacing it later as a failed download.
//
// The probe name is unique per call, so a leftover from an earlier run can
// never make a writable directory look unwritable and abort startup.
func CheckDataDirWritable(dataDir string) error {
	d, err := openArchiveDir(filepath.Join(dataDir, podcastsDir))
	if err != nil {
		return err
	}
	defer d.Close()
	name, err := randomName(".podcairn-writecheck-")
	if err != nil {
		return err
	}
	f, err := openRegularAt(d, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return errLegacyState
	}
	closeErr := f.Close()
	unlinkErr := unix.Unlinkat(int(d.Fd()), name, 0)
	if closeErr != nil || unlinkErr != nil {
		return errLegacyState
	}
	return nil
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
