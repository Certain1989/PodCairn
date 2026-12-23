package podcairn

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// transferClient answers with raw and the given framing. An HTTP/1.0 server
// without a length ends its response by closing the connection.
func transferClient(raw []byte, major int, framing ...string) HTTPClient {
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: -1, ProtoMajor: major, TransferEncoding: framing, Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
}

func transferFixtures(t *testing.T) (plain, cut []byte) {
	t.Helper()
	plain, e := os.ReadFile("testdata/media/plain.mp3")
	catMust(t, e)
	cut, e = os.ReadFile("testdata/media/truncated.mp3")
	catMust(t, e)
	return plain, cut
}

// A recording is only delivered when something proves that it was received to
// its end. Without any proof an intact one is kept privately; one that ends
// within a frame may have broken off and is not kept at all.
func TestTransferProofNative(t *testing.T) {
	ctx := t.Context()
	plain, cut := transferFixtures(t)
	for _, tc := range []struct {
		name      string
		client    HTTPClient
		stated    int
		refused   bool
		protected string
		proof     transferProof
	}{
		{name: "HTTP/2", client: transferClient(plain, 2), proof: transferFramed},
		{name: "chunked", client: transferClient(plain, 1, "chunked"), proof: transferFramed},
		{name: "feed size", client: transferClient(plain, 1), stated: len(plain), proof: transferFeedSize},
		{name: "nothing", client: transferClient(plain, 1), protected: unprovenTransferReason, proof: transferUnproven},
		{name: "cut, HTTP/2", client: transferClient(cut, 2), proof: transferFramed},
		{name: "cut, feed size", client: transferClient(cut, 1), stated: len(cut), refused: true},
		{name: "cut, nothing", client: transferClient(cut, 1), refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			j.ep.EnclosureLength = int64(tc.stated)
			e = ingestCatalogueEpisode(ctx, r, tc.client, j)
			if tc.refused {
				if !errors.Is(e, errMediaLength) {
					t.Fatal(e)
				}
				catalogueCount(t, r.catalogue, "protected_originals", 0)
				catalogueCount(t, r.catalogue, "media_receipts", 0)
				return
			}
			catMust(t, e)
			catMust(t, examineOriginal(ctx, r, testPodcastID, j.id, nil))
			var reason string
			var proof transferProof
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				return q.QueryRowContext(ctx, `SELECT coalesce(p.reason,''),m.completeness FROM episodes e JOIN media_receipts m ON m.episode_id=e.episode_id AND m.sha256=e.final_sha256 LEFT JOIN protected_originals p ON p.episode_id=e.episode_id WHERE e.episode_id=?`, j.id).Scan(&reason, &proof)
			}))
			if reason != tc.protected || proof != tc.proof {
				t.Fatal(reason, proof)
			}
			sweep := promotionSweep{before: time.Now().Add(time.Minute).UnixMilli()}
			if _, ok := sweep.next(ctx, r.catalogue, time.Now()); ok || sweep.failures != 0 {
				t.Fatal("possibly incomplete original examined again and again", e)
			}
		})
	}
}

// The proof still counts when a privately kept original is examined later.
func TestPromotionRequiresTransferProofNative(t *testing.T) {
	ctx := t.Context()
	plain, cut := transferFixtures(t)
	const forget = `DELETE FROM media_receipts`
	for _, tc := range []struct {
		name, change string
		raw          []byte
		promoted     bool
	}{
		{"cut, framed", "", cut, true},
		{"cut, feed size", `UPDATE media_receipts SET completeness='feed-size'`, cut, false},
		{"cut, receipt of other bytes", `UPDATE media_receipts SET sha256=replace(sha256,'a','b')`, cut, false},
		{"cut, stored before schema 37", forget, cut, false},
		{"intact, stored before schema 37", forget, plain, true},
		{"intact, feed size", `UPDATE media_receipts SET completeness='feed-size'`, plain, true},
		{"intact, unproven", `UPDATE media_receipts SET completeness='unproven'`, plain, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, media := syntheticArchive(t)
			nativeIngestFixture(t, r, media, 1)
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			decoder := decoderExecutable
			decoderExecutable = filepath.Join(t.TempDir(), "missing")
			e = ingestCatalogueEpisode(ctx, r, nativeFixtureClient(tc.raw), j)
			decoderExecutable = decoder
			catMust(t, e)
			requirePrivateOriginal(t, r, j.id)
			if tc.change != "" {
				catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(tc.change); return e }))
			}
			catMust(t, examineOriginal(ctx, r, testPodcastID, j.id, nil))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected == tc.promoted {
				t.Fatal("wrong result", v.protected)
			}
		})
	}
}

// A first reason is not replaced by the temporary one that the decoder did not
// run.
func TestUnprovenTransferKeepsItsReason(t *testing.T) {
	ctx := t.Context()
	decoder := decoderExecutable
	t.Cleanup(func() { decoderExecutable = decoder })
	decoderExecutable = filepath.Join(t.TempDir(), "missing")
	raw, _ := transferFixtures(t)
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	j.ep.EnclosureLength = 0
	catMust(t, ingestCatalogueEpisode(ctx, r, transferClient(raw, 1), j))
	var reason string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT reason FROM protected_originals WHERE episode_id=?`, j.id).Scan(&reason)
	}))
	if reason != unprovenTransferReason {
		t.Fatal(reason)
	}
}

// Only the bytes decide. A server that names another type is noted, also when
// the original had to wait for the decoder.
func TestWrongServerTypeDeliveredNative(t *testing.T) {
	ctx := t.Context()
	raw, _ := transferFixtures(t)
	for _, kind := range []string{"audio/x-m4a", "audio/flac", "text/html; charset=utf-8", "image/png", "a;b;"} {
		for _, late := range []bool{false, true} {
			t.Run(kind, func(t *testing.T) {
				r, _, media := syntheticArchive(t)
				nativeIngestFixture(t, r, media, 1)
				j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
				catMust(t, e)
				decoder := decoderExecutable
				if late {
					decoderExecutable = filepath.Join(t.TempDir(), "missing")
				}
				e = ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					return syntheticResponse(req, raw, kind), nil
				}), j)
				decoderExecutable = decoder
				catMust(t, e)
				if late {
					requirePrivateOriginal(t, r, j.id)
					catMust(t, examineOriginal(ctx, r, testPodcastID, j.id, nil))
				}
				v, e := readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
				catMust(t, e)
				if v.Protection != "" || v.Format != "mp3" || len(v.Findings) != 1 || v.Findings[0] != mediaFindingText[findingType] {
					t.Fatal(v.Protection, v.Format, v.Findings)
				}
			})
		}
	}
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	page := bytes.Repeat([]byte("<p>Please sign in</p>"), 1000)
	if e = ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return syntheticResponse(req, page, "text/html"), nil
	}), j); !errors.Is(e, errMediaHeld) {
		t.Fatal("page accepted as audio", e)
	}
}

func TestCompanionAudioCutTransferRefused(t *testing.T) {
	_, cut := transferFixtures(t)
	r, _, media := syntheticArchive(t)
	nativeIngestFixture(t, r, media, 1)
	catMust(t, os.WriteFile(filepath.Join(anchorDir(r.staging), "trailer"), cut, 0600))
	f, e := inspectIntentFile(r.staging, "trailer")
	catMust(t, e)
	defer f.close()
	if _, e = qualifyCompanionAudio(t.Context(), r, testPodcastID, "https://example.invalid/trailer.mp3", "trailer", f, false); !errors.Is(e, errMediaLength) {
		t.Fatal("possibly broken-off recording accepted", e)
	}
}
