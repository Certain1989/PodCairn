package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
)

// Do not guess which of several publisher variants represents the desired
// edition. A single distinct audio alternative is explicit enough to try
// before any edition has been archived. Duplicate declarations are benign.
func uniqueAudioAlternate(item RSSItem, base string) (string, int64, error) {
	if item.AlternateOverflow || item.AlternateJSON == "" {
		return "", 0, nil
	}
	var variants []RSSEnclosure
	if json.Unmarshal([]byte(item.AlternateJSON), &variants) != nil || len(variants) > 64 {
		return "", 0, errXMLBounds
	}
	var loc string
	var size int64
	for _, v := range variants {
		typ, _, e := mime.ParseMediaType(v.Type)
		if e != nil || !strings.HasPrefix(typ, "audio/") || isWavPackCorrection(typ) {
			continue
		}
		candidate := companionURL(base, v.URL)
		if candidate == "" || candidate == item.Enclosure.URL {
			continue
		}
		ep, e := observe(RSSItem{Enclosure: v})
		if e != nil {
			continue
		}
		if loc != "" && (loc != candidate || size != ep.EnclosureLength) {
			return "", 0, nil
		}
		loc, size = candidate, ep.EnclosureLength
	}
	return loc, size, nil
}
func recordAudioAlternate(ctx context.Context, tx feedMutationQuery, episode string, source, generation int64, base string, item RSSItem) error {
	loc, size, e := uniqueAudioAlternate(item, base)
	if e != nil {
		return e
	}
	if loc == "" {
		_, e = tx.ExecContext(ctx, `DELETE FROM audio_alternates WHERE episode_id=?`, episode)
		return e
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO audio_alternates(episode_id,source_generation,generation,locator,advisory_length) VALUES(?,?,?,?,?) ON CONFLICT(episode_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,locator=excluded.locator,advisory_length=excluded.advisory_length`, episode, source, generation, loc, size)
	return e
}
func loadAudioAlternate(ctx context.Context, q catalogueQuery, j *catalogueJob) error {
	e := q.QueryRowContext(ctx, `SELECT locator,advisory_length FROM audio_alternates WHERE episode_id=? AND source_generation=? AND generation=?`, j.id, j.source, j.generation).Scan(&j.alternate, &j.alternateLength)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	return e
}
func alternateEligibleError(e error) bool {
	var failure *mediaHTTPFailure
	if errors.As(e, &failure) {
		// Respect throttling, explicit retry deadlines, and authentication
		// failures. Do not try another URL to circumvent publisher access policy.
		return failure.retryAt.IsZero() && (failure.status == http.StatusNotFound || failure.status == http.StatusGone || failure.status >= 500 && failure.status <= 599)
	}
	return errors.Is(e, errOutboundFetch) || errors.Is(e, errBodyRead) || errors.Is(e, errBodyLimit) || errors.Is(e, errMediaHeld)
}
func additionalMediaAttempt(client HTTPClient) bool {
	switch c := client.(type) {
	case *checkedClient:
		return c.budget == nil || c.budget.attempt()
	case *testableContextClient:
		return c.budget == nil || c.budget.attempt()
	}
	return true
}
