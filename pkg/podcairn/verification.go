package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const verificationPassBytes int64 = 1 << 30
const verificationTimeout = 10 * time.Minute

var errVerificationDeferred = errors.New("verification exceeds remaining pass budget")

type verificationTarget struct {
	podcast, episode, folder, name, hash, origin string
	format, tag                                  string
	size, generation                             int64
	held, namespaceHold, protected               bool
}

// Load only a known archived episode. Retain privacy, alias and recovery holds;
// verification cannot grant ownership or approve a repair.
func loadVerificationTarget(ctx context.Context, c *catalogue, podcast, episode string) (verificationTarget, error) {
	v := verificationTarget{podcast: podcast, episode: episode}
	err := c.read(ctx, func(conn *sql.Conn) error {
		e := conn.QueryRowContext(ctx, `SELECT p.folder_name,coalesce(n.exact_name,''),coalesce(e.final_sha256,''),coalesce(e.hash_origin,''),coalesce(e.final_size,-1),p.generation,
			(p.held_reason IS NOT NULL OR `+mediaProtectionIncompleteSQL+` OR `+historicalArchiveHoldSQL+` OR n.episode_id IS NULL OR
			NOT EXISTS(SELECT 1 FROM folder_claims f WHERE f.podcast_id=p.podcast_id AND f.reason='owned' AND f.exact_name=p.folder_name) OR EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) OR
			EXISTS(SELECT 1 FROM folder_aliases f WHERE f.claim_key=p.folder_claim_key) OR
			EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=e.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key))),
 (coalesce(p.held_reason,'') IN ('folder-alias','folder-unavailable') OR coalesce(e.error_code,'')='physical-name-alias')
			FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned'
			WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived'`, episode, podcast).Scan(&v.folder, &v.name, &v.hash, &v.origin, &v.size, &v.generation, &v.held, &v.namespaceHold)
		if e != nil {
			return e
		}

		var pending bool
		e = conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=?1), EXISTS(SELECT 1 FROM protected_promotions WHERE episode_id=?1)`, v.episode).Scan(&v.protected, &pending)
		v.held = v.held || pending
		return e
	})
	return v, err
}

// Preserve errno for observation: only ENOENT from a validated parent means
// missing. Symlinks, nested mounts, unusual file types and aliases are held.
func verificationOpen(parent *os.File, name string, flags int) (*os.File, error) {
	if !safeComponent(name) {
		return nil, errUnsafePath
	}
	fd, err := unix.Openat2(int(parent.Fd()), name, &unix.OpenHow{Flags: uint64(flags | unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func verificationError(err error) string {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, errUnsafePath) || errors.Is(err, errOccupied) {
		return "ambiguous"
	}
	return "unreadable"
}

// Observe only; never modify or remove a media path. hook is a test seam for
// changes during a read, not used by the scheduler or management commands.
func observeVerification(ctx context.Context, root *os.File, v verificationTarget, remaining int64, hook func(), permissions archivePermissions) (status string, consumed int64, err error) {
	if ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	if v.held || v.name == "" || v.hash == "" || v.size < 0 || (v.origin != "acquired_final" && v.origin != "approved_replacement") {
		return "ambiguous", 0, nil
	}
	if e := checkFolderName(ctx, root, v.folder); e != nil {
		return verificationError(e), 0, ctx.Err()
	}
	d, e := verificationOpen(root, v.folder, unix.O_DIRECTORY)
	if e != nil {
		return verificationError(e), 0, ctx.Err()
	}
	defer d.Close()
	var dirBefore unix.Stat_t
	if unix.Fstat(int(d.Fd()), &dirBefore) != nil || v.protected && (!ownedPrivateDir(root) || !ownedPrivateDir(d)) || !v.protected && (!permissions.directory(root) || !permissions.directory(d)) {
		return "unreadable", 0, nil
	}
	if e = checkFinalNames(ctx, d, v.name, true); e != nil {
		return verificationError(e), 0, ctx.Err()
	}
	f, e := verificationOpen(d, v.name, 0)
	if errors.Is(e, unix.ENOENT) {
		// Definite absence is only meaningful under the still-bound folder.
		current, reopen := verificationOpen(root, v.folder, unix.O_DIRECTORY)
		if reopen != nil {
			return "unstable", 0, ctx.Err()
		}
		defer current.Close()
		var now unix.Stat_t
		if unix.Fstat(int(current.Fd()), &now) != nil || !statStable(dirBefore, now) {
			return "unstable", 0, nil
		}
		if e = checkFolderName(ctx, root, v.folder); e != nil {
			return verificationError(e), 0, ctx.Err()
		}
		if e = checkFinalNames(ctx, current, v.name, true); e != nil {
			return verificationError(e), 0, ctx.Err()
		}
		second, e := verificationOpen(current, v.name, 0)
		if second != nil {
			second.Close()
			return "unstable", 0, nil
		}
		if !errors.Is(e, unix.ENOENT) {
			return verificationError(e), 0, ctx.Err()
		}
		if unix.Fstat(int(current.Fd()), &now) != nil || !statStable(dirBefore, now) {
			return "unstable", 0, ctx.Err()
		}
		return "missing", 0, ctx.Err()
	}
	if e != nil {
		return verificationError(e), 0, ctx.Err()
	}
	defer f.Close()
	var before, after, named, dirAfter unix.Stat_t
	if unix.Fstat(int(f.Fd()), &before) != nil {
		return "unreadable", 0, nil
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 || !serviceOwned(before) {
		return "ambiguous", 0, nil
	}
	if before.Mode&07777 != permissions.fileMode(v.protected) || !noExtendedACL(int(f.Fd()), false) {
		return "unreadable", 0, nil
	}
	if before.Size < 0 || before.Size > maxEpisodeBytes {
		return "unsupported", 0, nil
	}
	if before.Size > remaining {
		return "", 0, errVerificationDeferred
	}
	// Charge the entire initial size even if an observation fails midway.
	consumed = before.Size
	h := sha256.New()
	rd := io.NewSectionReader(f, 0, before.Size)
	buf := make([]byte, 64<<10)
	var nread int64
	for {
		if ctx.Err() != nil {
			return "", consumed, ctx.Err()
		}
		n, re := rd.Read(buf)
		if n > 0 {
			nread += int64(n)
			_, _ = h.Write(buf[:n])
		}
		if re == io.EOF {
			break
		}
		if re != nil {
			return "unreadable", consumed, nil
		}
	}
	if hook != nil {
		hook()
	}
	if ctx.Err() != nil {
		return "", consumed, ctx.Err()
	}
	if unix.Fstat(int(f.Fd()), &after) != nil {
		return "unreadable", consumed, nil
	}
	if nread != before.Size || !statStable(before, after) {
		return "unstable", consumed, nil
	}
	// Reopen both names; a stable descriptor alone is not proof that the
	// catalogue path still refers to it. Keep no-follow/no-xdev protections.
	d2, e := verificationOpen(root, v.folder, unix.O_DIRECTORY)
	if e != nil {
		return "unstable", consumed, nil
	}
	defer d2.Close()
	if unix.Fstat(int(d2.Fd()), &dirAfter) != nil || !statStable(dirBefore, dirAfter) {
		return "unstable", consumed, nil
	}
	f2, e := verificationOpen(d2, v.name, 0)
	if e != nil {
		return "unstable", consumed, nil
	}
	defer f2.Close()
	if unix.Fstat(int(f2.Fd()), &named) != nil || !statStable(after, named) {
		return "unstable", consumed, nil
	}
	if e = checkFinalNames(ctx, d2, v.name, true); e != nil {
		return verificationError(e), consumed, ctx.Err()
	}
	if e = checkFolderName(ctx, root, v.folder); e != nil {
		return verificationError(e), consumed, ctx.Err()
	}
	if ctx.Err() != nil {
		return "", consumed, ctx.Err()
	}
	if before.Size != v.size || fmt.Sprintf("%x", h.Sum(nil)) != v.hash {
		return "mismatch", consumed, nil
	}
	return "verified", consumed, nil
}

// Acquire the existing podcast lock. The hash runs outside any DB lock.
// Generation and immutable baseline are rechecked in the result transaction.
func verifyCatalogueEpisode(ctx context.Context, r *archiveRoots, podcast, episode string, remaining int64) (string, int64, error) {
	return verifyCatalogueEpisodeCursor(ctx, r, podcast, episode, remaining, false)
}
func verifyCatalogueEpisodeCursor(ctx context.Context, r *archiveRoots, podcast, episode string, remaining int64, scheduled bool) (string, int64, error) {
	if ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return "", 0, errWriterBusy
	}
	defer unlock()
	v, e := loadVerificationTarget(ctx, r.catalogue, podcast, episode)
	if e != nil {
		return "", 0, e
	}
	if v.namespaceHold {
		// A namespace hold is not a permanent integrity verdict. Restrict
		// recovery to fresh physical evidence; other holds remain unchanged.
		if e = inventoryPodcastClaims(ctx, r, podcast); e != nil {
			return "", 0, e
		}
		v, e = loadVerificationTarget(ctx, r.catalogue, podcast, episode)
		if e != nil {
			return "", 0, e
		}
	}
	status, n, e := observeOwnedVerification(ctx, r, v, remaining)
	if e != nil {
		return "", n, e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET verification_status=?,checked_at=? WHERE episode_id=? AND podcast_id=? AND phase='archived' AND final_sha256=? AND hash_origin=? AND final_size=? AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.generation=?)`, status, time.Now().UnixMilli(), episode, podcast, v.hash, v.origin, v.size, v.generation)); err != nil {
			return err
		}
		if scheduled {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_cursor=? WHERE singleton=1`, episode))
		}
		return nil
	})
	if e != nil {
		return "", n, e
	}
	return status, n, nil
}

const maxVerificationRows = 64

type verificationRow struct{ podcast, episode string }

// Keyset pagination bounds both the result allocation and per-pass attempts.
// A manual podcast pass selects oldest observations first; a scheduled pass
// walks the durable cursor, wrapping only at the start of the next pass.
func verificationRows(ctx context.Context, c *catalogue, podcast, cursor string) ([]verificationRow, error) {
	var rows []verificationRow
	e := c.read(ctx, func(conn *sql.Conn) error {
		query := `SELECT podcast_id,episode_id FROM episodes WHERE phase='archived' AND episode_id>? ORDER BY episode_id LIMIT 65`
		args := []any{cursor}
		if podcast != "" {
			query = `SELECT podcast_id,episode_id FROM episodes WHERE phase='archived' AND podcast_id=? ORDER BY checked_at IS NOT NULL,checked_at,episode_id LIMIT 65`
			args = []any{podcast}
		}
		rs, e := conn.QueryContext(ctx, query, args...)
		if e != nil {
			return e
		}
		defer rs.Close()
		for rs.Next() {
			var row verificationRow
			if e = rs.Scan(&row.podcast, &row.episode); e != nil {
				return e
			}
			rows = append(rows, row)
		}
		return rs.Err()
	})
	return rows, e
}

type verificationReport struct {
	Observed           int            `json:"observed"`
	CompanionsObserved int            `json:"companions_observed,omitempty"`
	CompanionsDamaged  int            `json:"companions_damaged,omitempty"`
	Bytes              int64          `json:"bytes_read_budget"`
	Status             string         `json:"status"`
	Coverage           string         `json:"coverage"`
	AudioOutcomes      map[string]int `json:"audio_outcomes,omitempty"`
	CompanionOutcomes  map[string]int `json:"companion_outcomes,omitempty"`
	CoverStatus        string         `json:"cover_status,omitempty"`
}

// Observed outcomes and completeness are independent: a complete pass can find damage.
func (r *verificationReport) recordAudio(status string) {
	if r.AudioOutcomes == nil {
		r.AudioOutcomes = make(map[string]int)
	}
	r.AudioOutcomes[status]++
	r.Observed++
}
func (r *verificationReport) recordCompanion(status string) {
	if r.CompanionOutcomes == nil {
		r.CompanionOutcomes = make(map[string]int)
	}
	r.CompanionOutcomes[status]++
	r.CompanionsObserved++
	if status != "verified" {
		r.CompanionsDamaged++
	}
}
func (r verificationReport) summary() string {
	parts := []string{fmt.Sprintf("coverage: %s; audio checked: %d; companions checked: %d", r.Coverage, r.Observed, r.CompanionsObserved)}
	if r.CoverStatus != "" {
		parts = append(parts, "owned cover: "+r.CoverStatus)
	}
	for _, group := range []struct {
		label  string
		counts map[string]int
	}{{"audio", r.AudioOutcomes}, {"companions", r.CompanionOutcomes}} {
		for _, status := range []string{"verified", "missing", "mismatch", "unreadable", "ambiguous", "unstable", "unsupported", "held"} {
			if n := group.counts[status]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s %s: %d", group.label, status, n))
			}
		}
	}
	return strings.Join(parts, "; ")
}

func verifyPodcast(ctx context.Context, r *archiveRoots, podcast, episode string) (report verificationReport, err error) {
	defer func() {
		switch {
		case errors.Is(err, context.Canceled):
			report.Status = "cancelled"
			report.Coverage = "cancelled"
		case err != nil:
			report.Status = "incomplete"
			report.Coverage = "incomplete"
		case report.Status == "partial":
			report.Coverage = "partial"
		default:
			report.Coverage = "complete"
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	if err = ctx.Err(); err != nil {
		return report, err
	}

	return verifyArchiveMaterial(ctx, r, podcast, episode)

}

// One bounded native pass, after acquisition and only while the existing
// scheduler is idle. Persist the start before reading any media; restart
// cannot reset its interval or byte budget. No writes when disabled or empty.
func scheduledVerification(ctx context.Context, r *archiveRoots, interval time.Duration, now time.Time, capBytes int64, yield func() bool) (result error) {
	if interval == 0 {
		return nil
	}
	if interval < 24*time.Hour || capBytes <= 0 || capBytes > verificationPassBytes {
		return errSettings
	}
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	var cursor string
	var started sql.NullInt64
	e := r.catalogue.read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT verification_started,verification_cursor FROM archive WHERE singleton=1`).Scan(&started, &cursor)
	})
	if e != nil {
		return e
	}
	if started.Valid && started.Int64 > catalogueDeadline(now) {
		if yield() {
			return nil
		}
		// This field is the schedule anchor, not an observation timestamp.
		// Rebase once on clock rollback and retain the cursor and outcome.
		return r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=? WHERE singleton=1 AND verification_started IS ? AND verification_cursor=?`, catalogueDeadline(now), started, cursor))
		})
	}
	if started.Valid && now.Before(time.UnixMilli(started.Int64).Add(interval)) {
		return nil
	}
	if yield() {
		return nil
	}
	rows, e := verificationRows(ctx, r.catalogue, "", cursor)
	if e != nil {
		return e
	}
	if len(rows) == 0 && cursor != "" {
		rows, e = verificationRows(ctx, r.catalogue, "", "")
		if e != nil {
			return e
		}
	}
	companions, e := companionVerificationRows(ctx, r.catalogue, "", "", now.Add(-interval))
	if e != nil {
		return e
	}
	if len(rows) == 0 && len(companions) == 0 {
		return nil
	}
	companionFirst := len(rows) == 0
	if len(rows) > 0 && len(companions) > 0 {
		if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT coalesce((SELECT companion_first FROM companion_verification_schedule WHERE singleton=1),0)`).Scan(&companionFirst)
		}); e != nil {
			return e
		}
	}
	// Compare the previously read state to guard against accidental concurrent
	// admission even though there is one scheduler under the root writer lock.
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if e := exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_started=? WHERE singleton=1 AND verification_started IS ? AND verification_cursor=?`, catalogueDeadline(now), started, cursor)); e != nil {
			return e
		}
		if len(rows) > 0 && len(companions) > 0 {
			return exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_verification_schedule VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET companion_first=excluded.companion_first`, !companionFirst))
		}
		return nil
	})
	if e != nil {
		return e
	}
	advanced := false
	// Only an actual admitted pass can affect the persistent outcome.
	defer func() {
		if errors.Is(result, context.Canceled) || errors.Is(result, errWriterBusy) {
			return
		}
		// Queue arrival can interrupt further work but cannot erase an
		// already attempted failure. Preserve the existing conservative
		// positive-progress requirement for clearing a previous failure.
		queued := yield()
		if result == nil && (queued || !advanced) {
			return
		}
		statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		e := r.catalogue.write(statusCtx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(statusCtx, `UPDATE archive SET verification_failed=? WHERE singleton=1 AND verification_started=? AND verification_failed!=?`, result != nil, catalogueDeadline(now), result != nil)
			return e
		})
		result = errors.Join(result, e)
	}()
	remaining := capBytes
	rowBudget := maxVerificationRows
	if companionFirst && len(companions) > 0 {
		observed, _, n, _, e := verifyCompanionPass(ctx, r, companions, remaining, yield)
		if e != nil {
			return e
		}
		remaining -= n
		rowBudget -= observed
		advanced = observed > 0
	}
	for _, row := range rows[:min(len(rows), rowBudget)] {
		if yield() {
			return nil
		}
		_, n, e := verifyCatalogueEpisodeCursor(ctx, r, row.podcast, row.episode, remaining, true)
		remaining -= n
		if errors.Is(e, errVerificationDeferred) {
			// A supported file larger than the normal production budget
			// gets an isolated pass, with the same stable read and cursor
			// commit. A partially consumed pass leaves it for next time.
			if remaining == capBytes && capBytes == verificationPassBytes && !yield() {
				_, _, e = verifyCatalogueEpisodeCursor(ctx, r, row.podcast, row.episode, maxEpisodeBytes, true)
				advanced = advanced || e == nil
				return e
			}
			// A smaller explicitly supplied cap must still be respected.
			if remaining == capBytes && capBytes < verificationPassBytes {
				return r.catalogue.write(ctx, func(tx *sql.Tx) error {
					return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_cursor=? WHERE singleton=1`, row.episode))
				})
			}
			return nil
		}
		if e != nil {
			return e
		}
		advanced = true
		rowBudget--
		if remaining == 0 {
			return nil
		}
	}
	if !companionFirst && len(companions) > 0 && rowBudget > 0 && remaining > 0 {
		observed, _, _, _, e := verifyCompanionPass(ctx, r, companions[:min(len(companions), rowBudget)], remaining, yield)
		advanced = advanced || observed > 0
		return e
	}
	return nil
}

func observeOwnedVerification(ctx context.Context, r *archiveRoots, v verificationTarget, remaining int64) (string, int64, error) {
	if v.protected {
		d, e := protectedDirectory(ctx, r, v.podcast, false)
		if e != nil {
			return verificationError(e), 0, nil
		}
		d.Close()
		v.folder = protectedFolder(v.podcast)
		return observeVerification(ctx, r.private, v, remaining, nil, r.permissions)
	}
	return observeVerification(ctx, r.media, v, remaining, nil, r.permissions)
}
