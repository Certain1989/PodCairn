package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"regexp"
	"time"

	"golang.org/x/sys/unix"
)

// deliveryCopy is the result of the attempt to make a repaired copy of a
// damaged original for podcast apps. The original itself stays private and
// unchanged. A copy is only offered after it passed the same structure,
// disclosure and decoder checks as an intact original, and proves itself anew
// before it is delivered, see archiveProof.
type deliveryCopy struct {
	outcome  copyOutcome
	original string // digest of the original
	recipe   *deliveryRecipe
	encoded  []byte
	size     int64
	hash     string
	scan     string
	length   int64 // playing time in milliseconds
	leftOut  int64 // bytes of the original that are not in the copy
	lost     int64 // milliseconds of audio that may be missing or are silent
}

type copyOutcome string

const (
	copyReady        copyOutcome = "ready"
	copyUnrepairable copyOutcome = "unrepairable" // no repair passes the checks
	copyUndecoded    copyOutcome = "undecoded"    // the decoder does not get through
)

var copyOutcomes = []string{string(copyReady), string(copyUnrepairable), string(copyUndecoded)}

// The decoder can also fail for a reason that has nothing to do with the file,
// so that result is not final.
const undecodedRetryInterval = 24 * time.Hour

const readyCopySQL = `EXISTS(SELECT 1 FROM delivery_copies dc WHERE dc.episode_id=e.episode_id AND dc.original=e.final_sha256 AND dc.outcome='ready')`

// undeliveredOriginalSQL names the private originals that no app can get, not
// even as a repaired copy. While an original is moved it has no fixed place.
const undeliveredOriginalSQL = `(EXISTS(SELECT 1 FROM protected_originals pr WHERE pr.episode_id=e.episode_id) AND (NOT ` + readyCopySQL + ` OR EXISTS(SELECT 1 FROM protected_promotions pp WHERE pp.episode_id=e.episode_id)))`

// copyWork is an examined original that may not be delivered as it is. The
// open file pins it, so that its podcast needs no lock during the repair.
type copyWork struct {
	target protectedPromotion
	file   *intentFile
	framed bool
}

func (w *copyWork) close() {
	if w != nil {
		w.file.close()
	}
}

// makeDeliveryCopy tries to repair the original and records the result. An
// examination without a result about the file, for example because the decoder
// is missing, records nothing and is repeated with the next sweep.
func makeDeliveryCopy(ctx context.Context, r *archiveRoots, w *copyWork) error {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	v, e := prepareDeliveryCopy(ctx, r, w)
	if e != nil || v == nil {
		return e
	}
	return r.catalogue.write(ctx, func(tx *sql.Tx) error { return recordDeliveryCopy(ctx, tx, w.target.episode, v) })
}

func recordDeliveryCopy(ctx context.Context, tx *sql.Tx, episode string, v *deliveryCopy) error {
	// The original may have been replaced, or may be on its way to another
	// place, meanwhile. What is recorded about the current one then stays.
	var current bool
	if e := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e JOIN protected_originals pr ON pr.episode_id=e.episode_id WHERE e.episode_id=? AND e.phase='archived' AND e.final_sha256=? AND NOT EXISTS(SELECT 1 FROM protected_promotions pp WHERE pp.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=e.podcast_id))`, episode, v.original).Scan(&current); e != nil || !current {
		return e
	}
	if e := forgetDeliveryCopy(ctx, tx, episode); e != nil {
		return e
	}
	var ready any
	if v.outcome == copyReady {
		ready = 1
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO delivery_copies(episode_id,original,rules,made_at,outcome,size,sha256,scan,duration,left_out,lost,recipe) VALUES(?,?,?,?,?,?*?,nullif(?,''),nullif(?,''),nullif(?,0),?*?,?*?,?)`,
		episode, v.original, mediaRules, time.Now().UnixMilli(), string(v.outcome), v.size, ready, v.hash, v.scan, v.length, v.leftOut, ready, v.lost, ready, v.encoded)
	return e
}

func forgetDeliveryCopy(ctx context.Context, tx *sql.Tx, episode string) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM delivery_copies WHERE episode_id=?`, episode)
	return e
}

// storedDeliveryCopy loads the copy an app would get.
func storedDeliveryCopy(ctx context.Context, q catalogueQuery, episode, original string, size int64) (*deliveryCopy, error) {
	v := &deliveryCopy{outcome: copyReady, original: original}
	var encoded []byte
	e := q.QueryRowContext(ctx, `SELECT size,sha256,coalesce(scan,''),lost,recipe FROM delivery_copies WHERE episode_id=? AND original=? AND outcome='ready'`, episode, original).Scan(&v.size, &v.hash, &v.scan, &v.lost, &encoded)
	if e != nil {
		return nil, e
	}
	if v.recipe, e = decodeRecipe(encoded, size); e != nil || v.recipe.size != v.size {
		return nil, errCatalogue
	}
	return v, nil
}

// lostSeconds is the possibly missing audio for people to read, rounded up.
func lostSeconds(milliseconds int64) string {
	return fmt.Sprintf("%.1f", math.Ceil(float64(milliseconds)/100)/10)
}

// notesWarning tells listeners that audio may be missing. It only exists in the
// generated feed, never in the stored notes, and so goes with the damaged file.
func (v *deliveryCopy) notesWarning() string {
	if v == nil || v.lost <= 0 {
		return ""
	}
	return "Note from PodCairn: the publisher’s file is damaged. Up to about " + lostSeconds(v.lost) + " seconds of audio may be missing or silent in this episode."
}

// noteMarkup finds a common HTML tag. Plain notes can contain the character <
// or an address in angle brackets.
var noteMarkup = regexp.MustCompile(`(?i)</?(a|abbr|article|b|big|blockquote|br|center|cite|code|dd|del|div|dl|dt|em|figcaption|figure|font|footer|h[1-6]|header|hr|i|iframe|img|ins|li|mark|ol|p|pre|q|s|section|small|span|strike|strong|sub|sup|table|tbody|td|tfoot|th|thead|time|tr|tt|u|ul|video)(\s[^<>]*)?/?>`)

// withNotesWarning puts the warning in front of the notes, in their own form.
func withNotesWarning(warning, notes string) string {
	switch {
	case warning == "":
		return notes
	case notes == "":
		return warning
	case noteMarkup.MatchString(notes):
		return "<p>" + warning + "</p>\n" + notes
	}
	return warning + "\n\n" + notes
}

// copyFile is what the proof of a delivered copy needs to know about it.
func copyFile(ctx context.Context, r *archiveRoots, v protectedPromotion) (item rssFile, title string, e error) {
	item = rssFile{id: v.episode, folder: v.folder, name: v.name, hash: v.hash, size: v.size, mime: rssMIME(v.format)}
	var meta PodcastMeta
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		var e error
		if meta, e = catalogueMeta(ctx, q, v.podcast); e != nil {
			return e
		}
		if meta.Invalid {
			return errAcquisitionHeld
		}
		if e = q.QueryRowContext(ctx, `SELECT `+publisherDisplayTitleSQL+`,CASE WHEN e.identity_kind='guid' THEN e.guid ELSE '' END FROM episodes e WHERE e.episode_id=?`, v.episode).Scan(&title, &item.guid); e != nil {
			return e
		}
		return r.catalogue.classify(ctx, q, v.podcast, &meta)
	})
	if e != nil {
		return item, "", e
	}
	item.proofMeta, item.restricted = &meta, meta.MetadataContextRestricted
	return item, episodeLabel(&meta, &EpisodeEntry{Title: title}), nil
}

func prepareDeliveryCopy(ctx context.Context, r *archiveRoots, w *copyWork) (*deliveryCopy, error) {
	v := &deliveryCopy{outcome: copyUnrepairable, original: w.target.hash}
	item, title, e := copyFile(ctx, r, w.target)
	if e != nil {
		return nil, e
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(w.file.file.Fd()), &before) != nil {
		return nil, errInspectionUncertain
	}
	ctx = r.withPictureResults(ctx, w.target.podcast)
	within := func(size int64, run func(context.Context) error) error {
		_, e := inspectMediaWithin(ctx, mediaCheckLimit(size), func(ctx context.Context) (qualifiedMedia, error) { return qualifiedMedia{}, run(ctx) })
		return e
	}
	var recipes []*deliveryRecipe
	e = within(w.file.size, func(ctx context.Context) (e error) {
		recipes, e = repairMedia(ctx, w.file.data(), w.file.size, title, item.proofJob())
		return w.file.verdict(e)
	})
	if errors.Is(e, errMediaTime) {
		v.outcome = copyUndecoded
	} else if e != nil && (unseen(e) || !errors.Is(e, errMediaHeld)) {
		return nil, e
	}
	for _, recipe := range recipes {
		encoded, e := recipe.encode()
		// Only a proven transfer tells a damaged end from a missing one.
		if last := recipe.parts[len(recipe.parts)-1]; e != nil || !w.framed && (last.kind != recipeKeep || last.offset+last.length != w.file.size) {
			continue
		}
		file := *w.file
		file.recipe = recipe
		check, scan := withAudioScan(ctx, "")
		allowed := false
		e = within(recipe.size, func(work context.Context) (e error) {
			allowed, e = currentArchiveProof(context.WithValue(work, audioScanKey{}, scan), &file, item)
			return e
		})
		if errors.Is(e, errMediaTime) {
			v.outcome = copyUndecoded // no result about this one
			continue
		}
		if e != nil && (unseen(e) || !errors.Is(e, errMediaHeld)) {
			return nil, e
		}
		if !allowed || scan.found(findingCutFrame) || recipe.lost > lostAudioLimit(scan.length) {
			continue
		}
		result, hash, e := decodeRecipeCopy(check, r, &file)
		if e != nil {
			return nil, e
		}
		switch result {
		case decoderQualified:
			v.outcome, v.recipe, v.encoded = copyReady, recipe, encoded
			v.size, v.hash, v.scan, v.length = recipe.size, hash, scan.recorded, scan.length
			v.leftOut, v.lost = w.file.size-recipe.kept(), recipe.lost
		case decoderIndeterminate, decoderBudget:
			v.outcome = copyUndecoded
		default:
			return nil, nil
		}
		// Every other repair has the same audio.
		break
	}
	if unix.Fstat(int(w.file.file.Fd()), &after) != nil || !statStable(before, after) {
		return nil, errInspectionUncertain
	}
	reason := []any{"podcast", publicID(w.target.podcast), "result", string(v.outcome)}
	if v.outcome == copyReady {
		slog.Info("repaired copy of a damaged original prepared for private RSS", append(reason, "left_out_bytes", v.leftOut, "possibly_missing_ms", v.lost)...)
	} else {
		slog.Warn("damaged original has no repaired copy", reason...)
	}
	return v, nil
}

// decodeRecipeCopy writes the copy to an unnamed private file, because the
// decoder only accepts a real one, and decodes it completely. The file is gone
// as soon as it is closed, also after a crash.
func decodeRecipeCopy(ctx context.Context, r *archiveRoots, f *intentFile) (decoderOutcome, string, error) {
	size := f.recipe.size
	release, e := reserveSharedDisk(r.private, size)
	if e != nil {
		return "", "", e
	}
	defer release()
	out, e := openAnonymousFile(r.private)
	if e != nil {
		return "", "", e
	}
	defer out.Close()
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(out, h), backupContextReader{ctx, io.NewSectionReader(f.content(), 0, size)})
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if e != nil || n != size {
		return "", "", errBodyRead
	}
	in, e := os.Open(anchorDir(out))
	if e != nil {
		return "", "", errInspectionUncertain
	}
	result, e := validateDecoderFile(ctx, &intentFile{file: in, size: size})
	in.Close()
	return result, hex.EncodeToString(h.Sum(nil)), e
}

func openAnonymousFile(dir *os.File) (*os.File, error) {
	if !ownedPrivateDir(dir) {
		return nil, errUnsafePath
	}
	fd, e := unix.Openat(int(dir.Fd()), ".", unix.O_TMPFILE|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if e == nil {
		return os.NewFile(uintptr(fd), "private-spool"), nil
	}
	if errors.Is(e, unix.EOPNOTSUPP) || errors.Is(e, unix.EINVAL) || errors.Is(e, unix.ENOSYS) {
		return openUnlinkedSpool(dir)
	}
	return nil, e
}
