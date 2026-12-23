package podcairn

import (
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
	p.apply(promotionTarget{episode: "b"}, false, now)
	if p.due(false, now) || !p.due(false, now.Add(promotionSweepRetry)) || p.cursor != "" {
		t.Fatal("busy podcast not retried later")
	}
	p.apply(promotionTarget{episode: "b"}, true, now)
	if p.cursor != "b" {
		t.Fatal("examined original not passed")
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
				if !p.finished || p.due(false, time.Now().Add(time.Hour)) {
					t.Fatal("sweep not finished")
				}
				return steps
			}
			if !tryProtectedPromotion(ctx, r, v) {
				t.Fatal("sweep blocked")
			}
			p.apply(v, true, time.Now())
		}
	}
	recent := promotionSweep{before: 1}
	if _, ok := recent.next(ctx, r.catalogue, time.Now()); ok || !recent.finished {
		t.Fatal("original stored after the start examined again")
	}
	if n := sweep(); n != 3 {
		t.Fatal("refused originals examined more than once", n)
	}
	catalogueCount(t, r.catalogue, "protected_originals", 3)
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
