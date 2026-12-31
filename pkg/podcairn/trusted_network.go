package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxTrustedNetworkRules = 64
const maxTrustedNetworkPorts = 16

var errTrustedNetworkRule = errors.New("invalid trusted network rule")
var errTrustedNetworkChanged = errors.New("trusted network settings changed; reload before saving")

// A rule authorizes only an intersection of address, exact DNS name (if
// supplied), and HTTPS port. The permitted address classes are closed, not
// the complement of the public-address checks.
var trustedPrivateNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

type trustedNetworkRule struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	CIDR    string `json:"cidr"`
	Host    string `json:"hostname"`
	Ports   string `json:"ports"`
	Enabled bool   `json:"enabled"`
}

func trustedPrefix(raw string) (netip.Prefix, error) {
	var p netip.Prefix
	if len(raw) > 64 {
		return p, errTrustedNetworkRule
	}
	if a, e := netip.ParseAddr(raw); e == nil && a.Zone() == "" {
		p = netip.PrefixFrom(a, a.BitLen())
	} else {
		var e error
		p, e = netip.ParsePrefix(raw)
		if e != nil {
			return netip.Prefix{}, errTrustedNetworkRule
		}
	}
	// Host bits in a CIDR would silently authorize additional addresses.
	if !p.IsValid() || p.Addr().Is4In6() || p.Addr().Zone() != "" || p != p.Masked() {
		return netip.Prefix{}, errTrustedNetworkRule
	}
	for _, allowed := range trustedPrivateNetworks {
		if p.Bits() >= allowed.Bits() && allowed.Contains(p.Addr()) {
			return p, nil
		}
	}
	return netip.Prefix{}, errTrustedNetworkRule
}

func trustedPorts(raw string) (string, error) {
	if len(raw) > 128 {
		return "", errTrustedNetworkRule
	}
	if strings.TrimSpace(raw) == "" {
		return "443", nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxTrustedNetworkPorts {
		return "", errTrustedNetworkRule
	}
	var ports []int
	for _, part := range parts {
		part = strings.TrimSpace(part)
		n, e := strconv.ParseUint(part, 10, 16)
		if e != nil || n == 0 || strconv.FormatUint(n, 10) != part {
			return "", errTrustedNetworkRule
		}
		ports = append(ports, int(n))
	}
	slices.Sort(ports)
	ports = slices.Compact(ports)
	parts = parts[:0]
	for _, port := range ports {
		parts = append(parts, strconv.Itoa(port))
	}
	return strings.Join(parts, ","), nil
}

func normalizeTrustedNetworkRule(r trustedNetworkRule) (trustedNetworkRule, error) {
	if r.ID != "" && !rssID(r.ID) || len(r.Name) > 128 || !utf8.ValidString(r.Name) || strings.ContainsFunc(r.Name, unicode.IsControl) || len(r.Host) > 253 {
		return trustedNetworkRule{}, errTrustedNetworkRule
	}
	r.Name = strings.TrimSpace(r.Name)
	r.Host = strings.ToLower(strings.TrimSpace(r.Host))
	if r.Host != "" && !validDNSHost(r.Host) {
		return trustedNetworkRule{}, errTrustedNetworkRule
	}
	p, e := trustedPrefix(strings.TrimSpace(r.CIDR))
	if e != nil {
		return trustedNetworkRule{}, e
	}
	r.CIDR = p.String()
	r.Ports, e = trustedPorts(r.Ports)
	if e != nil {
		return trustedNetworkRule{}, e
	}
	return r, nil
}

// Only a completely validated snapshot may be used for admission. Persisted
// records must already be canonical, rather than silently repaired on load.
const trustedNetworkRows = `SELECT rule_id,name,cidr,hostname,ports,enabled FROM trusted_network_rules ORDER BY rule_id LIMIT 65`

func readTrustedNetworkRules(rows *sql.Rows) ([]trustedNetworkRule, error) {
	defer rows.Close()
	var rules []trustedNetworkRule
	for rows.Next() {
		var r trustedNetworkRule
		if len(rules) >= maxTrustedNetworkRules || rows.Scan(&r.ID, &r.Name, &r.CIDR, &r.Host, &r.Ports, &r.Enabled) != nil || r.ID == "" {
			return nil, errCatalogue
		}
		if normalized, e := normalizeTrustedNetworkRule(r); e != nil || normalized != r {
			return nil, errCatalogue
		}
		rules = append(rules, r)
	}
	if rows.Err() != nil || rows.Close() != nil {
		return nil, errCatalogue
	}
	return rules, nil
}

type trustedNetworkPolicy struct {
	ReviewRequired bool
	Rules          []trustedNetworkRule
}

func readTrustedNetworkPolicy(ctx context.Context, q catalogueQuery) (trustedNetworkPolicy, error) {
	var p trustedNetworkPolicy
	if e := q.QueryRowContext(ctx, `SELECT network_review_required FROM archive WHERE singleton=1`).Scan(&p.ReviewRequired); e != nil {
		return trustedNetworkPolicy{}, errCatalogue
	}
	rows, e := q.QueryContext(ctx, trustedNetworkRows)
	if e != nil {
		return trustedNetworkPolicy{}, errCatalogue
	}
	p.Rules, e = readTrustedNetworkRules(rows)
	if e != nil {
		return trustedNetworkPolicy{}, e
	}
	return p, nil
}

func loadTrustedNetworkPolicy(ctx context.Context, c *catalogue) (trustedNetworkPolicy, error) {
	var p trustedNetworkPolicy
	e := c.read(ctx, func(q *sql.Conn) error {
		var e error
		p, e = readTrustedNetworkPolicy(ctx, q)
		return e
	})
	return p, e
}

func (p trustedNetworkPolicy) revision() string {
	// Bounded scalar records have no fallible JSON fields. Include the review
	// state as well as all rules, so stale forms cannot clear a later hold.
	b, _ := json.Marshal(p)
	return catalogueDigest(b)
}

// names reports whether a rule in force is about this host and port.
func (p trustedNetworkPolicy) names(host, port string) bool {
	return !p.ReviewRequired && slices.ContainsFunc(p.Rules, func(r trustedNetworkRule) bool { return r.names(host, port) })
}

func (r trustedNetworkRule) names(host, port string) bool {
	return r.Enabled && (r.Host == "" || strings.EqualFold(host, r.Host)) && slices.Contains(strings.Split(r.Ports, ","), port)
}

// Pure policy evaluation. The public baseline remains available on 443;
// pending review or an empty ruleset grants no private access.
func (p trustedNetworkPolicy) allows(host, port string, addr netip.Addr) bool {
	if !validDNSHost(host) || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if port == "443" && publicAddress(addr) {
		return true
	}
	if p.ReviewRequired {
		return false
	}
	for _, r := range p.Rules {
		if !r.names(host, port) {
			continue
		}
		// Parse only a bounded, canonical private prefix. No arbitrary range
		// can become authority even if a caller constructs an invalid record.
		if prefix, e := trustedPrefix(r.CIDR); e == nil && prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// Management mutations are short checked transactions. The revision is an
// optimistic concurrency guard, not an authorization token. Review must be a
// separate explicit action, never an incidental consequence of editing.
func changeTrustedNetworkRule(ctx context.Context, c *catalogue, expected, action string, rule trustedNetworkRule) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		p, e := readTrustedNetworkPolicy(ctx, tx)
		if e != nil {
			return e
		}
		if expected != p.revision() {
			return errTrustedNetworkChanged
		}
		if action == "remove" {
			if !slices.ContainsFunc(p.Rules, func(r trustedNetworkRule) bool { return r.ID == rule.ID }) {
				return errTrustedNetworkChanged
			}
			_, e = tx.ExecContext(ctx, `DELETE FROM trusted_network_rules WHERE rule_id=?`, rule.ID)
			return e
		}
		rule, e = normalizeTrustedNetworkRule(rule)
		if e != nil {
			return e
		}
		if slices.ContainsFunc(p.Rules, func(r trustedNetworkRule) bool {
			return r.ID != rule.ID && r.CIDR == rule.CIDR && r.Host == rule.Host && r.Ports == rule.Ports
		}) {
			return errTrustedNetworkRule
		}
		switch action {
		case "add":
			if rule.ID != "" || len(p.Rules) >= maxTrustedNetworkRules {
				return errTrustedNetworkRule
			}
			rule.ID, e = rssRandom(16)
			if e != nil {
				return errCatalogue
			}
			_, e = tx.ExecContext(ctx, `INSERT INTO trusted_network_rules(rule_id,name,cidr,hostname,ports,enabled) VALUES(?,?,?,?,?,?)`, rule.ID, rule.Name, rule.CIDR, rule.Host, rule.Ports, rule.Enabled)
		case "edit":
			if !slices.ContainsFunc(p.Rules, func(r trustedNetworkRule) bool { return r.ID == rule.ID }) {
				return errTrustedNetworkChanged
			}
			_, e = tx.ExecContext(ctx, `UPDATE trusted_network_rules SET name=?,cidr=?,hostname=?,ports=?,enabled=? WHERE rule_id=?`, rule.Name, rule.CIDR, rule.Host, rule.Ports, rule.Enabled, rule.ID)
		default:
			return errTrustedNetworkRule
		}
		return e
	})
}

func reviewTrustedNetworkPolicy(ctx context.Context, c *catalogue, expected string) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		p, e := readTrustedNetworkPolicy(ctx, tx)
		if e != nil {
			return e
		}
		if expected != p.revision() || !p.ReviewRequired {
			return errTrustedNetworkChanged
		}
		_, e = tx.ExecContext(ctx, `UPDATE archive SET network_review_required=0 WHERE singleton=1`)
		return e
	})
}
