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

const (
	verificationPassBytes    int64 = 1 << 30
	verificationPassObjects        = 64
	verificationPassDuration       = 10 * time.Minute
)
const verificationTimeout = 10 * time.Minute

var errVerificationDeferred = errors.New("verification exceeds remaining pass budget")

type verificationTarget struct {
	podcast, episode, folder, name, hash, origin string
	format                                       string
	size, generation                             int64
	held, namespaceHold, protected               bool
	waiting                                      bool    // held, but not because of this file
	stamp                                        *string // receives the state of a verified file
}

// Load only a known archived episode. Retain privacy, alias and recovery holds;
// verification cannot grant ownership or approve a repair. A hold of the podcast
// or other work on the file says nothing about its bytes: it only waits.
func loadVerificationTarget(ctx context.Context, c *catalogue, podcast, episode string) (verificationTarget, error) {
	v := verificationTarget{podcast: podcast, episode: episode}
	err := c.read(ctx, func(conn *sql.Conn) error {
		e := conn.QueryRowContext(ctx, `SELECT p.folder_name,coalesce(n.exact_name,''),coalesce(e.final_sha256,''),coalesce(e.hash_origin,''),coalesce(e.final_size,-1),p.generation,
			(p.held_reason IS NOT NULL OR `+mediaProtectionIncompleteSQL+` OR `+historicalArchiveHoldSQL+` OR
			NOT EXISTS(SELECT 1 FROM folder_claims f WHERE f.podcast_id=p.podcast_id AND f.reason='owned' AND f.exact_name=p.folder_name) OR EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) OR
			EXISTS(SELECT 1 FROM folder_aliases f WHERE f.claim_key=p.folder_claim_key)),
			(n.episode_id IS NULL OR EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=e.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key))),
 (coalesce(p.held_reason,'') IN ('folder-alias','folder-unavailable') OR coalesce(e.error_code,'')='physical-name-alias')
			FROM episodes e JOIN podcasts p ON p.podcast_id=e.podcast_id LEFT JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned'
			WHERE e.episode_id=? AND e.podcast_id=? AND e.phase='archived'`, episode, podcast).Scan(&v.folder, &v.name, &v.hash, &v.origin, &v.size, &v.generation, &v.waiting, &v.held, &v.namespaceHold)
		if e != nil {
			return e
		}

		var pending bool
		e = conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM protected_originals WHERE episode_id=?1), EXISTS(SELECT 1 FROM protected_promotions WHERE episode_id=?1)`, v.episode).Scan(&v.protected, &pending)
		v.waiting = (v.waiting || pending) && !v.held
		v.held = v.held || v.waiting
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

func verificationError(err error, consumed int64, ctx context.Context) (string, int64, error) {
	if ctx.Err() != nil {
		return "", consumed, ctx.Err()
	}
	if unseen(err) {
		return "", consumed, err // a look that did not finish is not a result
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, errUnsafePath) || errors.Is(err, errOccupied) {
		return "ambiguous", consumed, nil
	}
	return "unreadable", consumed, nil
}

func sameFolder(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Uid == b.Uid && a.Gid == b.Gid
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
		return verificationError(e, 0, ctx)
	}
	d, e := verificationOpen(root, v.folder, unix.O_DIRECTORY)
	if e != nil {
		return verificationError(e, 0, ctx)
	}
	defer d.Close()
	var dirBefore unix.Stat_t
	if unix.Fstat(int(d.Fd()), &dirBefore) != nil || v.protected && (!ownedPrivateDir(root) || !ownedPrivateDir(d)) || !v.protected && (!permissions.directory(root) || !permissions.directory(d)) {
		return "unreadable", 0, nil
	}
	if e = checkFinalNames(ctx, d, v.name, true); e != nil {
		return verificationError(e, 0, ctx)
	}
	f, e := verificationOpen(d, v.name, 0)
	if errors.Is(e, unix.ENOENT) {
		// Definite absence is only meaningful under the still-bound folder.
		current, reopen := verificationOpen(root, v.folder, unix.O_DIRECTORY)
		if reopen != nil {
			return verificationError(errInspectionUncertain, 0, ctx)
		}
		defer current.Close()
		var now unix.Stat_t
		if unix.Fstat(int(current.Fd()), &now) != nil || !statStable(dirBefore, now) {
			return verificationError(errInspectionUncertain, 0, ctx)
		}
		if e = checkFolderName(ctx, root, v.folder); e != nil {
			return verificationError(e, 0, ctx)
		}
		if e = checkFinalNames(ctx, current, v.name, true); e != nil {
			return verificationError(e, 0, ctx)
		}
		second, e := verificationOpen(current, v.name, 0)
		if second != nil {
			second.Close()
			return "unstable", 0, nil
		}
		if !errors.Is(e, unix.ENOENT) {
			return verificationError(e, 0, ctx)
		}
		if unix.Fstat(int(current.Fd()), &now) != nil || !statStable(dirBefore, now) {
			return verificationError(errInspectionUncertain, 0, ctx)
		}
		return "missing", 0, ctx.Err()
	}
	if e != nil {
		return verificationError(e, 0, ctx)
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
	// Other files may come and go meanwhile. The name itself is checked below.
	if unix.Fstat(int(d2.Fd()), &dirAfter) != nil || !sameFolder(dirBefore, dirAfter) {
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
		return verificationError(e, consumed, ctx)
	}
	if e = checkFolderName(ctx, root, v.folder); e != nil {
		return verificationError(e, consumed, ctx)
	}
	if ctx.Err() != nil {
		return "", consumed, ctx.Err()
	}
	if before.Size != v.size || fmt.Sprintf("%x", h.Sum(nil)) != v.hash {
		return "mismatch", consumed, nil
	}
	if v.stamp != nil {
		*v.stamp = fileStamp(after)
	}
	return "verified", consumed, nil
}

// Acquire the existing podcast lock. The hash runs outside any DB lock.
// Generation and immutable baseline are rechecked in the result transaction.
func verifyCatalogueEpisode(ctx context.Context, r *archiveRoots, podcast, episode string, remaining int64) (string, int64, error) {
	return verifyCatalogueEpisodeCursor(ctx, r, podcast, episode, remaining, false)
}
func verifyCatalogueEpisodeCursor(ctx context.Context, r *archiveRoots, podcast, episode string, remaining int64, scheduled bool) (string, int64, error) {
	return verifyCatalogueEpisodeCursorWithSchedule(ctx, r, podcast, episode, remaining, scheduled, nil)
}

func verifyCatalogueEpisodeScheduled(ctx context.Context, r *archiveRoots, podcast, episode string, remaining int64, cursor *verificationScheduleCursor) (string, int64, error) {
	return verifyCatalogueEpisodeCursorWithSchedule(ctx, r, podcast, episode, remaining, false, cursor)
}

func verifyCatalogueEpisodeCursorWithSchedule(ctx context.Context, r *archiveRoots, podcast, episode string, remaining int64, scheduled bool, schedule *verificationScheduleCursor) (string, int64, error) {
	if ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	unlock, ok := tryLockPodcast(podcast)
	if !ok {
		return "", 0, errPodcastInUse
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
	if v.waiting {
		if schedule != nil {
			schedule.held = true
			e = r.catalogue.write(ctx, func(tx *sql.Tx) error { return advanceScheduledVerificationCursor(ctx, tx, *schedule) })
		}
		return "held", 0, e
	}
	var stamp string
	v.stamp = &stamp
	// Hashing only reads; the feed and media stay available meanwhile.
	reclaim := lendPodcast(podcast)
	status, n, e := observeOwnedVerification(ctx, r, v, remaining)
	reclaim()
	if schedule != nil {
		schedule.observed(n)
	}
	if e != nil {
		return "", n, e
	}
	e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		if err := exactlyOne(tx.ExecContext(ctx, `UPDATE episodes SET verification_status=?,checked_at=?,final_stamp=nullif(?,'') WHERE episode_id=? AND podcast_id=? AND phase='archived' AND final_sha256=? AND hash_origin=? AND final_size=? AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=episodes.podcast_id AND p.generation=?)`, status, time.Now().UnixMilli(), stamp, episode, podcast, v.hash, v.origin, v.size, v.generation)); err != nil {
			return err
		}
		if scheduled {
			return exactlyOne(tx.ExecContext(ctx, `UPDATE archive SET verification_cursor=? WHERE singleton=1`, episode))
		}
		if schedule != nil {
			return advanceScheduledVerificationCursor(ctx, tx, *schedule)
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
func (r *verificationReport) record(kind, status string, n int) {
	count := func(outcomes *map[string]int) {
		if *outcomes == nil {
			*outcomes = make(map[string]int)
		}
		(*outcomes)[status] += n
	}
	switch kind {
	case "audio":
		count(&r.AudioOutcomes)
		r.Observed += n
	case "cover":
		r.CoverStatus = status
	default:
		count(&r.CompanionOutcomes)
		r.CompanionsObserved += n
		if status != "verified" && status != "held" {
			r.CompanionsDamaged += n
		}
	}
}
func (r verificationReport) summary() string {
	parts := []string{}
	for _, group := range []struct {
		label  string
		counts map[string]int
	}{{"Episodes", r.AudioOutcomes}, {"Extras", r.CompanionOutcomes}} {
		var found []string
		for _, v := range []struct{ status, text string }{
			{"verified", "verified"}, {"missing", "missing"}, {"mismatch", "damaged"}, {"unreadable", "unreadable"},
			{"ambiguous", "not clearly assigned"}, {"unstable", "changing while read"}, {"unsupported", "not checkable"}, {"held", "held back"},
		} {
			if n := group.counts[v.status]; n > 0 {
				found = append(found, fmt.Sprintf("%d %s", n, v.text))
			}
		}
		if len(found) > 0 {
			parts = append(parts, group.label+": "+strings.Join(found, ", ")+".")
		}
	}
	if r.CoverStatus != "" {
		parts = append(parts, "Cover: "+words(r.CoverStatus)+".")
	}
	if r.Coverage != "complete" && r.Coverage != "in progress" {
		parts = append(parts, "Not every file could be checked.")
	}
	return strings.Join(parts, " ")
}

// settle names the outcome of a finished verification.
func (r *verificationReport) settle(episode string) {
	r.Status = "complete"
	if r.CompanionsDamaged > 0 || r.CompanionOutcomes["held"] > 0 || r.CoverStatus != "" && r.CoverStatus != "verified" {
		r.Status = "degraded"
		return
	}
	if r.AudioOutcomes["verified"] == r.Observed {
		if episode != "" && r.Observed != 0 {
			r.Status = "verified"
		}
		return
	}
	r.Status = "degraded"
	if episode != "" {
		for status := range r.AudioOutcomes {
			r.Status = status
		}
	}
}

func (r verificationReport) checked() int {
	n := r.Observed + r.CompanionsObserved
	if r.CoverStatus != "" {
		n++
	}
	return n
}

func verifyPodcast(ctx context.Context, r *archiveRoots, podcast, episode string) (verificationReport, error) {
	return verifyPodcastStep(ctx, r, podcast, episode, time.Time{}, &passedOver{})
}

// verifyPodcastStep checks one bounded part of the material that was not
// observed since before. Status "partial" means that more is left.
func verifyPodcastStep(ctx context.Context, r *archiveRoots, podcast, episode string, before time.Time, passed *passedOver) (report verificationReport, err error) {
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

	return verifyArchiveMaterial(ctx, r, podcast, episode, before, passed)

}

// One bounded native pass, after acquisition and only while the existing
// scheduler is idle. Persist the start before reading any media; restart
// cannot reset its interval or byte budget. No writes when disabled or empty.
func observeOwnedVerification(ctx context.Context, r *archiveRoots, v verificationTarget, remaining int64) (string, int64, error) {
	if v.protected {
		d, e := protectedDirectory(ctx, r, v.podcast, false)
		if e != nil {
			return verificationError(e, 0, ctx)
		}
		d.Close()
		v.folder = protectedFolder(v.podcast)
		return observeVerification(ctx, r.private, v, remaining, nil, r.permissions)
	}
	return observeVerification(ctx, r.media, v, remaining, nil, r.permissions)
}
