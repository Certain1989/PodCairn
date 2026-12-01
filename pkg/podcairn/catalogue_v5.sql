-- Independent integrity observations for immutable companion originals.
-- Absence of a row means unchecked, including originals retained by v4.
CREATE TABLE companion_verifications (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 baseline_sha256 TEXT NOT NULL CHECK(length(baseline_sha256)=64 AND baseline_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*'),
 status TEXT NOT NULL CHECK(status IN ('verified','mismatch')),
 checked_at TEXT NOT NULL,
 CHECK((status='verified')=(baseline_sha256=observed_sha256))
) STRICT;
CREATE INDEX companion_verification_age ON companion_verifications(checked_at,asset_id);
CREATE TABLE companion_verification_schedule (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 companion_first INTEGER NOT NULL CHECK(companion_first IN (0,1))
) STRICT;
CREATE INDEX companion_current_order ON companion_assets(podcast_id,episode_id,kind,state,generation DESC,(CASE WHEN mime='text/html' THEN 0 ELSE 1 END),asset_id);
PRAGMA user_version=5;
