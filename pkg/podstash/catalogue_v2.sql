-- Private catalogue. This migration is executed only by explicit initialization
-- or clone migration, never by a normal open. All foreign keys are restrictive.
CREATE TABLE archive (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    archive_id TEXT NOT NULL UNIQUE CHECK(length(archive_id)=32 AND archive_id NOT GLOB '*[^0-9a-f]*'),
    state TEXT NOT NULL CHECK(state IN ('pending','active')),
    migration_id TEXT REFERENCES migration_records(migration_id)
) STRICT;
CREATE TABLE migration_records (
    migration_id TEXT PRIMARY KEY CHECK(length(migration_id)=32 AND migration_id NOT GLOB '*[^0-9a-f]*'),
    phase TEXT NOT NULL CHECK(phase IN ('pending','metadata_move','sentinel','active','held')),
    plan_sha256 TEXT NOT NULL CHECK(length(plan_sha256)=64 AND plan_sha256 NOT GLOB '*[^0-9a-f]*'),
    backup_manifest BLOB NOT NULL CHECK(length(backup_manifest)<=8388608),
    restore_proof BLOB NOT NULL CHECK(length(restore_proof)<=8388608)
) STRICT;
CREATE TABLE migration_files (
    migration_id TEXT NOT NULL REFERENCES migration_records(migration_id),
    relative_path TEXT NOT NULL,
    source_identity TEXT NOT NULL,
    source_sha256 TEXT NOT NULL CHECK(length(source_sha256)=64 AND source_sha256 NOT GLOB '*[^0-9a-f]*'),
    backup_path TEXT NOT NULL,
    phase TEXT NOT NULL CHECK(phase IN ('planned','backed_up','removed','held')),
    PRIMARY KEY(migration_id,relative_path)
) STRICT;
CREATE TABLE podcasts (
    podcast_id TEXT PRIMARY KEY CHECK(length(podcast_id)=32 AND podcast_id NOT GLOB '*[^0-9a-f]*'),
    folder_name TEXT NOT NULL UNIQUE CHECK(length(CAST(folder_name AS BLOB)) BETWEEN 1 AND 255 AND folder_name NOT IN ('.','..','.podstash-private') AND instr(folder_name,'/')=0 AND instr(folder_name,char(92))=0 AND instr(folder_name,char(0))=0),
    folder_claim_key TEXT NOT NULL UNIQUE,
    source_url TEXT NOT NULL CHECK(length(CAST(source_url AS BLOB)) BETWEEN 1 AND 8192),
    auth_ref TEXT,
    paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1)),
    filters TEXT NOT NULL DEFAULT '{"version":1}' CHECK(length(CAST(filters AS BLOB))<=65536 AND json_valid(filters) AND json_extract(filters,'$.version')=1),
    source_generation INTEGER NOT NULL DEFAULT 0 CHECK(source_generation>=0),
    generation INTEGER NOT NULL DEFAULT 0 CHECK(generation>=0),
    accepted_source_generation INTEGER,
    accepted_generation INTEGER,
    snapshot_sha256 TEXT CHECK(length(snapshot_sha256)=64 AND snapshot_sha256 NOT GLOB '*[^0-9a-f]*'),
    validator_requested TEXT,
    validator_effective TEXT,
    validator_representation TEXT,
    validator_auth_generation INTEGER,
    etag TEXT CHECK(length(CAST(etag AS BLOB))<=8192),
    last_modified TEXT CHECK(length(CAST(last_modified AS BLOB))<=8192),
    last_changed_at TEXT,
    observed_item_count INTEGER NOT NULL DEFAULT 0 CHECK(observed_item_count>=0),
    title TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL DEFAULT '',
    publisher TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    image_url TEXT NOT NULL DEFAULT '',
    added_at TEXT,
    metadata_history_unknown INTEGER NOT NULL DEFAULT 0 CHECK(metadata_history_unknown IN (0,1)),
    index_history_unknown INTEGER NOT NULL DEFAULT 0 CHECK(index_history_unknown IN (0,1)),
    legacy_order_unknown INTEGER NOT NULL DEFAULT 0 CHECK(legacy_order_unknown IN (0,1)),
    next_ordinal INTEGER NOT NULL DEFAULT 1 CHECK(next_ordinal BETWEEN 1 AND 4294967296),
    held_reason TEXT,
    CHECK((accepted_source_generation IS NULL AND accepted_generation IS NULL AND snapshot_sha256 IS NULL AND validator_requested IS NULL AND validator_effective IS NULL AND validator_representation IS NULL AND validator_auth_generation IS NULL AND etag IS NULL AND last_modified IS NULL) OR
          (accepted_source_generation IS NOT NULL AND accepted_generation IS NOT NULL AND accepted_source_generation=source_generation AND accepted_generation BETWEEN 0 AND generation AND snapshot_sha256 IS NOT NULL AND validator_requested IS NOT NULL AND validator_effective IS NOT NULL AND validator_representation IS NOT NULL AND validator_auth_generation IS NOT NULL AND validator_auth_generation>=0))
) STRICT;
CREATE TABLE folder_claims (
    claim_key TEXT PRIMARY KEY,
    exact_name TEXT NOT NULL,
    podcast_id TEXT UNIQUE REFERENCES podcasts(podcast_id),
    reason TEXT NOT NULL CHECK(reason IN ('owned','unknown','ambiguous','private')),
    CHECK((reason='owned')=(podcast_id IS NOT NULL))
) STRICT;
CREATE TABLE folder_aliases (
 claim_key TEXT NOT NULL REFERENCES folder_claims(claim_key),
 exact_name TEXT NOT NULL,
 PRIMARY KEY(claim_key,exact_name)
) STRICT;
CREATE TABLE episodes (
    episode_id TEXT PRIMARY KEY CHECK(length(episode_id)=32 AND episode_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    first_seen TEXT NOT NULL,
    identity_kind TEXT NOT NULL CHECK(identity_kind IN ('guid','guidless','legacy')),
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
    format TEXT CHECK(format IN ('mp3','m4a','m4b','mp4','flac','ogg','opus')),
    tag_status TEXT NOT NULL DEFAULT 'pending' CHECK(tag_status IN ('pending','verified','passthrough','failed','legacy_unknown')),
    raw_sha256 TEXT CHECK(length(raw_sha256)=64 AND raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    final_size INTEGER CHECK(final_size>=0),
    final_sha256 TEXT CHECK(length(final_sha256)=64 AND final_sha256 NOT GLOB '*[^0-9a-f]*'),
    hash_origin TEXT CHECK(hash_origin IN ('acquired_final','legacy_observed','approved_replacement')),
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
    CHECK(phase!='archived' OR identity_kind='legacy' OR (final_size IS NOT NULL AND final_sha256 IS NOT NULL AND raw_sha256 IS NOT NULL AND format IS NOT NULL AND ordinal IS NOT NULL AND tag_status IN ('verified','passthrough')))
) STRICT;
CREATE INDEX episode_work ON episodes(podcast_id,phase,ordinal,episode_id);
CREATE INDEX episode_locator ON episodes(podcast_id,identity_kind,exact_locator);
CREATE TABLE path_claims (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    exact_name TEXT NOT NULL CHECK(length(CAST(exact_name AS BLOB)) BETWEEN 1 AND 255 AND exact_name NOT IN ('.','..') AND instr(exact_name,'/')=0 AND instr(exact_name,char(92))=0 AND instr(exact_name,char(0))=0),
    claim_key TEXT NOT NULL,
    stem_key TEXT NOT NULL,
    episode_id TEXT,
    reason TEXT NOT NULL CHECK(reason IN ('owned','unknown','ambiguous','sidecar')),
    legacy INTEGER NOT NULL DEFAULT 0 CHECK(legacy IN (0,1)),
    PRIMARY KEY(podcast_id,claim_key),
    UNIQUE(podcast_id,episode_id),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id),
    CHECK((reason='owned')=(episode_id IS NOT NULL))
) STRICT;
CREATE UNIQUE INDEX new_owned_stem ON path_claims(podcast_id,stem_key) WHERE reason='owned' AND legacy=0;
CREATE INDEX claim_stem ON path_claims(podcast_id,stem_key);
CREATE TABLE path_aliases (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
 exact_name TEXT NOT NULL,
 claim_key TEXT NOT NULL,
 stem_key TEXT NOT NULL,
 reason TEXT NOT NULL,
 PRIMARY KEY(podcast_id,exact_name)
) STRICT;
CREATE TABLE observations (
    observation_id TEXT PRIMARY KEY CHECK(length(observation_id)=32 AND observation_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    episode_id TEXT,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    kind TEXT NOT NULL CHECK(kind IN ('conflict','unresolved','legacy_claim','unknown_path')),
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
-- Current accepted feed representation, bounded by parser admission. Retain
-- exact private item data, not merely the normalized episode fields.
CREATE TABLE accepted_items (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    item_ordinal INTEGER NOT NULL CHECK(item_ordinal>=0 AND item_ordinal<10000),
    raw_item BLOB NOT NULL CHECK(length(raw_item)<=131072),
    PRIMARY KEY(podcast_id,item_ordinal)
) STRICT;
-- Known locator/GUID context is private. Bound it rather than forgetting
-- previously seen secrets when a feed rotates URLs or drops old episodes.
CREATE TABLE private_locators (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    value TEXT NOT NULL CHECK(length(CAST(value AS BLOB)) BETWEEN 1 AND 8192),
    PRIMARY KEY(podcast_id,value)
) STRICT;
-- Exact source files and row slices are provenance only, not live state.
CREATE TABLE legacy_files (
    file_id TEXT PRIMARY KEY CHECK(length(file_id)=32 AND file_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT REFERENCES podcasts(podcast_id),
    relative_path TEXT NOT NULL,
    physical_identity TEXT NOT NULL,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    kind TEXT NOT NULL CHECK(kind IN ('meta','index','other')),
    raw_bytes BLOB NOT NULL CHECK(length(raw_bytes)<=8388608),
    UNIQUE(relative_path,physical_identity,sha256)
) STRICT;
CREATE TABLE legacy_audit (
    relative_path TEXT PRIMARY KEY,
    status TEXT NOT NULL CHECK(status IN ('inspected','held')),
    reason TEXT NOT NULL
) STRICT;
CREATE TABLE legacy_rows (
    file_id TEXT NOT NULL REFERENCES legacy_files(file_id),
    row_ordinal INTEGER NOT NULL CHECK(row_ordinal>=0),
    raw_row BLOB NOT NULL CHECK(length(raw_row)<=8388608),
    raw_guid TEXT,
    raw_locator TEXT,
    raw_identity_kind TEXT,
    podcast_id TEXT REFERENCES podcasts(podcast_id),
    episode_id TEXT,
    disposition TEXT NOT NULL CHECK(disposition IN ('owned','matched','held','unresolved','pending','skipped')),
    reason TEXT,
    claim_group TEXT,
    PRIMARY KEY(file_id,row_ordinal),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id),
    CHECK(episode_id IS NULL OR podcast_id IS NOT NULL)
) STRICT;
CREATE INDEX legacy_guid ON legacy_rows(podcast_id,raw_guid);
CREATE INDEX legacy_locator ON legacy_rows(podcast_id,raw_locator);
CREATE TABLE intents (
    txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL UNIQUE REFERENCES episodes(episode_id),
    kind TEXT NOT NULL CHECK(kind IN ('acquire','repair')),
    phase TEXT NOT NULL CHECK(phase IN ('acquiring','prepared','repair_preview','repair_approved','repair_exchanged','published_cleanup')),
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
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size>=0),
    old_mount TEXT,
    old_device TEXT,
    old_inode TEXT,
    preview_expires_at TEXT,
    reserved_bytes INTEGER NOT NULL DEFAULT 0 CHECK(reserved_bytes>=0),
    approved_sha256 TEXT CHECK(length(approved_sha256)=64 AND approved_sha256 NOT GLOB '*[^0-9a-f]*'),
    confirmation_fingerprint TEXT UNIQUE CHECK(length(confirmation_fingerprint)=64 AND confirmation_fingerprint NOT GLOB '*[^0-9a-f]*'),
    held_reason TEXT,
    CHECK((stage_mount IS NULL AND stage_device IS NULL AND stage_inode IS NULL) OR (stage_mount IS NOT NULL AND stage_device IS NOT NULL AND stage_inode IS NOT NULL)),
    CHECK((raw_mount IS NULL AND raw_device IS NULL AND raw_inode IS NULL) OR (raw_mount IS NOT NULL AND raw_device IS NOT NULL AND raw_inode IS NOT NULL)),
    CHECK(kind!='acquire' OR phase='acquiring' OR raw_inode IS NULL),
    CHECK((final_mount IS NULL AND final_device IS NULL AND final_inode IS NULL) OR (final_mount IS NOT NULL AND final_device IS NOT NULL AND final_inode IS NOT NULL)),
    CHECK((old_mount IS NULL AND old_device IS NULL AND old_inode IS NULL) OR (old_mount IS NOT NULL AND old_device IS NOT NULL AND old_inode IS NOT NULL)),
    CHECK((kind='acquire' AND phase IN ('acquiring','prepared','published_cleanup')) OR (kind='repair' AND phase IN ('repair_preview','repair_approved','repair_exchanged','published_cleanup'))),
    CHECK(kind!='acquire' OR phase='acquiring' OR (stage_inode IS NOT NULL AND final_name IS NOT NULL AND prepared_size IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_format IS NOT NULL AND prepared_tag_status IS NOT NULL AND raw_sha256 IS NOT NULL)),
    CHECK(kind!='repair' OR phase='repair_preview' OR (approved_sha256 IS NOT NULL AND confirmation_fingerprint IS NOT NULL))
) STRICT;
CREATE TABLE repair_history (
    repair_id TEXT PRIMARY KEY CHECK(length(repair_id)=32 AND repair_id NOT GLOB '*[^0-9a-f]*'),
    txn_id TEXT NOT NULL UNIQUE CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL REFERENCES episodes(episode_id),
    mode TEXT NOT NULL CHECK(mode IN ('exact','replacement')),
    previous_sha256 TEXT CHECK(length(previous_sha256)=64 AND previous_sha256 NOT GLOB '*[^0-9a-f]*'),
    previous_origin TEXT CHECK(previous_origin IN ('acquired_final','legacy_observed','approved_replacement')),
    previous_size INTEGER CHECK(previous_size>=0),
    candidate_sha256 TEXT NOT NULL CHECK(length(candidate_sha256)=64 AND candidate_sha256 NOT GLOB '*[^0-9a-f]*'),
    candidate_size INTEGER NOT NULL CHECK(candidate_size>=0),
    source_kind TEXT NOT NULL CHECK(source_kind IN ('backup','upstream')),
    private_source_ref TEXT,
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size>=0),
    outcome TEXT NOT NULL,
    completed_at TEXT NOT NULL,
    CHECK((previous_sha256 IS NULL)=(previous_origin IS NULL))
) STRICT;
-- Preserve ownership and provenance. Repairs change digest via an audited
-- transaction but never reassign the identity or path.
CREATE TRIGGER immutable_episode BEFORE UPDATE ON episodes WHEN
    NEW.episode_id!=OLD.episode_id OR NEW.podcast_id!=OLD.podcast_id OR
    (OLD.ordinal IS NOT NULL AND NEW.ordinal IS NOT OLD.ordinal) OR
    NEW.first_seen!=OLD.first_seen OR NEW.backfill!=OLD.backfill
BEGIN SELECT RAISE(ABORT,'immutable episode'); END;
CREATE TRIGGER immutable_podcast BEFORE UPDATE ON podcasts WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.folder_name!=OLD.folder_name OR NEW.folder_claim_key!=OLD.folder_claim_key OR
    NEW.source_generation<OLD.source_generation OR NEW.generation<OLD.generation OR NEW.next_ordinal<OLD.next_ordinal OR
    NEW.metadata_history_unknown<OLD.metadata_history_unknown OR NEW.index_history_unknown<OLD.index_history_unknown
BEGIN SELECT RAISE(ABORT,'immutable podcast or sticky history'); END;
CREATE TRIGGER immutable_owned_claim BEFORE UPDATE ON path_claims WHEN OLD.reason='owned' AND
    (NEW.podcast_id!=OLD.podcast_id OR NEW.exact_name!=OLD.exact_name OR NEW.claim_key!=OLD.claim_key OR NEW.stem_key!=OLD.stem_key OR NEW.episode_id IS NOT OLD.episode_id OR NEW.reason!=OLD.reason)
BEGIN SELECT RAISE(ABORT,'immutable claim'); END;
CREATE TRIGGER preserve_owned_claim BEFORE DELETE ON path_claims WHEN OLD.reason='owned'
BEGIN SELECT RAISE(ABORT,'preserve owned claim'); END;
CREATE TRIGGER preserve_archived BEFORE UPDATE ON episodes WHEN OLD.phase='archived' AND NEW.phase!='archived'
BEGIN SELECT RAISE(ABORT,'preserve archived ownership'); END;
CREATE TRIGGER preserve_locator_history BEFORE UPDATE ON episodes WHEN NEW.locator_history_unknown<OLD.locator_history_unknown
BEGIN SELECT RAISE(ABORT,'sticky locator history'); END;
CREATE TRIGGER immutable_repair_update BEFORE UPDATE ON repair_history
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;
CREATE TRIGGER immutable_repair_delete BEFORE DELETE ON repair_history
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;
PRAGMA user_version=2;
