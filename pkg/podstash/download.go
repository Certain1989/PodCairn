package podstash

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxFileNameLen = 80
	coverFilename  = "cover.jpg"
)

// SanitizeFilename converts a title into a filesystem-safe string.
func SanitizeFilename(title string) string {
	return sanitizeName(title, "episode", maxFileNameLen)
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
	if ep.Filename != "" || !ep.DownloadedAt.IsZero() || ep.FileSize != 0 || ep.EnclosureURL == "" {
		return nil, errMediaHeld
	}
	// Only structurally qualified MP3 is published in this legacy writer.
	// Other formats remain held, not uninspected passthrough.
	label := episodeLabel(meta, ep)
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
	if s.occupied(filename) {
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

// DownloadEpisode is a standalone staging/publication helper. The scheduler
// uses prepareEpisode and commits the legacy index before reporting success.
func DownloadEpisode(client HTTPClient, podcastDir string, ep *EpisodeEntry, meta *PodcastMeta) error {
	if ep.Filename != "" {
		return nil
	}
	if meta == nil {
		meta = &PodcastMeta{Title: "Podcast"}
	}
	p, err := prepareEpisode(context.Background(), client, podcastDir, ep, meta)
	if err != nil {
		return err
	}
	if err := p.stage.publish("final.mp3", p.filename); err != nil {
		_ = p.close()
		return err
	}
	if err := p.close(); err != nil {
		return err
	}
	ep.Filename = p.filename
	ep.DownloadedAt = time.Now().UTC()
	ep.FileSize = p.size
	return nil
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

func DownloadCoverImage(client HTTPClient, podcastDir, imageURL string) error {
	if imageURL == "" {
		return nil
	}
	s, err := prepareCover(client, podcastDir, imageURL)
	if err != nil {
		return err
	}
	err = s.publish("cover", coverFilename)
	cleanup := s.closeOwned("cover")
	if err != nil {
		return err
	}
	return cleanup
}

func samePending(a, b EpisodeEntry) bool {
	return a.GUID == b.GUID && a.EnclosureURL == b.EnclosureURL && a.Title == b.Title && a.PubDate.Equal(b.PubDate) && a.EnclosureLength == b.EnclosureLength && a.Filename == "" && b.Filename == "" && a.DownloadedAt.IsZero() && b.DownloadedAt.IsZero() && a.FileSize == 0 && b.FileSize == 0 && a.HeldReason == "" && b.HeldReason == "" && a.ConfirmedGeneration != nil && b.ConfirmedGeneration != nil && *a.ConfirmedGeneration == *b.ConfirmedGeneration
}

func eligible(meta *PodcastMeta, ep *EpisodeEntry) bool {
	return eligibleWithFilters(meta, ep, CompileSkipPatterns(meta.SkipPatterns))
}
func eligibleWithFilters(meta *PodcastMeta, ep *EpisodeEntry, filters []*regexp.Regexp) bool {
	return !meta.Paused && ep.Filename == "" && ep.DownloadedAt.IsZero() && ep.FileSize == 0 && !ep.Skipped && ep.HeldReason == "" && ep.EnclosureURL != "" && ep.ConfirmedGeneration != nil && *ep.ConfirmedGeneration == meta.SourceGeneration && !MatchesSkipPattern(filters, ep.Title, ep.Description) && (meta.DownloadAfter == nil || ep.PubDate.IsZero() || !ep.PubDate.Before(*meta.DownloadAfter))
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
		counts[ep.GUID]++
	}
	filters := CompileSkipPatterns(meta.SkipPatterns)
	for _, ep := range idx.Episodes {
		if counts[ep.GUID] == 1 && eligibleWithFilters(meta, &ep, filters) {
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
		if ep.Filename != "" && (foldName(ep.Filename) == foldName(name) || foldName(strings.TrimSuffix(ep.Filename, filepath.Ext(ep.Filename))) == foldName(stem)) {
			return true
		}
	}
	return false
}

func commitPrepared(ctx context.Context, dataDir, slug string, snapshot *PodcastMeta, ep *EpisodeEntry, p *preparedEpisode) error {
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
		if idx.Episodes[i].GUID == ep.GUID {
			if pos >= 0 {
				return errMediaHeld
			}
			pos = i
		}
	}
	if pos < 0 || !samePending(*ep, idx.Episodes[pos]) || !eligible(meta, &idx.Episodes[pos]) || claimedFilename(idx, p.filename) {
		return errOccupied
	}
	if err := p.stage.publish("final.mp3", p.filename); err != nil {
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
	if err := SaveIndex(dir, idx); err != nil {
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
func downloadPass(ctx context.Context, client HTTPClient, dataDir string, workers int, budget *passBudget, podcasts []PodcastMeta) {
	downloadPassControlled(ctx, client, dataDir, workers, budget, podcasts, func(string) (context.Context, func()) { return ctx, func() {} })
}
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

func DownloadPending(client HTTPClient, dataDir string, workers int) error {
	podcasts, err := ListPodcasts(dataDir)
	if err != nil {
		return err
	}
	budget := newPassBudget(dataDir)
	downloadPass(context.Background(), client, dataDir, workers, budget, podcasts)
	return nil
}
