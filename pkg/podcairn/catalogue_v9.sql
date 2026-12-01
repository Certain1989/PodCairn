-- Small companion originals are already SQLite BLOBs. Their exact repair
-- candidate is private and bounded, and approval, restoration, observation
-- and immutable repair evidence commit in one SQLite transaction.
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

-- File-backed companion repair uses the existing protected directory and
-- private staging mount. Keep physical evidence until committed cleanup.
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
PRAGMA user_version=9;
