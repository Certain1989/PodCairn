package podcairn

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// This cache is only for the context-independent, generic disclosure policy.
// A positive result is never evidence for a new file, digest, or ordinal/date
// expectation. The cache is in memory, so a policy change or restart starts
// from no evidence. Keep one full feed's evidence, independent of hash progress.
type rssProofKey struct {
	digest               rssDigestKey
	mime, published, tag string
	ordinal              uint32
}

type rssProofEvidence struct {
	stat    unix.Stat_t
	allowed bool
	used    time.Time
	checked time.Time
}

const rssInlineProofBytes = 8 << 20

var errRSSProofIncomplete = errors.New("archive metadata proof incomplete")

// Only a previously hash-verified stable open file is eligible. A long proof
// can outlive a short feed request, but not the service or its bounded worker
// deadline. It holds a duplicate of the admitted descriptor, never reopens a
// path, and does not access the catalogue or retain the podcast lock.
func (d *rssDelivery) archiveProof(ctx context.Context, f *intentFile, item rssFile) (bool, error) {
	if e := ctx.Err(); e != nil {
		return false, e
	}
	key := rssProofKey{rssDigestKey{f.id, item.hash}, item.mime, item.published, item.tag, item.ordinal}
	var before unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return false, errInspectionUncertain
	}
	d.mu.Lock()
	verified, ok := d.verified[key.digest]
	if !ok || !statStable(verified, before) {
		d.mu.Unlock()
		return false, errRSSVerificationIncomplete
	}
	if proof, ok := d.proofs[key]; ok {
		if statStable(proof.stat, before) && (proof.allowed || time.Since(proof.checked) < time.Minute) {
			proof.used = time.Now()
			d.proofs[key] = proof
			d.mu.Unlock()
			return proof.allowed, nil
		}
		delete(d.proofs, key)
	}
	if d.proofBusy[key] {
		d.mu.Unlock()
		return false, errRSSProofIncomplete
	}
	d.proofBusy[key] = true
	d.mu.Unlock()

	finish := func(f *intentFile, allowed bool, e error) (bool, error) {
		var after unix.Stat_t
		if unix.Fstat(int(f.file.Fd()), &after) != nil || !statStable(before, after) {
			e = errInspectionUncertain
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.proofBusy, key)
		if e != nil {
			return false, e
		}
		if _, ok := d.proofs[key]; !ok && len(d.proofs) >= rssFileLimit {
			var oldest rssProofKey
			var stamp time.Time
			for k, v := range d.proofs {
				if stamp.IsZero() || v.used.Before(stamp) {
					oldest, stamp = k, v.used
				}
			}
			delete(d.proofs, oldest)
		}
		d.proofs[key] = rssProofEvidence{after, allowed, time.Now(), time.Now()}
		return allowed, nil
	}

	if f.size <= rssInlineProofBytes {
		allowed, e := genericArchiveProof(ctx, f, item)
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
	if d.proofWorkers >= 2 {
		delete(d.proofBusy, key)
		d.mu.Unlock()
		return false, errRSSProofIncomplete
	}
	d.proofWorkers++
	d.mu.Unlock()
	releaseWorker := func() {
		d.mu.Lock()
		d.proofWorkers--
		d.mu.Unlock()
	}
	fd, e := unix.FcntlInt(f.file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if e != nil {
		releaseWorker()
		return finish(f, false, errInspectionUncertain)
	}
	copy := *f
	copy.file = os.NewFile(uintptr(fd), "archive-proof")
	go func() {
		defer copy.close()
		defer releaseWorker()
		work, cancel := context.WithTimeout(d.ctx, 15*time.Minute)
		defer cancel()
		allowed, err := genericArchiveProof(work, &copy, item)
		_, _ = finish(&copy, allowed, err)
	}()
	return false, errRSSProofIncomplete
}
