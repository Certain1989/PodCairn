package podcairn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readHybridPair(t *testing.T) ([]byte, []byte) {
	t.Helper()
	read := func(name string) []byte {
		b, e := os.ReadFile("testdata/media/" + name + ".b64")
		catMust(t, e)
		raw, e := base64.StdEncoding.DecodeString(string(b))
		catMust(t, e)
		return raw
	}
	return read("hybrid.wv"), read("hybrid.wvc")
}

// The original synthetic encoder output was generated with libwavpack 5.8.1.
// Test-only libwavpack via its documented C API independently decodes the
// complete pair; it must restore different PCM than the playable lossy base.
const pairedWavPackProbe = `import ctypes as C, ctypes.util, hashlib, struct, sys
name=ctypes.util.find_library('wavpack')
assert name, 'test decoder libwavpack is unavailable'
lib=C.CDLL(name)
lib.WavpackOpenFileInput.argtypes=[C.c_char_p,C.c_char_p,C.c_int,C.c_int]
lib.WavpackOpenFileInput.restype=C.c_void_p
lib.WavpackUnpackSamples.argtypes=[C.c_void_p,C.POINTER(C.c_int32),C.c_uint32]
lib.WavpackUnpackSamples.restype=C.c_uint32
lib.WavpackGetNumErrors.argtypes=[C.c_void_p]
lib.WavpackGetNumErrors.restype=C.c_int
lib.WavpackCloseFile.argtypes=[C.c_void_p]
lib.WavpackCloseFile.restype=C.c_void_p
for flags in (0,1):
 err=C.create_string_buffer(80)
 ctx=lib.WavpackOpenFileInput(sys.argv[1].encode(),err,flags,0)
 assert ctx,err.value
 h=hashlib.sha256(); count=0; buf=(C.c_int32*4096)()
 while True:
  n=lib.WavpackUnpackSamples(ctx,buf,4096)
  if not n: break
  count+=n; assert count<=int(sys.argv[2])
  h.update(struct.pack('<'+'h'*n,*buf[:n]))
 assert lib.WavpackGetNumErrors(ctx)==0
 print(count,h.hexdigest())
 lib.WavpackCloseFile(ctx)
`

// Keep the native retention/repair regressions running on builders without
// the optional decoder. The dedicated media qualification job installs it
// and requires this independent check, including the complete PCM comparison.
func verifyIndependentWavPackPair(t *testing.T, path, samples, expected string) {
	t.Helper()
	t.Run("independent-decode", func(t *testing.T) {
		name := strings.TrimSpace(string(mediaTool(t, "python3", "-c", "import ctypes.util; print(ctypes.util.find_library('wavpack') or '')")))
		if name == "" {
			if os.Getenv("PODCAIRN_REQUIRE_MEDIA_TOOLS") == "1" {
				t.Fatal("required independent libwavpack decoder not installed")
			}
			t.Skip("optional independent libwavpack decoder not installed")
		}
		decoded := string(mediaTool(t, "python3", "-c", pairedWavPackProbe, path, samples))
		if decoded != expected {
			t.Fatal("independent paired PCM changed", decoded)
		}
	})
}

func TestWavPackCorrectionNative(t *testing.T) {
	ctx := context.Background()
	base, correction := readHybridPair(t)
	input := filepath.Join(t.TempDir(), "hybrid.wv")
	catMust(t, os.WriteFile(input, base, 0600))
	catMust(t, os.WriteFile(input+"c", correction, 0600))
	verifyIndependentWavPackPair(t, input, "24000", "24000 02ff6d22a97d0e2653d4067e0e800acb6dec1d12c422b67cf23f1c596c8d9dd3\n24000 118eb4da90b0dd9493cba9dedc9441842fda306fbc42e3e4169602be7d7373b1\n")
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	xml := `<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Hybrid</title><guid>pair</guid><enclosure url="https://example.invalid/hybrid.wv" type="audio/x-wavpack"/><podcast:alternateEnclosure type="audio/x-wavpack-correction"><podcast:source uri="https://example.invalid/declared-correction.bin"/></podcast:alternateEnclosure></item></channel></rss>`
	feed, e := ParseFeed([]byte(xml))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feed))
	catalogueCount(t, r.catalogue, "audio_alternates", 0)
	baseRequests, correctionRequests := 0, 0
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/hybrid.wv":
			baseRequests++
			return syntheticResponse(req, base, "audio/x-wavpack"), nil
		case "/declared-correction.bin":
			correctionRequests++
			return syntheticResponse(req, correction, wavPackCorrectionMIME), nil
		}
		t.Fatal("guessed locator")
		return nil, nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var asset, hash string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id,sha256 FROM companion_assets WHERE kind='wavpack-correction' AND state='retained' AND storage_kind='file'`).Scan(&asset, &hash)
	}))
	if baseRequests != 0 || correctionRequests != 1 || hash != catalogueDigest(correction) || !bytes.Equal(testCompanionOriginal(t, r, asset), correction) {
		t.Fatal("correction retention depended on audio or changed bytes")
	}
	unmatched := func(want int) {
		t.Helper()
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			got, e := unmatchedWavPackCorrections(ctx, q, testPodcastID)
			if e == nil && got != want {
				t.Fatalf("unmatched=%d want %d", got, want)
			}
			return e
		}))
	}
	unmatched(1)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	unmatched(0)
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	repairBytes(t, filepath.Join(media, v.folder, v.name), base)
	if baseRequests != 1 || correctionRequests != 1 {
		t.Fatal("unexpected fetch")
	}
	// The private correction is not advertised, and is never an audio enclosure
	// or a public raw companion. Consumer playback of the base is unchanged.
	if _, _, e = testFileCompanionContent(ctx, r, asset); e == nil {
		t.Fatal("correction exposed")
	}
	// Persist the pair and exact backup-based repair across restart and restore.
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	unmatched(0)
	catMust(t, os.WriteFile(testCompanionPath(t, r, asset), []byte("synthetic damage"), privateFileMode))
	req := localRequest{Archive: publicID(testPodcastID), Companion: asset, RepairMode: "damaged-exact", Action: "companion-repair-preview"}
	repair := func(req localRequest) (companionRepairReport, error) {
		return runLocalCompanionRepair(ctx, r, testPodcastID, req)
	}
	preview, e := repair(req)
	if errors.Is(e, errRepairUnsupported) {
		if preview.Status != "exchange-unqualified" {
			t.Fatal(preview, e)
		}
		// The production qualification refuses non-ext4/XFS mounts. Exercise
		// the journal on the synthetic test filesystem without changing it.
		t.Log("production exchange correctly refused; using synthetic exchange qualification")
		repair = func(req localRequest) (companionRepairReport, error) {
			return runLocalCompanionFileRepair(ctx, r, testPodcastID, req, syntheticCompanionExchange, nil)
		}
		preview, e = repair(req)
	}
	catMust(t, e)
	req.Action = "companion-repair-confirm"
	req.Transaction = preview.Transaction
	req.Token = preview.Token
	req.Confirm = true
	report, e := repair(req)
	catMust(t, e)
	if report.Status != "restored" {
		t.Fatal(report)
	}
	if !bytes.Equal(testCompanionOriginal(t, r, asset), correction) {
		t.Fatal("repair changed correction")
	}
	unmatched(0)
	catMust(t, r.Close())
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, backup, false, logical))
		r, e = acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
		catMust(t, e)
		unmatched(0)
		catMust(t, r.catalogue.fullIntegrity(ctx))
		if !bytes.Equal(testCompanionOriginal(t, r, asset), correction) {
			t.Fatal("restored correction changed")
		}
		catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
		meta, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
		catMust(t, e)
		catMust(t, beginConfirmedDeletion(ctx, r, testPodcastID, meta.Generation, 1, false, 1))
		done, e := processDeletion(ctx, r, testPodcastID, nil)
		catMust(t, e)
		if !done {
			t.Fatal("deletion incomplete")
		}
		for _, table := range []string{"wavpack_base_proofs", "wavpack_correction_bindings", "wavpack_correction_proofs"} {
			catalogueCount(t, r.catalogue, table, 0)
		}
		catMust(t, r.Close())
	}
}

func TestWavPackCorrectionNegative(t *testing.T) {
	ctx := context.Background()
	base, correction := readHybridPair(t)
	for _, raw := range [][]byte{base, correction[:len(correction)-1], append(append([]byte(nil), correction...), []byte("not a block")...)} {
		if _, e := wavPackEnvelope(ctx, bytes.NewReader(raw), int64(len(raw)), true); e == nil {
			t.Fatal("non-correction accepted")
		}
	}
	corrupt := append([]byte(nil), correction...)
	corrupt[len(corrupt)-32] ^= 1
	if _, e := wavPackEnvelope(ctx, bytes.NewReader(corrupt), int64(len(corrupt)), true); e == nil {
		t.Fatal("corrupt correction accepted")
	}
	f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><guid>pair</guid><title>Hybrid</title><podcast:alternateEnclosure type="audio/x-wavpack-correction"><podcast:source uri="https://example.invalid/only.wvc"/></podcast:alternateEnclosure></item></channel></rss>`))
	catMust(t, e)
	if f.Channel.Items[0].Enclosure.URL != "" {
		t.Fatal("correction selected as playable primary")
	}
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("synthetic-episode", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/one.wv")
	item.Enclosure.Type = "audio/wavpack"
	variant := []RSSEnclosure{{URL: "https://example.invalid/two.wv", Type: "audio/x-wavpack"}, {URL: "https://example.invalid/declared.wvc", Type: wavPackCorrectionMIME}}
	raw, e := json.Marshal(variant)
	catMust(t, e)
	item.AlternateJSON = string(raw)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	catalogueCount(t, r.catalogue, "wavpack_correction_bindings", 0)
	catalogueCount(t, r.catalogue, "companion_overflow", 1)
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		t.Fatal("ambiguous correction fetched", req.URL.Path)
		return nil, nil
	})
	done, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	if !done {
		t.Fatal("unexpected job")
	}
	raw, e = json.Marshal(variant[1:])
	catMust(t, e)
	item.AlternateJSON = string(raw)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(1), feedWith(item)))
	catalogueCount(t, r.catalogue, "wavpack_correction_bindings", 1)
	catalogueCount(t, r.catalogue, "companion_overflow", 0)
	// Different header envelope cannot become a matching pair merely because
	// the publisher repeats the locator. Checksum covers the altered header.
	original, e := wavPackEnvelope(ctx, bytes.NewReader(base), int64(len(base)), false)
	catMust(t, e)
	paired, e := wavPackEnvelope(ctx, bytes.NewReader(correction), int64(len(correction)), true)
	catMust(t, e)
	if original != paired || len(paired) != 64 || strings.Trim(paired, "0") == "" {
		t.Fatal("fixture envelope mismatch")
	}
}

// A v9 rebuild preserves existing BLOBs, file claims and an interrupted
// publication journal, including its original physical authority.
func TestWavPackCompanionJournalRestart(t *testing.T) {
	ctx := context.Background()
	r, config, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Episode</title><guid>synthetic</guid><description>Immutable note</description><enclosure url="https://example.invalid/audio.mp3" type="audio/mpeg"/><podcast:transcript url="https://example.invalid/transcript.txt" type="text/plain"/></item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), f))
	catMust(t, runCompanionBoundary(t, r, nil))
	catalogueCount(t, r.catalogue, "companion_files", 1)
	var asset string
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT asset_id FROM companion_files`).Scan(&asset)
	}))
	path := filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), companionFilename(asset))
	repairBytes(t, path, largeCompanionFixture())
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`UPDATE companion_declarations SET next_at=0`); return e }))
	interrupted := errors.New("synthetic interruption")
	e = runCompanionBoundary(t, r, func(step string) error {
		if step == "companion-prepared" {
			return interrupted
		}
		return nil
	})
	if !errors.Is(e, interrupted) {
		t.Fatal(e)
	}
	before, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, r.Close())
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	defer r.Close()
	after, e := loadCompanionFileIntent(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	if before != after {
		t.Fatal("journal authority changed")
	}

	catMust(t, finishCompanionFile(ctx, r, testPodcastID, nil))
	repairBytes(t, path, largeCompanionFixture())
	catalogueCount(t, r.catalogue, "companion_files", 1)
	catalogueCount(t, r.catalogue, "companion_file_intents", 0)
	var note []byte
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT body FROM companion_assets WHERE kind='notes'`).Scan(&note)
	}))
	if string(note) != "Immutable note" {
		t.Fatal("retained note changed")
	}
	catMust(t, r.catalogue.fullIntegrity(ctx))
}

// Assemble a longer synthetic paired publication from independently encoded
// blocks: adjust only the sample index, total sample count and corresponding
// block checksum. The independent decoder proves all samples of both streams.
func repeatHybridBlocks(t *testing.T, raw []byte, count int) []byte {
	t.Helper()
	if len(raw) < 36 || !bytes.Equal(raw[len(raw)-4:len(raw)-2], []byte{0x2f, 1}) {
		t.Fatal("fixture checksum layout changed")
	}
	out := make([]byte, 0, len(raw)*count)
	for i := range count {
		b := append([]byte(nil), raw...)
		binary.LittleEndian.PutUint32(b[12:], uint32(count*24000))
		binary.LittleEndian.PutUint32(b[16:], uint32(i*24000))
		sum := ^uint32(0)
		for j := 0; j < len(b)-4; j += 2 {
			sum = sum*3 + uint32(binary.LittleEndian.Uint16(b[j:]))
		}
		binary.LittleEndian.PutUint16(b[len(b)-2:], uint16(sum^(sum>>16)))
		out = append(out, b...)
	}
	return out
}

func TestLargeWavPackCorrectionNative(t *testing.T) {
	ctx := context.Background()
	base, correction := readHybridPair(t)
	smallCorrection := correction
	base = repeatHybridBlocks(t, base, 833)
	correction = repeatHybridBlocks(t, correction, 833)
	if int64(len(correction)) <= maxCompanionBytes {
		t.Fatal("fixture too small")
	}
	name := filepath.Join(t.TempDir(), "hybrid.wv")
	catMust(t, os.WriteFile(name, base, 0600))
	catMust(t, os.WriteFile(name+"c", correction, 0600))
	verifyIndependentWavPackPair(t, name, "19992000", "19992000 01a9e166319f3158797f174819ba55eb50cae3cbb4df1c8e91c9cfc8abbacedb\n19992000 3f72b0e60a4e4309224b82a12f8a33fea058367eda2302f991315a532ea3f23b\n")
	r, config, media := syntheticArchive(t)
	cfg := Config{ConfigDir: config, MediaDir: media, ManagementMode: "headless", LogFormat: "text", DownloadWorkers: 1, PollInterval: time.Hour}
	catMust(t, writeArchiveConfig(r, cfg, true))
	seedCatalogue(t, r.catalogue)
	catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	f, e := ParseFeed([]byte(`<rss xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example</title><item><title>Hybrid</title><guid>pair</guid><enclosure url="https://example.invalid/hybrid.wv" type="audio/x-wavpack"/><podcast:alternateEnclosure type="audio/x-wavpack-correction"><podcast:source uri="https://example.invalid/declared.wvc"/></podcast:alternateEnclosure></item></channel></rss>`))
	catMust(t, e)
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), f))
	responseCorrection := correction
	client := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/hybrid.wv":
			return syntheticResponse(req, base, "audio/x-wavpack"), nil
		case "/declared.wvc":
			return syntheticResponse(req, responseCorrection, wavPackCorrectionMIME), nil
		}
		t.Fatal("unexpected fetch")
		return nil, nil
	})
	_, e = acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
	catMust(t, e)
	var asset, hash string
	var n int64
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT a.asset_id,a.sha256,f.size FROM companion_assets a JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.kind='wavpack-correction'`).Scan(&asset, &hash, &n)
	}))
	if n != int64(len(correction)) || hash != catalogueDigest(correction) {
		t.Fatal("file-backed correction changed")
	}
	path := companionRepairPath(cfg, asset)
	repairBytes(t, path, correction)
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		n, e := unmatchedWavPackCorrections(ctx, q, testPodcastID)
		if e == nil && n != 0 {
			t.Fatal("large pair not matched")
		}
		return e
	}))
	// A valid but differently indexed correction cannot satisfy this pair.
	refresh := func(body []byte, want int) {
		t.Helper()
		responseCorrection = body
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.Exec(`UPDATE companion_declarations SET next_at=0,retry_at=0 WHERE kind='wavpack-correction'`)
			return e
		}))
		_, e := acquireCompanion(ctx, r, client, testPodcastID, newPassBudget(media))
		catMust(t, e)
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
			n, e := unmatchedWavPackCorrections(ctx, q, testPodcastID)
			if e == nil && n != want {
				t.Fatalf("unmatched correction count = %d, want %d", n, want)
			}
			return e
		}))
		repairBytes(t, path, correction)
	}
	refresh(smallCorrection, 1)
	refresh(correction, 0)
	catalogueCount(t, r.catalogue, "wavpack_correction_proofs", 2)
	catalogueCount(t, r.catalogue, "companion_files", 2)
	catMust(t, r.Close())
	backup := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, backup, false))
	t.Setenv("REPAIR_BACKUP_DIR", backup)
	catMust(t, os.Remove(path))
	r, e = acquireArchiveRoots(ctx, config, media, false)
	catMust(t, e)
	req := localRequest{Archive: publicID(testPodcastID), Companion: asset, RepairMode: "missing-exact", Action: "companion-repair-preview"}
	p, e := runLocalCompanionRepair(ctx, r, testPodcastID, req)
	catMust(t, e)
	req.Action = "companion-repair-confirm"
	req.Transaction = p.Transaction
	req.Token = p.Token
	req.Confirm = true
	report, e := runLocalCompanionRepair(ctx, r, testPodcastID, req)
	catMust(t, e)
	if report.Status != "restored" {
		t.Fatal(report)
	}
	repairBytes(t, path, correction)
	catMust(t, r.Close())
	target := emptyRestoreTargets(t, cfg)
	catMust(t, restoreArchiveMode(ctx, target, backup, false, true))
	r, e = acquireArchiveRoots(ctx, target.ConfigDir, target.MediaDir, false)
	catMust(t, e)
	defer r.Close()
	repairBytes(t, companionRepairPath(target, asset), correction)
	catMust(t, r.catalogue.fullIntegrity(ctx))
	catMust(t, editCatalogueMeta(ctx, r, testPodcastID, func(m *PodcastMeta) bool { return setRetirement(m, true) }))
	meta, e := loadCatalogueMeta(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, beginConfirmedDeletion(ctx, r, testPodcastID, meta.Generation, 1, false, 2))
	done, e := processDeletion(ctx, r, testPodcastID, nil)
	catMust(t, e)
	if !done {
		t.Fatal("deletion incomplete")
	}
	catalogueCount(t, r.catalogue, "wavpack_correction_proofs", 0)
	if _, e = os.Stat(companionRepairPath(target, asset)); !os.IsNotExist(e) {
		t.Fatal("correction file retained after confirmed deletion", e)
	}
}
