package podcairn

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var errSettings = errors.New("invalid archive settings")

// Local operations require the stopped service's exact provisioned root and
// exclusive writer lock. The operating system's access to that root and stdin
// is the authorization boundary; this command is never an HTTP route.
type localRequest struct {
	Action                string              `json:"action"`
	Archive               string              `json:"archive"`
	Episode               string              `json:"episode,omitempty"`
	Companion             string              `json:"companion,omitempty"`
	After                 string              `json:"after,omitempty"`
	Transaction           string              `json:"transaction,omitempty"`
	Token                 string              `json:"confirmation_token,omitempty"`
	ReconciliationMode    string              `json:"reconciliation_mode,omitempty"`
	RepairMode            string              `json:"repair_mode,omitempty"`
	RepairSource          string              `json:"repair_source,omitempty"`
	Locator               string              `json:"locator"`
	Pattern               string              `json:"pattern"`
	Rule                  string              `json:"rule"`
	Date                  string              `json:"date"`
	Confirm               bool                `json:"confirm"`
	NetworkRevision       string              `json:"network_revision,omitempty"`
	NetworkRule           *trustedNetworkRule `json:"network_rule,omitempty"`
	AcknowledgeBroadTrust bool                `json:"acknowledge_broad_trust,omitempty"`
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
	RuleIDs       []string       `json:"rule_ids,omitempty"`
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
	if !importOPML {
		data, err := readBounded(in, maxFormBytes)
		if err != nil || strictJSONDocument(data, &req) != nil {
			return errSettings
		}
	}
	// Management mode is external bootstrap, not a saved preference. Refuse
	// an incompatible command before opening either recovery store.
	if cfg.ManagementMode != "headless" {
		return errManagementConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Offline writer-exclusive work can traverse the complete archive.
	// The signal context controls cancellation; network/object budgets remain.
	readOnly := req.Action == "reconcile-preview" || req.Action == "repair-plan" || req.Action == "requalify-plan" || req.Action == "companion-repair-plan" || req.Action == "companion-clone-plan" || req.Action == "companion-list" || req.Action == "network-list"
	refuseJournal := req.Action == "verify" || strings.HasPrefix(req.Action, "network-")
	// Use the checked settings preview for caller-specific admission. A
	// refused local command must not consume the original settings journal.
	root, err := acquireAdmittedRoots(ctx, cfg, requireMount, readOnly, refuseJournal, func(r *archiveRoots, resolved Config, _ settingsRecord) error {
		if importOPML {
			var err error
			locators, err = parseOPMLWithBudgets(in, resolved.budgets)
			if err != nil || len(locators) == 0 {
				return errSettings
			}
			for _, u := range locators {
				if !validNewLocator(u) {
					return errSettings
				}
			}
			return nil
		}
		// Network management already requires both journals to be absent.
		if strings.HasPrefix(req.Action, "network-") {
			return nil
		}
		return admitLocalCatalogueCommand(ctx, r.catalogue, req)
	})
	if err != nil {
		return err
	}
	defer root.Close()
	budgets := root.configuration.budgets
	// Network settings do not acquire, inventory or reconcile media. The
	// same exclusive archive binding and saved headless policy still apply.
	if strings.HasPrefix(req.Action, "network-") {
		return runLocalTrustedNetwork(ctx, root.catalogue, req, out)
	}
	// Observation-only commands never perform inventory or publication recovery.
	// Verification may record its own observation but cannot replay a journal.
	if req.Action == "reconcile-preview" || req.Action == "repair-plan" || req.Action == "verify" || req.Action == "requalify-plan" || req.Action == "companion-repair-plan" || req.Action == "companion-clone-plan" || req.Action == "companion-list" {
		return runCatalogueLocal(ctx, root, newCatalogueCheckedClientWithBudgets(ctx, root.catalogue, budgets), req, locators, out)
	}
	if err = inventoryRootClaims(ctx, root); err != nil && !errors.Is(err, errDirectoryInventoryBudget) {
		return err
	}
	if err = recoverAcquisitions(ctx, root); err != nil {
		return err
	}
	return runCatalogueLocal(ctx, root, newCatalogueCheckedClientWithBudgets(ctx, root.catalogue, budgets), req, locators, out)
}

// Check the command and its archive selection before recovery. The operation
// still checks its own current state, eligibility and confirmation evidence
// when executed; this is admission, not a dry run of archive mutations.
func admitLocalCatalogueCommand(ctx context.Context, c *catalogue, req localRequest) error {
	switch req.Action {
	case "list":
		return nil
	case "export":
		if !req.Confirm {
			return errSettings
		}
		return nil
	case "add":
		if !validNewLocator(req.Locator) {
			return errOutboundPolicy
		}
		return nil
	case "show", "refresh", "pause", "resume", "unsubscribe", "resubscribe", "date", "filter-add", "filter-remove", "new",
		"reconcile-companions", "reconcile-preview", "reconcile-confirm", "rotate", "requalify-plan", "requalify", "companion-list",
		"companion-clone-plan", "companion-clone-confirm", "companion-repair-plan", "companion-repair-preview", "companion-repair-confirm", "companion-repair-cancel",
		"repair-plan", "repair-preview", "repair-confirm", "repair-cancel", "verify":
		_, err := resolveCatalogue(ctx, c, req.Archive)
		return err
	default:
		return errSettings
	}
}
