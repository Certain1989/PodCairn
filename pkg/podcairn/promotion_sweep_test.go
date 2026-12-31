package podcairn

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPromotionSweepTurns(t *testing.T) {
	now := time.Now()
	var p promotionSweep
	if p.due(true, now) || !p.due(true, now) || p.due(true, now) || !p.due(true, now) {
		t.Fatal("sweep does not alternate with downloads")
	}
	if !p.due(false, now) || !p.due(false, now) {
		t.Fatal("idle lane not used")
	}
	p.apply(promotionTarget{episode: "b"}, promotionBusy, now)
	if p.due(false, now) || !p.due(false, now.Add(promotionSweepRetry)) || p.cursor != "" {
		t.Fatal("busy podcast not retried later")
	}
	p.apply(promotionTarget{episode: "b"}, promotionExamined, now)
	if p.cursor != "b" {
		t.Fatal("examined original not passed")
	}
	// A failure is tried again soon, a lasting one ever more rarely.
	r, _, _ := syntheticArchive(t)
	for i, want := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second} {
		p.apply(promotionTarget{episode: "b"}, promotionFailed, now)
		if _, ok := p.next(t.Context(), r.catalogue, now); ok || p.cursor != "" || !p.notBefore.Equal(now.Add(want)) {
			t.Fatal(i, p.notBefore.Sub(now))
		}
	}
	if _, ok := p.next(t.Context(), r.catalogue, now); ok || !p.notBefore.Equal(now.Add(promotionSweepInterval)) || p.failures != 0 {
		t.Fatal(p.notBefore.Sub(now), p.failures)
	}
}

// Originals kept privately because the decoder could not run move to the
// podcast folder without another download once it can.
func TestPromotionSweepNative(t *testing.T) {
	ctx := t.Context()
	decoder := decoderExecutable
	t.Cleanup(func() { decoderExecutable = decoder })
	decoderExecutable = filepath.Join(t.TempDir(), "missing")
	r, _, media := syntheticArchive(t)
	raw := nativeIngestFixture(t, r, media, 3)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	for range 3 {
		j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), j))
	}
	catalogueCount(t, r.catalogue, "protected_originals", 3)
	sweep := func() (steps int) {
		p := promotionSweep{before: time.Now().Add(time.Minute).UnixMilli()}
		for ; ; steps++ {
			v, ok := p.next(ctx, r.catalogue, time.Now())
			if !ok {
				if now := time.Now(); p.due(false, now.Add(time.Hour)) || !p.due(false, now.Add(promotionSweepInterval+time.Minute)) {
					t.Fatal("sweep not finished")
				}
				return steps
			}
			if tryProtectedPromotion(ctx, r, v) != promotionExamined {
				t.Fatal("sweep blocked")
			}
			p.apply(v, promotionExamined, time.Now())
		}
	}
	recent := promotionSweep{before: 1}
	if _, ok := recent.next(ctx, r.catalogue, time.Now()); ok || recent.notBefore.IsZero() {
		t.Fatal("original stored after the start examined again")
	}
	if n := sweep(); n != 3 {
		t.Fatal("refused originals examined more than once", n)
	}
	catalogueCount(t, r.catalogue, "protected_originals", 3)
	// While something else is received for the podcast, its originals wait, but
	// not until the next regular sweep.
	receiving := func(reason any) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE podcasts SET held_reason=?`, reason)
			return e
		}))
	}
	receiving("ancillary-fetch")
	busy := promotionSweep{before: time.Now().Add(time.Minute).UnixMilli()}
	now := time.Now()
	if _, ok := busy.next(ctx, r.catalogue, now); ok || !busy.due(false, now.Add(promotionSweepRetry)) {
		t.Fatal("sweep complete without the busy podcast")
	}
	receiving(nil)
	if _, ok := busy.next(ctx, r.catalogue, now.Add(promotionSweepRetry)); !ok {
		t.Fatal("originals not found afterwards")
	}
	// The same if it begins between the selection and the examination, and for
	// an original that can't be examined right after its download.
	v, ok := busy.next(ctx, r.catalogue, now.Add(promotionSweepRetry))
	receiving("ancillary-fetch")
	if !ok || tryProtectedPromotion(ctx, r, v) != promotionFailed || !examineStoredOriginal(ctx, r, v.episode) {
		t.Fatal("examined while something else is received")
	}
	receiving(nil)
	unlock := lockPodcast(v.podcast)
	if !examineStoredOriginal(ctx, r, v.episode) {
		t.Fatal("examined in a podcast in use")
	}
	unlock()
	if examineStoredOriginal(ctx, r, v.episode) {
		t.Fatal("not examined")
	}
	idle := promotionSweep{notBefore: now.Add(time.Hour), before: now.Add(time.Hour).UnixMilli()}
	idle.soon("x", now)
	if idle.due(false, now) || !idle.due(false, now.Add(promotionSweepRetry)) || idle.before != idle.notBefore.UnixMilli() {
		t.Fatal("no sweep soon")
	}
	started := promotionSweep{cursor: "x"}
	if started.soon("x", now); !started.failed {
		t.Fatal("no sweep soon after the current one")
	}
	// While sweeps keep failing, a new original is examined by itself.
	failing := promotionSweep{notBefore: now.Add(time.Hour), before: 1, failures: 5}
	failing.soon("gone", now)
	failing.soon(v.episode, now)
	soon := now.Add(promotionSweepRetry)
	if failing.due(false, now) || !failing.due(false, soon) || !failing.wakeAt().Equal(soon) || failing.before != 1 {
		t.Fatal("the new original starts a sweep")
	}
	if _, ok := failing.next(ctx, r.catalogue, soon); ok || len(failing.fresh) != 1 {
		t.Fatal("an original that is gone", failing.fresh)
	}
	receiving("ancillary-fetch")
	if _, ok := failing.next(ctx, r.catalogue, soon); ok || len(failing.fresh) != 1 || failing.due(false, soon) {
		t.Fatal("not kept while something else is received")
	}
	receiving(nil)
	soon = soon.Add(promotionSweepRetry)
	fresh, ok := failing.next(ctx, r.catalogue, soon)
	if !ok || fresh.episode != v.episode {
		t.Fatal("the new original is not selected")
	}
	failing.apply(fresh, promotionBusy, soon)
	if len(failing.fresh) != 1 || failing.due(false, soon) {
		t.Fatal("a busy podcast")
	}
	// It delays no other one.
	failing.fresh = append(failing.fresh, freshOriginal{"other", soon})
	if !failing.due(false, soon) || failing.freshDue(soon) != 1 || !failing.wakeAt().Equal(soon) {
		t.Fatal("another original waits for the busy one")
	}
	// A full list leaves the pause of the sweep alone.
	full := promotionSweep{notBefore: now.Add(time.Hour), before: 1, failures: 5, fresh: make([]freshOriginal, maxFreshOriginals)}
	if full.soon("x", now); !full.notBefore.Equal(now.Add(time.Hour)) || full.before != 1 || len(full.fresh) != maxFreshOriginals {
		t.Fatal("a full list starts a sweep")
	}
	failing.fresh = failing.fresh[:1]
	failing.apply(fresh, promotionExamined, soon)
	if failing.due(false, soon.Add(time.Minute)) || failing.cursor != "" || failing.failures != 5 || failing.failed {
		t.Fatal("the sweep was changed")
	}
	decoderExecutable = decoder
	if n := sweep(); n != 3 {
		t.Fatal("sweep incomplete", n)
	}
	catalogueCount(t, r.catalogue, "protected_originals", 0)
	files, e := filepath.Glob(filepath.Join(media, "Example", "*.mp3"))
	catMust(t, e)
	if len(files) != 3 {
		t.Fatal("originals not in the podcast folder", files)
	}
	for _, f := range files {
		repairBytes(t, f, raw)
	}
}

// An original that is stored after a sweep began is followed soon, also while
// the first original of the sweep is still busy.
func TestPromotionSweepFollowsLateOriginal(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for _, full := range []bool{false, true} {
		p := promotionSweep{before: now.UnixMilli(), notBefore: now}
		if full {
			p.failures, p.fresh = 1, make([]freshOriginal, maxFreshOriginals)
		} else {
			p.apply(promotionTarget{episode: "a"}, promotionBusy, now)
		}
		if p.soon("new", now.Add(time.Second)); !p.failed {
			t.Error("not followed, full list:", full)
		}
	}
}
