package podcairn

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestCatalogueRotationRejectsExactDuplicate(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, []byte(`<rss><channel><title>Example</title><item><guid>recording</guid><title>Recording</title><enclosure url="https://media.example/recording.mp3"/></item></channel></rss>`), "application/rss+xml"), nil
	})
	const first = "https://publisher.example/feed?edition=first"
	const second = "https://publisher.example/feed?edition=second"
	a, err := createCatalogueSubscription(ctx, r, client, first)
	catMust(t, err)
	b, err := createCatalogueSubscription(ctx, r, client, second)
	catMust(t, err)
	before, err := loadCatalogueMeta(ctx, r.catalogue, b)
	catMust(t, err)
	if err = rotateCatalogueSource(ctx, r.catalogue, b, first); !errors.Is(err, errOccupied) {
		t.Fatalf("duplicate rotation: %v", err)
	}
	after, err := loadCatalogueMeta(ctx, r.catalogue, b)
	catMust(t, err)
	if after.FeedURL != before.FeedURL || after.Generation != before.Generation || after.SourceGeneration != before.SourceGeneration {
		t.Fatal("rejected rotation changed source authority")
	}
	catalogueCount(t, r.catalogue, "accepted_items", 2)
	const target = "https://publisher.example/relocated"
	type rotationResult struct {
		id  string
		err error
	}
	results := make(chan rotationResult, 2)
	start := make(chan struct{})
	for _, id := range []string{a, b} {
		go func() {
			<-start
			results <- rotationResult{id, rotateCatalogueSource(ctx, r.catalogue, id, target)}
		}()
	}
	close(start)
	var successes, collisions int
	var busy []string
	for range 2 {
		result := <-results
		switch err := result.err; {
		case err == nil:
			successes++
		case errors.Is(err, errOccupied):
			collisions++
		case errors.Is(err, errWriterBusy):
			busy = append(busy, result.id)
		default:
			t.Fatalf("unexpected rotation result: %v", err)
		}
	}
	// The catalogue may refuse concurrent writers instead of waiting. Once
	// the winner is committed, retrying must refuse the exact duplicate.
	for _, id := range busy {
		if err := rotateCatalogueSource(ctx, r.catalogue, id, target); !errors.Is(err, errOccupied) {
			t.Fatalf("retry after busy writer: %v", err)
		}
		collisions++
	}
	if successes != 1 || collisions != 1 {
		t.Fatalf("successful rotations=%d, refused collisions=%d", successes, collisions)
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}
