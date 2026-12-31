package podcairn

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"sort"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Proofs are bound to the exact disclosure context and verified file identity.
// A positive result is never evidence for a new file, digest, or ordinal/date
// expectation. The cache is in memory, so a policy change or restart starts
// from no evidence. Keep four full feeds' evidence, independent of hash progress.
type rssProofKey struct {
	digest     rssDigestKey
	copy       string // digest of a repaired copy
	mime       string
	published  publicationDate
	contextKey string
	ordinal    uint32
}

type rssProofEvidence struct {
	stat    unix.Stat_t
	change  *rssChangeToken
	allowed bool
	checked time.Time
}

const rssInlineProofBytes = 8 << 20

var errRSSProofIncomplete = errors.New("archive metadata proof incomplete")

// proofEnd tells a request that asks again and again whether the background
// check that it began has ended without a result. Such an end is not remembered
// for others, and the request does not begin another one.
type proofEnd struct{ e atomic.Pointer[error] }

type proofEndKey struct{}

func (p *proofEnd) note(e error) {
	if p != nil && unseen(e) {
		p.e.Store(&e)
	}
}

func (p *proofEnd) noted() error {
	if p != nil {
		if e := p.e.Load(); e != nil {
			return *e
		}
	}
	return nil
}

// Only a previously hash-verified stable open file is eligible. A long proof
// can outlive a short feed request, but not the service or its bounded worker
// deadline. It holds a duplicate of the admitted descriptor, never reopens a
// path, and does not access the catalogue or retain the podcast lock.
func (d *rssDelivery) archiveProof(ctx context.Context, f *intentFile, item rssFile) (bool, error) {
	if e := ctx.Err(); e != nil {
		return false, e
	}
	end, _ := ctx.Value(proofEndKey{}).(*proofEnd)
	key := rssProofKey{rssDigestKey{f.id, item.hash}, item.copyHash(), item.mime, item.published, item.proofContext, item.ordinal}
	var before unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return false, errInspectionUncertain
	}
	d.mu.Lock()
	verified, ok := d.verified.get(key.digest)
	if !ok || verified.change != f.change || !statStable(verified.stat, before) || !d.changes.valid(f.change) {
		d.mu.Unlock()
		return false, errRSSVerificationIncomplete
	}
	checks := feedChecksOf(ctx)
	if checks.allows(item) {
		d.mu.Unlock()
		return true, nil
	}
	if checks != nil {
		item.compared = &comparedText{}
	}
	pending := errRSSProofIncomplete
	if proof, ok := d.proofs.get(key); ok {
		if proof.change == f.change && statStable(proof.stat, before) {
			// Read it once more to store the result while private RSS is on.
			if proof.allowed && checks == nil || !proof.allowed && time.Since(proof.checked) < time.Minute {
				d.mu.Unlock()
				return proof.allowed, nil
			}
			// A refusal stands while it is being checked again.
			pending = nil
		} else {
			d.proofs.remove(key)
		}
	}
	// A background check notes its end before it stops being busy.
	if e := end.noted(); e != nil {
		d.mu.Unlock()
		return false, e
	}
	if d.proofBusy[key] {
		d.mu.Unlock()
		return false, pending
	}
	d.proofBusy[key] = true
	d.mu.Unlock()
	busy, handedOver := true, false
	release := func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if busy {
			delete(d.proofBusy, key)
			busy = false
		}
	}
	defer func() {
		if !handedOver {
			release()
		}
	}()

	finish := func(f *intentFile, allowed bool, e error) (bool, error) {
		var found []byte
		if allowed && e == nil && checks != nil {
			found = item.compared.pack(item.guid)
		}
		var after unix.Stat_t
		if unix.Fstat(int(f.file.Fd()), &after) != nil || !statStable(before, after) {
			e = errInspectionUncertain
		}
		end.note(e)
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.proofBusy, key)
		busy = false
		if !d.changes.valid(f.change) {
			return false, errRSSProofIncomplete
		}
		if e != nil {
			return false, e
		}
		d.proofs.put(key, rssProofEvidence{after, f.change, allowed, time.Now()})
		if allowed && checks != nil {
			checks.keepRecording(item, found, f)
		}
		return allowed, nil
	}

	// In a cancellable long assembly qualify the current object before
	// moving on. Cache eviction cannot make large histories retry forever.
	if ctx.Value(rssLongContextKey{}) != nil {
		work, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		allowed, e := currentArchiveProof(work, f, item)
		return finish(f, allowed, e)
	}
	_, _, _, scanned := parseAudioScan(item.scan)
	if scanned || f.contentSize() <= rssInlineProofBytes {
		allowed, e := currentArchiveProof(ctx, f, item)
		if !errors.Is(e, context.DeadlineExceeded) {
			return finish(f, allowed, e)
		}
		// Even a small but expensive file must not restart on every short
		// request. Give the worker a single independently bounded attempt.
	}
	if d.ctx.Err() != nil || errors.Is(ctx.Err(), context.Canceled) {
		return finish(f, false, context.Canceled)
	}
	d.mu.Lock()
	if d.stopping || d.proofWorkers+d.companionProofs.workers >= d.proofWorkerLimit {
		d.mu.Unlock()
		return false, pending
	}
	d.proofWorkers++
	d.proofDone.Add(1)
	d.mu.Unlock()
	releaseWorker := func() {
		d.mu.Lock()
		d.proofWorkers--
		d.mu.Unlock()
		d.proofDone.Done()
	}
	fd, e := unix.FcntlInt(f.file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if e != nil {
		releaseWorker()
		return finish(f, false, errInspectionUncertain)
	}
	copy := *f
	copy.file, copy.failed = os.NewFile(uintptr(fd), "archive-proof"), new(atomic.Bool)
	releaseMetadata, ok := retainMetadataIndex(item.proofMeta)
	if !ok {
		copy.close()
		releaseWorker()
		return finish(f, false, errRSSProofIncomplete)
	}
	handedOver = true
	go func() {
		defer releaseMetadata()
		defer copy.close()
		defer releaseWorker()
		defer release()
		var fault error
		defer func() { end.note(fault) }()
		defer contained("recording", errRSSProofIncomplete, &fault)
		work, cancel := context.WithTimeout(withResultsOf(d.ctx, ctx), 15*time.Minute)
		defer cancel()
		work, scan := withAudioScan(work, item.scan)
		allowed, err := currentArchiveProof(work, &copy, item)
		if allowed, err = finish(&copy, allowed, err); allowed && err == nil && item.copy == nil {
			d.keepAudioScan(work, item, scan.recorded)
		}
		_ = d.settled(&copy, nil) // the request may be over by now
	}()
	return false, pending
}

// keepAudioScan stores the audio result of a recording archived before its
// format had one, so that its audio is read for a delivery only once.
func (d *rssDelivery) keepAudioScan(ctx context.Context, item rssFile, scan string) {
	if scan == "" {
		return
	}
	ctx = recording(ctx)
	e := d.roots.catalogue.write(ctx, func(tx *sql.Tx) error {
		// A companion recording has no place for it and matches no episode.
		_, e := tx.ExecContext(ctx, `UPDATE episodes SET final_scan=? WHERE episode_id=? AND phase='archived' AND final_sha256=?`, scan, item.id, item.hash)
		return e
	})
	if e != nil && !errors.Is(e, errWriterBusy) {
		slog.Warn("audio check result not stored", "recording", publicID(item.id), "reason", failureReason(e))
	}
}

// disclosureContext reads what the podcast keeps private now, as a key for
// comparison.
func (d *rssDelivery) disclosureContext(ctx context.Context, podcast string) (key string, e error) {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	e = d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
		meta, e := catalogueMeta(ctx, c, podcast)
		if e == nil {
			e = d.roots.catalogue.classify(ctx, c, podcast, &meta)
		}
		key = archiveProofContext(&meta)
		return e
	})
	return key, e
}

// sameDisclosure reports, right before a body is sent, whether the proof was
// made with what the podcast keeps private now. A value can become known while
// a large file is being verified. commits was read before the catalogue was,
// so that it is only read again after a later commit.
func (d *rssDelivery) sameDisclosure(ctx context.Context, podcast, key string, commits uint64) bool {
	if d.roots.catalogue.commits.Load() == commits {
		return true
	}
	now, e := d.disclosureContext(ctx, podcast)
	return e == nil && now == key
}

// Hash the bounded, immutable redaction context once per feed. Never persist or
// display this key; separate contexts cannot reuse each other's proofs.
func archiveProofContext(meta *PodcastMeta) string {
	if v := meta.evidence; v != nil && meta.metadataClassified && !meta.MetadataContextRestricted && !meta.MetadataHistoryUnknown && meta.descriptiveMetadata == v.descriptive {
		return v.key()
	}
	return hashProofContext(meta)
}

func hashProofContext(meta *PodcastMeta) string {
	h := sha256.New()
	add := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	flags := byte(0)
	if meta.metadataClassified {
		flags |= 1
	}
	if meta.descriptiveMetadata {
		flags |= 2
	}
	if meta.MetadataContextRestricted {
		flags |= 4
	}
	if meta.MetadataHistoryUnknown {
		flags |= 8
	}
	h.Write([]byte{flags})
	if meta.metadataIndex != nil {
		add("indexed evidence")
		add(meta.metadataIndex.digest)
		return hex.EncodeToString(h.Sum(nil))
	}
	secrets := append([]string(nil), meta.privateMetadata...)
	sort.Strings(secrets)
	urls := make([]string, 0, len(meta.privateNoteURLs))
	for k, v := range meta.privateNoteURLs {
		if v {
			urls = append(urls, k)
		}
	}
	sort.Strings(urls)
	add("secrets")
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], uint64(len(secrets)))
	h.Write(count[:])
	for _, v := range secrets {
		add(v)
	}
	add("urls")
	binary.BigEndian.PutUint64(count[:], uint64(len(urls)))
	h.Write(count[:])
	for _, v := range urls {
		add(v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// proofJob is the context in which a file is examined before its delivery.
func (f rssFile) proofJob() catalogueJob {
	j := catalogueJob{reserved: f.reserved()}
	if f.proofMeta == nil || f.restricted {
		return j
	}
	j.meta = *f.proofMeta
	j.meta.compared = f.compared
	if f.guid != "" {
		j.ep = EpisodeEntry{GUID: f.guid, IdentityKind: "guid"}
	}
	return j
}

func currentArchiveProof(ctx context.Context, f *intentFile, item rssFile) (allowed bool, result error) {
	defer contained("recording", errMediaHeld, &result)
	checking("recording")
	if s, _ := ctx.Value(audioScanKey{}).(*audioScan); s == nil {
		ctx, _ = withAudioScan(ctx, item.scan)
	}
	if item.proofMeta == nil || item.restricted {
		return genericArchiveProof(ctx, f, item)
	}
	q, e := inspectCatalogueMedia(ctx, f.content(), f.contentSize(), mediaGeneric, item.proofJob())
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if errors.Is(e, errMediaHeld) && !unseen(e) {
		return false, nil
	}
	return e == nil && rssMIME(q.format) == item.mime && !q.protected, e
}
