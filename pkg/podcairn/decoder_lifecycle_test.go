package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A deterministic test-only child exercises the parent's actual process
// lifecycle without depending on the duration of a particular media decode.
// This is not a decoder or a substitute for the native confinement canaries.
func init() {
	if len(os.Args) < 2 || os.Args[1] != "-nostdin" {
		return
	}
	switch filepath.Base(os.Args[0]) {
	case "decoder-fixture-wait":
		if e := os.WriteFile(os.Args[0]+".started", []byte(strconv.Itoa(os.Getpid())), 0600); e != nil {
			os.Exit(126)
		}
		time.Sleep(time.Hour)
		os.Exit(126)
	case "decoder-fixture-crash":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		os.Exit(126)
	case "decoder-fixture-unavailable":
		os.Exit(125)
	}
}

func decoderLifecycleFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	exe, e := os.Executable()
	catMust(t, e)
	src, e := os.Open(exe)
	catMust(t, e)
	defer src.Close()
	path := filepath.Join(dir, "decoder-fixture-wait")
	dst, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0500)
	catMust(t, e)
	_, e = io.Copy(dst, src)
	catMust(t, e)
	catMust(t, dst.Close())
	for _, name := range []string{"decoder-fixture-crash", "decoder-fixture-unavailable"} {
		catMust(t, os.Link(path, filepath.Join(dir, name)))
	}
	return dir
}

func waitDecoderFixture(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, e := os.ReadFile(path + ".started")
		if e == nil {
			pid, e := strconv.Atoi(string(data))
			if e == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("decoder child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConfinedDecoderProcessLifecycle(t *testing.T) {
	dir := decoderLifecycleFixture(t)
	original := decoderExecutable
	defer func() { decoderExecutable = original }()
	decoderExecutable = filepath.Join(dir, "decoder-fixture-wait")
	raw, e := os.ReadFile("testdata/media/aac.m4a")
	catMust(t, e)
	f, e := os.Open(dir)
	catMust(t, e)
	defer f.Close()
	input := func(name string) *intentFile {
		t.Helper()
		catMust(t, os.WriteFile(filepath.Join(dir, name), raw, 0600))
		v, e := inspectIntentFile(f, name)
		catMust(t, e)
		if v == nil {
			t.Fatal("missing fixture")
		}
		t.Cleanup(v.close)
		return v
	}
	first, second := input("first.m4a"), input("second.m4a")
	type result struct {
		outcome decoderOutcome
		err     error
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan result, 1)
	go func() { v, e := validateDecoderFile(ctx, first); done <- result{v, e} }()
	// Join even on assertion failure before restoring the fixture executable.
	joined := false
	defer func() {
		cancel()
		if !joined {
			<-done
		}
	}()
	pid := waitDecoderFixture(t, decoderExecutable)
	if len(decoderAdmission) != 1 {
		t.Fatal("missing admission permit")
	}
	if v, e := validateDecoderFileWithin(context.Background(), second, 100*time.Millisecond); v != decoderBudget || e != nil {
		t.Fatalf("queued deadline: %s %v", v, e)
	}
	queued, cancelQueued := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelQueued()
	if v, e := validateDecoderFile(queued, second); v != decoderInterrupted || !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("queued cancellation: %s %v", v, e)
	}
	if waitDecoderFixture(t, decoderExecutable) != pid {
		t.Fatal("second child started while first owned permit")
	}
	cancel()
	v := <-done
	joined = true
	if v.outcome != decoderInterrupted || !errors.Is(v.err, context.Canceled) || len(decoderAdmission) != 0 {
		t.Fatalf("running cancellation: %+v", v)
	}
	if e := syscall.Kill(pid, 0); !errors.Is(e, syscall.ESRCH) {
		t.Fatal("cancelled child not reaped", e)
	}
	catMust(t, os.Remove(decoderExecutable+".started"))
	if v, e := validateDecoderFileWithin(context.Background(), second, 2*time.Second); v != decoderBudget || e != nil {
		t.Fatalf("running deadline: %s %v", v, e)
	}
	pid = waitDecoderFixture(t, decoderExecutable)
	if e := syscall.Kill(pid, 0); !errors.Is(e, syscall.ESRCH) || len(decoderAdmission) != 0 {
		t.Fatal("timed-out child or permit retained", e)
	}
	for _, tc := range []struct {
		name string
		want decoderOutcome
	}{{"decoder-fixture-crash", decoderInterrupted}, {"decoder-fixture-unavailable", decoderUnavailable}} {
		decoderExecutable = filepath.Join(dir, tc.name)
		if v, e := validateDecoderFile(context.Background(), second); v != tc.want || e != nil || len(decoderAdmission) != 0 {
			t.Fatalf("child failure %s: %s %v", tc.name, v, e)
		}
	}
	decoderExecutable = original
	// Inspecting a file before another hard link appears is not proof of its
	// current ownership. Reject it before the decoder can read it.
	catMust(t, os.Link(filepath.Join(dir, "second.m4a"), filepath.Join(dir, "alias")))
	if v, e := validateDecoderFile(context.Background(), second); v != decoderInterrupted || !errors.Is(e, errInspectionUncertain) {
		t.Fatalf("changed link count: %s %v", v, e)
	}
	catMust(t, os.Remove(filepath.Join(dir, "alias")))
	if v, e := validateDecoderFile(context.Background(), second); v != decoderQualified || e != nil {
		t.Fatalf("real decoder recovery: %s %v", v, e)
	}
	repairBytes(t, filepath.Join(dir, "first.m4a"), raw)
	repairBytes(t, filepath.Join(dir, "second.m4a"), raw)
}

// A decoder that exits before parsing must not lose a valid original or
// admit it as an ordinary enclosure. Recovery must use the real decoder,
// and move the same inode rather than acquire it again.
func TestConfinedDecoderOperationalRecovery(t *testing.T) {
	dir := decoderLifecycleFixture(t)
	original := decoderExecutable
	defer func() { decoderExecutable = original }()
	path := filepath.Join(dir, "generated.m4a")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1", "-c:a", "aac", path)
	raw, e := os.ReadFile(path)
	catMust(t, e)
	for _, mode := range []string{"missing", "decoder-fixture-crash", "decoder-fixture-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			r, config, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("synthetic-operational", "Recording", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.m4a")
			item.Enclosure.Type = "audio/mp4"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			decoderExecutable = filepath.Join(dir, mode)
			defer func() { decoderExecutable = original }()
			catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mp4"), nil }), j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if !v.protected || v.hash != catalogueDigest(raw) {
				t.Fatal("operational failure lost original or qualified it")
			}
			private := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			public := filepath.Join(media, v.folder, v.name)
			before, e := os.Stat(private)
			catMust(t, e)
			repairBytes(t, private, raw)
			repairAbsent(t, public)
			catMust(t, beginProtectedPromotion(ctx, r, testPodcastID, j.id, nil))
			repairAbsent(t, public)
			g := newRSSNativeTLS(t, r)
			g.action(t, "/distribution", "enable", "", 303)
			manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, manage, "enable", "", 303)
			cred := g.action(t, manage, "create", "", 200)
			g.feed(t, testPodcastID, cred, 0)
			if code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil); code != 404 || strings.Contains(string(body), "ftyp") {
				t.Fatal("protected resource admitted", code)
			}
			catMust(t, r.Close())
			r, e = acquireArchiveRoots(ctx, config, media, false)
			catMust(t, e)
			defer r.Close()
			catMust(t, recoverAcquisitions(ctx, r))
			repairBytes(t, private, raw)
			decoderExecutable = original
			catMust(t, beginProtectedPromotion(ctx, r, testPodcastID, j.id, nil))
			repairAbsent(t, private)
			repairBytes(t, public, raw)
			after, e := os.Stat(public)
			catMust(t, e)
			current, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if !os.SameFile(before, after) || current.protected || current.hash != v.hash || current.name != v.name || current.origin != v.origin {
				t.Fatal("requalification replaced original identity")
			}
			g = newRSSNativeTLS(t, r)
			g.feed(t, testPodcastID, cred, 1)
			if code, _, body := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil); code != 200 || catalogueDigest(body) != v.hash {
				t.Fatal("recovered original not delivered", code)
			}
		})
	}
}

func TestConfinedDecoderCancelledAcquisition(t *testing.T) {
	dir := decoderLifecycleFixture(t)
	original := decoderExecutable
	defer func() { decoderExecutable = original }()
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	raw, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	item := sampleItem("synthetic-cancel", "Recording", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.mp3")
	item.Enclosure.Length = strconv.Itoa(len(raw))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	decoderExecutable = filepath.Join(dir, "decoder-fixture-wait")
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ingestCatalogueEpisode(interrupted, r, nativeFixtureClient(raw), j) }()
	joined := false
	defer func() {
		cancel()
		if !joined {
			<-done
		}
	}()
	pid := waitDecoderFixture(t, decoderExecutable)
	cancel()
	e = <-done
	joined = true
	if !errors.Is(e, context.Canceled) || len(decoderAdmission) != 0 {
		t.Fatal("acquisition cancellation", e)
	}
	if e := syscall.Kill(pid, 0); !errors.Is(e, syscall.ESRCH) {
		t.Fatal("cancelled acquisition child not reaped", e)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	n, e := nativeTestArchived(ctx, r)
	catMust(t, e)
	if n != 0 {
		t.Fatal("cancelled acquisition marked archived")
	}
	catalogueCount(t, r.catalogue, "intents", 0)
	catalogueCount(t, r.catalogue, "protected_originals", 0)
	catalogueCount(t, r.catalogue, "path_claims", 0)
	entries, e := os.ReadDir(filepath.Join(media, "Example"))
	catMust(t, e)
	if len(entries) != 0 {
		t.Fatal("cancelled acquisition published a final")
	}
	decoderExecutable = original
	retry, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if retry.id != j.id {
		t.Fatal("cancellation replaced episode identity")
	}
	catMust(t, ingestCatalogueEpisode(ctx, r, nativeFixtureClient(raw), retry))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected || v.hash != catalogueDigest(raw) {
		t.Fatal("retry did not qualify original")
	}
	repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
	catalogueCount(t, r.catalogue, "intents", 0)
}
