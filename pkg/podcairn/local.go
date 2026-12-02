package podcairn

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
)

var errSettings = errors.New("invalid archive settings")

// Mutate only after acquiring the short podcast control lock, with exactly the
// same durable generation and uncertainty rules for local and HTTP controls.
func editLegacyMeta(dataDir, slug string, change func(*PodcastMeta) bool) error {
	unlock, ok := tryLockPodcast(slug)
	if !ok {
		return errWriterBusy
	}
	defer unlock()
	dir := PodcastDir(dataDir, slug)
	m, err := LoadMeta(dir)
	if err != nil || m.Generation == math.MaxUint64 {
		return errLegacyState
	}
	if !change(m) {
		return errSettings
	}
	m.Generation++
	return SaveMeta(dir, m)
}
func rotateSource(m *PodcastMeta, locator string) bool {
	if m.SourceGeneration == math.MaxUint64 || locator == m.FeedURL || !validNewLocator(locator) {
		return false
	}
	m.SourceGeneration++
	m.FeedURL = locator
	m.ImageURL = ""
	m.ETag = ""
	m.LastModified = ""
	return true
}

// Local operations require the stopped service's exact provisioned root and
// exclusive writer lock. The operating system's access to that root and stdin
// is the authorization boundary; this command is never an HTTP route.
type localRequest struct {
	Action       string `json:"action"`
	Archive      string `json:"archive"`
	Episode      string `json:"episode,omitempty"`
	Companion    string `json:"companion,omitempty"`
	After        string `json:"after,omitempty"`
	Transaction  string `json:"transaction,omitempty"`
	Token        string `json:"confirmation_token,omitempty"`
	RepairMode   string `json:"repair_mode,omitempty"`
	RepairSource string `json:"repair_source,omitempty"`
	Locator      string `json:"locator"`
	Pattern      string `json:"pattern"`
	Index        *int   `json:"index"`
	Date         string `json:"date"`
	Confirm      bool   `json:"confirm"`
}

type localSummary struct {
	ID            string         `json:"id"`
	Title         string         `json:"title"`
	Paused        bool           `json:"paused"`
	Retired       bool           `json:"retired,omitempty"`
	Held          bool           `json:"held"`
	Recorded      int            `json:"recorded_unverified"`
	Pending       int            `json:"pending"`
	Skipped       int            `json:"skipped"`
	HeldRows      int            `json:"held_rows"`
	FilterCount   int            `json:"filter_count"`
	DownloadAfter *time.Time     `json:"download_after,omitempty"`
	Episodes      []EpisodeView  `json:"episodes,omitempty"`
	Next          string         `json:"next,omitempty"`
	Integrity     *archiveStatus `json:"integrity,omitempty"`
}

func summarizeLocal(dataDir string, p PodcastMeta, detail bool) localSummary {
	v := localSummary{ID: publicID(p.Slug), Title: "Held archive", Paused: p.Paused, Held: p.Invalid, FilterCount: len(p.SkipPatterns), DownloadAfter: p.DownloadAfter}
	if p.Invalid {
		return v
	}
	idx, err := LoadIndex(PodcastDir(dataDir, p.Slug))
	if err != nil {
		v.Held = true
		return v
	}
	classifyMetadata(&p, idx)
	v.Title = podcastLabel(&p)
	for _, ep := range idx.Episodes {
		state := "Pending"
		switch {
		case ep.Filename != "":
			v.Recorded++
			state = "Recorded (unverified)"
		case ep.HeldReason != "" || ep.ReservedFilename != "" || ep.ConfirmedGeneration == nil || *ep.ConfirmedGeneration != p.SourceGeneration:
			v.HeldRows++
			v.Held = true
			state = heldState(ep)
		case ep.Skipped:
			v.Skipped++
			state = "Skipped"
		default:
			v.Pending++
		}
		if detail && len(v.Episodes) < 500 {
			v.Episodes = append(v.Episodes, EpisodeView{Title: episodeLabel(&p, &ep), State: state, PubDate: ep.PubDate, FileSize: ep.FileSize})
		}
	}
	return v
}

// RunLocal accepts a bounded private JSON command, or an explicit OPML import
// from stdin. An export requires confirmation and writes credential-bearing
// bytes only to the deliberate output stream. All other output is redacted.
func RunLocal(cfg Config, importOPML bool, in io.Reader, out io.Writer) error {
	return runLocalWithMount(cfg, importOPML, in, out, true)
}

// The mount flag is false only in isolated filesystem tests.
func runLocalWithMount(cfg Config, importOPML bool, in io.Reader, out io.Writer, requireMount bool) error {
	var req localRequest
	var locators []string
	if importOPML {
		var err error
		locators, err = ParseOPML(in)
		if err != nil || len(locators) == 0 {
			return errSettings
		}
		for _, u := range locators {
			if !validNewLocator(u) {
				return errSettings
			}
		}
	} else {
		data, err := readBounded(in, maxFormBytes)
		if err != nil || strictLegacyJSON(data, &req) != nil {
			return errSettings
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Offline writer-exclusive work can traverse the complete archive.
	// The signal context controls cancellation; network/object budgets remain.
	root, cfg, err := openConfiguredArchivePolicy(ctx, cfg, requireMount, req.Action == "repair-plan" || req.Action == "requalify-plan" || req.Action == "companion-repair-plan" || req.Action == "companion-clone-plan" || req.Action == "companion-list", req.Action == "verify")
	if err != nil {
		return err
	}
	defer root.Close()
	if cfg.ManagementMode != "headless" {
		return errManagementConfig
	}
	// Observation-only commands never perform inventory or publication recovery.
	// Verification may record its own observation but cannot replay a journal.
	if req.Action == "repair-plan" || req.Action == "verify" || req.Action == "requalify-plan" || req.Action == "companion-repair-plan" || req.Action == "companion-clone-plan" || req.Action == "companion-list" {
		return runCatalogueLocal(ctx, root, newCheckedClient(ctx), req, locators, out)
	}
	if err = inventoryRootClaims(ctx, root); err != nil && !errors.Is(err, errDirectoryInventoryBudget) {
		return err
	}
	if err = recoverAcquisitions(ctx, root); err != nil {
		return err
	}
	return runCatalogueLocal(ctx, root, newCheckedClient(ctx), req, locators, out)
}
func runLocalCommand(ctx context.Context, dataDir string, client HTTPClient, req localRequest, locators []string, out io.Writer) error {
	encode := func(v any) error { return json.NewEncoder(out).Encode(v) }
	add := func(locator string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !validNewLocator(locator) {
			return errSettings
		}
		_, err := createSubscription(ctx, scopedClient(ctx, client, newPassBudget(dataDir)), dataDir, locator)
		return err
	}
	if len(locators) > 0 {
		if len(locators) > maxOPMLFeeds {
			return errSettings
		}
		for _, u := range locators {
			if !validNewLocator(u) {
				return errSettings
			}
		}
		completed := 0
		for _, u := range locators {
			if err := add(u); err != nil {
				_ = encode(map[string]any{"completed": completed, "requested": len(locators), "status": "partial"})
				return err
			}
			completed++
		}
		return encode(map[string]any{"completed": completed, "status": "complete"})
	}
	switch req.Action {
	case "list":
		list, err := ListPodcasts(dataDir)
		if err != nil {
			return err
		}
		rows := make([]localSummary, 0, len(list))
		for _, p := range list {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rows = append(rows, summarizeLocal(dataDir, p, false))
		}
		return encode(rows)
	case "export":
		if !req.Confirm {
			return errSettings
		}
		data, err := buildOPMLExport(ctx, dataDir)
		if err != nil {
			return err
		}
		n, err := out.Write(data)
		if err != nil || n != len(data) {
			return io.ErrShortWrite
		}
		return nil
	case "add":
		if err := add(req.Locator); err != nil {
			return err
		}
		return encode(map[string]string{"status": "complete"})
	}
	slug, err := resolveArchive(dataDir, req.Archive)
	if err != nil {
		return err
	}
	switch req.Action {
	case "show":
		m, err := LoadMeta(PodcastDir(dataDir, slug))
		if err != nil {
			return err
		}
		return encode(summarizeLocal(dataDir, *m, true))
	case "refresh":
		_, err := refreshPodcast(ctx, scopedClient(ctx, client, newPassBudget(dataDir)), dataDir, slug)
		if err != nil {
			return err
		}
	case "pause", "resume", "date", "filter-add", "filter-remove", "rotate", "new":
		change := func(m *PodcastMeta) bool {
			switch req.Action {
			case "pause", "resume":
				m.Paused = req.Action == "pause"
				return true
			case "date":
				if req.Date == "" {
					m.DownloadAfter = nil
					return true
				}
				t, e := time.Parse("2006-01-02", req.Date)
				if e != nil {
					return false
				}
				m.DownloadAfter = &t
				return true
			case "filter-add":
				if req.Pattern == "" {
					return false
				}
				m.SkipPatterns = append(m.SkipPatterns, req.Pattern)
				return validFilters(m.SkipPatterns)
			case "filter-remove":
				if req.Index == nil || *req.Index < 0 || *req.Index >= len(m.SkipPatterns) {
					return false
				}
				m.SkipPatterns = slices.Delete(m.SkipPatterns, *req.Index, *req.Index+1)
				return true
			case "rotate":
				return req.Confirm && rotateSource(m, req.Locator)
			case "new":
				if !req.Confirm || !validNewLocator(req.Locator) || req.Locator == m.FeedURL {
					return false
				}
				m.Paused = true
				return true
			}
			return false
		}
		if err := editLegacyMeta(dataDir, slug, change); err != nil {
			return err
		}
		if req.Action == "new" {
			if err := add(req.Locator); err != nil {
				return err
			}
		}
	default:
		return errSettings
	}
	return encode(map[string]string{"status": "complete"})
}
