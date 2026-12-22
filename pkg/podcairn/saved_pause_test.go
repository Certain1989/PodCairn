package podcairn

import (
	"errors"
	"net/http"
	"testing"
)

// A pause or unsubscribe saved while another settings change is being prepared
// survives that change; a change of the same state is refused instead.
func TestSavedPauseSurvivesConcurrentSettings(t *testing.T) {
	ctx := t.Context()
	for _, retired := range []bool{false, true} {
		r, _, _ := syntheticArchive(t)
		id, e := createCatalogueSubscription(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
			return syntheticResponse(req, nativeTestFeed(1), "application/rss+xml"), nil
		}), "https://media.invalid/feed")
		catMust(t, e)
		press := func() {
			t.Helper()
			// The other change holds the podcast, as in the management handlers.
			if _, e := changeCataloguePause(ctx, r, id, true, nil, false); !errors.Is(e, errWriterBusy) {
				t.Fatal("podcast not held", e)
			}
			catMust(t, savePauseWhileBusy(ctx, r, id, true, retired, nil))
		}
		if _, e = changeCatalogueMeta(ctx, r, id, func(m *PodcastMeta) (bool, error) {
			press()
			m.AudioFormat = "mp3"
			return true, nil
		}); e != nil {
			t.Fatal(e)
		}
		m, e := loadCatalogueMeta(ctx, r.catalogue, id)
		catMust(t, e)
		if !m.Paused || m.Retired != retired || m.AudioFormat != "mp3" {
			t.Fatalf("paused %t, unsubscribed %t, format %q", m.Paused, m.Retired, m.AudioFormat)
		}
		if retired {
			continue
		}
		catMust(t, editCatalogueMeta(ctx, r, id, func(m *PodcastMeta) bool { m.Paused = false; return true }))
		if _, e = changeCatalogueMeta(ctx, r, id, func(m *PodcastMeta) (bool, error) {
			press()
			return setRetirement(m, true), nil
		}); !errors.Is(e, errStaleSettings) {
			t.Fatal("outdated change accepted", e)
		}
		if m, e = loadCatalogueMeta(ctx, r.catalogue, id); e != nil || !m.Paused || m.Retired {
			t.Fatal("saved pause lost", m.Paused, m.Retired, e)
		}
	}
}
