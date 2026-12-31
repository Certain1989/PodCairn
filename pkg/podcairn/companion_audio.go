package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// A companion recording is a trailer or another version of an episode. It is
// owned like every companion file, checked like an episode's audio, and never
// fetched again once retained: a changed copy would be a new recording.
type companionAudio struct {
	format, scan string
	length       int64
}

// Trying again costs a complete download when the recording itself is not
// acceptable, but only a request when the server did not deliver it.
const companionAudioRetry = 6 * time.Hour
const companionAudioRejectedRetry = 30 * 24 * time.Hour

func companionAudioRetryDelay(e error) time.Duration {
	if unseen(e) {
		return companionAudioRetry
	}
	for _, rejected := range []error{errMediaHeld, errMediaInspectionLimit, errObjectCapacity, errBodyLimit} {
		if errors.Is(e, rejected) {
			return companionAudioRejectedRetry
		}
	}
	return companionAudioRetry
}

// qualifyCompanionAudio inspects and completely decodes a staged recording.
// Private values in its tags do not prevent keeping it; the feed refuses it.
func qualifyCompanionAudio(ctx context.Context, r *archiveRoots, podcast, locator, stage string, f *intentFile, framed bool) (v companionAudio, e error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	j := catalogueJob{ep: EpisodeEntry{EnclosureURL: locator}}
	if e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		if j.meta, e = catalogueMeta(ctx, q, podcast); e != nil {
			return e
		}
		return r.catalogue.classify(ctx, q, podcast, &j.meta)
	}); e != nil {
		return v, e
	}
	ctx, scan := withAudioScan(r.withPictureResults(ctx, podcast), "")
	inspect := func(work context.Context) (qualifiedMedia, error) {
		return inspectCatalogueMedia(work, f.data(), f.size, mediaGeneric, j)
	}
	q, e := inspectMediaWithin(ctx, mediaCheckLimit(f.size), inspect)
	if errors.Is(e, errMediaHeld) && !errors.Is(e, errMediaTime) {
		j.meta.retentionOnly = true
		q, e = inspectMediaWithin(ctx, mediaCheckLimit(f.size), inspect)
	}
	if !framed && scan.found(findingCutFrame) {
		return v, errMediaLength // it may have broken off
	}
	if e != nil {
		return v, e
	}
	if q, e = qualifyDecodedCandidate(ctx, r.staging, stage, f.file, q, false); e != nil {
		return v, e
	}
	if q.format == "" || rssMIME(q.format) == "" {
		return v, errMediaHeld
	}
	return companionAudio{format: q.format, scan: scan.recorded, length: scan.length}, nil
}

func recordCompanionAudio(ctx context.Context, tx *sql.Tx, podcast, asset string, published *intentFile) error {
	var st unix.Stat_t
	if unix.Fstat(int(published.file.Fd()), &st) != nil {
		return errInspectionUncertain
	}
	return exactlyOne(tx.ExecContext(ctx, `INSERT INTO companion_audio(asset_id,format,archived_at,stamp,scan,duration) SELECT ?,format,?,?,scan,duration FROM companion_intent_audio WHERE podcast_id=?`, asset, time.Now().UnixMilli(), fileStamp(st), podcast))
}

// companionRecording loads a retained recording for delivery. The rules for a
// recording of an episode are those of the episode.
func (d *rssDelivery) companionRecording(ctx context.Context, podcast, id string, classified *PodcastMeta, contextKey string) (rssFile, error) {
	f := rssFile{id: id, name: companionFilename(id)}
	e := d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
		if classified == nil {
			meta, e := catalogueMeta(ctx, c, podcast)
			if e != nil {
				return e
			}
			if e = d.roots.catalogue.classify(ctx, c, podcast, &meta); e != nil {
				return e
			}
			classified, contextKey = &meta, archiveProofContext(&meta)
		}
		f.proofMeta, f.proofContext, f.restricted = classified, contextKey, classified.MetadataContextRestricted
		return c.QueryRowContext(ctx, `SELECT a.sha256,f.size,m.format,CASE WHEN `+unreadCompanionSQL("a")+` THEN '' ELSE coalesce(m.stamp,'') END,coalesce(m.scan,''),coalesce(e.guid,'') FROM companion_audio m JOIN companion_assets a ON a.asset_id=m.asset_id JOIN companion_files f ON f.asset_id=a.asset_id LEFT JOIN episodes e ON e.episode_id=a.episode_id AND e.identity_kind='guid' WHERE a.asset_id=?1 AND a.podcast_id=?2 AND a.state='retained' AND `+deliverableCompanionSQL("a")+` AND EXISTS(SELECT 1 FROM podcasts p WHERE p.podcast_id=a.podcast_id AND `+rssScopeSQL+`) AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND e.podcast_id=a.podcast_id AND `+rssRequestSQL+`))`, id, podcast).Scan(&f.hash, &f.size, &f.format, &f.stamp, &f.scan, &f.guid)
	})
	f.mime = rssMIME(f.format)
	return f, e
}

func (d *rssDelivery) openCompanionRecording(ctx context.Context, podcast string, item rssFile) (*intentFile, error) {
	dir, e := d.readingFolder(ctx, podcast)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	return d.openRSSFileAt(podcast, dir, item, privateFileMode)
}

// companionRecordingAllowed proves a recording for a complete feed. If it is
// left out, withheld says why.
func (d *rssDelivery) companionRecordingAllowed(ctx context.Context, podcast, id string, meta *PodcastMeta, contextKey string) (item rssFile, withheld, _ error) {
	item, e := d.companionRecording(ctx, podcast, id, meta, contextKey)
	if errors.Is(e, sql.ErrNoRows) {
		return item, e, nil
	}
	if e != nil {
		return item, nil, e
	}
	checks := feedChecksOf(ctx)
	if checks.unopened(item) {
		return item, nil, nil
	}
	withheld, e = d.otherRecordingWithheld(ctx, podcast, item)
	return item, withheld, e
}

func (d *rssDelivery) otherRecordingWithheld(ctx context.Context, podcast string, item rssFile) (withheld, _ error) {
	withheld, e := startingAgain(func() (error, error) { return d.lookAtRecording(ctx, podcast, item) })
	if unseen(e) && ctx.Err() == nil && d.ctx.Err() == nil {
		withheld, e = e, nil // left out this time
	}
	if e == nil && unseen(withheld) {
		leftOutNow(ctx)
	}
	return withheld, e
}

// lookAtRecording checks a recording from opening its file on.
func (d *rssDelivery) lookAtRecording(ctx context.Context, podcast string, item rssFile) (withheld, _ error) {
	start := time.Now()
	before := d.fromNow()
	f, e := d.openCompanionRecording(ctx, podcast, item)
	if errors.Is(e, errFileChanged) {
		return nil, e
	}
	stopped := errors.Join(ctx.Err(), d.ctx.Err())
	if e != nil {
		// What is known to be wrong with the file counts also if time is up.
		d.rejectUnopened(verificationClassCompanion, podcast, item, before, e)
		return e, stopped
	}
	defer f.close()
	if stopped != nil {
		return nil, d.settled(f, stopped)
	}
	d.trustStamp(f, item)
	e = d.settled(f, d.verify(ctx, f, item.hash))
	if errors.Is(e, errFileChanged) {
		return nil, e
	}
	d.rejectUnverified(verificationClassCompanion, podcast, item.id, item.hash, item.size, f.change.found(), e)
	if refused(e) {
		return e, nil
	} else if e != nil {
		return nil, e
	}
	allowed, e := d.archiveProof(ctx, f, item)
	if e = d.settled(f, e); e != nil {
		return nil, e
	}
	feedChecksOf(ctx).looked(item.id, "", start, f)
	if !allowed {
		return errMediaHeld, nil
	}
	return nil, nil
}
