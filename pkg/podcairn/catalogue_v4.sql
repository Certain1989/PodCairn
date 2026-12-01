-- Rebuild the native episode format constraint with foreign keys enabled.
-- Temporary tables are transaction-local copies; old rows are compared by the migration driver.
CREATE TEMP TABLE saved_artwork_evidence AS SELECT * FROM artwork_evidence;
CREATE TEMP TABLE saved_repair_history AS SELECT * FROM repair_history;
CREATE TEMP TABLE saved_intents AS SELECT * FROM intents;
CREATE TEMP TABLE saved_observations AS SELECT * FROM observations;
CREATE TEMP TABLE saved_path_claims AS SELECT * FROM path_claims;
CREATE TEMP TABLE saved_episodes AS SELECT * FROM episodes;
DROP TABLE artwork_evidence;
DROP TABLE repair_history;
DROP TABLE intents;
DROP TABLE observations;
DROP TABLE path_claims;
DROP TABLE episodes;
CREATE TABLE episodes (
    episode_id TEXT PRIMARY KEY CHECK(length(episode_id)=32 AND episode_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    first_seen TEXT NOT NULL,
    identity_kind TEXT NOT NULL CHECK(identity_kind IN ('guid','guidless')),
    guid TEXT CHECK(length(CAST(guid AS BLOB)) BETWEEN 1 AND 8192),
    exact_locator TEXT,
    first_title TEXT NOT NULL,
    first_published TEXT,
    advisory_length INTEGER CHECK(advisory_length>0),
    current_locator TEXT,
    locator_source_generation INTEGER CHECK(locator_source_generation>=0),
    locator_history_unknown INTEGER NOT NULL DEFAULT 0 CHECK(locator_history_unknown IN (0,1)),
    title TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL DEFAULT '',
    publisher TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    published TEXT,
    availability TEXT NOT NULL DEFAULT 'unknown' CHECK(availability IN ('present','absent','unknown')),
    phase TEXT NOT NULL CHECK(phase IN ('pending','skipped','acquiring','prepared','archived','held')),
    ordinal INTEGER CHECK(ordinal BETWEEN 1 AND 4294967295),
    backfill INTEGER NOT NULL DEFAULT 0 CHECK(backfill IN (0,1)),
    format TEXT CHECK(length(format) BETWEEN 1 AND 12 AND format NOT GLOB '*[^a-z0-9]*'),
    tag_status TEXT NOT NULL DEFAULT 'pending' CHECK(tag_status IN ('pending','verified','passthrough','failed')),
    raw_sha256 TEXT CHECK(length(raw_sha256)=64 AND raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    final_size INTEGER CHECK(final_size>=0),
    final_sha256 TEXT CHECK(length(final_sha256)=64 AND final_sha256 NOT GLOB '*[^0-9a-f]*'),
    hash_origin TEXT CHECK(hash_origin IN ('acquired_final','approved_replacement')),
    verification_status TEXT NOT NULL DEFAULT 'unknown' CHECK(verification_status IN ('unknown','unbaselined','observed_baseline','verified','missing','mismatch','unreadable','unstable','ambiguous','unsupported')),
    checked_at TEXT,
    error_code TEXT,
    UNIQUE(podcast_id,episode_id),
    UNIQUE(podcast_id,guid),
    UNIQUE(podcast_id,ordinal),
    CHECK((identity_kind='guid')=(guid IS NOT NULL)),
    CHECK((current_locator IS NULL)=(locator_source_generation IS NULL)),
    CHECK((final_sha256 IS NULL)=(hash_origin IS NULL)),
    CHECK(final_sha256 IS NULL OR final_size IS NOT NULL),
    CHECK(verification_status NOT IN ('verified','observed_baseline') OR final_sha256 IS NOT NULL),
    CHECK(phase!='archived' OR (final_size IS NOT NULL AND final_sha256 IS NOT NULL AND raw_sha256 IS NOT NULL AND format IS NOT NULL AND ordinal IS NOT NULL AND tag_status IN ('verified','passthrough')))
) STRICT;
CREATE INDEX episode_detail ON episodes(podcast_id,coalesce(published,'') DESC,episode_id);
CREATE INDEX episode_work ON episodes(podcast_id,phase,ordinal,episode_id);
CREATE INDEX episode_locator ON episodes(podcast_id,identity_kind,exact_locator);
INSERT INTO episodes SELECT * FROM saved_episodes;
DROP TABLE saved_episodes;
CREATE TRIGGER immutable_episode BEFORE UPDATE ON episodes WHEN
    NEW.episode_id!=OLD.episode_id OR NEW.podcast_id!=OLD.podcast_id OR
    (OLD.ordinal IS NOT NULL AND NEW.ordinal IS NOT OLD.ordinal) OR
    NEW.first_seen!=OLD.first_seen OR NEW.backfill!=OLD.backfill
BEGIN SELECT RAISE(ABORT,'immutable episode'); END;
CREATE TRIGGER preserve_archived BEFORE UPDATE ON episodes WHEN OLD.phase='archived' AND NEW.phase!='archived'
BEGIN SELECT RAISE(ABORT,'preserve archived ownership'); END;
CREATE TRIGGER preserve_locator_history BEFORE UPDATE ON episodes WHEN NEW.locator_history_unknown<OLD.locator_history_unknown
BEGIN SELECT RAISE(ABORT,'sticky locator history'); END;
CREATE TABLE path_claims (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    exact_name TEXT NOT NULL CHECK(length(CAST(exact_name AS BLOB)) BETWEEN 1 AND 255 AND exact_name NOT IN ('.','..') AND instr(exact_name,'/')=0 AND instr(exact_name,char(92))=0 AND instr(exact_name,char(0))=0),
    claim_key TEXT NOT NULL,
    stem_key TEXT NOT NULL,
    episode_id TEXT,
    reason TEXT NOT NULL CHECK(reason IN ('owned','unknown','ambiguous','sidecar')),
    PRIMARY KEY(podcast_id,claim_key),
    UNIQUE(podcast_id,episode_id),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id),
    CHECK((reason='owned')=(episode_id IS NOT NULL))
) STRICT;
CREATE UNIQUE INDEX new_owned_stem ON path_claims(podcast_id,stem_key) WHERE reason='owned';
CREATE INDEX claim_stem ON path_claims(podcast_id,stem_key);
INSERT INTO path_claims SELECT * FROM saved_path_claims;
DROP TABLE saved_path_claims;
CREATE TRIGGER immutable_owned_claim BEFORE UPDATE ON path_claims WHEN OLD.reason='owned' AND
    (NEW.podcast_id!=OLD.podcast_id OR NEW.exact_name!=OLD.exact_name OR NEW.claim_key!=OLD.claim_key OR NEW.stem_key!=OLD.stem_key OR NEW.episode_id IS NOT OLD.episode_id OR NEW.reason!=OLD.reason)
BEGIN SELECT RAISE(ABORT,'immutable claim'); END;
CREATE TRIGGER preserve_owned_claim BEFORE DELETE ON path_claims WHEN OLD.reason='owned' AND NOT EXISTS(
    SELECT 1 FROM deletion_intents d JOIN deletion_files f ON f.podcast_id=d.podcast_id
    WHERE d.podcast_id=OLD.podcast_id AND d.phase='catalogue' AND d.held_reason IS NULL
      AND f.claim_key=OLD.claim_key AND f.exact_name=OLD.exact_name AND f.episode_id=OLD.episode_id AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'preserve owned claim'); END;
CREATE TABLE observations (
    observation_id TEXT PRIMARY KEY CHECK(length(observation_id)=32 AND observation_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    episode_id TEXT,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    kind TEXT NOT NULL CHECK(kind IN ('conflict','unresolved','unknown_path')),
    fingerprint TEXT NOT NULL CHECK(length(fingerprint)=64 AND fingerprint NOT GLOB '*[^0-9a-f]*'),
    private_data BLOB NOT NULL CHECK(length(private_data)<=131072),
    reason TEXT NOT NULL,
    identity_guid TEXT,
    identity_locator TEXT,
    UNIQUE(podcast_id,source_generation,fingerprint),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id)
) STRICT;
CREATE INDEX observation_guid ON observations(podcast_id,identity_guid);
CREATE INDEX observation_locator ON observations(podcast_id,identity_locator);
INSERT INTO observations SELECT * FROM saved_observations;
DROP TABLE saved_observations;
CREATE TABLE repair_history (
    repair_id TEXT PRIMARY KEY CHECK(length(repair_id)=32 AND repair_id NOT GLOB '*[^0-9a-f]*'),
    txn_id TEXT NOT NULL UNIQUE CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL REFERENCES episodes(episode_id),
    mode TEXT NOT NULL CHECK(mode IN ('exact','replacement')),
    previous_sha256 TEXT NOT NULL CHECK(length(previous_sha256)=64 AND previous_sha256 NOT GLOB '*[^0-9a-f]*'),
    previous_origin TEXT NOT NULL CHECK(previous_origin IN ('acquired_final','approved_replacement')),
    previous_size INTEGER NOT NULL CHECK(previous_size>0),
    previous_raw_sha256 TEXT NOT NULL CHECK(length(previous_raw_sha256)=64 AND previous_raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    candidate_raw_sha256 TEXT CHECK(length(candidate_raw_sha256)=64 AND candidate_raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    candidate_sha256 TEXT NOT NULL CHECK(length(candidate_sha256)=64 AND candidate_sha256 NOT GLOB '*[^0-9a-f]*'),
    candidate_size INTEGER NOT NULL CHECK(candidate_size>0),
    source_kind TEXT NOT NULL CHECK(source_kind IN ('backup','upstream')),
    private_source_ref TEXT NOT NULL CHECK(length(private_source_ref)=64 AND private_source_ref NOT GLOB '*[^0-9a-f]*'),
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size>=0),
    outcome TEXT NOT NULL,
    completed_at TEXT NOT NULL,
    CHECK((source_kind='backup')=(candidate_raw_sha256 IS NULL)),
    CHECK((damaged_sha256 IS NULL)=(damaged_size IS NULL)),
    CHECK((mode='exact' AND outcome='restored' AND previous_sha256=candidate_sha256 AND previous_size=candidate_size) OR (mode='replacement' AND outcome='replaced' AND source_kind='upstream' AND (previous_sha256!=candidate_sha256 OR previous_size!=candidate_size)))
) STRICT;

INSERT INTO repair_history SELECT * FROM saved_repair_history;
DROP TABLE saved_repair_history;
CREATE TRIGGER immutable_repair_update BEFORE UPDATE ON repair_history
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;
CREATE TRIGGER immutable_repair_delete BEFORE DELETE ON repair_history WHEN NOT EXISTS(
    SELECT 1 FROM deletion_intents d JOIN deletion_files f ON f.podcast_id=d.podcast_id
    WHERE d.phase='catalogue' AND d.held_reason IS NULL AND f.episode_id=OLD.episode_id AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;
CREATE TABLE artwork_evidence (
    podcast_id TEXT NOT NULL,
    claim_key TEXT NOT NULL,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size>0 AND size<=5242880),
    PRIMARY KEY(podcast_id,claim_key),
    FOREIGN KEY(podcast_id,claim_key) REFERENCES path_claims(podcast_id,claim_key)
) STRICT;

INSERT INTO artwork_evidence SELECT * FROM saved_artwork_evidence;
DROP TABLE saved_artwork_evidence;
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
    prepared_format TEXT CHECK(length(prepared_format) BETWEEN 1 AND 12 AND prepared_format NOT GLOB '*[^a-z0-9]*'),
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
    CHECK(kind!='repair' OR prepared_sha256 IS NULL OR (stage_inode IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL AND ((prepared_format IS 'mp3' AND prepared_tag_status IS 'verified') OR (prepared_format IS NOT NULL AND prepared_tag_status IS 'passthrough')))),
    CHECK(prepared_format IS NULL AND prepared_tag_status IS NULL OR ((prepared_format IS 'mp3' AND prepared_tag_status IS 'verified') OR (prepared_format IS NOT NULL AND prepared_tag_status IS 'passthrough'))),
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
INSERT INTO intents_v4 SELECT * FROM saved_intents;
DROP TABLE saved_intents;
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

-- Owned originals retained outside consumer-visible folders. The public claim
-- remains reserved for eventual qualified publication without a rename.
CREATE TABLE protected_originals (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 reason TEXT NOT NULL CHECK(reason IN ('unqualified-media','unqualified-media-metadata','unqualified-embedded-artwork','unqualified-media-codec','unqualified-media-disclosure','media-inspection-limit'))
) STRICT;

CREATE TABLE protected_deletion_dirs (
 podcast_id TEXT PRIMARY KEY REFERENCES deletion_intents(podcast_id) ON DELETE CASCADE,
 folder_mount TEXT NOT NULL, folder_device TEXT NOT NULL, folder_inode TEXT NOT NULL
) STRICT;

-- Publisher-declared ancillary material. A committed BLOB is its complete
-- original, with hash and ownership in the same SQLite transaction.
CREATE TABLE companion_assets (
 asset_id TEXT PRIMARY KEY CHECK(length(asset_id)=64 AND asset_id NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT REFERENCES episodes(episode_id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('artwork','chapters','transcript','notes','chapter-art')),
 locator TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL, parent_id TEXT REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL, generation INTEGER NOT NULL,
 retry_at INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL CHECK(state IN ('pending','retained','unavailable')),
 body BLOB, sha256 TEXT, effective TEXT,
 CHECK((state='retained' AND body IS NOT NULL AND length(body)<=10485760 AND length(sha256)=64) OR (state!='retained' AND body IS NULL AND sha256 IS NULL))
) STRICT;
CREATE INDEX companion_ready ON companion_assets(podcast_id,state,retry_at,generation,asset_id);

CREATE INDEX companion_rss ON companion_assets(podcast_id,episode_id,state,generation,asset_id);
CREATE TABLE companion_limits (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE) STRICT;
CREATE TABLE companion_scans (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE) STRICT;

-- Current accepted item JSON may contain several independently bounded note
-- fields and escaped text. Keep the aggregate snapshot budget unchanged.
CREATE TEMP TABLE saved_accepted_items AS SELECT * FROM accepted_items;
DROP TABLE accepted_items;
CREATE TABLE accepted_items (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    item_ordinal INTEGER NOT NULL CHECK(item_ordinal>=0 AND item_ordinal<10000),
    raw_item BLOB NOT NULL CHECK(length(raw_item)<=4194304),
    PRIMARY KEY(podcast_id,item_ordinal)
) STRICT;
INSERT INTO accepted_items SELECT * FROM saved_accepted_items;
DROP TABLE saved_accepted_items;

-- A promotion changes only the location of an already owned original. Both
-- names and their parents are bound before the no-replace rename. The private
-- claim remains authoritative until the two parents have been synced.
CREATE TABLE protected_promotions (
 episode_id TEXT PRIMARY KEY REFERENCES protected_originals(episode_id),
 private_mount TEXT NOT NULL, private_device TEXT NOT NULL, private_inode TEXT NOT NULL,
 public_mount TEXT NOT NULL, public_device TEXT NOT NULL, public_inode TEXT NOT NULL,
 file_mount TEXT NOT NULL, file_device TEXT NOT NULL, file_inode TEXT NOT NULL,
 size INTEGER NOT NULL CHECK(size>0),
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1))
) STRICT;

-- A unique publisher-declared audio alternative may be attempted before any
-- original has been archived. Identity continues to be tied to the primary
-- observation. Retain the successful alternate locator as private provenance.
CREATE TABLE audio_alternates (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 generation INTEGER NOT NULL CHECK(generation>=0),
 locator TEXT NOT NULL, advisory_length INTEGER NOT NULL CHECK(advisory_length>=0)
) STRICT;
CREATE TABLE archived_alternate_sources (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 locator TEXT NOT NULL, source_generation INTEGER NOT NULL CHECK(source_generation>=0)
) STRICT;

CREATE TABLE repair_alternate_sources (
 txn_id TEXT PRIMARY KEY REFERENCES intents(txn_id) ON DELETE CASCADE,
 locator TEXT NOT NULL, source_generation INTEGER NOT NULL CHECK(source_generation>=0)
) STRICT;
