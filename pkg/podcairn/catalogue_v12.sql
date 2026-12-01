-- Explicit clone reconciliation evidence survives journal completion.
CREATE TABLE companion_clone_rebindings (
 confirmation_sha256 TEXT PRIMARY KEY CHECK(length(confirmation_sha256)=64 AND confirmation_sha256 NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('acquisition','repair')),
 subject TEXT NOT NULL CHECK(length(subject) BETWEEN 1 AND 128),
 manifest_sha256 TEXT NOT NULL CHECK(length(manifest_sha256)=64 AND manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 evidence TEXT NOT NULL CHECK(length(evidence) BETWEEN 1 AND 16384),
 confirmed_at TEXT NOT NULL
) STRICT;
PRAGMA user_version=12;
