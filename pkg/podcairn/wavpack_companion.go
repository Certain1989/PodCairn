package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"mime"
)

const wavPackCorrectionMIME = "audio/x-wavpack-correction"
const wavPackCorrectionKind = "wavpack-correction"

func isWavPackCorrection(typ string) bool { return typ == wavPackCorrectionMIME }

// A typed correction source is supporting material, not another audio
// edition. Require an unambiguous publisher-declared WavPack base in the
// same accepted item. Do not construct a URL by changing a file suffix.
func recordWavPackCorrections(ctx context.Context, tx feedMutationQuery, batch *companionBatch, podcast, episode string, source, generation int64, base string, item RSSItem) error {
	if item.AlternateJSON == "" {
		return nil
	}
	var variants []RSSEnclosure
	if json.Unmarshal([]byte(item.AlternateJSON), &variants) != nil || len(variants) > 64 {
		return errXMLBounds
	}
	bases := map[string]bool{}
	invalidBase := false
	var corrections []companionDeclaration
	seen := map[string]bool{}
	for _, v := range append([]RSSEnclosure{item.Enclosure}, variants...) {
		typ, _, e := mime.ParseMediaType(v.Type)
		if e != nil {
			continue
		}
		loc := companionURL(base, v.URL)
		switch typ {
		case "audio/wavpack", "audio/x-wavpack":
			if loc != "" {
				bases[loc] = true
			} else {
				invalidBase = true
			}
		case wavPackCorrectionMIME:
			if !seen[v.URL] {
				corrections = append(corrections, companionDeclaration{Kind: wavPackCorrectionKind, URL: v.URL, MIME: wavPackCorrectionMIME})
				seen[v.URL] = true
			}
		}
	}
	if len(corrections) == 0 {
		return nil
	}
	var baseLocator string
	if len(bases) == 1 && !invalidBase && !item.AlternateOverflow {
		for v := range bases {
			baseLocator = v
		}
	}
	var retained []companionDeclaration
	var omitted []string
	for _, d := range corrections {
		loc := companionURL(base, d.URL)
		if baseLocator == "" || loc == "" || loc == baseLocator {
			omitted = append(omitted, companionFingerprint(d))
			continue
		}
		key := catalogueDigest([]byte("wavpack-correction\x00" + companionRecognitionKey(podcast, episode, d.Kind, loc, d.MIME, "", "") + "\x00" + baseLocator))
		a := companionAsset{podcast: podcast, episode: episode, kind: d.Kind, locator: loc, mime: d.MIME, source: source, generation: generation}
		if e := recordExternalDeclaration(ctx, tx, key, a, batch.hint); e != nil {
			return e
		}
		id, e := companionDeclarationID(ctx, tx, key)
		if e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO wavpack_correction_bindings(declaration_id,source_generation,base_locator) VALUES(?,?,?) ON CONFLICT DO NOTHING`, id, source, baseLocator); e != nil {
			return e
		}
		batch.locators[loc] = true
		batch.locators[baseLocator] = true
		retained = append(retained, d)
	}
	return reconcileCompanionOverflow(ctx, tx, podcast, episode, source, base, retained, omitted, batch.corroborated)
}

// The base proof is bound to the exact prepared acquisition digest and the
// actual primary or selected alternate locator, not a mutable later feed URL.
// A pending/held base cannot satisfy a retained correction. A different
// replacement digest cannot inherit the old proof.
func recordWavPackBaseProof(ctx context.Context, tx *sql.Tx, v acquisitionIntent, q qualifiedMedia, hash, envelope string) error {
	if envelope == "" {
		return nil
	}
	loc := q.selectedAlternate
	if loc == "" {
		if e := tx.QueryRowContext(ctx, `SELECT current_locator FROM episodes WHERE episode_id=? AND locator_source_generation=?`, v.episode, v.source).Scan(&loc); e != nil {
			return e
		}
	}
	if !validNewLocator(loc) {
		return errAcquisitionHeld
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO wavpack_base_proofs(episode_id,sha256,source_generation,locator,envelope) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, v.episode, hash, v.source, loc, envelope)
	return e
}

func recordWavPackCorrectionProof(ctx context.Context, tx *sql.Tx, id, envelope string) error {
	if envelope == "" {
		return errMediaHeld
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO wavpack_correction_proofs(asset_id,envelope) VALUES(?,?) ON CONFLICT DO NOTHING`, id, envelope)
	if e != nil {
		return e
	}
	var actual string
	if e = tx.QueryRowContext(ctx, `SELECT envelope FROM wavpack_correction_proofs WHERE asset_id=?`, id).Scan(&actual); e != nil {
		return e
	}
	if actual != envelope {
		return errMediaHeld
	}
	return nil
}

// Retention is independently valuable before the base arrives, but never
// report a complete pair on a locator-only association or mismatched block
// envelope. Old versions remain intact. Pair evidence is structural only.
func unmatchedWavPackCorrections(ctx context.Context, q catalogueQuery, podcast string) (int, error) {
	var n int
	e := q.QueryRowContext(ctx, `SELECT count(*)`+unmatchedWavPackFrom, podcast).Scan(&n)
	return n, e
}

const unmatchedWavPackFrom = ` FROM companion_declarations d WHERE d.podcast_id=?1 AND d.kind='wavpack-correction' AND d.current_id IS NOT NULL AND NOT EXISTS(
 SELECT 1 FROM wavpack_correction_bindings b JOIN companion_versions v ON v.declaration_id=b.declaration_id AND v.source_generation=b.source_generation AND v.asset_id=d.current_id
 JOIN wavpack_correction_proofs c ON c.asset_id=v.asset_id JOIN episodes ep ON ep.episode_id=d.episode_id
 JOIN wavpack_base_proofs p ON p.episode_id=ep.episode_id AND p.sha256=ep.final_sha256 AND p.source_generation=b.source_generation AND p.locator=b.base_locator AND p.envelope=c.envelope
 WHERE b.declaration_id=d.declaration_id AND b.source_generation=d.source_generation AND ep.phase='archived' AND ep.format='wv')`
