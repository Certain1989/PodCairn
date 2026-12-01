-- Large originals occupy ordinary files in the existing protected namespace.
-- An empty BLOB is a storage marker only when the explicit file claim exists.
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
CREATE VIEW companion_all_verifications AS SELECT asset_id,status,checked_at FROM companion_verifications UNION ALL SELECT asset_id,status,checked_at FROM companion_file_observations;
-- Prevent loss of an owned file's catalogue record through any removal path
-- other than completed, explicitly approved archive deletion.
CREATE TRIGGER preserve_companion_file BEFORE DELETE ON companion_files WHEN NOT EXISTS(
 SELECT 1 FROM companion_assets a JOIN deletion_intents d ON d.podcast_id=a.podcast_id JOIN deletion_files f ON f.podcast_id=d.podcast_id
 WHERE a.asset_id=OLD.asset_id AND d.phase='catalogue' AND d.held_reason IS NULL AND f.exact_name='companion-'||OLD.asset_id||'.asset' AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'preserve companion original'); END;
PRAGMA user_version=8;
