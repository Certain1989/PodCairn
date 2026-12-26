package podcairn

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// A test-only launcher changes an inherited resource limit before executing
// the same confined native binary with its original arguments and descriptor.
// This neither changes the production sandbox nor interprets its diagnostics.
func constrainedDecoderFixture(t *testing.T, resource string, limit uint64) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "limited-decoder")
	source := filepath.Join(dir, "limit.c")
	code := fmt.Sprintf(`#include <sys/resource.h>
#include <unistd.h>
int main(int argc, char **argv) {
    struct rlimit bound = {%d, %d};
    if (setrlimit(%s, &bound)) return 125;
    argv[0] = %s;
    execv(argv[0], argv);
    return 125;
}
`, limit, limit, resource, strconv.Quote(decoderExecutable))
	catMust(t, os.WriteFile(source, []byte(code), 0600))
	mediaTool(t, "cc", "-O2", "-o", path, source)
	catMust(t, os.Chmod(path, 0755)) // the decoder is refused when its group may replace it
	return path
}

func TestConfinedDecoderInheritedAS(t *testing.T) {
	ctx := t.Context()
	original := decoderExecutable
	defer func() { decoderExecutable = original }()
	limited := constrainedDecoderFixture(t, "RLIMIT_AS", 6<<20)
	path := filepath.Join(t.TempDir(), "audio.m4a")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=620:sample_rate=48000:duration=2", "-c:a", "aac", path)
	if len(decodedPCM(t, path)) == 0 {
		t.Fatal("empty independent audio control")
	}
	raw, e := os.ReadFile(path)
	catMust(t, e)
	dir, e := os.Open(filepath.Dir(path))
	catMust(t, e)
	defer dir.Close()
	input, e := inspectIntentFile(dir, filepath.Base(path))
	catMust(t, e)
	if input == nil {
		t.Fatal("missing candidate")
	}
	defer input.close()
	if outcome, e := validateDecoderFile(ctx, input); outcome != decoderQualified || e != nil {
		t.Fatal("normal decode", outcome, e)
	}
	decoderExecutable = limited
	outcome, e := validateDecoderFile(ctx, input)
	catMust(t, e)
	// The exact native decoder currently exits normally when allocation
	// fails. Its exit status alone cannot identify that resource failure.
	if outcome != decoderIndeterminate && outcome != decoderInterrupted {
		t.Fatal("ambiguous resource refusal classified as", outcome)
	}
	if _, e := qualifyDecodedCandidate(ctx, dir, filepath.Base(path), input.file, qualifiedMedia{}, false); e == nil || failureReason(e) != "unqualified-media" {
		t.Fatal("non-retention qualification misclassified resource refusal", e)
	}
	checkConstrainedRetention(t, original, raw, "audio.m4a", "audio/mp4", "unqualified-media")
}

// The same failure must be truthful after acquisition, through management
// presentation and authorization, and recover without replacing the inode.
func checkConstrainedRetention(t *testing.T, original string, raw []byte, name, mime, wantReason string) {
	t.Helper()
	ctx := t.Context()
	limited := decoderExecutable
	defer func() { decoderExecutable = limited }()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("synthetic-resource-control", "Recording", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+name)
	item.Enclosure.Type = mime
	item.Enclosure.Length = strconv.Itoa(len(raw))
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, raw, mime), nil
	}), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	var reason string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT reason FROM protected_originals WHERE episode_id=?`, j.id).Scan(&reason)
	}))
	if !v.protected || v.hash != catalogueDigest(raw) || reason != wantReason {
		t.Fatal("resource refusal lost or misclassified original", reason)
	}
	private := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
	public := filepath.Join(media, v.folder, v.name)
	before, e := os.Stat(private)
	catMust(t, e)
	repairBytes(t, private, raw)
	repairAbsent(t, public)
	g := newRSSNativeTLS(t, r)
	g.action(t, "/settings/distribution", "enable", "", 303)
	manage := "/podcasts/" + publicID(testPodcastID)
	g.action(t, manage+"/distribution", "enable", "", 303)
	cred := g.action(t, manage+"/distribution", "create", "", 200)
	g.feed(t, testPodcastID, cred, 0)
	if code, _, _ := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil); code != 404 {
		t.Fatal("protected resource admitted", code)
	}
	// Inspect the actual authenticated management reason, not just the log.
	manager := rssTestCredential{user: "test", secret: "synthetic-password-long"}
	code, _, body := g.exchange(t, "GET", manage+"/episode/"+j.id, manager, nil, nil)
	if code != 200 || !bytes.Contains(body, []byte(wantReason)) || bytes.Contains(body, []byte("unqualified-media-codec")) || wantReason == "unqualified-media" && !bytes.Contains(body, []byte("could not confirm that this is a complete, playable audio file")) {
		t.Fatal("incorrect management qualification reason", code)
	}
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	catMust(t, recoverAcquisitions(ctx, r))
	repairBytes(t, private, raw)
	decoderExecutable = original
	catMust(t, examineOriginal(ctx, r, testPodcastID, j.id, nil))
	repairAbsent(t, private)
	repairBytes(t, public, raw)
	after, e := os.Stat(public)
	catMust(t, e)
	if !os.SameFile(before, after) {
		t.Fatal("requalification replaced original inode")
	}
	current, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if current.protected || current.hash != v.hash || current.origin != v.origin || current.name != v.name {
		t.Fatal("requalification changed archival evidence")
	}
	g = newRSSNativeTLS(t, r)
	// The large original can require more than one bounded RSS proof turn.
	// The existing scale helper admits only a complete authenticated feed.
	readRSSScaleFeed(t, g, cred, 1, 0, "")
	code, _, part := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, http.Header{"Range": {"bytes=0-127"}}, nil)
	if code != 206 || !bytes.Equal(part, raw[:128]) {
		t.Fatal("requalified original range unavailable", code)
	}
}

// A real hard CPU limit may kill a child without SIGXCPU. A kill does not
// identify the cause and must not be reported as a codec or proven CPU fault.
func TestConfinedDecoderInheritedCPU(t *testing.T) {
	original := decoderExecutable
	defer func() { decoderExecutable = original }()
	limited := constrainedDecoderFixture(t, "RLIMIT_CPU", 1)
	path := filepath.Join(t.TempDir(), "long.flac")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=550:sample_rate=48000:duration=1800", "-ac", "6", "-c:a", "flac", path)
	mediaTool(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-")
	dir, e := os.Open(filepath.Dir(path))
	catMust(t, e)
	defer dir.Close()
	input, e := inspectIntentFile(dir, filepath.Base(path))
	catMust(t, e)
	if input == nil {
		t.Fatal("missing long candidate")
	}
	defer input.close()
	ctx := t.Context()
	decoderExecutable = limited
	outcome, e := validateDecoderFile(ctx, input)
	catMust(t, e)
	if outcome != decoderInterrupted && outcome != decoderBudget {
		t.Fatal("hard CPU refusal not observed", outcome)
	}
	if len(decoderAdmission) != 0 {
		t.Fatal("resource failure leaked admission")
	}
	raw, e := os.ReadFile(path)
	catMust(t, e)
	wantReason := "unqualified-media"
	if outcome == decoderBudget {
		wantReason = "media-inspection-limit"
	}
	checkConstrainedRetention(t, original, raw, "long.flac", "audio/flac", wantReason)
	decoderExecutable = original
	if outcome, e := validateDecoderFile(ctx, input); outcome != decoderQualified || e != nil {
		t.Fatal("same candidate failed after limit restored", outcome, e)
	}
}
