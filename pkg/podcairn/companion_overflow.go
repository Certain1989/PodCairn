package podcairn

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
)

// A bounded per-observation witness, not a second store of publisher URLs.
// Keep unresolved witnesses across withdrawal; clear only the exact declaration
// re-observed in the same corroborated episode and source. The accumulated
// catalogue is limited by actual storage admission, not this parser budget.
const maxCompanionOverflowEvidence = 4096

func companionFingerprint(d companionDeclaration) string {
	// Preserve the transport witness identity across presentation-role changes.
	d.Relation = ""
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

func reconcileCompanionOverflow(ctx context.Context, tx feedMutationQuery, podcast, episode string, source int64, base string, retained []companionDeclaration, omitted []string, corroborated bool) error {
	if len(omitted) > maxCompanionOverflowEvidence {
		return errXMLBounds
	}
	// Do not infer identity resolution from a locator alone after a conflict.
	// recordEpisodeCompanions is reached only for a matched singleton; delay
	// clearing witnesses while its identity is still disputed.
	var mayResolve bool
	// Only retained declarations can remove a witness. With none, no
	// history query is needed; omitted declarations are still retained below.
	if len(retained) != 0 {
		if e := scanCatalogueRow(ctx, tx, `SELECT EXISTS(SELECT 1 FROM companion_overflow WHERE podcast_id=?1 AND episode_id=?2 AND source_generation=?3) AND (?4 OR NOT EXISTS(SELECT 1 FROM observations WHERE podcast_id=?1 AND episode_id=?2 AND kind='conflict'))`, []any{podcast, episode, source, corroborated}, &mayResolve); e != nil {
			return e
		}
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
	for _, value := range omitted {
		fingerprint, key, e := companionOverflowKey(value, base)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO companion_overflow(podcast_id,episode_id,source_generation,fingerprint,base_key) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, podcast, episode, source, fingerprint, key); e != nil {
			return e
		}
	}
	return nil
}
