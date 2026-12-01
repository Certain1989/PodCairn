package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"
)

// A bounded compact witness, not a second store of publisher URLs. Keep
// unresolved witnesses across withdrawal; clear only the exact declaration
// re-observed in the same corroborated episode and source. If the evidence
// budget itself is exhausted, retain an explicit unscoped incompleteness hold.
const maxCompanionOverflowEvidence = 4096

func companionFingerprint(d companionDeclaration) string {
	raw, _ := json.Marshal(d)
	// Relative URLs and inline chapter documents depend on the effective base.
	prefix := "r:"
	if u, e := url.Parse(d.URL); e == nil && u.IsAbs() && d.Inline == "" {
		prefix = "a:"
	}
	return prefix + catalogueDigest(raw)
}

func companionOverflowKey(value, base string) (string, string, error) {
	if len(value) != 66 || strings.IndexFunc(value[2:], func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') }) >= 0 {
		return "", "", errXMLBounds
	}
	switch value[:2] {
	case "a:":
		return value[2:], "", nil
	case "r:":
		return value[2:], catalogueDigest([]byte(base)), nil
	default:
		return "", "", errXMLBounds
	}
}

func reconcileCompanionOverflow(ctx context.Context, tx *sql.Tx, podcast, episode string, source int64, base string, retained []companionDeclaration, omitted []string, corroborated bool) error {
	if len(omitted) > maxCompanionOverflowEvidence {
		return errXMLBounds
	}
	// Do not infer identity resolution from a locator alone after a conflict.
	// recordEpisodeCompanions is reached only for a matched singleton; delay
	// clearing witnesses while its identity is still disputed.
	var mayResolve bool
	if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_overflow WHERE podcast_id=?1 AND episode_id=?2 AND source_generation=?3) AND (?4 OR NOT EXISTS(SELECT 1 FROM observations WHERE podcast_id=?1 AND episode_id=?2 AND kind='conflict'))`, podcast, episode, source, corroborated).Scan(&mayResolve); e != nil {
		return e
	}
	if mayResolve {
		for _, d := range retained {
			fingerprint, key, e := companionOverflowKey(companionFingerprint(d), base)
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `DELETE FROM companion_overflow WHERE podcast_id=? AND episode_id=? AND source_generation=? AND fingerprint=? AND base_key=?`, podcast, episode, source, fingerprint, key); e != nil {
				return e
			}
		}
	}
	if len(omitted) == 0 {
		return nil
	}
	var count int
	if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM companion_overflow WHERE podcast_id=?`, podcast).Scan(&count); e != nil {
		return e
	}
	for _, value := range omitted {
		fingerprint, key, e := companionOverflowKey(value, base)
		if e != nil {
			return e
		}
		if count >= maxCompanionOverflowEvidence {
			var exists bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_overflow WHERE podcast_id=? AND episode_id=? AND source_generation=? AND fingerprint=? AND base_key=?)`, podcast, episode, source, fingerprint, key).Scan(&exists); e != nil {
				return e
			}
			if !exists {
				return markCompanionLimit(ctx, tx, podcast)
			}
			continue
		}
		result, e := tx.ExecContext(ctx, `INSERT INTO companion_overflow VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, podcast, episode, source, fingerprint, key)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		count += int(n)
	}
	return nil
}
