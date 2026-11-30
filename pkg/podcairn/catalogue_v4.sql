-- Native media qualification and opt-in private RSS. No archived paths or bytes change.
CREATE TABLE intents_v4 (
    txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL UNIQUE REFERENCES episodes(episode_id),
    kind TEXT NOT NULL CHECK(kind IN ('acquire','repair')),
    phase TEXT NOT NULL CHECK(phase IN ('acquiring','prepared','repair_preview','repair_cancel_cleanup','repair_approved','repair_exchanged','repair_abandon_cleanup','published_cleanup')),
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=0),
    staged_basename TEXT NOT NULL UNIQUE CHECK(length(staged_basename) BETWEEN 1 AND 255 AND staged_basename NOT IN ('.','..') AND instr(staged_basename,'/')=0 AND instr(staged_basename,char(92))=0 AND instr(staged_basename,char(0))=0),
    stage_mount TEXT,
    stage_device TEXT,
    stage_inode TEXT,
    raw_mount TEXT,
    raw_device TEXT,
    raw_inode TEXT,
    final_name TEXT,
    prepared_size INTEGER CHECK(prepared_size>=0),
    prepared_sha256 TEXT CHECK(length(prepared_sha256)=64 AND prepared_sha256 NOT GLOB '*[^0-9a-f]*'),
    prepared_format TEXT CHECK(prepared_format IN ('mp3','m4a','m4b','mp4','flac','ogg','opus')),
    prepared_tag_status TEXT CHECK(prepared_tag_status IN ('verified','passthrough')),
    raw_sha256 TEXT CHECK(length(raw_sha256)=64 AND raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    final_mount TEXT,
    final_device TEXT,
    final_inode TEXT,
    expected_old_sha256 TEXT CHECK(length(expected_old_sha256)=64 AND expected_old_sha256 NOT GLOB '*[^0-9a-f]*'),
    expected_old_size INTEGER CHECK(expected_old_size>=0),
    expected_old_origin TEXT CHECK(expected_old_origin IN ('acquired_final','approved_replacement')),
    expected_old_raw_sha256 TEXT CHECK(length(expected_old_raw_sha256)=64 AND expected_old_raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size>=0),
    old_mount TEXT,
    old_device TEXT,
    old_inode TEXT,
    preview_expires_at TEXT,
    repair_mode TEXT CHECK(repair_mode IN ('missing-exact','damaged-exact','missing-replacement','damaged-replacement')),
    repair_source_kind TEXT CHECK(repair_source_kind IN ('backup','upstream')),
    repair_source_ref TEXT CHECK(length(repair_source_ref)=64 AND repair_source_ref NOT GLOB '*[^0-9a-f]*'),
    repair_authority TEXT,
    preview_token_sha256 TEXT CHECK(length(preview_token_sha256)=64 AND preview_token_sha256 NOT GLOB '*[^0-9a-f]*'),
    target_dir_mount TEXT,
    target_dir_device TEXT,
    target_dir_inode TEXT,
    reserved_bytes INTEGER NOT NULL DEFAULT 0 CHECK(reserved_bytes>=0),
    approved_sha256 TEXT CHECK(length(approved_sha256)=64 AND approved_sha256 NOT GLOB '*[^0-9a-f]*'),
    confirmation_fingerprint TEXT UNIQUE CHECK(length(confirmation_fingerprint)=64 AND confirmation_fingerprint NOT GLOB '*[^0-9a-f]*'),
    cancel_stage_sha256 TEXT CHECK(length(cancel_stage_sha256)=64 AND cancel_stage_sha256 NOT GLOB '*[^0-9a-f]*'),
    cancel_stage_size INTEGER CHECK(cancel_stage_size BETWEEN 0 AND reserved_bytes),
    cancel_stage_mode INTEGER CHECK(cancel_stage_mode IN (384,416)),
    cancel_stage_stamp TEXT CHECK(length(cancel_stage_stamp) BETWEEN 7 AND 100),
    cancel_raw_sha256 TEXT CHECK(length(cancel_raw_sha256)=64 AND cancel_raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    cancel_raw_size INTEGER CHECK(cancel_raw_size BETWEEN 0 AND 2147483649),
    cancel_raw_stamp TEXT CHECK(length(cancel_raw_stamp) BETWEEN 7 AND 100),
    held_reason TEXT,
    CHECK((cancel_stage_sha256 IS NULL)=(cancel_stage_size IS NULL) AND (cancel_stage_sha256 IS NULL)=(cancel_stage_mode IS NULL) AND (cancel_stage_sha256 IS NULL)=(cancel_stage_stamp IS NULL) AND (cancel_raw_sha256 IS NULL)=(cancel_raw_size IS NULL) AND (cancel_raw_sha256 IS NULL)=(cancel_raw_stamp IS NULL)),
    -- An unfinished upstream preview may record both exact scratch proofs
    -- before raw removal. They authorize only private scratch cancellation;
    -- the ready-preview transaction clears them with the raw identity.
    CHECK(phase='repair_cancel_cleanup' OR (cancel_stage_sha256 IS NULL AND cancel_raw_sha256 IS NULL) OR (kind='repair' AND phase='repair_preview' AND repair_source_kind IS 'upstream' AND stage_inode IS NOT NULL AND raw_inode IS NOT NULL AND cancel_stage_sha256 IS NOT NULL AND cancel_stage_size>0 AND cancel_stage_mode IS 416 AND cancel_raw_sha256 IS NOT NULL AND cancel_raw_size BETWEEN 1 AND 2147483648 AND prepared_sha256 IS NULL AND preview_token_sha256 IS NULL AND preview_expires_at IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL)),
    CHECK(phase!='repair_cancel_cleanup' OR ((stage_inode IS NULL)=(cancel_stage_sha256 IS NULL) AND (raw_inode IS NULL)=(cancel_raw_sha256 IS NULL) AND (prepared_sha256 IS NULL OR (cancel_stage_sha256 IS prepared_sha256 AND cancel_stage_size IS prepared_size AND cancel_stage_mode IS 416)))),
    CHECK((stage_mount IS NULL AND stage_device IS NULL AND stage_inode IS NULL) OR (stage_mount IS NOT NULL AND stage_device IS NOT NULL AND stage_inode IS NOT NULL)),
    CHECK((raw_mount IS NULL AND raw_device IS NULL AND raw_inode IS NULL) OR (raw_mount IS NOT NULL AND raw_device IS NOT NULL AND raw_inode IS NOT NULL)),
    CHECK(kind!='acquire' OR phase='acquiring' OR raw_inode IS NULL),
    CHECK((final_mount IS NULL AND final_device IS NULL AND final_inode IS NULL) OR (final_mount IS NOT NULL AND final_device IS NOT NULL AND final_inode IS NOT NULL)),
    CHECK((old_mount IS NULL AND old_device IS NULL AND old_inode IS NULL) OR (old_mount IS NOT NULL AND old_device IS NOT NULL AND old_inode IS NOT NULL)),
    CHECK((kind='acquire' AND phase IN ('acquiring','prepared','published_cleanup')) OR (kind='repair' AND phase IN ('repair_preview','repair_cancel_cleanup','repair_approved','repair_exchanged','repair_abandon_cleanup','published_cleanup'))),
    CHECK(kind!='acquire' OR phase='acquiring' OR (stage_inode IS NOT NULL AND final_name IS NOT NULL AND prepared_size IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_format IS NOT NULL AND prepared_tag_status IS NOT NULL AND raw_sha256 IS NOT NULL)),
    CHECK(kind!='repair' OR (repair_mode IS NOT NULL AND repair_source_kind IS NOT NULL AND expected_old_raw_sha256 IS NOT NULL AND repair_source_ref IS NOT NULL AND repair_authority IS NOT NULL AND target_dir_mount IS NOT NULL AND target_dir_device IS NOT NULL AND target_dir_inode IS NOT NULL AND expected_old_sha256 IS NOT NULL AND expected_old_size IS NOT NULL AND expected_old_size>0 AND expected_old_origin IS NOT NULL AND final_name IS NOT NULL AND reserved_bytes BETWEEN 1 AND 2147483648 AND (repair_source_kind!='backup' OR reserved_bytes=expected_old_size))),
    CHECK(kind!='repair' OR phase NOT IN ('repair_preview','repair_cancel_cleanup') OR (approved_sha256 IS NULL AND confirmation_fingerprint IS NULL)),
    CHECK(kind!='repair' OR phase IN ('repair_preview','repair_cancel_cleanup') OR (approved_sha256 IS NOT NULL AND confirmation_fingerprint IS NOT NULL AND stage_inode IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_size IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL)),
    CHECK(kind!='repair' OR (prepared_sha256 IS NULL OR (prepared_size BETWEEN 1 AND reserved_bytes AND ((repair_mode IN ('missing-exact','damaged-exact') AND prepared_sha256=expected_old_sha256 AND prepared_size=expected_old_size) OR (repair_mode IN ('missing-replacement','damaged-replacement') AND repair_source_kind='upstream' AND raw_sha256 IS NOT NULL AND (prepared_sha256!=expected_old_sha256 OR prepared_size!=expected_old_size))))) AND (approved_sha256 IS NULL OR approved_sha256=prepared_sha256)),
    CHECK(kind!='repair' OR (prepared_sha256 IS NULL)=(prepared_size IS NULL)),
    CHECK(kind!='repair' OR prepared_sha256 IS NULL OR (stage_inode IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL AND ((prepared_format IS 'mp3' AND prepared_tag_status IS 'verified') OR (prepared_format IN ('m4a','m4b','mp4','flac','ogg','opus') AND prepared_tag_status IS 'passthrough')))),
    CHECK(prepared_format IS NULL AND prepared_tag_status IS NULL OR ((prepared_format IS 'mp3' AND prepared_tag_status IS 'verified') OR (prepared_format IN ('m4a','m4b','mp4','flac','ogg','opus') AND prepared_tag_status IS 'passthrough'))),
    CHECK(prepared_tag_status IS NOT 'passthrough' OR repair_source_kind IS 'backup' OR raw_sha256 IS prepared_sha256),
    CHECK(kind!='repair' OR phase IN ('repair_preview','repair_cancel_cleanup') OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='upstream' OR prepared_sha256 IS NULL OR (raw_sha256 IS NOT NULL AND raw_inode IS NULL)),
    CHECK(kind!='repair' OR repair_source_kind!='backup' OR (raw_sha256 IS NULL AND raw_inode IS NULL)),
    CHECK(kind!='repair' OR repair_source_kind!='backup' OR repair_mode IN ('missing-exact','damaged-exact')),
    CHECK(kind!='repair' OR repair_mode NOT IN ('missing-exact','missing-replacement') OR (phase!='repair_exchanged' AND old_inode IS NULL AND damaged_sha256 IS NULL AND damaged_size IS NULL)),
    CHECK(kind!='repair' OR repair_mode NOT IN ('damaged-exact','damaged-replacement') OR (old_inode IS NOT NULL AND damaged_sha256 IS NOT NULL AND damaged_size IS NOT NULL AND (damaged_sha256!=expected_old_sha256 OR damaged_size!=expected_old_size)))
) STRICT;
-- The locked migration preserves admitted native and restricted copied journals.
-- Preserve the column order and prior evidence, including copied-identity holds.
INSERT INTO intents_v4 SELECT * FROM intents;
DROP TABLE intents;
ALTER TABLE intents_v4 RENAME TO intents;
CREATE INDEX repair_preview_expiry ON intents(preview_expires_at) WHERE kind='repair' AND phase='repair_preview' AND held_reason IS NULL;
CREATE TABLE rss_global (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    activation_id TEXT NOT NULL CHECK(length(activation_id)=32 AND activation_id NOT GLOB '*[^0-9a-f]*')
) STRICT;
CREATE TABLE rss_podcasts (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id),
    activation_id TEXT NOT NULL CHECK(length(activation_id)=32 AND activation_id NOT GLOB '*[^0-9a-f]*')
) STRICT;
CREATE TABLE rss_grants (
    grant_id TEXT PRIMARY KEY CHECK(length(grant_id)=32 AND grant_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    salt TEXT NOT NULL CHECK(length(salt)=64 AND salt NOT GLOB '*[^0-9a-f]*'),
    verifier TEXT NOT NULL CHECK(length(verifier)=64 AND verifier NOT GLOB '*[^0-9a-f]*'),
    created_at TEXT NOT NULL,
    client_label TEXT NOT NULL DEFAULT '' CHECK(length(client_label)<=40 AND length(CAST(client_label AS BLOB))<=160)
) STRICT;
CREATE INDEX rss_grants_scope ON rss_grants(podcast_id);
-- Preserve the exact deletion authorization and monotonic progress. Only
-- the operational hold can be lifted by physical revalidation; copied
-- restores may strengthen any prior hold, never release it.
DROP TRIGGER immutable_deletion_intent;
CREATE TRIGGER immutable_deletion_intent BEFORE UPDATE ON deletion_intents WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.generation!=OLD.generation OR NEW.folder_mount!=OLD.folder_mount OR NEW.folder_device!=OLD.folder_device OR NEW.folder_inode!=OLD.folder_inode OR NEW.approved_at!=OLD.approved_at OR
    (OLD.phase='catalogue' AND NEW.phase!='catalogue') OR
    (OLD.held_reason IS NOT NULL AND NEW.held_reason IS NOT OLD.held_reason AND NOT (OLD.held_reason='identity-or-namespace-unverified' AND NEW.held_reason IS NULL) AND NEW.held_reason IS NOT 'restored-identity-unverified')
BEGIN SELECT RAISE(ABORT,'immutable deletion authorization'); END;
PRAGMA user_version=4;

-- A bounded, durable privacy restriction for incomplete observed media
-- context. Unlike legacy missing identity/history, this does not forbid
-- acquisition whose output uses generic labels and qualified media.
CREATE TABLE media_context_restrictions (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    reason TEXT NOT NULL CHECK(reason IN ('interrupted-context','locator-capacity','locator-unqualified'))
) STRICT;

-- One bounded recovery cursor per subscription, never a per-attempt log.
CREATE TABLE requalification_retry (
 podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 retry_at INTEGER NOT NULL CHECK(retry_at>=0),
 last_ordinal INTEGER NOT NULL CHECK(last_ordinal BETWEEN 1 AND 4294967295)
) STRICT;

-- Fixed cardinality per subscription; no row per attempt or episode.
CREATE TABLE upstream_retry (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 operation TEXT NOT NULL CHECK(operation IN ('feed','media','cover','server')),
 failures INTEGER NOT NULL CHECK(failures BETWEEN 1 AND 7),
 retry_at INTEGER NOT NULL CHECK(retry_at>=0),
 PRIMARY KEY(podcast_id,operation)
) STRICT;

-- Compact identity evidence, not an event log. Full-width digests avoid
-- conflating unrelated GUIDs or locators. A stable signature can be resolved
-- by fresh corroboration; contradictory or incomplete evidence stays held.
CREATE TABLE identity_overflow (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 identity_sha256 TEXT NOT NULL CHECK(length(identity_sha256)=64 AND identity_sha256 NOT GLOB '*[^0-9a-f]*'),
 title_sha256 TEXT NOT NULL CHECK(length(title_sha256) IN (0,64) AND title_sha256 NOT GLOB '*[^0-9a-f]*'),
 published_sha256 TEXT NOT NULL CHECK(length(published_sha256) IN (0,64) AND published_sha256 NOT GLOB '*[^0-9a-f]*'),
 partial_locator_sha256 TEXT NOT NULL CHECK(length(partial_locator_sha256) IN (0,64) AND partial_locator_sha256 NOT GLOB '*[^0-9a-f]*'),
 advisory_length INTEGER NOT NULL CHECK(advisory_length>=0),
 -- NULL until an actual complete witness (not merely combined fields).
 source_generation INTEGER CHECK(source_generation>=0),
 partial_source_generation INTEGER NOT NULL CHECK(partial_source_generation>=0),
 ambiguous INTEGER NOT NULL CHECK(ambiguous IN (0,1)),
 PRIMARY KEY(podcast_id,identity_sha256)
) STRICT, WITHOUT ROWID;

-- A missing historic locator remains recorded. A new accepted singleton may
-- establish current authority without claiming historical completeness.
CREATE TABLE locator_revalidations (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 generation INTEGER NOT NULL CHECK(generation>=0),
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 8192)
) STRICT;

CREATE INDEX observation_episode_kind ON observations(podcast_id,episode_id,kind);

-- A hard identity-capacity refusal does not accept a new feed snapshot.
-- Bounded proof rows permit only independently corroborated existing work
-- under the previous exact accepted source/generation/locator.
CREATE TABLE feed_capacity_limits (
 podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE
) STRICT;
CREATE TABLE capacity_revalidations (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 podcast_id TEXT NOT NULL REFERENCES feed_capacity_limits(podcast_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 generation INTEGER NOT NULL CHECK(generation>=0),
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 8192)
) STRICT;
CREATE INDEX capacity_revalidations_scope ON capacity_revalidations(podcast_id);

-- Artwork reserves its name before publication. A claim alone is not evidence
-- that a file is available; evidence and published_cleanup commit together.
CREATE TABLE artwork_intents (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id),
    claim_key TEXT NOT NULL CHECK(claim_key='cover.jpg'),
    staged_basename TEXT NOT NULL UNIQUE CHECK(length(staged_basename)=38 AND substr(staged_basename,1,6)='cover-' AND substr(staged_basename,7) NOT GLOB '*[^0-9a-f]*'),
    folder_mount TEXT NOT NULL, folder_device TEXT NOT NULL, folder_inode TEXT NOT NULL,
    stage_mount TEXT, stage_device TEXT, stage_inode TEXT,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=0),
    snapshot_sha256 TEXT NOT NULL CHECK(length(snapshot_sha256)=64 AND snapshot_sha256 NOT GLOB '*[^0-9a-f]*'),
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size>0),
    phase TEXT NOT NULL CHECK(phase IN ('staging','prepared','cancel_cleanup','published_cleanup')),
    restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1)),
    FOREIGN KEY(podcast_id,claim_key) REFERENCES path_claims(podcast_id,claim_key),
    CHECK((stage_inode IS NULL AND stage_mount IS NULL AND stage_device IS NULL AND phase='staging') OR (stage_inode IS NOT NULL AND stage_mount IS NOT NULL AND stage_device IS NOT NULL))
) STRICT;
