package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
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
	ID             string         `json:"id"`
	Title          string         `json:"title"`
	Paused         bool           `json:"paused"`
	Retired        bool           `json:"retired,omitempty"`
	Held           bool           `json:"held"`
	Recorded       int            `json:"recorded_unverified"`
	Pending        int            `json:"pending"`
	Skipped        int            `json:"skipped"`
	HeldRows       int            `json:"held_rows"`
	FilterCount    int            `json:"filter_count"`
	RuleIDs        []string       `json:"rule_ids,omitempty"`
	DownloadAfter  *time.Time     `json:"download_after,omitempty"`
	Episodes       []EpisodeView  `json:"episodes,omitempty"`
	Next           string         `json:"next,omitempty"`
	NextAction     string         `json:"next_action,omitempty"`
	NextActionKind string         `json:"next_action_kind,omitempty"`
	Integrity      *archiveStatus `json:"integrity,omitempty"`
}

// RunLocal accepts a bounded private JSON command, or an explicit OPML import
// from stdin. An export requires confirmation and writes credential-bearing
// bytes only to the deliberate output stream. All other output is redacted.
func RunLocal(cfg Config, importOPML bool, in io.Reader, out io.Writer) error {
	return runLocalWithMount(cfg, importOPML, in, out, true)
}

// The mount flag is false only in isolated filesystem tests.
func runLocalWithMount(cfg Config, importOPML bool, in io.Reader, out io.Writer, requireMount bool) (result error) {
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
	// Validate pure request shape before either recovery store is opened.
	// Network management and verification retain their stricter journal
	// refusal policy; their command checks run after that admission gate.
	if !importOPML && req.Action != "verify" && !strings.HasPrefix(req.Action, "network-") {
		if err := validateLocalCatalogueRequest(req); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer func() {
		if result != nil && ctx.Err() != nil {
			result = errors.Join(context.Canceled, result)
		}
	}()
	// Offline writer-exclusive work can traverse the complete archive.
	// The signal context controls cancellation; network/object budgets remain.
	readOnly := req.Action == "restore-review" || req.Action == "reconcile-preview" || req.Action == "repair-plan" || req.Action == "requalify-plan" || req.Action == "companion-repair-plan" || req.Action == "companion-clone-plan" || req.Action == "companion-list" || req.Action == "network-list"
	refuseJournal := req.Action == "restore-review" || req.Action == "verify" || strings.HasPrefix(req.Action, "network-")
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
		if req.Action == "verify" {
			if err := validateLocalCatalogueRequest(req); err != nil {
				return err
			}
		}
		return admitLocalCatalogueCommand(ctx, r.catalogue, req)
	})
	if err != nil {
		return err
	}
	defer closeArchive(root, &result)
	if req.Action == "restore-review" {
		review, err := readRestoreReview(ctx, root)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(review)
	}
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
	if err = inventoryRootClaims(ctx, root); err != nil && !passingInventory(err) {
		return err
	}
	if err = recoverAcquisitions(ctx, root); err != nil {
		return err
	}
	return runCatalogueLocal(ctx, root, newCatalogueCheckedClientWithBudgets(ctx, root.catalogue, budgets), req, locators, out)
}

// Validate the state-independent request shape, using the same predicates as
// the operation implementations. Do not fetch, plan or mutate archive state
// here. State-dependent eligibility and confirmation evidence still belong
// to the actual operation.
func validateLocalCatalogueRequest(req localRequest) error {
	switch req.Action {
	case "restore-review":
		if req != (localRequest{Action: "restore-review"}) {
			return errSettings
		}
	case "list", "refresh", "pause", "resume", "unsubscribe", "resubscribe":
	case "export", "reconcile-companions":
		if !req.Confirm {
			return errSettings
		}
	case "add":
		if !validNewLocator(req.Locator) {
			return errOutboundPolicy
		}
	case "new":
		if !req.Confirm || !validNewLocator(req.Locator) {
			return errSettings
		}
	case "date":
		if req.Date != "" {
			if _, err := time.Parse("2006-01-02", req.Date); err != nil {
				return errSettings
			}
		}
	case "filter-add":
		if req.Pattern == "" || !validFilters([]string{req.Pattern}) {
			return errSettings
		}
	case "filter-remove":
		if !validRootBinding(req.Rule) {
			return errSettings
		}
	case "show":
		if req.After != "" && !validRootBinding(req.After) {
			return errSettings
		}
	case "verify":
		if req.Episode != "" && !validRootBinding(req.Episode) {
			return errSettings
		}
	case "reconcile-preview", "reconcile-confirm", "rotate":
		if req.Locator != "" && !validNewLocator(req.Locator) {
			return errSettings
		}
		if req.Action == "reconcile-preview" {
			if req.After != "" && !validCompanionID(req.After) {
				return errSettings
			}
			break
		}
		if !req.Confirm || req.Token == "" {
			return errSettings
		}
		switch req.ReconciliationMode {
		case "", "apply", "distinct-all":
		case "distinct":
			if !validCompanionID(req.Episode) {
				return errSettings
			}
		default:
			return errSettings
		}
		if !validCompanionID(req.Token) {
			return errStaleReconciliation
		}
	case "requalify-plan", "requalify":
		if req.Action == "requalify" && !req.Confirm {
			return errSettings
		}
		if !validRootBinding(req.Episode) {
			return sql.ErrNoRows
		}
	case "companion-list":
		if req.After != "" && !validCompanionID(req.After) {
			return errSettings
		}
	case "companion-clone-plan", "companion-clone-confirm":
		switch req.RepairMode {
		case "acquisition":
			if req.Transaction != "" || req.Action == "companion-clone-confirm" {
				id, ok := strings.CutPrefix(req.Transaction, "companion-")
				if !ok || !validRootBinding(id) {
					return errRepairHeld
				}
			}
		case "repair":
			if !validRootBinding(req.Transaction) {
				return errSettings
			}
			if !validCompanionID(req.Companion) {
				return errRepairHeld
			}
		default:
			return errSettings
		}
		if req.Action == "companion-clone-confirm" && (!req.Confirm || !validCompanionID(req.Token)) {
			return errRepairHeld
		}
	case "companion-repair-plan", "companion-repair-preview", "companion-repair-confirm", "companion-repair-cancel":
		if !validCompanionID(req.Companion) || req.RepairSource != "" && req.RepairSource != "backup" ||
			req.RepairMode != "" && req.RepairMode != "missing-exact" && req.RepairMode != "damaged-exact" {
			return errSettings
		}
		if (req.Action == "companion-repair-confirm" || req.Action == "companion-repair-cancel") && !validRootBinding(req.Transaction) {
			return errSettings
		}
		// The remaining shape checks depend on whether the selected
		// representation is a file or a catalogue body (see admission).
	case "repair-plan", "repair-preview", "repair-confirm", "repair-cancel":
		if !validRootBinding(req.Episode) || req.RepairSource != "" && req.RepairSource != "backup" && req.RepairSource != "upstream" ||
			req.RepairMode != "" && !validRepairMode(req.RepairMode) {
			return errSettings
		}
		if (req.Action == "repair-plan" || req.Action == "repair-preview") && req.RepairSource != "upstream" && repairReplacement(req.RepairMode) {
			return errSettings
		}
		if req.Action == "repair-confirm" && (!req.Confirm || !validRootBinding(req.Transaction) || !validRootBinding(req.Token)) {
			return errSettings
		}
		if req.Action == "repair-cancel" && !validRootBinding(req.Transaction) {
			return sql.ErrNoRows
		}
	default:
		return errSettings
	}
	return nil
}

// Check the selected archive and the bounded facts needed for command
// admission before the authoritative settings recovery. The operation must
// still recheck current eligibility, identity and confirmation when executed.
func admitLocalCatalogueCommand(ctx context.Context, c *catalogue, req localRequest) error {
	switch req.Action {
	case "restore-review", "list", "export", "add":
		return nil
	}
	id, err := resolveCatalogue(ctx, c, req.Archive)
	if err != nil {
		return err
	}
	switch req.Action {
	case "companion-repair-plan", "companion-repair-preview", "companion-repair-confirm", "companion-repair-cancel":
		_, err := companionClaim(ctx, c, id, req.Companion)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return validateLocalCompanionRepairShape(req, err == nil)
	case "new":
		var current string
		if err := c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT source_url FROM podcasts WHERE podcast_id=?`, id).Scan(&current)
		}); err != nil {
			return err
		}
		if req.Locator == current {
			return errSettings
		}
	}
	return nil
}

// File and inline companion repair have different default modes and existing
// refusal identities. Share their representation-dependent shape checks
// between staged admission and actual local repair.
func validateLocalCompanionRepairShape(req localRequest, file bool) error {
	if !file && req.RepairMode != "" && req.RepairMode != "damaged-exact" {
		return errSettings
	}
	if req.Action == "companion-repair-confirm" && (!req.Confirm || !validRootBinding(req.Token)) {
		if file {
			return errRepairHeld
		}
		return errSettings
	}
	return nil
}
