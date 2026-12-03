package podcairn

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/signal"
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
