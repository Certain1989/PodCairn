package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Publishers replace the audio of a published episode, for a correction or
// only for other advertising. The archived recording always stays. A lasting
// new address of the same host is noted once per episode; nothing is fetched
// until the operator asks for it.
const (
	audioChangeObserved  = "observed"  // new address, not yet confirmed by a later check
	audioChangeOpen      = "open"      // confirmed; the operator can decide
	audioChangeKept      = "kept"      // the operator keeps this version too
	audioChangeDismissed = "dismissed" // the operator keeps only the original
	audioChangeSettled   = "settled"   // nothing to decide, such as a move to another host
)

// Addresses that change with every feed never last this long.
const audioChangeConfirmation = 24 * time.Hour

var hostSegment = regexp.MustCompile(`^([a-z0-9-]+\.)+[a-z]{2,}$`)

// audioAddress reduces an address to the host and path that identify a file.
// Query values are tokens or tracking, and a tracking service that is put in
// front carries the publisher's own host and path within its path.
func audioAddress(raw string) (host, path string) {
	u, e := url.Parse(raw)
	if e != nil {
		return "", raw
	}
	host, path = strings.ToLower(u.Hostname()), strings.Trim(u.EscapedPath(), "/")
	segments := strings.Split(path, "/")
	for i := len(segments) - 2; i >= 0; i-- {
		if v := strings.ToLower(segments[i]); hostSegment.MatchString(v) {
			return v, strings.Join(segments[i+1:], "/")
		}
	}
	return host, path
}

type audioChange struct {
	locator, state         string
	seen, changes          int64
	first                  sql.NullInt64
	previousLength, length int64
	described              bool
}

const audioChangeColumns = `locator,state,seen_at,first_at,changes,coalesce(previous_length,0),coalesce(length,0),described`

func (v *audioChange) fields() []any {
	return []any{&v.locator, &v.state, &v.seen, &v.first, &v.changes, &v.previousLength, &v.length, &v.described}
}

// next tells what a feed's current address means for the known state. The
// second result is false when nothing needs to be stored.
func (v audioChange) next(archived string, ep EpisodeEntry, now time.Time) (audioChange, bool) {
	if v.locator == ep.EnclosureURL || slices.Contains(ep.editions, v.locator) {
		return v, false
	}
	host, path := audioAddress(ep.EnclosureURL)
	oldHost, oldPath := audioAddress(v.locator)
	if host == oldHost && path == oldPath {
		return v, false
	}
	if v.state != audioChangeObserved {
		v.previousLength, v.described = v.length, false
	}
	v.locator, v.length, v.seen = ep.EnclosureURL, max(ep.EnclosureLength, 0), now.UnixMilli()
	archivedHost, archivedPath := audioAddress(archived)
	if host != oldHost || host == archivedHost && path == archivedPath {
		v.state = audioChangeSettled
	} else {
		v.state = audioChangeObserved
	}
	return v, true
}

// observeAudioChange records the address a feed gives for an archived episode
// that carries a GUID. It reports whether the item is certainly the same
// episode with other audio, so that a new length is no identity conflict.
func observeAudioChange(ctx context.Context, tx feedMutationQuery, podcast string, m matchedEpisode, ep EpisodeEntry, now time.Time) (bool, error) {
	first := m.firstPublished.Time()
	if m.phase != "archived" || m.confirmed || m.kind == "guidless" || ep.IdentityKind != "guid" || m.currentLocator == "" || !validNewLocator(ep.EnclosureURL) || first.IsZero() || !first.Equal(ep.PubDate) {
		return false, nil
	}
	moved := m.currentLocator != ep.EnclosureURL
	same := moved && m.firstTitle != "" && m.firstTitle == ep.Title
	var v audioChange
	e := scanCatalogueRow(ctx, tx, `SELECT `+audioChangeColumns+` FROM audio_changes WHERE episode_id=?`, []any{m.id}, v.fields()...)
	known := e == nil
	if errors.Is(e, sql.ErrNoRows) {
		if !moved {
			return false, nil
		}
		v, e = audioChange{locator: m.currentLocator, state: audioChangeSettled, length: m.length}, nil
	}
	if e != nil {
		return false, e
	}
	next, changed := v.next(m.currentLocator, ep, now)
	if !changed && (next.state != audioChangeObserved || next.described) {
		return same, nil
	}
	if next.state == audioChangeObserved && !next.described {
		var title, description string
		if e = scanCatalogueRow(ctx, tx, `SELECT `+publisherDisplayTitleSQL+`,`+publisherDisplayDescriptionSQL+` FROM episodes e WHERE e.episode_id=?`, []any{m.id}, &title, &description); e != nil {
			return false, e
		}
		next.described = title != ep.Title || description != ep.Description
		changed = changed || next.described
	}
	if !changed {
		return same, nil
	}
	if known {
		_, e = tx.ExecContext(ctx, `UPDATE audio_changes SET locator=?,state=?,seen_at=?,previous_length=?,length=?,described=? WHERE episode_id=?`, next.locator, next.state, next.seen, dbPositive(next.previousLength), dbPositive(next.length), next.described, m.id)
	} else {
		_, e = tx.ExecContext(ctx, `INSERT INTO audio_changes(episode_id,podcast_id,locator,state,seen_at,previous_length,length,described) VALUES(?,?,?,?,?,?,?,?)`, m.id, podcast, next.locator, next.state, next.seen, dbPositive(next.previousLength), dbPositive(next.length), next.described)
	}
	return same, e
}

// confirmAudioChanges follows a successful feed check. An address first seen
// a day ago and still current is a real change.
func confirmAudioChanges(ctx context.Context, c *catalogue, podcast string, now time.Time) error {
	const where = ` WHERE podcast_id=? AND state='observed' AND seen_at<=? AND EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=audio_changes.episode_id AND e.availability='present')`
	limit := now.Add(-audioChangeConfirmation).UnixMilli()
	var due bool
	if e := c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audio_changes`+where+`)`, podcast, limit).Scan(&due)
	}); e != nil || !due {
		return e
	}
	return c.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `UPDATE audio_changes SET state='open',changes=min(changes+1,1000000000),first_at=coalesce(first_at,seen_at),confirmed_at=?`+where, now.UnixMilli(), podcast, limit)
		return e
	})
}

// audioChoice names one noted change by its episode and what stands for the
// new address and for how often the audio has changed by then. A time would not
// do, because clocks are corrected.
type audioChoice struct{ episode, version string }

func newAudioChoice(episode, locator string, changes int64) audioChoice {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d %s", changes, locator))
	return audioChoice{episode, hex.EncodeToString(sum[:16])}
}

func (v audioChoice) String() string { return v.episode + "." + v.version }

func parseAudioChoice(v string) (audioChoice, bool) {
	episode, version, ok := strings.Cut(v, ".")
	return audioChoice{episode, version}, ok && validRootBinding(episode) && validRootBinding(version)
}

// openAudioChanges counts the open notes of a podcast. The second result
// stands for exactly these.
func openAudioChanges(ctx context.Context, q catalogueQuery, podcast string) (n int, all string, e error) {
	rows, e := q.QueryContext(ctx, `SELECT episode_id,locator,changes FROM audio_changes WHERE podcast_id=? AND state='open' ORDER BY episode_id`, podcast)
	if e != nil {
		return 0, "", e
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var episode, locator string
		var changes int64
		if e = rows.Scan(&episode, &locator, &changes); e != nil {
			return 0, "", e
		}
		io.WriteString(h, newAudioChoice(episode, locator, changes).String()+"\n")
		n++
	}
	return n, hex.EncodeToString(h.Sum(nil)[:16]), rows.Err()
}

// decideAudioChanges applies the operator's choice to open notes. It needs no
// podcast lock: keeping only queues a further recording. Each choice names the
// change the operator saw; one that was replaced meanwhile refuses them all.
// Without choices, all open notes are dismissed, if they are still those that
// the operator saw.
func decideAudioChanges(ctx context.Context, c *catalogue, podcast string, choices []audioChoice, all string, keep bool) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		m, e := managementMeta(ctx, tx, podcast)
		if e != nil {
			return e
		}
		if m.Deleting {
			return errSettings
		}
		if len(choices) == 0 {
			if keep {
				return errSettings // every version is a complete further recording
			}
			_, open, e := openAudioChanges(ctx, tx, podcast)
			if e != nil {
				return e
			}
			if open != all {
				return errStaleSettings
			}
			_, e = tx.ExecContext(ctx, `UPDATE audio_changes SET state='dismissed' WHERE podcast_id=? AND state='open'`, podcast)
			return e
		}
		// Keeping stays possible after an earlier "only the original".
		state, from := audioChangeDismissed, `state='open'`
		if keep {
			state, from = audioChangeKept, `state IN ('open','dismissed')`
		}
		for _, choice := range choices {
			episode := choice.episode
			if !validRootBinding(episode) {
				return errSettings
			}
			var locator string
			var changes int64
			e = tx.QueryRowContext(ctx, `SELECT locator,changes FROM audio_changes WHERE podcast_id=? AND episode_id=? AND `+from, podcast, episode).Scan(&locator, &changes)
			if errors.Is(e, sql.ErrNoRows) || e == nil && newAudioChoice(episode, locator, changes) != choice {
				return errStaleSettings
			}
			if e != nil {
				return e
			}
			if e = exactlyOne(tx.ExecContext(ctx, `UPDATE audio_changes SET state=? WHERE podcast_id=? AND episode_id=?`, state, podcast, episode)); e != nil {
				return e
			}
			if !keep {
				continue
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO supplement_roles(podcast_id,episode_key,role,position,locator,attributes) SELECT c.podcast_id,c.episode_id,'replacement',(SELECT coalesce(max(position)+1,0) FROM supplement_roles r WHERE r.podcast_id=c.podcast_id AND r.episode_key=c.episode_id AND r.role='replacement'),c.locator,'{}' FROM audio_changes c WHERE c.episode_id=? AND NOT EXISTS(SELECT 1 FROM supplement_roles r WHERE r.podcast_id=c.podcast_id AND r.episode_key=c.episode_id AND r.role='replacement' AND r.locator=c.locator)`, episode); e != nil {
				return e
			}
		}
		if !keep {
			return nil
		}
		return declareKnownVersions(ctx, tx, podcast, replacementRole)
	})
}
