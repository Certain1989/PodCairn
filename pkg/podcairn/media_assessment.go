package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// mediaRules is the revision of the checks that decide whether audio is held
// back, kept privately or delivered. Raise it when they accept more than
// before: every held episode and every private original of an earlier revision
// is then examined once more.
const mediaRules = 1

const (
	findingStrayZeros  = "stray-zeros"
	findingCutFrame    = "cut-last-frame"
	findingLateChapter = "chapter-after-audio"
	findingTag         = "damaged-tag"
	findingFrames      = "damaged-frames"
	findingType        = "content-type-mismatch"
)

var mediaFindings = []string{findingStrayZeros, findingCutFrame, findingLateChapter, findingTag, findingFrames, findingType}

// Statements about the publisher's file for the episode page.
var mediaFindingText = map[string]string{
	findingStrayZeros:  "There are single empty bytes between audio frames, usually where parts were joined. Players skip them.",
	findingCutFrame:    "The recording ends in the middle of its last audio frame, a fraction of a second.",
	findingLateChapter: "A chapter ends after the audio does.",
	findingTag:         "The tag with title, pictures and chapters is damaged or unusual.",
	findingFrames:      "The audio data has gaps or foreign bytes.",
	findingType:        "The server declared another kind of file than it sent.",
}

// noteFinding records what an inspector noticed about the file.
func noteFinding(ctx context.Context, finding string) {
	if s, _ := ctx.Value(audioScanKey{}).(*audioScan); s != nil && !slices.Contains(s.findings, finding) {
		s.findings = append(s.findings, finding)
	}
}

func (s *audioScan) found(finding string) bool { return slices.Contains(s.findings, finding) }

// noteAssessed marks the examination in ctx as begun and names the refused
// part, if there is one.
func noteAssessed(ctx context.Context, e error) {
	s, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if s == nil {
		return
	}
	s.assessed = true
	noteFault(ctx, e)
	switch {
	case errors.Is(e, errMediaTag):
		noteFinding(ctx, findingTag)
	case errors.Is(e, errMediaFrames):
		noteFinding(ctx, findingFrames)
	}
}

// noteUndecided marks an examination without a result about the file itself.
func noteUndecided(ctx context.Context) {
	if s, _ := ctx.Value(audioScanKey{}).(*audioScan); s != nil {
		s.undecided = true
	}
}

// noteFault marks an examination that a program fault ended as undecided.
func noteFault(ctx context.Context, e error) {
	if errors.Is(e, errCheckFault) {
		noteUndecided(ctx)
	}
}

// recordAssessment replaces the episode's last assessment with that in ctx.
func recordAssessment(ctx context.Context, tx *sql.Tx, episode string) error {
	s, _ := ctx.Value(audioScanKey{}).(*audioScan)
	if s == nil || !s.assessed {
		return nil
	}
	now := time.Now().UnixMilli()
	first := now
	if e := tx.QueryRowContext(ctx, `SELECT min(first_at,?) FROM media_assessments WHERE episode_id=? AND rules=?`, now, episode, mediaRules).Scan(&first); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if e := forgetAssessment(ctx, tx, episode); e != nil || s.undecided {
		return e
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO media_assessments(episode_id,rules,first_at,assessed_at) VALUES(?,?,?,?)`, episode, mediaRules, first, now); e != nil {
		return e
	}
	for _, finding := range s.findings {
		if _, e := tx.ExecContext(ctx, `INSERT INTO media_findings(episode_id,finding) VALUES(?,?)`, episode, finding); e != nil {
			return e
		}
	}
	return nil
}

// forgetAssessment is for audio that is no longer the assessed file.
func forgetAssessment(ctx context.Context, tx *sql.Tx, episode string) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM media_assessments WHERE episode_id=?`, episode)
	return e
}

func readMediaFindings(ctx context.Context, q catalogueQuery, episode string) ([]string, error) {
	rows, e := q.QueryContext(ctx, `SELECT finding FROM media_findings WHERE episode_id=?`, episode)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var v string
		if e = rows.Scan(&v); e != nil {
			return nil, e
		}
		found[v] = true
	}
	var texts []string
	for _, v := range mediaFindings {
		if found[v] {
			texts = append(texts, mediaFindingText[v])
		}
	}
	return texts, rows.Err()
}
