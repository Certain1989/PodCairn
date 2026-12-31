package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kinds of recorded problems, as the Problems page groups them. An
// acknowledgement covers single items of a kind, never the kind as such.
const (
	problemFeed      = "feed"         // the feed can't be read
	problemCover     = "cover"        // the cover can't be fetched
	problemEpisode   = "episode"      // an episode can't be downloaded
	problemHeld      = "held"         // an episode is held back
	problemFile      = "file"         // an archived episode file is not in order
	problemCoverFile = "cover-file"   // the archived cover is not in order
	problemExtra     = "extra"        // an extra can't be fetched
	problemExtraFile = "extra-file"   // an archived extra is not in order
	problemIdentity  = "identity"     // a feed entry fits more than one episode
	problemPublisher = "publisher"    // the feed as a whole doesn't fit the archive
	problemUnknown   = "unknown-file" // a file that PodCairn doesn't know
	problemRepair    = "repair"       // an unfinished repair
)

var problemKinds = []string{problemFeed, problemCover, problemEpisode, problemHeld, problemFile, problemCoverFile, problemExtra, problemExtraFile, problemIdentity, problemPublisher, problemUnknown, problemRepair}

// answerKinds are the problems for which the server's last answer is kept.
var answerKinds = []string{problemFeed, problemCover, problemEpisode, problemExtra}

// problemItem is one recorded problem with one thing. Not every item is a
// lasting problem already: rule names the incident it raises now, if any.
type problemItem struct {
	Kind, Subject, Cause string
	Episode              string
	rule                 string
	status               int       // the server's last answer, if there was one
	extra                string    // what kind of extra it is
	Acknowledged         time.Time // zero unless the operator acknowledged this
}

// Causes derived from an answer of the publisher's server.
const (
	causeRefused = "refused"      // 401 and 403
	causeGone    = "gone"         // 404 and 410
	causeServer  = "server-error" // 429 and 5xx
	causeBlocked = "blocked"      // PodCairn's own rules for addresses
	causeFailing = "failing"      // no answer, or an unusable one
	causeUnknown = ""             // the address changed; not tried since
)

func answerCause(status int) string {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return causeRefused
	case status == http.StatusNotFound || status == http.StatusGone:
		return causeGone
	case status == http.StatusTooManyRequests || status >= 500:
		return causeServer
	}
	return "http-" + strconv.Itoa(status)
}

// goneAnswerSQL holds for a thing that the publisher's server said it doesn't
// have. state is the column with the state of its failures.
func goneAnswerSQL(podcast, kind, subject, state string) string {
	return `(` + state + `!='blocked' AND EXISTS(SELECT 1 FROM server_answers ga WHERE ga.podcast_id=` + podcast + ` AND ga.kind='` + kind + `' AND ga.subject=` + subject + ` AND ga.status IN (404,410)))`
}

// neverOffered holds for the cover or an extra that the publisher no longer has.
// PodCairn asks again by itself and nobody can do more, so it is noted, but is
// no lasting problem and needs no acknowledgement.
func (i problemItem) neverOffered() bool {
	return i.Cause == causeGone && (i.Kind == problemExtra || i.Kind == problemCover)
}

// notOffered holds for a missing recording as well, once the operator has
// acknowledged it or tried it again. The archive is there for the audio.
func (i problemItem) notOffered() bool {
	return i.neverOffered() || i.Cause == causeGone && i.Kind == problemEpisode && !i.Acknowledged.IsZero()
}

func fetchCause(state string, status int) string {
	switch {
	case status != 0 && (state != "blocked" || answerCause(status) == causeRefused):
		return answerCause(status)
	case state == "blocked":
		return causeBlocked
	case state == "retry":
		return causeFailing
	}
	return causeUnknown
}

// causeToken bounds a recorded reason to what the catalogue accepts.
func causeToken(reason string) string {
	if len(reason) == 0 || len(reason) > 64 || strings.Trim(reason, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return "other"
	}
	return reason
}

func problemSubject(parts ...string) string {
	return catalogueDigest([]byte(strings.Join(parts, "\x00")))
}

type serverAnswer struct {
	status      int
	first, last time.Time
}

func readServerAnswers(ctx context.Context, q catalogueQuery, podcast string) (map[[2]string]serverAnswer, error) {
	rows, e := q.QueryContext(ctx, `SELECT kind,subject,status,first_at,last_at FROM server_answers WHERE podcast_id=?`, podcast)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	found := map[[2]string]serverAnswer{}
	for rows.Next() {
		var key [2]string
		var v serverAnswer
		var first, last int64
		if e = rows.Scan(&key[0], &key[1], &v.status, &first, &last); e != nil {
			return nil, e
		}
		v.first, v.last = time.UnixMilli(first).UTC(), time.UnixMilli(last).UTC()
		found[key] = v
	}
	return found, rows.Err()
}

// recordServerAnswer keeps what the server said about a failed request. fresh
// says that the thing worked before. Without an answer there is nothing to
// record, but a transfer that broke off began with an accepting one.
func recordServerAnswer(ctx context.Context, tx *sql.Tx, podcast, kind, subject string, cause error, fresh bool, now time.Time) error {
	var failure *mediaHTTPFailure
	if !errors.As(cause, &failure) || failure.status < 100 || failure.status > 599 {
		if !fresh && !errors.Is(cause, errBodyRead) {
			return nil
		}
		_, e := tx.ExecContext(ctx, `DELETE FROM server_answers WHERE podcast_id=? AND kind=? AND subject=?`, podcast, kind, subject)
		return e
	}
	var status int
	var last int64
	first := now.UnixMilli()
	e := tx.QueryRowContext(ctx, `SELECT status,min(first_at,?),last_at FROM server_answers WHERE podcast_id=? AND kind=? AND subject=?`, first, podcast, kind, subject).Scan(&status, &first, &last)
	if errors.Is(e, sql.ErrNoRows) || e == nil && (fresh || answerCause(status) != answerCause(failure.status)) {
		first, e = now.UnixMilli(), nil
	}
	if e != nil {
		return e
	}
	if gone := (problemItem{Kind: kind, Cause: answerCause(status)}); gone.neverOffered() && !fresh && answerCause(failure.status) == causeServer {
		return nil // a fault of the server says nothing new about what it doesn't have
	}
	if (kind == problemCover || kind == problemExtra) && !fresh && answerCause(status) == causeRefused && answerCause(failure.status) != causeRefused && now.Sub(time.UnixMilli(last)).Abs() < accessCheckInterval {
		return nil // some servers answer in turn, and that is one problem
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO server_answers(podcast_id,kind,subject,status,first_at,last_at) VALUES(?,?,?,?,?,?) ON CONFLICT(podcast_id,kind,subject) DO UPDATE SET status=excluded.status,first_at=excluded.first_at,last_at=excluded.last_at`, podcast, kind, subject, failure.status, first, now.UnixMilli())
	return e
}

// readProblemItems lists every recorded problem of a podcast that can be
// acknowledged. What stops a podcast altogether, such as an interrupted
// deletion, is not among them, nor are choices, which have their own answers.
// Only sparse failure records are read, never the healthy history.
func readProblemItems(ctx context.Context, q catalogueQuery, id string, now time.Time) ([]problemItem, error) {
	answers, e := readServerAnswers(ctx, q, id)
	if e != nil {
		return nil, e
	}
	var items []problemItem
	add := func(v problemItem) {
		if answer, ok := answers[[2]string{v.Kind, v.Subject}]; ok {
			v.status = answer.status
		}
		if slices.Contains(answerKinds, v.Kind) {
			v.Cause = fetchCause(v.Cause, v.status)
		} else {
			v.Cause = causeToken(v.Cause)
		}
		if v.neverOffered() {
			v.rule = ""
		}
		items = append(items, v)
	}
	scan := func(kind, query string, args ...any) error {
		rows, e := q.QueryContext(ctx, query, append([]any{id}, args...)...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			v := problemItem{Kind: kind}
			if e = rows.Scan(&v.Subject, &v.Cause, &v.Episode, &v.rule); e != nil {
				return e
			}
			if kind == problemPublisher || kind == problemUnknown {
				v.Subject = problemSubject(v.Subject) // may hold an address or a name
			}
			add(v)
		}
		return rows.Err()
	}
	sustained := now.Add(-notificationSustained).UnixMilli()
	const lasting = `(%s_failure_state='blocked' OR %[1]s_failure_state='retry' AND %[1]s_failures>=2 AND %[1]s_failed_at<=?2)`
	for _, v := range []struct {
		kind, query string
		args        []any
	}{
		{problemFeed, `SELECT '',feed_failure_state,'',CASE WHEN ` + fmt.Sprintf(lasting, "feed") + ` THEN 'feed' ELSE '' END FROM podcasts WHERE podcast_id=?1 AND feed_failures>0`, []any{sustained}},
		{problemCover, `SELECT '',cover_failure_state,'',CASE WHEN ` + fmt.Sprintf(lasting, "cover") + ` THEN 'cover' ELSE '' END FROM podcasts WHERE podcast_id=?1 AND cover_failures>0 AND image_url!=''`, []any{sustained}},
		{problemEpisode, `SELECT e.episode_id,e.acquisition_failure_state,e.episode_id,CASE WHEN e.phase='pending' AND ` + failingEpisodeSQL + ` THEN 'media' ELSE '' END FROM episodes e INDEXED BY notification_media_failure JOIN podcasts p ON p.podcast_id=e.podcast_id WHERE e.podcast_id=?1 AND e.acquisition_failures>0 AND e.phase IN ('pending','acquiring','prepared')`, []any{sustained}},
		{problemHeld, `SELECT episode_id,coalesce(error_code,''),episode_id,CASE WHEN error_code IN ('identity-conflict','identity-uncertain') THEN 'identity' WHEN error_code='stale-generation' THEN '' ELSE 'media' END FROM episodes INDEXED BY notification_held_episode WHERE podcast_id=?1 AND phase='held'`, nil},
		{problemFile, `SELECT episode_id,verification_status,episode_id,'integrity' FROM episodes INDEXED BY notification_audio_damage WHERE podcast_id=?1 AND phase='archived' AND verification_status IN ('missing','mismatch','unreadable')
 UNION ALL SELECT episode_id,verification_status,episode_id,'' FROM episodes INDEXED BY notification_audio_unknown WHERE podcast_id=?1 AND phase='archived' AND verification_status NOT IN ('verified','missing','mismatch','unreadable') AND verification_status IN ('ambiguous','unstable')`, nil},
		{problemCoverFile, `SELECT '',verification_status,'',CASE WHEN verification_status IN ('missing','mismatch','unreadable') THEN 'integrity' ELSE '' END FROM artwork_evidence WHERE podcast_id=?1 AND verification_status!='verified'`, nil},
		{problemExtraFile, `SELECT v.asset_id,v.status,coalesce(a.episode_id,''),'integrity' FROM companion_verifications v INDEXED BY companion_operational_fault CROSS JOIN companion_assets a ON a.asset_id=v.asset_id WHERE v.status!='verified' AND a.podcast_id=?1
 UNION ALL SELECT v.asset_id,v.status,coalesce(a.episode_id,''),'integrity' FROM companion_file_observations v INDEXED BY companion_file_operational_fault CROSS JOIN companion_assets a ON a.asset_id=v.asset_id WHERE v.status!='verified' AND a.podcast_id=?1`, nil},
		{problemIdentity, `SELECT fingerprint,reason,coalesce(episode_id,''),CASE kind WHEN 'conflict' THEN 'identity' ELSE '' END FROM observations WHERE podcast_id=?1 AND kind IN ('conflict','unresolved') AND reason!='` + damagedEntryReason + `'
 UNION ALL SELECT identity_sha256,'overflow','','identity' FROM identity_overflow WHERE podcast_id=?1`, nil},
		{problemPublisher, `SELECT 'deferral '||kind||' '||value,'deferral-'||reason,'','identity' FROM publisher_deferrals WHERE podcast_id=?1
 UNION ALL SELECT 'relocation','relocation-'||h.status,'','identity' FROM publisher_relocation_hints h JOIN podcasts p ON p.podcast_id=h.podcast_id WHERE h.podcast_id=?1 AND h.source_generation=p.source_generation AND h.generation=p.generation AND h.status!='temporary'
 UNION ALL SELECT 'feed-limit','feed-limit','','identity' FROM feed_capacity_limits WHERE podcast_id=?1
 UNION ALL SELECT 'media-context',reason,'','identity' FROM media_context_restrictions WHERE podcast_id=?1
 UNION ALL SELECT 'extras-limit','extras-limit','','identity' FROM companion_limits WHERE podcast_id=?1
 UNION ALL SELECT 'extras-omitted '||episode_id||' '||fingerprint||' '||base_key,'extras-omitted',episode_id,'identity' FROM companion_overflow WHERE podcast_id=?1
 UNION ALL SELECT 'extras-deferred '||recognition_key,'extras-deferred',coalesce(episode_id,''),'identity' FROM companion_declarations INDEXED BY notification_companion_deferred WHERE podcast_id=?1 AND migration_deferred=1`, nil},
		{problemUnknown, `SELECT 'claim '||claim_key,reason,'','' FROM path_claims WHERE podcast_id=?1 AND reason IN ('unknown','ambiguous') UNION ALL SELECT 'alias '||exact_name,reason,'','' FROM path_aliases WHERE podcast_id=?1 AND reason='nonportable-name'`, nil},
		{problemRepair, `SELECT i.txn_id,CASE WHEN i.held_reason IS NULL THEN 'preview' ELSE i.held_reason END,i.episode_id,CASE WHEN i.held_reason IS NULL THEN '' ELSE 'repair' END FROM intents i CROSS JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?1 AND (i.held_reason IS NOT NULL AND i.held_reason NOT IN ` + mediaProtectionStatesSQL + ` OR i.held_reason IS NULL AND i.phase='repair_preview')
 UNION ALL SELECT r.txn_id,CASE WHEN r.held=1 THEN 'held' ELSE 'pending' END,coalesce(a.episode_id,''),CASE WHEN r.held=1 THEN 'repair' ELSE '' END FROM companion_file_repairs r JOIN companion_assets a ON a.asset_id=r.asset_id WHERE r.podcast_id=?1
 UNION ALL SELECT i.declaration_id,'restored',coalesce(d.episode_id,''),'' FROM companion_file_intents i JOIN companion_declarations d ON d.declaration_id=i.declaration_id WHERE i.podcast_id=?1 AND i.restored=1
 UNION ALL SELECT pr.episode_id,'restored',pr.episode_id,'' FROM protected_promotions pr JOIN episodes e ON e.episode_id=pr.episode_id WHERE e.podcast_id=?1 AND pr.restored=1`, nil},
	} {
		if e = scan(v.kind, v.query, v.args...); e != nil {
			return nil, e
		}
	}
	extras, e := failingCompanions(ctx, q, id, now)
	if e != nil {
		return nil, e
	}
	for _, v := range extras {
		if v.skipped || v.settled {
			continue
		}
		item := problemItem{Kind: problemExtra, Subject: v.id, Cause: v.state, Episode: v.episode, extra: v.kind}
		if v.active {
			item.rule = "companion"
		}
		add(item)
	}
	return items, nil
}

// knownProblems are the items of a podcast that has acknowledged ones.
type knownProblems struct {
	items []problemItem
	stale []problemItem // acknowledged, but solved or different by now
}

// readKnownProblems is nil for the usual podcast without acknowledgements.
func readKnownProblems(ctx context.Context, q catalogueQuery, id string, now time.Time) (*knownProblems, error) {
	acknowledged, e := readAcknowledgements(ctx, q, id)
	if e != nil || len(acknowledged) == 0 {
		return nil, e
	}
	v := &knownProblems{}
	if v.items, e = readProblemItems(ctx, q, id, now); e != nil {
		return nil, e
	}
	matchAcknowledgements(v, acknowledged)
	// While PodCairn tries an episode again, it is briefly neither held nor
	// failing. Only an archived or skipped one is settled.
	open := v.stale[:0]
	for _, item := range v.stale {
		if item.rule == "" && (item.Kind == problemEpisode || item.Kind == problemHeld) {
			var settled bool
			if e = q.QueryRowContext(ctx, `SELECT coalesce((SELECT phase IN ('archived','skipped') FROM episodes WHERE podcast_id=? AND episode_id=?),1)`, id, item.Subject).Scan(&settled); e != nil {
				return nil, e
			}
			if !settled {
				continue
			}
		}
		open = append(open, item)
	}
	v.stale = open
	return v, nil
}

func readAcknowledgements(ctx context.Context, q catalogueQuery, id string) ([]problemItem, error) {
	rows, e := q.QueryContext(ctx, `SELECT kind,subject,cause,acknowledged_at FROM acknowledged_problems WHERE podcast_id=?`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var found []problemItem
	for rows.Next() {
		var v problemItem
		var at int64
		if e = rows.Scan(&v.Kind, &v.Subject, &v.Cause, &at); e != nil {
			return nil, e
		}
		v.Acknowledged = time.UnixMilli(at).UTC()
		found = append(found, v)
	}
	return found, rows.Err()
}

// covers reports whether an acknowledgement of one cause holds for the present
// one as well. A server that fails answers differently from one attempt to the
// next, and the thing stays unavailable all the same. Only refused access and an
// address that PodCairn may not use are news, because the operator can act on
// them. A cause that is not known at the moment changes nothing.
func (a problemItem) covers(cause string) bool {
	if a.Cause == cause || cause == causeUnknown {
		return true
	}
	return slices.Contains(answerKinds, a.Kind) && cause != causeRefused && cause != causeBlocked
}

// matchAcknowledgements marks the items that were acknowledged.
func matchAcknowledgements(v *knownProblems, acknowledged []problemItem) {
	index := make(map[[2]string]int, len(v.items))
	for i, item := range v.items {
		index[[2]string{item.Kind, item.Subject}] = i
	}
	extras := map[[2]string][]problemItem{}
	for _, a := range acknowledged {
		i, ok := index[[2]string{a.Kind, a.Subject}]
		if ok && (v.items[i].neverOffered() || a.covers(v.items[i].Cause)) {
			// What isn't offered needs none now, but may again after another answer.
			if !v.items[i].neverOffered() {
				v.items[i].Acknowledged = a.Acknowledged
			}
			if a.Kind == problemExtra {
				key := [2]string{v.items[i].Episode, v.items[i].extra}
				extras[key] = append(extras[key], a)
			}
			continue
		}
		if ok {
			a.rule = "changed"
		}
		v.stale = append(v.stale, a)
	}
	// Some feeds give an extra a new address at every check, and each address
	// is an item of its own. The same extra of the same episode stays known.
	for i, item := range v.items {
		if item.Kind != problemExtra || item.neverOffered() || !item.Acknowledged.IsZero() {
			continue
		}
		for _, a := range extras[[2]string{item.Episode, item.extra}] {
			if a.covers(item.Cause) {
				v.items[i].Acknowledged = a.Acknowledged
			}
		}
	}
}

func (v *knownProblems) count(match func(problemItem) bool) (n int) {
	for _, item := range v.items {
		if match(item) {
			n++
		}
	}
	return n
}

// remaining is the evidence of a rule without what was acknowledged. An
// incident with nothing left is withdrawn silently: nothing has recovered.
func (v *knownProblems) remaining(rule string, o notificationObservation) notificationObservation {
	if v != nil && o.state == "uncertain" {
		// Known, but not certain at the moment: its end is no news either.
		kind := incidentKinds[rule]
		if rule == "feed" {
			kind = problemFeed
		}
		of := func(known bool) int {
			return v.count(func(i problemItem) bool {
				return i.Kind == kind && !i.neverOffered() && i.Acknowledged.IsZero() != known
			})
		}
		if of(true) > 0 && of(false) == 0 {
			return notificationSuppressed
		}
	}
	if v == nil || o.state != "active" {
		return o
	}
	known := v.count(func(i problemItem) bool { return i.rule == rule && !i.Acknowledged.IsZero() })
	if known == 0 {
		return o
	}
	open := v.count(func(i problemItem) bool { return i.rule == rule && i.Acknowledged.IsZero() })
	o.count = int64(open) + max(0, o.count-int64(known+open))
	if o.count == 0 {
		return notificationSuppressed
	}
	if rule == "media" && v.count(func(i problemItem) bool { return i.rule == rule && i.Kind == problemHeld && i.Acknowledged.IsZero() }) == 0 {
		o.severity = 1
	}
	return o
}

// pruneProblemRecords removes acknowledgements that no longer fit, and answers
// about what works again. Without a transaction it only reports whether there
// is any, so that an idle archive is not written to.
func pruneProblemRecords(ctx context.Context, q catalogueQuery, tx *sql.Tx, id string, now time.Time) (bool, error) {
	var acknowledged, answers bool
	if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM acknowledged_problems WHERE podcast_id=?1),EXISTS(SELECT 1 FROM server_answers WHERE podcast_id=?1)`, id).Scan(&acknowledged, &answers); e != nil || !acknowledged && !answers {
		return false, e
	}
	stale := false
	if acknowledged {
		v, e := readKnownProblems(ctx, q, id, now)
		if e != nil {
			return false, e
		}
		stale = v != nil && len(v.stale) > 0
		if tx != nil && stale {
			if e = acknowledgementTimes.keep(ctx, tx, id); e != nil {
				return false, e
			}
			for _, item := range v.stale {
				if _, e = tx.ExecContext(ctx, `DELETE FROM acknowledged_problems WHERE podcast_id=? AND kind=? AND subject=?`, id, item.Kind, item.Subject); e != nil {
					return false, e
				}
			}
		}
	}
	if answers {
		const settled = ` FROM server_answers WHERE podcast_id=?1 AND CASE kind
 WHEN 'feed' THEN EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=?1 AND feed_failures=0)
 WHEN 'cover' THEN EXISTS(SELECT 1 FROM podcasts WHERE podcast_id=?1 AND cover_failures=0)
 WHEN 'episode' THEN NOT EXISTS(SELECT 1 FROM episodes e WHERE e.episode_id=subject AND e.podcast_id=?1 AND e.phase NOT IN ('archived','skipped'))
 ELSE NOT EXISTS(SELECT 1 FROM companion_assets a WHERE a.asset_id=subject AND a.podcast_id=?1 AND a.state='pending' AND a.failures>0) AND NOT EXISTS(SELECT 1 FROM companion_declarations d WHERE d.declaration_id=subject AND d.podcast_id=?1 AND d.failures>0) END`
		var any bool
		if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+settled+`)`, id).Scan(&any); e != nil {
			return false, e
		}
		if any && tx != nil {
			if _, e := tx.ExecContext(ctx, `DELETE`+settled, id); e != nil {
				return false, e
			}
		}
		stale = stale || any
	}
	return stale, nil
}

// Access that has probably ended: the server has refused the feed for days,
// without a single success. Asking it every hour then helps nobody.
const (
	accessRefusedLimit  = 3 * 24 * time.Hour
	accessCheckInterval = 24 * time.Hour
)

// endedAccessSQL needs podcast_id in the given column, and the limit and the
// current time in milliseconds.
func endedAccessSQL(podcast, limit, now string) string {
	return `EXISTS(SELECT 1 FROM server_answers fa JOIN podcasts fp ON fp.podcast_id=fa.podcast_id WHERE fa.podcast_id=` + podcast + ` AND fa.kind='feed' AND fa.subject='' AND fa.status IN (401,403) AND fp.feed_failures>0 AND fa.first_at<=` + limit + ` AND fa.last_at<=` + now + `)`
}

// A missing recording is asked for again after as long as it has been failing,
// between a minute and six hours. Once the server has said for a week that it
// doesn't have it, and nothing else, it is asked for once a day.
const (
	missingFirstRest = time.Minute
	missingRest      = 6 * time.Hour
	missingLong      = 7 * 24 * time.Hour
	missingLongRest  = 24 * time.Hour
)

// goneEpisodeSQL holds for an episode (e) of podcast ?1 whose recording the
// server didn't have, while it isn't asked for again yet. The other episodes go
// on. now is the current time in milliseconds. An answer from later than now says
// nothing: the clock was corrected, or the operator asked again.
func goneEpisodeSQL(now string) string {
	failing := `(ga.last_at-coalesce(e.acquisition_failed_at,ga.first_at))`
	rest := fmt.Sprintf(`CASE WHEN ga.last_at-ga.first_at>=%[2]d THEN %[3]d ELSE min(max(%[1]s,%[4]d),%[5]d) END`, failing, missingLong.Milliseconds(), missingLongRest.Milliseconds(), missingFirstRest.Milliseconds(), missingRest.Milliseconds())
	return `(e.acquisition_failure_state='retry' AND EXISTS(SELECT 1 FROM server_answers ga WHERE ga.podcast_id=?1 AND ga.kind='` + problemEpisode + `' AND ga.subject=e.episode_id AND ga.status IN (404,410) AND ga.last_at<=` + now + ` AND ga.last_at+` + rest + `>` + now + `))`
}

// refusedTodaySQL holds for a thing that the server refused within the last
// day although the access to the podcast has ended.
func refusedTodaySQL(podcast, kind, subject, limit, day, now string) string {
	return `(EXISTS(SELECT 1 FROM server_answers ra WHERE ra.podcast_id=` + podcast + ` AND ra.kind='` + kind + `' AND ra.subject=` + subject + ` AND ra.status IN (401,403) AND ra.last_at>` + day + ` AND ra.last_at<=` + now + `) AND ` + endedAccessSQL(podcast, limit, now) + `)`
}

func accessLimits(now time.Time) (limit, day, at int64) {
	return now.Add(-accessRefusedLimit).UnixMilli(), now.Add(-accessCheckInterval).UnixMilli(), now.UnixMilli()
}

// refusedToday reports whether a thing of the podcast itself should wait for
// tomorrow. The operator can still ask for it at any time.
func refusedToday(ctx context.Context, c *catalogue, podcast, kind string, now time.Time) (refused bool, e error) {
	limit, day, at := accessLimits(now)
	e = c.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT `+refusedTodaySQL("?1", kind, "''", "?2", "?3", "?4"), podcast, limit, day, at).Scan(&refused)
	})
	return refused, e
}
