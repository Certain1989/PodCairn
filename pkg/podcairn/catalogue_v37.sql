-- Additions of schema 37 to the frozen schema 36. A new catalogue applies both
-- files; an existing one only applies this file, so both end up identical.

-- The last completed examination of an episode's audio. rules is the revision
-- of PodCairn's checks (see mediaRules): audio examined by an earlier revision,
-- or without a row, is examined once more. An examination that could not be
-- completed, for example because the decoder did not run, leaves no row.
-- first_at is when this revision first gave a result without a break since.
CREATE TABLE media_assessments (
    episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
    rules INTEGER NOT NULL CHECK(rules BETWEEN 1 AND 4294967295),
    first_at INTEGER NOT NULL CHECK(first_at BETWEEN 0 AND 253402300799999),
    assessed_at INTEGER NOT NULL CHECK(assessed_at BETWEEN 0 AND 253402300799999)
) STRICT;

-- What that examination noticed about the publisher's file. A finding does not
-- decide about delivery; that remains with protected_originals and phase.
CREATE TABLE media_findings (
    episode_id TEXT NOT NULL REFERENCES media_assessments(episode_id) ON DELETE CASCADE,
    finding TEXT NOT NULL CHECK(length(finding) BETWEEN 1 AND 64 AND finding NOT GLOB '*[^a-z0-9-]*'),
    PRIMARY KEY(episode_id,finding)
) STRICT;

-- How the stored original was received: facts that only the publisher's server
-- could tell, and only then. final_address is where the redirects ended; like
-- every media address it can hold personal tokens and is never published. A
-- header the server did not send, or that is not usable text, is NULL. Audio
-- stored before schema 37 has no row, and none is ever made up for it.
-- completeness says what proves that nothing is missing: the framing of the
-- transfer, only a size that equals the one in the feed, or nothing. While the
-- owner decides about a replacement, its receipt stands beside the original's.
CREATE TABLE media_receipts (
    episode_id TEXT NOT NULL REFERENCES episodes(episode_id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    received_at INTEGER NOT NULL CHECK(received_at BETWEEN 0 AND 253402300799999),
    final_address TEXT NOT NULL CHECK(length(CAST(final_address AS BLOB)) BETWEEN 1 AND 32768),
    content_type TEXT CHECK(length(CAST(content_type AS BLOB)) BETWEEN 1 AND 1024),
    last_modified TEXT CHECK(length(CAST(last_modified AS BLOB)) BETWEEN 1 AND 1024),
    etag TEXT CHECK(length(CAST(etag AS BLOB)) BETWEEN 1 AND 1024),
    announced_size INTEGER CHECK(announced_size BETWEEN 1 AND 1099511627776),
    completeness TEXT NOT NULL CHECK(completeness IN ('framed','feed-size','unproven')),
    PRIMARY KEY(episode_id,sha256)
) STRICT;

-- The attempt to make a repaired copy of a damaged private original for podcast
-- apps. The copy is never stored: recipe lists the ranges of the original it
-- consists of and the bytes in between, see delivery_recipe.go. size, sha256,
-- scan and duration describe the assembled copy, left_out the bytes of the
-- original that are not in it, and lost how many milliseconds of audio may be
-- missing or are silent. The row belongs to exactly one original and goes with
-- it. rules is as in media_assessments.
CREATE TABLE delivery_copies (
    episode_id TEXT PRIMARY KEY REFERENCES protected_originals(episode_id) ON DELETE CASCADE,
    original TEXT NOT NULL CHECK(length(original)=64 AND original NOT GLOB '*[^0-9a-f]*'),
    rules INTEGER NOT NULL CHECK(rules BETWEEN 1 AND 4294967295),
    made_at INTEGER NOT NULL CHECK(made_at BETWEEN 0 AND 253402300799999),
    outcome TEXT NOT NULL CHECK(length(outcome) BETWEEN 1 AND 64 AND outcome NOT GLOB '*[^a-z0-9-]*'),
    size INTEGER CHECK(size BETWEEN 1 AND 1099511627776),
    sha256 TEXT CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    scan TEXT CHECK(length(scan) BETWEEN 1 AND 256),
    duration INTEGER CHECK(duration BETWEEN 1 AND 315360000000),
    left_out INTEGER CHECK(left_out BETWEEN 0 AND 1099511627776),
    lost INTEGER CHECK(lost BETWEEN 0 AND 315360000000),
    recipe BLOB CHECK(length(recipe) BETWEEN 1 AND 1048576),
    CHECK((outcome='ready')=(recipe IS NOT NULL) AND (outcome='ready')=(size IS NOT NULL) AND (outcome='ready')=(sha256 IS NOT NULL) AND (outcome='ready')=(left_out IS NOT NULL) AND (outcome='ready')=(lost IS NOT NULL) AND (outcome='ready' OR scan IS NULL AND duration IS NULL))
) STRICT;

-- When a complete reading of the feed first no longer showed an episode. An
-- episode that was already gone before schema 37 has no row.
CREATE TABLE feed_absences (
    episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
    noticed_at INTEGER NOT NULL CHECK(noticed_at BETWEEN 0 AND 253402300799999)
) STRICT;

-- A mount or device number only holds for one run (see journal_mount.go), so
-- an approved deletion may be carried over to new ones. Everything else that
-- identifies its files stays immutable.
DROP TRIGGER immutable_deletion_file;
CREATE TRIGGER immutable_deletion_file BEFORE UPDATE ON deletion_files WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.claim_key!=OLD.claim_key OR NEW.exact_name!=OLD.exact_name OR NEW.episode_id IS NOT OLD.episode_id OR
    NEW.sha256!=OLD.sha256 OR NEW.size!=OLD.size OR NEW.file_inode!=OLD.file_inode OR
    (OLD.phase='pending' AND NEW.phase='removed') OR (OLD.phase='removed' AND NEW.phase!='removed') OR (OLD.phase='unlinking' AND NEW.phase='pending')
BEGIN SELECT RAISE(ABORT,'immutable deletion evidence'); END;

DROP TRIGGER immutable_deletion_intent;
CREATE TRIGGER immutable_deletion_intent BEFORE UPDATE ON deletion_intents WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.generation!=OLD.generation OR NEW.folder_inode!=OLD.folder_inode OR NEW.approved_at!=OLD.approved_at OR
    (OLD.phase='catalogue' AND NEW.phase!='catalogue') OR
    (OLD.held_reason IS NOT NULL AND NEW.held_reason IS NOT OLD.held_reason AND NOT (OLD.held_reason='identity-or-namespace-unverified' AND NEW.held_reason IS NULL) AND NEW.held_reason IS NOT 'restored-identity-unverified')
BEGIN SELECT RAISE(ABORT,'immutable deletion authorization'); END;

-- An unfinished repair may also replace an intact file that the publisher had
-- already delivered damaged. A CHECK cannot be changed, so the table is made
-- anew. Its only child is set aside with it: dropping a table also deletes the
-- rows that refer to it.
CREATE TABLE intents_36 AS SELECT * FROM intents;
CREATE TABLE repair_alternate_sources_36 AS SELECT * FROM repair_alternate_sources;
DROP TABLE repair_alternate_sources;
DROP TABLE intents;
CREATE TABLE "intents" (
    txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL UNIQUE REFERENCES episodes(episode_id),
    kind TEXT NOT NULL CHECK(kind IN ('acquire','repair')),
    phase TEXT NOT NULL CHECK(phase IN ('acquiring','prepared','repair_preview','repair_cancel_cleanup','repair_approved','repair_exchanged','repair_abandon_cleanup','published_cleanup')),
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=0),
    staged_basename TEXT NOT NULL UNIQUE CHECK(length(staged_basename) BETWEEN 1 AND 255 AND substr(staged_basename,1,1)!='.' AND instr(staged_basename,'/')=0 AND instr(staged_basename,char(92))=0 AND instr(staged_basename,char(0))=0),
    stage_mount TEXT,
    stage_device TEXT,
    stage_inode TEXT,
    raw_mount TEXT,
    raw_device TEXT,
    raw_inode TEXT,
    final_name TEXT CHECK(final_name IS NULL OR (length(CAST(final_name AS BLOB)) BETWEEN 1 AND 255 AND substr(final_name,1,1)!='.' AND instr(final_name,'/')=0 AND instr(final_name,char(92))=0 AND instr(final_name,char(0))=0)),
    prepared_size INTEGER CHECK(prepared_size BETWEEN 0 AND 1099511627776),
    prepared_sha256 TEXT CHECK(length(prepared_sha256)=64 AND prepared_sha256 NOT GLOB '*[^0-9a-f]*'),
    prepared_format TEXT CHECK(length(prepared_format) BETWEEN 1 AND 12 AND prepared_format NOT GLOB '*[^a-z0-9]*'),
    final_mount TEXT,
    final_device TEXT,
    final_inode TEXT,
    expected_old_sha256 TEXT CHECK(length(expected_old_sha256)=64 AND expected_old_sha256 NOT GLOB '*[^0-9a-f]*'),
    expected_old_size INTEGER CHECK(expected_old_size BETWEEN 0 AND 1099511627776),
    expected_old_origin TEXT CHECK(expected_old_origin IN ('acquired_final','approved_replacement')),
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size BETWEEN 0 AND 1099511627776),
    old_mount TEXT,
    old_device TEXT,
    old_inode TEXT,
    preview_expires_at INTEGER CHECK(preview_expires_at BETWEEN 0 AND 253402300799999),
    repair_mode TEXT CHECK(repair_mode IN ('missing-exact','damaged-exact','missing-replacement','damaged-replacement','defective-replacement')),
    repair_source_kind TEXT CHECK(repair_source_kind IN ('backup','upstream')),
    repair_source_ref TEXT CHECK(length(repair_source_ref)=64 AND repair_source_ref NOT GLOB '*[^0-9a-f]*'),
    repair_authority TEXT,
    preview_token_sha256 TEXT CHECK(length(preview_token_sha256)=64 AND preview_token_sha256 NOT GLOB '*[^0-9a-f]*'),
    target_dir_mount TEXT,
    target_dir_device TEXT,
    target_dir_inode TEXT,
    reserved_bytes INTEGER NOT NULL DEFAULT 0 CHECK(reserved_bytes BETWEEN 0 AND 1099511627776),
    approved_sha256 TEXT CHECK(length(approved_sha256)=64 AND approved_sha256 NOT GLOB '*[^0-9a-f]*'),
    confirmation_fingerprint TEXT UNIQUE CHECK(length(confirmation_fingerprint)=64 AND confirmation_fingerprint NOT GLOB '*[^0-9a-f]*'),
    cancel_stage_sha256 TEXT CHECK(length(cancel_stage_sha256)=64 AND cancel_stage_sha256 NOT GLOB '*[^0-9a-f]*'),
    cancel_stage_size INTEGER CHECK(cancel_stage_size BETWEEN 0 AND reserved_bytes),
    cancel_stage_mode INTEGER CHECK(cancel_stage_mode IN (384,416)),
    cancel_stage_stamp TEXT CHECK(length(cancel_stage_stamp) BETWEEN 7 AND 100),
    cancel_raw_sha256 TEXT CHECK(length(cancel_raw_sha256)=64 AND cancel_raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    cancel_raw_size INTEGER CHECK(cancel_raw_size BETWEEN 0 AND 1099511627776),
    cancel_raw_stamp TEXT CHECK(length(cancel_raw_stamp) BETWEEN 7 AND 100),
    held_reason TEXT CHECK(held_reason IS NULL OR (length(held_reason) BETWEEN 1 AND 64 AND held_reason NOT GLOB '*[^a-z0-9-]*')),
    CHECK((cancel_stage_sha256 IS NULL)=(cancel_stage_size IS NULL) AND (cancel_stage_sha256 IS NULL)=(cancel_stage_mode IS NULL) AND (cancel_stage_sha256 IS NULL)=(cancel_stage_stamp IS NULL) AND (cancel_raw_sha256 IS NULL)=(cancel_raw_size IS NULL) AND (cancel_raw_sha256 IS NULL)=(cancel_raw_stamp IS NULL)),
    -- An unfinished upstream preview may record both exact scratch proofs
    -- before raw removal. They authorize only private scratch cancellation;
    -- the ready-preview transaction clears them with the raw identity.
    CHECK(phase='repair_cancel_cleanup' OR (cancel_stage_sha256 IS NULL AND cancel_raw_sha256 IS NULL) OR (kind='repair' AND phase='repair_preview' AND repair_source_kind IS 'upstream' AND stage_inode IS NOT NULL AND raw_inode IS NOT NULL AND cancel_stage_sha256 IS NOT NULL AND cancel_stage_size>0 AND cancel_stage_mode IN (384,416) AND cancel_raw_sha256 IS NOT NULL AND cancel_raw_size BETWEEN 1 AND 1099511627776 AND prepared_sha256 IS NULL AND preview_token_sha256 IS NULL AND preview_expires_at IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL)),
    CHECK(phase!='repair_cancel_cleanup' OR ((stage_inode IS NULL)=(cancel_stage_sha256 IS NULL) AND (raw_inode IS NULL)=(cancel_raw_sha256 IS NULL) AND (prepared_sha256 IS NULL OR (cancel_stage_sha256 IS prepared_sha256 AND cancel_stage_size IS prepared_size AND cancel_stage_mode IN (384,416))))),
    CHECK((stage_mount IS NULL AND stage_device IS NULL AND stage_inode IS NULL) OR (stage_mount IS NOT NULL AND stage_device IS NOT NULL AND stage_inode IS NOT NULL)),
    CHECK((raw_mount IS NULL AND raw_device IS NULL AND raw_inode IS NULL) OR (raw_mount IS NOT NULL AND raw_device IS NOT NULL AND raw_inode IS NOT NULL)),
    CHECK(kind!='acquire' OR phase='acquiring' OR raw_inode IS NULL),
    CHECK((final_mount IS NULL AND final_device IS NULL AND final_inode IS NULL) OR (final_mount IS NOT NULL AND final_device IS NOT NULL AND final_inode IS NOT NULL)),
    CHECK((old_mount IS NULL AND old_device IS NULL AND old_inode IS NULL) OR (old_mount IS NOT NULL AND old_device IS NOT NULL AND old_inode IS NOT NULL)),
    CHECK((kind='acquire' AND phase IN ('acquiring','prepared','published_cleanup')) OR (kind='repair' AND phase IN ('repair_preview','repair_cancel_cleanup','repair_approved','repair_exchanged','repair_abandon_cleanup','published_cleanup'))),
    CHECK(kind!='acquire' OR phase='acquiring' OR (stage_inode IS NOT NULL AND final_name IS NOT NULL AND prepared_size IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_format IS NOT NULL)),
    CHECK(kind!='repair' OR (repair_mode IS NOT NULL AND repair_source_kind IS NOT NULL AND repair_source_ref IS NOT NULL AND repair_authority IS NOT NULL AND target_dir_mount IS NOT NULL AND target_dir_device IS NOT NULL AND target_dir_inode IS NOT NULL AND expected_old_sha256 IS NOT NULL AND expected_old_size IS NOT NULL AND expected_old_size>0 AND expected_old_origin IS NOT NULL AND final_name IS NOT NULL AND reserved_bytes BETWEEN 1 AND 1099511627776 AND (repair_source_kind!='backup' OR reserved_bytes=expected_old_size))),
    CHECK(kind!='repair' OR phase NOT IN ('repair_preview','repair_cancel_cleanup') OR (approved_sha256 IS NULL AND confirmation_fingerprint IS NULL)),
    CHECK(kind!='repair' OR phase IN ('repair_preview','repair_cancel_cleanup') OR (approved_sha256 IS NOT NULL AND confirmation_fingerprint IS NOT NULL AND stage_inode IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_size IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL)),
    CHECK(kind!='repair' OR (prepared_sha256 IS NULL OR (prepared_size BETWEEN 1 AND reserved_bytes AND ((repair_mode IN ('missing-exact','damaged-exact') AND prepared_sha256=expected_old_sha256 AND prepared_size=expected_old_size) OR (repair_mode IN ('missing-replacement','damaged-replacement','defective-replacement') AND repair_source_kind='upstream' AND (prepared_sha256!=expected_old_sha256 OR prepared_size!=expected_old_size))))) AND (approved_sha256 IS NULL OR approved_sha256=prepared_sha256)),
    CHECK((prepared_sha256 IS NULL)=(prepared_size IS NULL)),
    CHECK(prepared_size IS NULL OR prepared_size>0),
    CHECK(kind!='repair' OR prepared_sha256 IS NULL OR (stage_inode IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL AND prepared_format IS NOT NULL)),
    CHECK(kind!='repair' OR phase IN ('repair_preview','repair_cancel_cleanup') OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='upstream' OR prepared_sha256 IS NULL OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='backup' OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='backup' OR repair_mode IN ('missing-exact','damaged-exact')),
    CHECK(kind!='repair' OR repair_mode NOT IN ('missing-exact','missing-replacement') OR (phase!='repair_exchanged' AND old_inode IS NULL AND damaged_sha256 IS NULL AND damaged_size IS NULL)),
    CHECK(kind!='repair' OR repair_mode NOT IN ('damaged-exact','damaged-replacement') OR (old_inode IS NOT NULL AND damaged_sha256 IS NOT NULL AND damaged_size IS NOT NULL AND (damaged_sha256!=expected_old_sha256 OR damaged_size!=expected_old_size))),
    -- The file is still the one that was archived; the publisher delivered it damaged.
    CHECK(kind!='repair' OR repair_mode!='defective-replacement' OR (repair_source_kind='upstream' AND old_inode IS NOT NULL AND damaged_sha256 IS NOT NULL AND damaged_size IS NOT NULL AND damaged_sha256=expected_old_sha256 AND damaged_size=expected_old_size))
) STRICT;
CREATE INDEX repair_preview_expiry ON intents(preview_expires_at) WHERE kind='repair' AND phase='repair_preview' AND held_reason IS NULL;
CREATE INDEX intents_restore_review ON intents(txn_id) WHERE held_reason='restored-identity-unverified';
CREATE TABLE repair_alternate_sources (
 txn_id TEXT PRIMARY KEY REFERENCES intents(txn_id) ON DELETE CASCADE,
 locator TEXT NOT NULL, source_generation INTEGER NOT NULL CHECK(source_generation>=0)
) STRICT;
INSERT INTO intents SELECT * FROM intents_36;
INSERT INTO repair_alternate_sources SELECT * FROM repair_alternate_sources_36;
DROP TABLE repair_alternate_sources_36;
DROP TABLE intents_36;

PRAGMA user_version=37;
