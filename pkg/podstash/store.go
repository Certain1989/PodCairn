package podstash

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
	metaFilename      = ".podstash.meta.json"
	indexFilename     = ".podstash.index.json"
	podcastsDir       = "podcasts"
	maxSlugLen        = 80
	maxMetaJSON       = 1 << 20
	maxLegacyEpisodes = 100000
	maxFilterCount    = 32
	maxFilterBytes    = 1024
)

var multiHyphenRe = regexp.MustCompile(`-{2,}`)

// PodcastMeta holds podcast-level metadata, stored in .podstash.meta.json.
type PodcastMeta struct {
	FeedURL          string    `json:"feed_url"`
	Title            string    `json:"title"`
	Author           string    `json:"author"`
	Description      string    `json:"description"`
	ImageURL         string    `json:"image_url"`
	AddedAt          time.Time `json:"added_at"`
	Paused           bool      `json:"paused"`
	Generation       uint64    `json:"generation,omitzero"`
	SourceGeneration uint64    `json:"source_generation,omitzero"`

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
	Slug    string `json:"-"`
	Invalid bool   `json:"-"`
}

// EpisodeEntry represents a single episode in the index.
type EpisodeEntry struct {
	GUID                string    `json:"guid"`
	Title               string    `json:"title"`
	PubDate             time.Time `json:"pub_date"`
	EnclosureURL        string    `json:"enclosure_url"`
	EnclosureType       string    `json:"enclosure_type"`
	Description         string    `json:"description"`
	Filename            string    `json:"filename,omitzero"`
	DownloadedAt        time.Time `json:"downloaded_at,omitzero"`
	FileSize            int64     `json:"file_size,omitzero"`
	Skipped             bool      `json:"skipped,omitzero"`
	EnclosureLength     int64     `json:"enclosure_length,omitzero"`
	ConfirmedGeneration *uint64   `json:"confirmed_source_generation,omitzero"`
	HeldReason          string    `json:"held_reason,omitzero"`
}

// EpisodeIndex is the list of all known episodes for a podcast.
type EpisodeIndex struct {
	Episodes []EpisodeEntry `json:"episodes"`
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

// LoadMeta reads the .podstash.meta.json file from the given podcast directory.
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

// SaveMeta atomically writes the .podstash.meta.json file.
func SaveMeta(dir string, meta *PodcastMeta) error {
	if !validFilters(meta.SkipPatterns) || len(meta.FeedURL) > maxLocatorBytes || len(meta.ImageURL) > maxLocatorBytes {
		return errLegacyState
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil || len(data)+1 > maxMetaJSON {
		return errLegacyState
	}
	return writeLegacyJSON(filepath.Join(dir, metaFilename), append(data, '\n'))
}

// LoadIndex reads the .podstash.index.json file from the given podcast directory.
func LoadIndex(dir string) (*EpisodeIndex, error) {
	path := filepath.Join(dir, indexFilename)
	data, err := readArchiveFile(path, maxLegacyJSON)
	if err != nil {
		return nil, fmt.Errorf("load index: %w", err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields["episodes"] == nil {
		return nil, errLegacyState
	}
	var idx EpisodeIndex
	if err := strictLegacyJSON(data, &idx); err != nil {
		return nil, fmt.Errorf("parse index: %w", err)
	}
	if len(idx.Episodes) > maxLegacyEpisodes {
		return nil, errLegacyState
	}
	for _, e := range idx.Episodes {
		if len(e.EnclosureURL) > maxLocatorBytes || len(e.GUID) > maxXMLField || len(e.Title) > maxXMLField || len(e.Description) > maxXMLField || e.EnclosureLength < 0 || e.FileSize < 0 || e.Filename != "" && !safeComponent(e.Filename) {
			return nil, errLegacyState
		}
	}
	return &idx, nil
}

// SaveIndex atomically writes the .podstash.index.json file.
func SaveIndex(dir string, idx *EpisodeIndex) error {
	return atomicWriteJSON(filepath.Join(dir, indexFilename), idx)
}

// ListPodcasts scans the data directory and loads metadata for all podcasts.
func ListPodcasts(dataDir string) ([]PodcastMeta, error) {
	root := filepath.Join(dataDir, podcastsDir)
	d, err := openArchiveDir(root)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(maxSubscriptions + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errLegacyState
	}
	if len(entries) > maxSubscriptions {
		return nil, errLegacyState
	}

	var podcasts []PodcastMeta
	for _, e := range entries {
		if !e.IsDir() || !ValidSlug(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		meta, err := LoadMeta(dir)
		if err != nil {
			podcasts = append(podcasts, PodcastMeta{Slug: e.Name(), Title: "Held archive", Invalid: true, Paused: true})
			continue
		}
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
	name, err := randomName(".podstash-writecheck-")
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

// atomicWriteJSON marshals v to JSON and writes it atomically to path.
//
// The write is skipped when the file already holds identical bytes. Every write
// dirties the containing directory and forces a filesystem journal commit, which
// on spinning disks keeps the drive awake; most polls change nothing, so
// comparing first lets an idle library disk spin down. See issue #8.
func atomicWriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	data = append(data, '\n')

	return writeLegacyJSON(path, data)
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
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return errLegacyState
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errLegacyState
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errLegacyState
	}
	// Decode once more as a streaming token tree, with bounded depth and
	// case-insensitive duplicate key rejection (encoding/json matches fields
	// case-insensitively).
	d = json.NewDecoder(bytes.NewReader(data))
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 16 {
			return errLegacyState
		}
		tok, err := d.Token()
		if err != nil {
			return errLegacyState
		}
		switch tok {
		case json.Delim('{'):
			keys := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok {
					return errLegacyState
				}
				key = strings.ToLower(key)
				if keys[key] || len(keys) >= 128 {
					return errLegacyState
				}
				keys[key] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err = d.Token()
		case json.Delim('['):
			for d.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err = d.Token()
		}
		if err != nil {
			return errLegacyState
		}
		return nil
	}
	return walk(0)
}
