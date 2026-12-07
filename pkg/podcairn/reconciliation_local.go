package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"math"
)

// The exclusive offline root is the authorization boundary. The opaque
// digest binds a confirmation to the exact fresh prospective representation
// and proposal; it is not an authentication credential or a new journal.
func runLocalReconciliation(ctx context.Context, c *catalogue, client HTTPClient, podcast string, req localRequest, out io.Writer) error {
	if req.Action == "rotate" && (!req.Confirm || req.Token == "") {
		return errSettings
	}
	if req.Action != "reconcile-preview" && (!req.Confirm || req.Token == "") {
		return errSettings
	}
	ctx, cancel := context.WithTimeout(ctx, reconciliationTimeout)
	defer cancel()
	var p feedControl
	if e := c.read(ctx, func(q *sql.Conn) error { var e error; p, e = loadFeedControl(ctx, q, podcast); return e }); e != nil {
		return e
	}
	if p.held != "" || p.filters.Retired || p.generation == math.MaxInt64 {
		return errStaleReconciliation
	}
	locator := req.Locator
	if locator == "" {
		locator = p.locator
	}
	if !validNewLocator(locator) {
		return errSettings
	}
	scope := feedScope{requested: locator, source: p.source, generation: p.generation}
	if locator != p.locator {
		if p.source == math.MaxInt64 || p.generation >= math.MaxInt64-1 {
			return errStaleReconciliation
		}
		var occupied bool
		if e := c.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts WHERE podcast_id!=? AND source_url=?)`, podcast, locator).Scan(&occupied)
		}); e != nil {
			return e
		}
		if occupied {
			return errOccupied
		}
		scope.source++
		scope.generation++
	}
	feed, effective, validators, e := fetchCatalogueSnapshotForPodcast(ctx, c, podcast, scopedClient(ctx, client, nil), locator, FeedValidators{})
	defer feed.releaseCapacity()
	if e != nil {
		return e
	}
	if feed == nil {
		return errOutboundFetch
	}
	scope.effective = effective
	scope.validators = validators
	confirmation := reconciliationConfirmation{original: p.locator, source: p.source, generation: p.generation}
	if req.Action == "reconcile-preview" {
		if e = prepareBlankGUIDs(ctx, c, podcast, feed, false); e != nil {
			return e
		}
		var plan reconciliationPlan
		var snapshot string
		if e = c.read(ctx, func(q *sql.Conn) error {
			var e error
			plan, snapshot, e = publisherReconciliationPlan(ctx, q, podcast, p, scope, feed)
			return e
		}); e != nil {
			return e
		}
		token := reconciliationToken(podcast, confirmation, scope, snapshot, reconciliationDigest(plan))
		// Return only bounded counts and one page of opaque choices. No publisher
		// locators, raw identifiers or descriptive fields in ordinary output.
		start := 0
		if req.After != "" {
			found := false
			for i, k := range plan.order {
				if reconciliationEntryID(plan.entries[k]) == req.After {
					start = i + 1
					found = true
					break
				}
			}
			if !found {
				return errSettings
			}
		}
		end := min(start+reconciliationPageSize, len(plan.order))
		var rows []map[string]any
		for _, k := range plan.order[start:end] {
			v := plan.entries[k]
			rows = append(rows, map[string]any{"id": reconciliationEntryID(v), "reason": v.reason, "evidence": v.evidence, "distinct": distinctEligible(v)})
		}
		next := ""
		if end < len(plan.order) {
			next = reconciliationEntryID(plan.entries[plan.order[end-1]])
		}
		return json.NewEncoder(out).Encode(map[string]any{"status": "preview", "confirmation_token": token, "known": plan.known, "proposed": plan.proposed, "ambiguous": plan.ambiguous, "new": plan.newCount, "rotating": locator != p.locator, "rows": rows, "next": next})
	}
	// Validate the token against the fresh plan inside the checked commit.
	// No second read-only planning pass is needed before that transaction.
	confirmation.token = req.Token
	switch req.ReconciliationMode {
	case "", "apply":
		confirmation.mappings = true
	case "distinct-all":
		confirmation.distinctAll = true
	case "distinct":
		if req.Episode == "" {
			return errSettings
		}
		confirmation.distinct = map[string]bool{req.Episode: true}
	default:
		return errSettings
	}
	if e = commitCatalogueFeedReconciled(ctx, c, podcast, scope, feed, nil, &confirmation); e != nil {
		return e
	}
	return json.NewEncoder(out).Encode(map[string]string{"status": "complete"})
}
