package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// Separate costly independent fixture families so the exhaustive race
// scheduler can distribute them without increasing the package deadline.
type replacementRecoveryFormat struct{ name, mime string }

func TestPassthroughReplacementRecovery(t *testing.T) {
	testPassthroughReplacementRecovery(t, []replacementRecoveryFormat{
		{"aac.m4a", "audio/mp4"}, {"alac.m4a", "audio/mp4"}, {"audio.m4b", "audio/mp4"}, {"chapters.m4b", "audio/mp4"},
	})
}
func TestPassthroughReplacementRecoveryRemaining(t *testing.T) {
	testPassthroughReplacementRecovery(t, []replacementRecoveryFormat{
		{"audio.mp4", "video/mp4"}, {"audio.flac", "audio/flac"}, {"vorbis.ogg", "audio/ogg"}, {"audio.opus", "audio/opus"},
	})
}
func testPassthroughReplacementRecovery(t *testing.T, formats []replacementRecoveryFormat) {
	t.Helper()
	for _, tc := range formats {
		t.Run(tc.name, func(t *testing.T) {
			raw, e := os.ReadFile("testdata/media/" + tc.name)
			catMust(t, e)
			// Replace only a safe descriptive field, retaining the complete codec
			// payload. For Ogg, recompute every page checksum after the replacement.
			changed := bytes.ReplaceAll(raw, []byte("Synthetic tone"), []byte("Synthetic song"))
			if bytes.Equal(raw, changed) {
				t.Fatal("fixture title not found")
			}
			if bytes.HasPrefix(changed, []byte("OggS")) {
				for pos := 0; pos < len(changed); {
					n := int(changed[pos+26])
					end := pos + 27 + n
					for _, l := range changed[pos+27 : end] {
						end += int(l)
					}
					clear(changed[pos+22 : pos+26])
					binary.LittleEndian.PutUint32(changed[pos+22:], oggCRC(changed[pos:end]))
					pos = end
				}
			}
			for _, step := range []string{"after-repair-approval", "after-repair-exchange", "after-repair-history"} {
				t.Run(step, func(t *testing.T) {
					ctx := context.Background()
					r, config, media := syntheticArchive(t)
					seedCatalogue(t, r.catalogue)
					catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
					catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
					item := sampleItem("synthetic-replacement", "Synthetic episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio/"+tc.name)
					item.Enclosure.Length = strconv.Itoa(len(raw))
					item.Enclosure.Type = tc.mime
					catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
					j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
					catMust(t, e)
					client := func(data []byte) HTTPClient {
						return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
							if req.URL.String() != item.Enclosure.URL {
								t.Fatal("unexpected locator")
							}
							return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": {tc.mime}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
						})
					}
					catMust(t, ingestCatalogueEpisode(ctx, r, client(raw), j))
					var name, format string
					catMust(t, r.catalogue.read(ctx, func(c *sql.Conn) error {
						return c.QueryRowContext(ctx, `SELECT n.exact_name,e.format FROM path_claims n JOIN episodes e ON e.episode_id=n.episode_id WHERE e.episode_id=?`, j.id).Scan(&name, &format)
					}))
					path := filepath.Join(media, j.folder, name)
					repairBytes(t, path, raw)
					damaged := []byte("synthetic damaged original")
					catMust(t, os.WriteFile(path, damaged, 0640))
					p, e := previewRepair(ctx, r, testPodcastID, j.id, "", "damaged-exact", "upstream", localRepairAuthority(), client(changed), syntheticExchange, nil)
					catMust(t, e)
					if !repairReplacement(p.Mode) || p.Candidate != catalogueDigest(changed) {
						t.Fatal("nonmatching candidate not recognized")
					}
					if e = confirmExactRepair(ctx, r, testPodcastID, j.id, p.Transaction, p.Token, "damaged-exact", syntheticExchange, nil); e == nil {
						t.Fatal("replacement accepted as exact")
					}
					repairBytes(t, path, damaged)
					fault := errors.New("synthetic interruption")
					e = confirmExactRepair(ctx, r, testPodcastID, j.id, p.Transaction, p.Token, p.Mode, syntheticExchange, func(s string) error {
						if s == step {
							return fault
						}
						return nil
					})
					if !errors.Is(e, fault) {
						t.Fatal("fault not reached", e)
					}
					if step == "after-repair-approval" {
						repairBytes(t, path, damaged)
					} else {
						repairBytes(t, path, changed)
						if step == "after-repair-exchange" {
							repairBytes(t, filepath.Join(media, archivePrivate, archiveStaging, p.Transaction+".mp3"), damaged)
						}
					}
					catMust(t, r.Close())
					for range 2 {
						rr, e := acquireArchiveRoots(ctx, config, media, false)
						catMust(t, e)
						e = recoverRepairWithQualification(ctx, rr, p.Transaction, syntheticExchange)
						if !errors.Is(e, sql.ErrNoRows) {
							catMust(t, e)
						}
						repairBytes(t, path, changed)
						catalogueCount(t, rr.catalogue, "intents", 0)
						catalogueCount(t, rr.catalogue, "repair_history", 1)
						catMust(t, rr.catalogue.read(ctx, func(c *sql.Conn) error {
							var f, tag, hash, rawHash, origin, previous, previousRaw, candidate, damagedHash string
							e := c.QueryRowContext(ctx, `SELECT e.format,e.tag_status,e.final_sha256,e.raw_sha256,e.hash_origin,h.previous_sha256,h.previous_raw_sha256,h.candidate_raw_sha256,h.damaged_sha256 FROM episodes e JOIN repair_history h ON h.episode_id=e.episode_id WHERE e.episode_id=?`, j.id).Scan(&f, &tag, &hash, &rawHash, &origin, &previous, &previousRaw, &candidate, &damagedHash)
							if e != nil {
								return e
							}
							if f != format || tag != "passthrough" || hash != catalogueDigest(changed) || rawHash != hash || candidate != hash || origin != "approved_replacement" || previous != catalogueDigest(raw) || previousRaw != previous || damagedHash != catalogueDigest(damaged) {
								t.Fatal("replacement provenance changed")
							}
							return nil
						}))
						catMust(t, rr.Close())
					}
				})
			}
		})
	}
}
