package podcairn

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
)

var errTrustedNetworkConfirmation = errors.New("network policy confirmation required")

// A CIDR wider than one address, or a rule without an exact host, grants
// broader authority even when its other fields are narrowly constrained.
func broadTrustedNetworkRule(r trustedNetworkRule) bool {
	p, e := trustedPrefix(r.CIDR)
	return e != nil || r.Host == "" || p.Bits() != p.Addr().BitLen()
}

// Browser and stopped-writer management share the same confirmation policy.
// A revision binds the acknowledged state to the checked mutation; a racing
// update cannot turn an acknowledgement into consent for different rules.
func applyTrustedNetworkChange(ctx context.Context, c *catalogue, revision, action string, rule trustedNetworkRule, confirm, broad bool) error {
	if !confirm {
		return errTrustedNetworkConfirmation
	}
	if _, e := hex.DecodeString(revision); len(revision) != 64 || e != nil {
		return errTrustedNetworkRule
	}
	switch action {
	case "review":
		if rule != (trustedNetworkRule{}) {
			return errTrustedNetworkRule
		}
		p, e := loadTrustedNetworkPolicy(ctx, c)
		if e != nil {
			return e
		}
		if p.revision() != revision || !p.ReviewRequired {
			return errTrustedNetworkChanged
		}
		if !broad && slices.ContainsFunc(p.Rules, func(r trustedNetworkRule) bool { return r.Enabled && broadTrustedNetworkRule(r) }) {
			return errTrustedNetworkConfirmation
		}
		return reviewTrustedNetworkPolicy(ctx, c, revision)
	case "remove":
		if !rssID(rule.ID) || rule != (trustedNetworkRule{ID: rule.ID}) {
			return errTrustedNetworkRule
		}
	case "add", "edit":
		if action == "add" && rule.ID != "" || action == "edit" && !rssID(rule.ID) {
			return errTrustedNetworkRule
		}
		normalized, e := normalizeTrustedNetworkRule(rule)
		if e != nil {
			return e
		}
		if normalized.Enabled && broadTrustedNetworkRule(normalized) && !broad {
			return errTrustedNetworkConfirmation
		}
		rule = normalized
	default:
		return errTrustedNetworkRule
	}
	return changeTrustedNetworkRule(ctx, c, revision, action, rule)
}

type trustedNetworkPage struct {
	CSRF, Revision string
	Policy         trustedNetworkPolicy
	CanAdd         bool
}

func (app *App) handleTrustedNetwork(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	c := app.Roots.catalogue
	ctx := r.Context()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		p, e := loadTrustedNetworkPolicy(ctx, c)
		if e != nil {
			app.unavailablePage(w, r, "The network settings could not be read.")
			return
		}
		app.render(w, r, "network.html", trustedNetworkPage{csrfToken(r), p.revision(), p, len(p.Rules) < maxTrustedNetworkRules})
		return
	}
	action := field(r, "action")
	allowed := map[string]bool{"csrf": true, "action": true, "revision": true, "confirm": true, "acknowledge-broad": true}
	switch action {
	case "add", "edit":
		for _, key := range []string{"name", "cidr", "hostname", "ports", "enabled"} {
			allowed[key] = true
		}
		if action == "edit" {
			allowed["rule"] = true
		}
	case "remove":
		allowed["rule"] = true
	case "review":
	default:
		http.Error(w, badRequestText, http.StatusBadRequest)
		return
	}
	for key, values := range r.PostForm {
		if !allowed[key] || len(values) != 1 {
			http.Error(w, badRequestText, http.StatusBadRequest)
			return
		}
	}
	for _, key := range []string{"enabled", "confirm", "acknowledge-broad"} {
		if values, ok := r.PostForm[key]; ok && values[0] != "yes" {
			http.Error(w, badRequestText, http.StatusBadRequest)
			return
		}
	}
	// Never echo input, database errors, or upstream locators in diagnostics.
	rule := trustedNetworkRule{ID: field(r, "rule"), Name: field(r, "name"), CIDR: field(r, "cidr"), Host: field(r, "hostname"), Ports: field(r, "ports"), Enabled: field(r, "enabled") == "yes"}
	e := applyTrustedNetworkChange(ctx, c, field(r, "revision"), action, rule, field(r, "confirm") == "yes", field(r, "acknowledge-broad") == "yes")
	if e != nil {
		switch {
		case errors.Is(e, errTrustedNetworkConfirmation):
			http.Error(w, "Tick the confirmation. A rule with a range or without a hostname also needs the second box.", 400)
		case errors.Is(e, errTrustedNetworkRule):
			http.Error(w, "This rule can’t be used, or it exists already. Check the private range, the exact hostname and the ports; the number of rules is limited, too.", 400)
		case errors.Is(e, errTrustedNetworkChanged):
			http.Error(w, "The network settings changed in the meantime. Reload the page before saving.", 409)
		default:
			http.Error(w, "It is not certain that this was saved. Reload the page and look before you try again.", 503)
		}
		return
	}
	app.notifications.interrupt()
	http.Redirect(w, r, "/settings/network", http.StatusSeeOther)
}

// Network policy is private administrative data. Only the explicit list
// action writes the rules to the deliberate local management output stream.
func runLocalTrustedNetwork(ctx context.Context, c *catalogue, req localRequest, out io.Writer) error {
	if req != (localRequest{Action: req.Action, NetworkRevision: req.NetworkRevision, NetworkRule: req.NetworkRule, Confirm: req.Confirm, AcknowledgeBroadTrust: req.AcknowledgeBroadTrust}) {
		return errSettings
	}
	enc := json.NewEncoder(out)
	action := strings.TrimPrefix(req.Action, "network-")
	if action == "list" {
		if req.NetworkRevision != "" || req.NetworkRule != nil || req.Confirm || req.AcknowledgeBroadTrust {
			return errSettings
		}
		p, e := loadTrustedNetworkPolicy(ctx, c)
		if e != nil {
			return e
		}
		return enc.Encode(struct {
			Revision       string               `json:"revision"`
			ReviewRequired bool                 `json:"review_required"`
			Rules          []trustedNetworkRule `json:"rules"`
		}{p.revision(), p.ReviewRequired, append([]trustedNetworkRule{}, p.Rules...)})
	}
	if (action == "review") != (req.NetworkRule == nil) {
		return errSettings
	}
	var rule trustedNetworkRule
	if req.NetworkRule != nil {
		rule = *req.NetworkRule
	}
	if e := applyTrustedNetworkChange(ctx, c, req.NetworkRevision, action, rule, req.Confirm, req.AcknowledgeBroadTrust); e != nil {
		// Only stable, sanitized error identities may leave the management path.
		for _, known := range []error{errTrustedNetworkRule, errTrustedNetworkChanged, errTrustedNetworkConfirmation} {
			if errors.Is(e, known) {
				return known
			}
		}
		return errCatalogue
	}
	return enc.Encode(map[string]string{"status": "complete"})
}
