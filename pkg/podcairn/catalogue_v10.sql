-- Add a first-class private correction representation without changing any
-- existing companion identity, digest, body, claim, or journal. Foreign keys
-- remain enabled. The migration driver compares every pre-existing row and
-- reserves disk for the rebuild after verifying a pre-upgrade backup.
DROP VIEW companion_all_verifications;
DROP TRIGGER preserve_companion_file;
DROP INDEX companion_ready;
DROP INDEX companion_rss;
DROP INDEX companion_current_order;
DROP INDEX companion_content_match;
DROP INDEX companion_verification_age;
DROP INDEX companion_declaration_due;
DROP INDEX companion_declaration_current;
DROP INDEX companion_declaration_parent;
DROP INDEX companion_version_asset;
DROP INDEX companion_version_order;
ALTER TABLE companion_assets RENAME TO old_companion_assets;
ALTER TABLE companion_verifications RENAME TO old_companion_verifications;
ALTER TABLE companion_declarations RENAME TO old_companion_declarations;
ALTER TABLE companion_versions RENAME TO old_companion_versions;
ALTER TABLE companion_files RENAME TO old_companion_files;
ALTER TABLE companion_file_intents RENAME TO old_companion_file_intents;
ALTER TABLE companion_file_observations RENAME TO old_companion_file_observations;
ALTER TABLE companion_blob_repair_previews RENAME TO old_companion_blob_repair_previews;
ALTER TABLE companion_blob_repair_history RENAME TO old_companion_blob_repair_history;
ALTER TABLE companion_file_repairs RENAME TO old_companion_file_repairs;
ALTER TABLE companion_file_repair_history RENAME TO old_companion_file_repair_history;
CREATE TABLE companion_assets (
 asset_id TEXT PRIMARY KEY CHECK(length(asset_id)=64 AND asset_id NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT REFERENCES episodes(episode_id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('artwork','chapters','transcript','notes','chapter-art','wavpack-correction')),
 locator TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL, parent_id TEXT REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL, generation INTEGER NOT NULL,
 retry_at INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL CHECK(state IN ('pending','retained','unavailable')),
 body BLOB, sha256 TEXT, effective TEXT,
 CHECK((state='retained' AND body IS NOT NULL AND length(body)<=10485760 AND length(sha256)=64) OR (state!='retained' AND body IS NULL AND sha256 IS NULL))
) STRICT;
CREATE TABLE companion_verifications (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 baseline_sha256 TEXT NOT NULL CHECK(length(baseline_sha256)=64 AND baseline_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*'),
 status TEXT NOT NULL CHECK(status IN ('verified','mismatch')),
 checked_at TEXT NOT NULL,
 CHECK((status='verified')=(baseline_sha256=observed_sha256))
) STRICT;
CREATE TABLE companion_declarations (
 declaration_id TEXT PRIMARY KEY CHECK(length(declaration_id)=64 AND declaration_id NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT REFERENCES episodes(episode_id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('artwork','chapters','transcript','chapter-art','wavpack-correction')),
 locator TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL,
 parent_id TEXT REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0), generation INTEGER NOT NULL CHECK(generation>=0),
 hint TEXT NOT NULL DEFAULT '', current_id TEXT REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 next_at INTEGER NOT NULL DEFAULT 0 CHECK(next_at>=0), retry_at INTEGER NOT NULL DEFAULT 0 CHECK(retry_at>=0),
 etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '',
 CHECK((kind='chapter-art')=(parent_id IS NOT NULL))
) STRICT;
CREATE TABLE companion_versions (
 declaration_id TEXT NOT NULL REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE,
 asset_id TEXT NOT NULL REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 effective TEXT NOT NULL, first_generation INTEGER NOT NULL CHECK(first_generation>=0), last_generation INTEGER NOT NULL CHECK(last_generation>=first_generation),
 PRIMARY KEY(declaration_id,asset_id,source_generation,effective)
) STRICT;
CREATE TABLE companion_files (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 size INTEGER NOT NULL CHECK(size>10485760 AND size<=268435456)
) STRICT;
CREATE TABLE companion_file_intents (
 podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 declaration_id TEXT NOT NULL REFERENCES companion_declarations(declaration_id),
 stage TEXT NOT NULL UNIQUE CHECK(length(stage) BETWEEN 1 AND 100 AND instr(stage,'/')=0 AND instr(stage,char(92))=0 AND stage NOT IN ('.','..')),
 stage_mount TEXT, stage_device TEXT, stage_inode TEXT,
 dir_mount TEXT NOT NULL, dir_device TEXT NOT NULL, dir_inode TEXT NOT NULL,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0), generation INTEGER NOT NULL CHECK(generation>=0),
 effective TEXT NOT NULL, asset_id TEXT, sha256 TEXT, size INTEGER,
 etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '',
 phase TEXT NOT NULL CHECK(phase IN ('receiving','prepared','duplicate_cleanup')),
 restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1)),
 CHECK((stage_inode IS NULL AND stage_mount IS NULL AND stage_device IS NULL) OR (stage_inode IS NOT NULL AND stage_mount IS NOT NULL AND stage_device IS NOT NULL)),
 CHECK((phase='receiving' AND asset_id IS NULL AND sha256 IS NULL AND size IS NULL) OR (phase!='receiving' AND stage_inode IS NOT NULL AND length(asset_id)=64 AND asset_id NOT GLOB '*[^0-9a-f]*' AND length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*' AND size>10485760 AND size<=268435456))
) STRICT;
CREATE TABLE companion_file_observations (
 asset_id TEXT PRIMARY KEY REFERENCES companion_files(asset_id) ON DELETE CASCADE,
 observed_sha256 TEXT CHECK(observed_sha256 IS NULL OR (length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*')),
 status TEXT NOT NULL CHECK(status IN ('verified','mismatch','missing','unreadable')),
 checked_at TEXT NOT NULL
) STRICT;
CREATE TABLE companion_blob_repair_previews (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL UNIQUE REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 podcast_id TEXT NOT NULL UNIQUE REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 generation INTEGER NOT NULL CHECK(generation>=0), source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*' AND observed_sha256!=expected_sha256),
 observed_size INTEGER NOT NULL CHECK(observed_size BETWEEN 0 AND 10485760),
 candidate BLOB NOT NULL CHECK(length(candidate)<=10485760),
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, token_sha256 TEXT NOT NULL CHECK(length(token_sha256)=64 AND token_sha256 NOT GLOB '*[^0-9a-f]*'),
 expires_at TEXT NOT NULL
) STRICT;
CREATE TABLE companion_blob_repair_history (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*' AND observed_sha256!=expected_sha256),
 observed_size INTEGER NOT NULL CHECK(observed_size BETWEEN 0 AND 10485760),
 restored_size INTEGER NOT NULL CHECK(restored_size BETWEEN 0 AND 10485760),
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, repaired_at TEXT NOT NULL
) STRICT;
CREATE TABLE companion_file_repairs (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL UNIQUE REFERENCES companion_files(asset_id),
 podcast_id TEXT NOT NULL UNIQUE REFERENCES podcasts(podcast_id),
 generation INTEGER NOT NULL CHECK(generation>=0), source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 size INTEGER NOT NULL CHECK(size>10485760 AND size<=268435456),
 mode TEXT NOT NULL CHECK(mode IN ('missing-exact','damaged-exact')),
 dir_mount TEXT NOT NULL, dir_device TEXT NOT NULL, dir_inode TEXT NOT NULL,
 old_mount TEXT, old_device TEXT, old_inode TEXT, old_sha256 TEXT, old_size INTEGER,
 stage_mount TEXT, stage_device TEXT, stage_inode TEXT,
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, token_sha256 TEXT, expires_at TEXT,
 phase TEXT NOT NULL CHECK(phase IN ('receiving','preview','approved','cleanup','cancel_cleanup')),
 restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1)), held INTEGER NOT NULL DEFAULT 0 CHECK(held IN (0,1)),
 CHECK((mode='missing-exact' AND old_mount IS NULL AND old_device IS NULL AND old_inode IS NULL AND old_sha256 IS NULL AND old_size IS NULL) OR (mode='damaged-exact' AND old_mount IS NOT NULL AND old_device IS NOT NULL AND old_inode IS NOT NULL AND old_sha256 IS NOT NULL AND old_size IS NOT NULL AND length(old_sha256)=64 AND old_sha256 NOT GLOB '*[^0-9a-f]*' AND old_size BETWEEN 0 AND 268435456 AND (old_sha256!=expected_sha256 OR old_size!=size))),
 CHECK((stage_inode IS NULL AND stage_mount IS NULL AND stage_device IS NULL) OR (stage_inode IS NOT NULL AND stage_mount IS NOT NULL AND stage_device IS NOT NULL)),
 CHECK(phase='receiving' OR (stage_inode IS NOT NULL AND token_sha256 IS NOT NULL AND length(token_sha256)=64 AND token_sha256 NOT GLOB '*[^0-9a-f]*' AND expires_at IS NOT NULL))
) STRICT;
CREATE TABLE companion_file_repair_history (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL REFERENCES companion_files(asset_id) ON DELETE CASCADE,
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 size INTEGER NOT NULL CHECK(size>10485760 AND size<=268435456),
 mode TEXT NOT NULL CHECK(mode IN ('missing-exact','damaged-exact')),
 observed_sha256 TEXT, observed_size INTEGER,
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, repaired_at TEXT NOT NULL,
 CHECK((mode='missing-exact' AND observed_sha256 IS NULL AND observed_size IS NULL) OR (mode='damaged-exact' AND observed_sha256 IS NOT NULL AND observed_size IS NOT NULL AND length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*' AND observed_size BETWEEN 0 AND 268435456 AND (observed_sha256!=expected_sha256 OR observed_size!=size)))
) STRICT;
INSERT INTO companion_assets SELECT * FROM old_companion_assets;
INSERT INTO companion_verifications SELECT * FROM old_companion_verifications;
INSERT INTO companion_declarations SELECT * FROM old_companion_declarations;
INSERT INTO companion_versions SELECT * FROM old_companion_versions;
INSERT INTO companion_files SELECT * FROM old_companion_files;
INSERT INTO companion_file_intents SELECT * FROM old_companion_file_intents;
INSERT INTO companion_file_observations SELECT * FROM old_companion_file_observations;
INSERT INTO companion_blob_repair_previews SELECT * FROM old_companion_blob_repair_previews;
INSERT INTO companion_blob_repair_history SELECT * FROM old_companion_blob_repair_history;
INSERT INTO companion_file_repairs SELECT * FROM old_companion_file_repairs;
INSERT INTO companion_file_repair_history SELECT * FROM old_companion_file_repair_history;
DROP TABLE old_companion_file_repair_history;
DROP TABLE old_companion_file_repairs;
DROP TABLE old_companion_blob_repair_history;
DROP TABLE old_companion_blob_repair_previews;
DROP TABLE old_companion_file_observations;
DROP TABLE old_companion_file_intents;
DROP TABLE old_companion_files;
DROP TABLE old_companion_versions;
DROP TABLE old_companion_declarations;
DROP TABLE old_companion_verifications;
DROP TABLE old_companion_assets;
CREATE INDEX companion_ready ON companion_assets(podcast_id,state,retry_at,generation,asset_id);
CREATE INDEX companion_rss ON companion_assets(podcast_id,episode_id,state,generation,asset_id);
CREATE INDEX companion_current_order ON companion_assets(podcast_id,episode_id,kind,state,generation DESC,(CASE WHEN mime='text/html' THEN 0 ELSE 1 END),asset_id);
CREATE INDEX companion_content_match ON companion_assets(podcast_id,episode_id,kind,mime,language,parent_id,sha256,state);
CREATE INDEX companion_verification_age ON companion_verifications(checked_at,asset_id);
CREATE INDEX companion_declaration_due ON companion_declarations(podcast_id,source_generation,next_at,retry_at,declaration_id);
CREATE INDEX companion_declaration_current ON companion_declarations(current_id);
CREATE INDEX companion_declaration_parent ON companion_declarations(parent_id);
CREATE INDEX companion_version_asset ON companion_versions(asset_id,declaration_id);
CREATE INDEX companion_version_order ON companion_versions(declaration_id,last_generation DESC,asset_id);
CREATE VIEW companion_all_verifications AS SELECT asset_id,status,checked_at FROM companion_verifications UNION ALL SELECT asset_id,status,checked_at FROM companion_file_observations;
CREATE TRIGGER preserve_companion_file BEFORE DELETE ON companion_files WHEN NOT EXISTS(
 SELECT 1 FROM companion_assets a JOIN deletion_intents d ON d.podcast_id=a.podcast_id JOIN deletion_files f ON f.podcast_id=d.podcast_id
 WHERE a.asset_id=OLD.asset_id AND d.phase='catalogue' AND d.held_reason IS NULL AND f.exact_name='companion-'||OLD.asset_id||'.asset' AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'preserve companion original'); END;
-- Associate explicit correction declarations with a unique base locator in
-- the accepted source generation. Store structural envelopes independently
-- of immutable body digests, never as a decoded-payload guarantee.
CREATE TABLE wavpack_correction_bindings (
 declaration_id TEXT NOT NULL REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 base_locator TEXT NOT NULL CHECK(length(CAST(base_locator AS BLOB)) BETWEEN 1 AND 8192),
 PRIMARY KEY(declaration_id,source_generation)
) STRICT;
CREATE TABLE wavpack_base_proofs (
 episode_id TEXT NOT NULL REFERENCES episodes(episode_id) ON DELETE CASCADE,
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 8192),
 envelope TEXT NOT NULL CHECK(length(envelope)=64 AND envelope NOT GLOB '*[^0-9a-f]*'),
 PRIMARY KEY(episode_id,sha256,source_generation,locator)
) STRICT;
CREATE TABLE wavpack_correction_proofs (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 envelope TEXT NOT NULL CHECK(length(envelope)=64 AND envelope NOT GLOB '*[^0-9a-f]*')
) STRICT;
CREATE INDEX wavpack_correction_assets ON companion_assets(asset_id) WHERE kind='wavpack-correction' AND state='retained';
CREATE INDEX wavpack_correction_declarations ON companion_declarations(podcast_id,declaration_id) WHERE kind='wavpack-correction';
PRAGMA user_version=10;
