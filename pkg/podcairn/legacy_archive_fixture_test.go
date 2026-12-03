package podcairn

// The historical JSON archive exists only as a regression fixture. Production
// uses the bound catalogue; these helpers cannot be linked into the service.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	metaFilename        = ".podcairn.meta.json"
	indexFilename       = ".podcairn.index.json"
	podcastsDir         = "podcasts"
	maxDirectoryEntries = 32768
	maxSubscriptions    = 200
	legacyLockName      = ".podcairn-writer.lock"
)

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

// FileExtFromURL extracts the file extension from an enclosure URL.
// Falls back to ".mp3" if none can be determined.
func FileExtFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ".mp3"
	}
	ext := path.Ext(u.Path)
	if ext == "" {
		return ".mp3"
	}
	return ext
}

// EpisodeFilename generates a filename for an episode.
// Format: {YYYY-MM-DD}-{sanitized-title}.{ext}
func EpisodeFilename(ep *EpisodeEntry) string {
	datePart := "0000-00-00"
	if !ep.PubDate.IsZero() {
		datePart = ep.PubDate.Format("2006-01-02")
	}
	titlePart := SanitizeFilename(ep.Title)
	ext := FileExtFromURL(ep.EnclosureURL)
	return fmt.Sprintf("%s-%s%s", datePart, titlePart, ext)
}

// A prepared file is exclusively owned by this invocation. Publication and
// catalogue commit happen separately, under the podcast's short control lock.
type preparedEpisode struct {
	stage    *legacyStage
	filename string
	size     int64
}

func (p *preparedEpisode) close() error {
	if p.stage == nil {
		return nil
	}
	s := p.stage
	p.stage = nil
	return s.closeOwned("raw", "final.mp3")
}

func prepareEpisode(ctx context.Context, client HTTPClient, dir string, ep *EpisodeEntry, meta *PodcastMeta) (*preparedEpisode, error) {
	if ep.Filename != "" || ep.ReservedFilename != "" || ep.HeldReason != "" || !ep.DownloadedAt.IsZero() || ep.FileSize != 0 || ep.EnclosureURL == "" {
		return nil, errMediaHeld
	}
	// Only structurally qualified MP3 is published in this legacy writer.
	// Other formats remain held, not uninspected passthrough.
	if !meta.metadataAttempted {
		classifyMetadata(meta, &EpisodeIndex{Episodes: []EpisodeEntry{*ep}})
	}
	label := publicFilenameTitle(meta, ep)
	copyEntry := *ep
	copyEntry.Title = label
	copyEntry.EnclosureURL = ""
	filename := EpisodeFilename(&copyEntry)
	s, err := newLegacyStage(dir)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			if s.closeOwned("raw", "final.mp3") != nil {
				slog.Warn("owned staging cleanup incomplete")
			}
		}
	}()
	if s.occupiedContext(ctx, filename) {
		return nil, errOccupied
	}
	resp, err := fetchURL(client, ep.EnclosureURL, 60*time.Minute)
	if err != nil {
		return nil, errOutboundFetch
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("media HTTP status rejected")
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" || resp.Uncompressed {
		return nil, errMediaHeld
	}
	if resp.ContentLength > maxEpisodeBytes || ep.EnclosureLength > maxEpisodeBytes {
		return nil, errBodyLimit
	}
	ctype := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if ctype != "" && ctype != "audio/mpeg" && ctype != "audio/mp3" && ctype != "application/octet-stream" {
		return nil, errMediaHeld
	}
	raw, err := openRegularAt(s.dir, "raw", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, errLegacyState
	}
	defer raw.Close()
	n, err := io.Copy(raw, io.LimitReader(resp.Body, maxEpisodeBytes+1))
	closeErr := resp.Body.Close()
	if err != nil || closeErr != nil || n <= 0 {
		return nil, errBodyRead
	}
	if n > maxEpisodeBytes {
		return nil, errBodyLimit
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength || ep.EnclosureLength > 0 && n != ep.EnclosureLength {
		return nil, errBodyRead
	}
	final, err := openRegularAt(s.dir, "final.mp3", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, errLegacyState
	}
	tagCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := writeSafeMP3(tagCtx, final, raw, n, meta, ep); err != nil {
		final.Close()
		return nil, err
	}
	st, err := final.Stat()
	syncErr := final.Sync()
	closeErr = final.Close()
	rawErr := raw.Close()
	if err != nil || syncErr != nil || closeErr != nil || rawErr != nil || ctx.Err() != nil {
		return nil, errLegacyState
	}
	keep = true
	return &preparedEpisode{stage: s, filename: filename, size: st.Size()}, nil
}

func prepareCover(client HTTPClient, dir, imageURL string) (*legacyStage, error) {
	s, err := newLegacyStage(dir)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = s.closeOwned("cover")
		}
	}()
	if s.occupied(coverFilename) {
		return nil, errOccupied
	}
	resp, err := fetchURL(client, imageURL, time.Minute)
	if err != nil {
		return nil, errOutboundFetch
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxCoverBytes || resp.Uncompressed {
		return nil, errCover
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return nil, errCover
	}
	data, err := readBounded(resp.Body, maxCoverBytes)
	closeErr := resp.Body.Close()
	if err != nil || closeErr != nil || resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
		return nil, errCover
	}
	data, err = safeCover(data)
	if err != nil {
		return nil, err
	}
	f, err := openRegularAt(s.dir, "cover", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, errLegacyState
	}
	_, err = f.Write(data)
	closeErr = f.Close()
	if err != nil || closeErr != nil {
		return nil, errLegacyState
	}
	keep = true
	return s, nil
}

func samePending(a, b EpisodeEntry) bool {
	return identityKey(a) == identityKey(b) && a.IdentityKind == b.IdentityKind && a.EnclosureURL == b.EnclosureURL && a.Title == b.Title && a.PubDate.Equal(b.PubDate) && a.EnclosureLength == b.EnclosureLength && a.Filename == "" && b.Filename == "" && a.ReservedFilename == "" && b.ReservedFilename == "" && a.DownloadedAt.IsZero() && b.DownloadedAt.IsZero() && a.FileSize == 0 && b.FileSize == 0 && a.HeldReason == "" && b.HeldReason == "" && a.ConfirmedGeneration != nil && b.ConfirmedGeneration != nil && *a.ConfirmedGeneration == *b.ConfirmedGeneration
}

func eligible(meta *PodcastMeta, ep *EpisodeEntry) bool {
	return eligibleWithFilters(meta, ep, CompileSkipPatterns(meta.SkipPatterns))
}
func eligibleWithFilters(meta *PodcastMeta, ep *EpisodeEntry, filters []*regexp.Regexp) bool {
	return !meta.Paused && ep.Filename == "" && ep.ReservedFilename == "" && ep.DownloadedAt.IsZero() && ep.FileSize == 0 && !ep.Skipped && ep.HeldReason == "" && ep.EnclosureURL != "" && ep.ConfirmedGeneration != nil && *ep.ConfirmedGeneration == meta.SourceGeneration && !excludedByAcquisitionFilters(filters, meta.DownloadAfter, ep.Title, ep.Description, ep.PubDate)
}

func pendingSnapshot(dataDir, slug string) (*PodcastMeta, *EpisodeEntry, error) {
	defer lockPodcast(slug)()
	dir := PodcastDir(dataDir, slug)
	meta, err := LoadMeta(dir)
	if err != nil {
		return nil, nil, err
	}
	if meta.Paused {
		return meta, nil, nil
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		return nil, nil, err
	}
	counts := make(map[string]int, len(idx.Episodes))
	for _, ep := range idx.Episodes {
		counts[identityKey(ep)]++
	}
	classifyMetadata(meta, idx)
	filters := CompileSkipPatterns(meta.SkipPatterns)
	for _, ep := range idx.Episodes {
		if counts[identityKey(ep)] == 1 && eligibleWithFilters(meta, &ep, filters) {
			return meta, &ep, nil
		}
	}
	return meta, nil, nil
}

// Do not adopt an existing filename or a name already reserved by another
// historical record (including a case or extension alias).
func claimedFilename(idx *EpisodeIndex, name string) bool {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	for _, ep := range idx.Episodes {
		for _, claim := range []string{ep.Filename, ep.ReservedFilename} {
			if claim != "" && (foldName(claim) == foldName(name) || foldName(strings.TrimSuffix(claim, filepath.Ext(claim))) == foldName(stem)) {
				return true
			}
		}
	}
	return false
}

func commitPrepared(ctx context.Context, dataDir, slug string, snapshot *PodcastMeta, ep *EpisodeEntry, p *preparedEpisode) error {
	return commitPreparedWithSave(ctx, dataDir, slug, snapshot, ep, p, SaveIndex)
}
func commitPreparedWithSave(ctx context.Context, dataDir, slug string, snapshot *PodcastMeta, ep *EpisodeEntry, p *preparedEpisode, save func(string, *EpisodeIndex) error) error {
	defer lockPodcast(slug)()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	dir := PodcastDir(dataDir, slug)
	meta, err := LoadMeta(dir)
	if err != nil {
		return err
	}
	if meta.Paused || meta.Generation != snapshot.Generation || meta.SourceGeneration != snapshot.SourceGeneration || meta.FeedURL != snapshot.FeedURL {
		return errMediaHeld
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		return err
	}
	pos := -1
	for i := range idx.Episodes {
		if identityKey(idx.Episodes[i]) == identityKey(*ep) {
			if pos >= 0 {
				return errMediaHeld
			}
			pos = i
		}
	}
	if pos < 0 || !samePending(*ep, idx.Episodes[pos]) || !eligible(meta, &idx.Episodes[pos]) || claimedFilename(idx, p.filename) {
		return errOccupied
	}
	// Persist a conservative episode-level hold BEFORE the first possible link.
	// No recovery adoption, no automatic retry under a different name. If the
	// process stops anywhere before the final index commit, the hold survives.
	idx.Episodes[pos].ReservedFilename = p.filename
	idx.Episodes[pos].HeldReason = "publication-uncertain"
	if err := save(dir, idx); err != nil {
		return errLegacyState
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := p.stage.publishContext(ctx, "final.mp3", p.filename); err != nil {
		return err
	}
	// Remove the intentional staging alias before recording success. A crash
	// before SaveIndex leaves a foreign/uncertain final name held for recovery.
	if err := p.close(); err != nil {
		return err
	}
	p.stage = nil
	idx.Episodes[pos].Filename = p.filename
	idx.Episodes[pos].DownloadedAt = time.Now().UTC()
	idx.Episodes[pos].FileSize = p.size
	idx.Episodes[pos].ReservedFilename = ""
	idx.Episodes[pos].HeldReason = ""
	if err := save(dir, idx); err != nil {
		return errLegacyState
	}
	return nil
}

// Mark a pending record held only if it is still the same job generation. A
// transport/resource error is retryable, not a claim that media was acquired.
func holdPending(dataDir, slug string, meta *PodcastMeta, ep *EpisodeEntry, reason string) {
	defer lockPodcast(slug)()
	dir := PodcastDir(dataDir, slug)
	current, err := LoadMeta(dir)
	if err != nil || current.Generation != meta.Generation || current.SourceGeneration != meta.SourceGeneration {
		return
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		return
	}
	for i := range idx.Episodes {
		if samePending(*ep, idx.Episodes[i]) {
			idx.Episodes[i].HeldReason = reason
			if SaveIndex(dir, idx) != nil {
				slog.Warn("pending hold could not be persisted")
			}
			return
		}
	}
}

type acquisitionResult uint8

const (
	noAcquisition acquisitionResult = iota
	failedAcquisition
	successfulAcquisition
)

func downloadOne(ctx context.Context, client HTTPClient, dataDir, slug string, budget *passBudget) acquisitionResult {
	// Reserve disk before any podcast lock. No lock is held during fetch/tag.
	release, err := budget.reserveDisk(3 * maxEpisodeBytes)
	if err != nil {
		slog.Warn("disk reservation unavailable")
		return failedAcquisition
	}
	defer release()
	meta, ep, err := pendingSnapshot(dataDir, slug)
	if err != nil || ep == nil || ctx.Err() != nil {
		return noAcquisition
	}
	if !budget.attempt() {
		return noAcquisition
	}
	p, err := prepareEpisode(ctx, client, PodcastDir(dataDir, slug), ep, meta)
	if err == nil {
		err = commitPrepared(ctx, dataDir, slug, meta, ep, p)
		if p.stage != nil {
			if p.close() != nil {
				slog.Warn("owned staging cleanup incomplete")
			}
		}
	}
	if err != nil {
		if errors.Is(err, errOccupied) {
			holdPending(dataDir, slug, meta, ep, "occupied-or-conflicting-name")
		} else if errors.Is(err, errMediaHeld) {
			holdPending(dataDir, slug, meta, ep, "unqualified-media")
		}
		slog.Warn("episode acquisition incomplete")
		return failedAcquisition
	}
	slog.Info("episode archive index committed")
	return successfulAcquisition
}

// A pass uses at most two workers, each processing one episode per podcast per
// round. Failed podcasts are not retried in the same pass. No goroutine per
// episode or unbounded wait queue is created.
func downloadPassControlled(ctx context.Context, client HTTPClient, dataDir string, workers int, budget *passBudget, podcasts []PodcastMeta, begin func(string) (context.Context, func())) map[string]bool {
	outcomes := make(map[string]bool)
	workers = min(max(workers, 1), 2)
	for len(podcasts) > 0 && ctx.Err() == nil {
		next := make([]PodcastMeta, 0, len(podcasts))
		var mu sync.Mutex
		jobs := make(chan PodcastMeta)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for p := range jobs {
					jobCtx, done := begin(p.Slug)
					result := downloadOne(jobCtx, scopedClient(jobCtx, client, budget), dataDir, p.Slug, budget)
					done()
					mu.Lock()
					if result == successfulAcquisition {
						outcomes[p.Slug] = true
						next = append(next, p)
					} else if result == failedAcquisition {
						outcomes[p.Slug] = false
					}
					mu.Unlock()
				}
			})
		}
		for _, p := range podcasts {
			if ctx.Err() != nil {
				break
			}
			jobs <- p
		}
		close(jobs)
		wg.Wait()
		podcasts = next
	}
	return outcomes
}

// The fixture root is held open for the entire test writer lifetime. The fd
// anchor is generated by the service, never accepted from HTTP/configuration.
// The /proc string is only an internal path carrier: all archive operations
// resolve the suffix with openat2 relative to the retained directory fd.
type legacyRoot struct {
	dir     *os.File
	lock    *os.File
	binding string
}

func (r *legacyRoot) anchor() string { return fdPrefix + strconv.Itoa(int(r.dir.Fd())) }
func (r *legacyRoot) Close()         { _ = r.lock.Close(); _ = r.dir.Close() }

// acquireLegacyRoot refuses an unprovisioned fixture path. The supplied
// path must be an actual mount root (including same-filesystem bind mounts),
// not merely a directory on the container's root filesystem.
func acquireLegacyRoot(path string, requireMount bool, expected string) (*legacyRoot, error) {
	if !validRootBinding(expected) {
		return nil, errLegacyState
	}
	return openLegacyRoot(path, requireMount, expected, false)
}

// ProvisionLegacyRoot is an explicit offline operation after the operator has
// verified the actual mounted root. The existing stable flock file carries
// the legacy binding; no v2 archive sentinel or catalogue is initialized.
func ProvisionLegacyRoot(path string) (string, error) { return provisionLegacyRoot(path, true) }
func provisionLegacyRoot(path string, requireMount bool) (string, error) {
	r, err := openLegacyRoot(path, requireMount, "", true)
	if err != nil {
		return "", err
	}
	defer r.Close()
	return r.binding, nil
}
func openLegacyRoot(path string, requireMount bool, expected string, provision bool) (*legacyRoot, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errUnsafePath
	}
	dir, err := openAbsoluteDir(path)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*legacyRoot, error) { _ = dir.Close(); return nil, e }
	if requireMount {
		parent, err := openAbsoluteDir(filepath.Dir(path))
		if err != nil {
			return fail(err)
		}
		var a, b unix.Statx_t
		e1 := unix.Statx(int(dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &a)
		e2 := unix.Statx(int(parent.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &b)
		_ = parent.Close()
		if e1 != nil || e2 != nil || a.Mask&unix.STATX_MNT_ID == 0 || b.Mask&unix.STATX_MNT_ID == 0 || a.Mnt_id == b.Mnt_id {
			return fail(errUnsafePath)
		}
	}
	anchor := fdPrefix + strconv.Itoa(int(dir.Fd()))
	podcasts, err := openArchiveDir(filepath.Join(anchor, podcastsDir))
	if err != nil {
		return fail(errLegacyState)
	}
	_ = podcasts.Close()
	// Stable file: never unlink/recreate it, even at shutdown. An existing
	// lock must be a private single-link regular file.
	flags := unix.O_RDWR
	mode := uint64(0)
	if provision {
		flags |= unix.O_CREAT
		mode = 0600
	}
	lock, err := openRegularAt(dir, legacyLockName, flags, mode)
	if err != nil {
		return fail(errWriterBusy)
	}
	st, err := lock.Stat()
	if err != nil || st.Mode().Perm()&0077 != 0 {
		_ = lock.Close()
		return fail(errWriterBusy)
	}
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		_ = lock.Close()
		return fail(errWriterBusy)
	}
	failLock := func(e error) (*legacyRoot, error) { _ = lock.Close(); return fail(e) }
	data, err := readBounded(lock, 33)
	if err != nil {
		return failLock(errLegacyState)
	}
	binding := strings.TrimSuffix(string(data), "\n")
	if len(data) == 0 && provision {
		binding, err = randomName("")
		if err != nil {
			return failLock(errLegacyState)
		}
		n, err := lock.WriteAt([]byte(binding+"\n"), 0)
		if err != nil || n != 33 || lock.Sync() != nil || dir.Sync() != nil {
			return failLock(errLegacyState)
		}
	} else if len(data) != 33 || !strings.HasSuffix(string(data), "\n") || !validRootBinding(binding) {
		return failLock(errLegacyState)
	}
	if provision && (lock.Sync() != nil || dir.Sync() != nil) {
		return failLock(errLegacyState)
	}
	if !provision && binding != expected {
		return failLock(errLegacyState)
	}
	return &legacyRoot{dir: dir, lock: lock, binding: binding}, nil
}

func readArchiveFile(path string, max int64) ([]byte, error) {
	dir, err := openArchiveDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if pathExistsAt(dir, metadataHoldName) {
		return nil, errMetadataUncertain
	}
	return readRegularAt(dir, filepath.Base(path), max)
}

func mkdirArchivePodcast(dataDir, slug string) error {
	if !safeComponent(slug) {
		return errUnsafePath
	}
	dir, err := openArchiveDir(filepath.Join(dataDir, podcastsDir))
	if err != nil {
		return err
	}
	defer dir.Close()
	// Never adopt an occupied directory or unknown file, including symlinks.
	entries, err := dir.ReadDir(maxSubscriptions + 1)
	if err != nil && err != io.EOF {
		return errLegacyState
	}
	if len(entries) >= maxSubscriptions {
		return errLegacyState
	}
	for _, e := range entries {
		if foldName(e.Name()) == foldName(slug) {
			return errOccupied
		}
	}
	release, err := reserveSharedDisk(dir, 64<<10)
	if err != nil {
		return err
	}
	defer release()
	if err := unix.Mkdirat(int(dir.Fd()), slug, 0750); err != nil {
		return errOccupied
	}
	if dir.Sync() != nil {
		return errLegacyState
	}
	return nil
}

// An explicitly owned staging directory keeps library/tagger scratch names
// private. Unknown leftover directories are never adopted or cleaned up.
type legacyStage struct {
	parent, dir *os.File
	name        string
}

func newLegacyStage(podcastDir string) (*legacyStage, error) {
	parent, err := openArchiveDir(podcastDir)
	if err != nil {
		return nil, err
	}
	name, err := randomName(".podcairn-stage-")
	if err != nil {
		parent.Close()
		return nil, errLegacyState
	}
	if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
		parent.Close()
		return nil, errLegacyState
	}
	stagePath := fdPrefix + strconv.Itoa(int(parent.Fd())) + "/" + name
	dir, err := openArchiveDir(stagePath)
	if err != nil {
		parent.Close()
		return nil, err
	}
	if parent.Sync() != nil {
		dir.Close()
		parent.Close()
		return nil, errLegacyState
	}
	return &legacyStage{parent: parent, dir: dir, name: name}, nil
}

func (s *legacyStage) occupied(name string) bool {
	return s.occupiedContext(context.Background(), name)
}
func (s *legacyStage) occupiedContext(ctx context.Context, name string) bool {
	if !safeComponent(name) {
		return true
	}
	var st unix.Stat_t
	err := unix.Fstatat(int(s.parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(err, unix.ENOENT) {
		return true
	}
	// Reject case aliases as well on a case-sensitive volume.
	dup, err := openArchiveDir(fdPrefix + strconv.Itoa(int(s.parent.Fd())))
	if err != nil {
		return true
	}
	defer dup.Close()
	for {
		if ctx.Err() != nil {
			return true
		}
		es, e := dup.ReadDir(256)
		for _, entry := range es {
			if foldName(entry.Name()) == foldName(name) || (filepath.Ext(name) == ".mp3" && foldName(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))) == foldName(strings.TrimSuffix(name, filepath.Ext(name)))) {
				return true
			}
		}
		if e == io.EOF {
			return false
		}
		if e != nil {
			return true
		}
	}
}

func (s *legacyStage) publish(stageName, finalName string) error {
	return s.publishContext(context.Background(), stageName, finalName)
}
func (s *legacyStage) publishContext(ctx context.Context, stageName, finalName string) error {
	return s.publishWithFault(ctx, stageName, finalName, nil)
}
func (s *legacyStage) publishWithFault(ctx context.Context, stageName, finalName string, fault func(string) error) error {
	fail := func(step string) bool { return fault != nil && fault(step) != nil }
	if !safeComponent(finalName) || s.occupiedContext(ctx, finalName) {
		return errOccupied
	}
	f, err := openRegularAt(s.dir, stageName, unix.O_RDONLY, 0)
	if err != nil {
		return errLegacyState
	}
	chmodErr := f.Chmod(0640)
	syncErr := f.Sync()
	closeErr := f.Close()
	if chmodErr != nil || syncErr != nil || closeErr != nil || s.dir.Sync() != nil {
		return errLegacyState
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fail("link") {
		return errOccupied
	}
	if err := unix.Linkat(int(s.dir.Fd()), stageName, int(s.parent.Fd()), finalName, 0); err != nil {
		return errOccupied
	}
	if fail("parent-sync") || s.parent.Sync() != nil {
		return errLegacyState
	}
	return nil
}

// Only names created exclusively in this invocation's private directory are
// removed. If publication or metadata commit is uncertain the final name is
// left alone; a later attempt observes an occupied name and holds it.
func (s *legacyStage) closeOwned(names ...string) error {
	var failed bool
	for _, name := range names {
		if !safeComponent(name) {
			failed = true
			continue
		}
		if err := unix.Unlinkat(int(s.dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			failed = true
		}
	}
	if s.dir.Sync() != nil {
		failed = true
	}
	if s.dir.Close() != nil {
		failed = true
	}
	if err := unix.Unlinkat(int(s.parent.Fd()), s.name, unix.AT_REMOVEDIR); err != nil {
		failed = true
	}
	if s.parent.Sync() != nil {
		failed = true
	}
	if s.parent.Close() != nil {
		failed = true
	}
	if failed {
		return fmt.Errorf("staging cleanup incomplete")
	}
	return nil
}

// GenerateFeed builds an RSS feed document for the locally-downloaded episodes
// of a podcast. Only episodes with a downloaded file are included. The
// enclosure URLs are constructed using baseURL so that podcast clients can
// fetch the audio directly from this server.
//
// Episodes are sorted newest-first, matching standard podcast feed conventions.
func GenerateFeed(meta *PodcastMeta, episodes []EpisodeEntry, baseURL string) ([]byte, error) {
	// Collect only downloaded episodes, sorted newest-first.
	downloaded := make([]EpisodeEntry, 0, len(episodes))
	for _, ep := range episodes {
		if ep.Filename != "" {
			downloaded = append(downloaded, ep)
		}
	}
	slices.SortFunc(downloaded, func(a, b EpisodeEntry) int {
		return b.PubDate.Compare(a.PubDate)
	})

	items := make([]rssOutputItem, 0, len(downloaded))
	for _, ep := range downloaded {
		enclosureURL := baseURL + "/podcasts/" + meta.Slug + "/episodes/" + ep.Filename
		pubDate := ""
		if !ep.PubDate.IsZero() {
			pubDate = ep.PubDate.Format(time.RFC1123Z)
		}
		items = append(items, rssOutputItem{
			Title:       ep.Title,
			Description: ep.Description,
			GUID:        ep.GUID,
			PubDate:     pubDate,
			Enclosure: RSSEnclosure{
				URL:    enclosureURL,
				Length: strconv.FormatInt(ep.FileSize, 10),
				Type:   ep.EnclosureType,
			},
		})
	}

	coverURL := baseURL + "/podcasts/" + meta.Slug + "/cover.jpg"
	feed := &rssOutput{
		Version:  "2.0",
		ITunesNS: itunesNS,
		Channel: rssOutputChannel{
			Title:       meta.Title,
			Description: meta.Description,
			Image: &rssOutputImage{
				URL:   coverURL,
				Title: meta.Title,
				Link:  baseURL,
			},
			ITunesImage: &rssOutputITunesImage{Href: coverURL},
			Items:       items,
		},
	}

	out, err := xml.MarshalIndent(feed, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("generate feed: %w", err)
	}
	return append([]byte(xml.Header), out...), nil
}

// rssOutput, rssOutputChannel, and rssOutputItem are minimal RSS 2.0 structures
// used only for marshalling (output). The existing RSSFeed/RSSChannel/RSSItem
// types carry iTunes-namespace fields with xml tags that would emit empty
// elements when marshalled with zero values, so we use separate output types.
type rssOutput struct {
	XMLName  xml.Name         `xml:"rss"`
	Version  string           `xml:"version,attr"`
	ITunesNS string           `xml:"xmlns:itunes,attr"`
	Channel  rssOutputChannel `xml:"channel"`
}

// rssOutputImage is the standard RSS 2.0 <image> element.
type rssOutputImage struct {
	URL   string `xml:"url"`
	Title string `xml:"title"`
	Link  string `xml:"link,omitempty"`
}

// rssOutputITunesImage is the iTunes <itunes:image> element.
type rssOutputITunesImage struct {
	XMLName xml.Name `xml:"itunes:image"`
	Href    string   `xml:"href,attr"`
}

type rssOutputChannel struct {
	Title       string          `xml:"title"`
	Description string          `xml:"description,omitempty"`
	Image       *rssOutputImage `xml:"image,omitempty"`
	ITunesImage *rssOutputITunesImage
	Items       []rssOutputItem `xml:"item"`
}

type rssOutputItem struct {
	Title       string       `xml:"title"`
	Description string       `xml:"description,omitempty"`
	GUID        string       `xml:"guid"`
	PubDate     string       `xml:"pubDate,omitempty"`
	Enclosure   RSSEnclosure `xml:"enclosure"`
}

// RefreshPodcast and ForceRefreshPodcast both use a full feed in legacy mode.
// The existing JSON format cannot establish a durable effective-resource
// validator scope. An unconditional request is safer than a stale 304.
func RefreshPodcast(client HTTPClient, dataDir, slug string) (int, error) {
	return refreshPodcast(context.Background(), client, dataDir, slug)
}
func ForceRefreshPodcast(client HTTPClient, dataDir, slug string) (int, error) {
	return RefreshPodcast(client, dataDir, slug)
}

func refreshPodcast(ctx context.Context, client HTTPClient, dataDir, slug string) (int, error) {
	dir := PodcastDir(dataDir, slug)
	unlock := lockPodcast(slug)
	snapshot, err := LoadMeta(dir)
	if err == nil {
		_, err = LoadIndex(dir)
	}
	unlock()
	if err != nil {
		return 0, errLegacyState
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if snapshot.Paused {
		return 0, errMediaHeld
	}
	feed, err := FetchFeed(client, snapshot.FeedURL)
	if err != nil {
		return 0, err
	}
	defer lockPodcast(slug)()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	meta, err := LoadMeta(dir)
	if err != nil {
		return 0, errLegacyState
	}
	if meta.Paused || meta.Generation != snapshot.Generation || meta.SourceGeneration != snapshot.SourceGeneration || meta.FeedURL != snapshot.FeedURL {
		return 0, errMediaHeld
	}
	idx, err := LoadIndex(dir)
	if err != nil {
		return 0, errLegacyState
	}
	beforeMeta := *meta
	beforeIndex := *idx
	beforeIndex.Episodes = slices.Clone(idx.Episodes)
	added, err := mergeLegacyFeed(meta, idx, feed)
	if err != nil {
		return 0, err
	}
	// Persist the sticky privacy guard with observations, before metadata.
	// Even a pre-marker failure saving meta must not expose new labels with
	// incomplete private locator context. Validators remain unused.
	if !reflect.DeepEqual(beforeIndex, *idx) {
		if err := SaveIndex(dir, idx); err != nil {
			return 0, errLegacyState
		}
	}
	if !reflect.DeepEqual(beforeMeta, *meta) {
		if err := SaveMeta(dir, meta); err != nil {
			return 0, errLegacyState
		}
	}
	return added, nil
}

func sameObservation(a, b EpisodeEntry) bool {
	return a.GUID == b.GUID && a.IdentityKind == b.IdentityKind && a.EnclosureURL == b.EnclosureURL && a.Title == b.Title && a.PubDate.Equal(b.PubDate) && a.EnclosureLength == b.EnclosureLength && a.EnclosureType == b.EnclosureType && a.Description == b.Description
}

func corroborates(old, observed EpisodeEntry, rotated bool) bool {
	if identityKey(old) != identityKey(observed) {
		return false
	}
	if !old.PubDate.IsZero() && !observed.PubDate.IsZero() && !old.PubDate.Equal(observed.PubDate) {
		return false
	}
	if old.EnclosureLength > 0 && observed.EnclosureLength > 0 && old.EnclosureLength != observed.EnclosureLength {
		return false
	}
	if observed.IdentityKind == "locator" {
		return !rotated && old.EnclosureURL != "" && old.EnclosureURL == observed.EnclosureURL && old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate)
	}
	// Rotated legacy locators lack reliable GUID provenance. Require independent
	// date, title and positive matching length; old unknown lengths stay held.
	if rotated {
		return old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate) && old.EnclosureLength > 0 && old.EnclosureLength == observed.EnclosureLength
	}
	if old.EnclosureURL == observed.EnclosureURL && old.EnclosureURL != "" {
		// A legacy unconfirmed row needs more than an exact URL, whose bytes may
		// be reused. Previously accepted same-generation rows may correct title.
		if old.ConfirmedGeneration != nil {
			return true
		}
		return old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate)
	}
	return old.Title != "" && old.Title == observed.Title && !old.PubDate.IsZero() && old.PubDate.Equal(observed.PubDate)
}

func mergeLegacyFeed(meta *PodcastMeta, idx *EpisodeIndex, feed *RSSFeed) (int, error) {
	// The legacy index and metadata are separate durable writes. If known
	// artwork context is new, replaced or not retained in metadata, preserve
	// a sticky generic-label guard in the same index write as observations.
	// New subscriptions already carry their selected artwork in meta; other
	// known artwork locators are still unrepresented. Never clear this guard.
	for _, artwork := range []string{feed.Channel.ITunesImage, feed.Channel.Image.URL} {
		if artwork != "" && artwork != meta.ImageURL {
			idx.MetadataHistoryUnknown = true
		}
	}
	for _, item := range feed.Channel.Items {
		if item.ITunesImage.Href != "" && item.ITunesImage.Href != meta.ImageURL {
			idx.MetadataHistoryUnknown = true
		}
	}
	// Hold simultaneous differing observations; never let feed order select an
	// identity. Preserve original rows/claims for migration, including conflicts.
	known := make(map[string][]int, len(idx.Episodes))
	for i, e := range idx.Episodes {
		key := identityKey(e)
		if len(known[key]) >= 8 {
			return 0, errLegacyState
		}
		known[key] = append(known[key], i)
	}
	observed := make(map[string][]EpisodeEntry, len(feed.Channel.Items))
	var order []string
	for _, item := range feed.Channel.Items {
		e, err := observe(item)
		if err != nil {
			return 0, err
		}
		if e.GUID == "" {
			continue
		}
		key := identityKey(e)
		if len(observed[key]) == 0 {
			order = append(order, key)
		}
		// Keep bounded conflict evidence; repeated identical observations are benign.
		// An adversarial single GUID cannot induce an unbounded quadratic scan.
		variants := observed[key]
		if !slices.ContainsFunc(variants, func(v EpisodeEntry) bool { return sameObservation(v, e) }) {
			if len(variants) >= 8 {
				return 0, errLegacyState
			}
			observed[key] = append(variants, e)
		}
	}
	filters := CompileSkipPatterns(meta.SkipPatterns)
	skipped := func(e EpisodeEntry) bool {
		return excludedByAcquisitionFilters(filters, meta.DownloadAfter, e.Title, e.Description, e.PubDate)
	}
	added := 0
	hold := func(pos int, reason string) {
		if idx.Episodes[pos].HeldReason == "" {
			idx.Episodes[pos].HeldReason = reason
		}
	}
	overflow := false
	appendHeld := func(e EpisodeEntry, positions []int, reason string) {
		for _, pos := range positions {
			if sameObservation(idx.Episodes[pos], e) {
				return
			}
		}
		if len(positions) >= 8 {
			overflow = true
			return
		}
		e.HeldReason = reason
		idx.Episodes = append(idx.Episodes, e)
		key := identityKey(e)
		known[key] = append(known[key], len(idx.Episodes)-1)
		added++
	}
	for _, key := range order {
		variants := observed[key]
		e := variants[0]
		positions := known[key]
		generation := meta.SourceGeneration
		uncertain := known["legacy\x00"+e.GUID]
		if len(uncertain) > 0 {
			for _, pos := range uncertain {
				hold(pos, "legacy-guid-provenance-uncertain")
			}
			for _, pos := range positions {
				hold(pos, "legacy-guid-provenance-uncertain")
			}
			for _, v := range variants {
				appendHeld(v, known[key], "legacy-guid-provenance-uncertain")
			}
			continue
		}
		if len(variants) > 1 || len(positions) > 1 {
			for _, pos := range positions {
				hold(pos, "identity-conflict")
			}
			for _, v := range variants {
				appendHeld(v, known[key], "identity-conflict")
			}
			continue
		}
		if len(positions) == 1 {
			old := &idx.Episodes[positions[0]]
			rotated := meta.SourceGeneration != 0 && (old.ConfirmedGeneration == nil || *old.ConfirmedGeneration != meta.SourceGeneration)
			if !corroborates(*old, e, rotated) {
				hold(positions[0], "identity-conflict")
				appendHeld(e, positions, "identity-conflict")
				continue
			}
			// Never change any previously claimed or historically ambiguous media row.
			if old.Filename != "" || !old.DownloadedAt.IsZero() || old.FileSize != 0 {
				if e.EnclosureURL != old.EnclosureURL {
					idx.MetadataHistoryUnknown = true
				}
				continue
			}
			// Holds caused by occupied files or unqualified media must not be reset
			// automatically by a quiet feed. Identity conflicts may only be resolved
			// by explicit future reconciliation, not by a later indistinguishable row.
			if old.HeldReason != "" {
				if e.EnclosureURL != old.EnclosureURL {
					idx.MetadataHistoryUnknown = true
				}
				continue
			}
			if old.EnclosureURL != "" && old.EnclosureURL != e.EnclosureURL {
				old.LocatorHistoryUnknown = true
			}
			old.EnclosureURL = e.EnclosureURL
			old.EnclosureType = e.EnclosureType
			if e.EnclosureLength > 0 {
				old.EnclosureLength = e.EnclosureLength
			}
			old.ConfirmedGeneration = &generation
			// Preserve original title, description and date. Evaluate filters on the
			// currently observed title/description as well as the retained row.
			old.Skipped = skipped(e) || skipped(*old)
			continue
		}
		e.Skipped = skipped(e)
		if e.IdentityKind == "locator" && (e.PubDate.IsZero() || e.Title == "") {
			e.HeldReason = "ambiguous-guidless-observation"
		} else if e.EnclosureURL == "" {
			e.HeldReason = "missing-enclosure"
		} else {
			e.ConfirmedGeneration = &generation
		}
		idx.Episodes = append(idx.Episodes, e)
		added++
	}
	if overflow || len(idx.Episodes) > maxLegacyEpisodes {
		return 0, errLegacyState
	}
	changed := added > 0
	if title := feed.Channel.Title; title != meta.Title && title != "" {
		meta.Title = title
		changed = true
	}
	if a := feed.Channel.Author(); a != "" && a != meta.Author {
		meta.Author = a
		changed = true
	}
	if desc := feed.Channel.Description; desc != "" && desc != meta.Description {
		meta.Description = desc
		changed = true
	}
	if image := feed.Channel.ImageURL(); image != "" && image != meta.ImageURL {
		if meta.ImageURL != "" {
			meta.MetadataHistoryUnknown = true
		}
		meta.ImageURL = image
		changed = true
	}
	if changed {
		meta.LastChangedAt = time.Now().UTC()
	}
	return added, nil
}

// ExportOPML retains the bounded in-memory helper for legacy callers.
func ExportOPML(podcasts []PodcastMeta) ([]byte, error) {
	if len(podcasts) > maxOPMLFeeds {
		return nil, errXMLBounds
	}
	var buf bytes.Buffer
	w := &limitWriter{w: &buf, remaining: maxOPMLSize}
	e := writeOPML(w, func(add func(PodcastMeta) error) error {
		for _, p := range podcasts {
			if e := add(p); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		return nil, errXMLBounds
	}
	return buf.Bytes(), nil
}
